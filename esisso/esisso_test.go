package esisso

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

var b64 = base64.RawURLEncoding.EncodeToString

// sso is a small EVE SSO. Refresh tokens rotate: r1 gives r2, r2 gives r3.
type sso struct {
	t        *testing.T
	rsa      *rsa.PrivateKey
	ec       *ecdsa.PrivateKey
	mu       sync.Mutex
	clock    time.Time
	refresh  int // the only valid refresh token is "r<n>"
	form     url.Values
	auth     string
	calls    int
	keyCalls int
	broken   bool
}

func setup(t *testing.T, secret string) (*sso, *Client) {
	t.Helper()
	s := &sso{t: t, clock: time.Now(), refresh: 1}
	var err error
	if s.rsa, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
		t.Fatal(err)
	}
	if s.ec, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	c := New(Config{ClientID: "app", ClientSecret: secret, RedirectURL: "https://example.com/callback", Endpoints: Endpoints{
		Authorize: srv.URL + "/authorize", Token: srv.URL + "/token", Revoke: srv.URL + "/revoke", Keys: srv.URL + "/keys",
	}})
	c.now = func() time.Time { s.mu.Lock(); defer s.mu.Unlock(); return s.clock }
	return s, c
}

func (s *sso) advance(d time.Duration) { s.mu.Lock(); s.clock = s.clock.Add(d); s.mu.Unlock() }

func (s *sso) claims() map[string]any {
	return map[string]any{
		"sub": "CHARACTER:EVE:2112625428", "name": "CCP Bartender", "owner": "hash=", "iss": "https://login.eveonline.com",
		"aud": []string{"app", "EVE Online"}, "scp": []string{"esi-a.v1", "esi-b.v1"}, "exp": s.clock.Add(20 * time.Minute).Unix(),
	}
}

func (s *sso) sign(alg, kid string, claims map[string]any) string {
	h, _ := json.Marshal(map[string]string{"alg": alg, "kid": kid, "typ": "JWT"})
	p, _ := json.Marshal(claims)
	signed := b64(h) + "." + b64(p)
	sum := sha256.Sum256([]byte(signed))
	var sig []byte
	switch alg {
	case "RS256":
		sig, _ = rsa.SignPKCS1v15(rand.Reader, s.rsa, crypto.SHA256, sum[:])
	case "ES256":
		r, v, _ := ecdsa.Sign(rand.Reader, s.ec, sum[:])
		sig = append(r.FillBytes(make([]byte, 32)), v.FillBytes(make([]byte, 32))...)
	}
	return signed + "." + b64(sig)
}

func (s *sso) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, "<html>maintenance</html>")
		return
	}
	switch r.URL.Path {
	case "/keys":
		s.keyCalls++
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{
			{"kty": "RSA", "alg": "RS256", "kid": "rsa", "n": b64(s.rsa.N.Bytes()), "e": b64(big.NewInt(int64(s.rsa.E)).Bytes())},
			{"kty": "EC", "alg": "ES256", "crv": "P-256", "kid": "ec", "x": b64(s.ec.X.FillBytes(make([]byte, 32))), "y": b64(s.ec.Y.FillBytes(make([]byte, 32)))},
		}})
	case "/token":
		s.calls++
		r.ParseForm()
		s.form, s.auth = r.PostForm, r.Header.Get("Authorization")
		if s.form.Get("grant_type") == "refresh_token" {
			if s.form.Get("refresh_token") != fmt.Sprintf("r%d", s.refresh) {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":"invalid_grant","error_description":"Invalid refresh token."}`)
				return
			}
			s.refresh++
		}
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": s.sign("RS256", "rsa", s.claims()), "refresh_token": fmt.Sprintf("r%d", s.refresh), "expires_in": 1199,
		})
	case "/revoke":
		r.ParseForm()
		s.form = r.PostForm
	}
}

func TestLogin(t *testing.T) {
	for _, secret := range []string{"", "s3cret"} {
		s, c := setup(t, secret)
		state, verifier := Random(), Random()
		if state == verifier || len(state) < 43 {
			t.Errorf("Random gave %q and %q", state, verifier)
		}
		u, err := url.Parse(c.LoginURL(state, verifier, "esi-a.v1", "esi-b.v1"))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(verifier))
		for name, want := range map[string]string{
			"state": state, "scope": "esi-a.v1 esi-b.v1", "client_id": "app", "response_type": "code",
			"redirect_uri": "https://example.com/callback", "code_challenge": b64(sum[:]), "code_challenge_method": "S256",
		} {
			if got := u.Query().Get(name); got != want {
				t.Errorf("%s = %q, want %q", name, got, want)
			}
		}
		tok, err := c.Exchange(context.Background(), "the-code", verifier)
		if err != nil {
			t.Fatal(err)
		}
		if s.form.Get("code") != "the-code" || s.form.Get("code_verifier") != verifier {
			t.Errorf("form = %v", s.form)
		}
		if withSecret := s.auth != ""; withSecret != (secret != "") || withSecret == s.form.Has("client_id") {
			t.Errorf("secret %q: Authorization %q, form %v", secret, s.auth, s.form)
		}
		ch := tok.Character
		if ch.ID != 2112625428 || ch.Name != "CCP Bartender" || ch.Owner != "hash=" || !ch.HasScopes("esi-a.v1", "esi-b.v1") || ch.HasScopes("esi-c.v1") {
			t.Errorf("character = %+v", ch)
		}
		if tok.RefreshToken != "r1" || tok.Expires.IsZero() {
			t.Errorf("token = %+v", tok)
		}
	}
}

func TestVerify(t *testing.T) {
	s, c := setup(t, "")
	ctx := context.Background()
	for _, k := range [][2]string{{"RS256", "rsa"}, {"ES256", "ec"}} {
		if ch, err := c.Verify(ctx, s.sign(k[0], k[1], s.claims())); err != nil || ch.ID != 2112625428 {
			t.Errorf("%s: %+v, %v", k[0], ch, err)
		}
	}
	with := func(name string, v any) map[string]any { m := s.claims(); m[name] = v; return m }
	good := s.sign("RS256", "rsa", s.claims())
	parts := strings.Split(good, ".")
	forged, _ := json.Marshal(with("sub", "CHARACTER:EVE:1"))
	for name, raw := range map[string]string{
		"garbage":               "abc",
		"changed payload":       parts[0] + "." + b64(forged) + "." + parts[2],
		"no signature":          parts[0] + "." + parts[1] + ".",
		"alg none":              s.sign("none", "rsa", s.claims()),
		"HMAC with public key":  s.sign("HS256", "rsa", s.claims()),
		"key of another alg":    s.sign("ES256", "rsa", s.claims()),
		"unknown key":           s.sign("RS256", "other", s.claims()),
		"expired":               s.sign("RS256", "rsa", with("exp", s.clock.Add(-time.Second).Unix())),
		"no expiry":             s.sign("RS256", "rsa", with("exp", nil)),
		"other application":     s.sign("RS256", "rsa", with("aud", []string{"other", "EVE Online"})),
		"single audience":       s.sign("RS256", "rsa", with("aud", "app")),
		"other issuer":          s.sign("RS256", "rsa", with("iss", "https://login.eveonline.com.evil.example")),
		"subject not character": s.sign("RS256", "rsa", with("sub", "USER:1")),
	} {
		if _, err := c.Verify(ctx, raw); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if s.keyCalls != 1 {
		t.Errorf("keys fetched %d times", s.keyCalls)
	}
	// Known keys survive an SSO outage; an unknown one is then not the token's fault.
	s.broken = true
	s.advance(2 * time.Hour)
	if _, err := c.Verify(ctx, s.sign("RS256", "rsa", s.claims())); err != nil {
		t.Errorf("keys expired during an outage: %v", err)
	}
	if _, err := New(c.cfg).Verify(ctx, good); err == nil || errors.Is(err, ErrInvalidToken) {
		t.Errorf("keys unreachable: %v", err)
	}
}

func TestSource(t *testing.T) {
	s, c := setup(t, "")
	ctx := context.Background()
	var saved []string
	var saveErr error
	src := c.Source("r1", func(_ context.Context, rt string) error { saved = append(saved, rt); return saveErr })

	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := src.Token(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if s.calls != 1 || fmt.Sprint(saved) != "[r2]" {
		t.Errorf("20 callers: %d refreshes, saved %v", s.calls, saved)
	}
	s.advance(18 * time.Minute)
	src.Token(ctx)
	if s.calls != 1 {
		t.Error("refreshed with two minutes left")
	}
	s.advance(90 * time.Second)
	saveErr = errors.New("db down")
	if _, err := src.Token(ctx); !errors.Is(err, saveErr) {
		t.Errorf("failed save: %v", err)
	}
	saveErr = nil
	if _, err := src.Token(ctx); err != nil || s.calls != 2 || fmt.Sprint(saved) != "[r2 r3 r3]" {
		t.Errorf("save retried: %v, %d refreshes, saved %v", err, s.calls, saved)
	}
}

func TestSourceFailures(t *testing.T) {
	s, c := setup(t, "")
	_, err := c.Source("stolen", nil).Token(context.Background())
	if !IsRevoked(err) {
		t.Errorf("invalid_grant: %v", err)
	}
	s.broken = true
	src := c.Source("r1", nil)
	var e *Error
	if _, err := src.Token(context.Background()); IsRevoked(err) || !errors.As(err, &e) || e.StatusCode != 503 {
		t.Errorf("maintenance: %v", err)
	}
	s.broken = false
	if _, err := src.Token(context.Background()); err != nil {
		t.Errorf("after maintenance: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := s.calls
	if _, err := c.Source("r2", nil).Token(ctx); !errors.Is(err, context.Canceled) || s.calls != calls {
		t.Errorf("cancelled before starting: %v, %d calls", err, s.calls-calls)
	}
}

func TestRevoke(t *testing.T) {
	s, c := setup(t, "")
	if err := c.Revoke(context.Background(), "r1"); err != nil || s.form.Get("token") != "r1" {
		t.Errorf("%v, form %v", err, s.form)
	}
}
