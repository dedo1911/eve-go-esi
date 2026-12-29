// Package esisso logs characters in through EVE SSO and keeps their access
// tokens fresh.
//
// A web application sends the player to [Client.LoginURL], checks the state on
// the way back and passes the code to [Client.Exchange]. It stores the refresh
// token, and from then on a [Source] hands out access tokens:
//
//	token, err := source.Token(ctx)
//	assets, _, err := client.GetCharactersCharacterIDAssets(ctx, id, params, esi.WithToken(token))
//
// [Client.Verify] is for access tokens that reach you some other way, for
// example in a request to your own API.
package esisso

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dedo1911/eve-go-esi/internal/jwt"
)

// Endpoints are the URLs of the SSO.
type Endpoints struct {
	Authorize, Token, Revoke, Keys string
}

// DefaultEndpoints are those of login.eveonline.com, as published in
// https://login.eveonline.com/.well-known/oauth-authorization-server.
var DefaultEndpoints = Endpoints{
	Authorize: "https://login.eveonline.com/v2/oauth/authorize",
	Token:     "https://login.eveonline.com/v2/oauth/token",
	Revoke:    "https://login.eveonline.com/v2/oauth/revoke",
	Keys:      "https://login.eveonline.com/oauth/jwks",
}

// Config describes an application registered at
// https://developers.eveonline.com/applications.
type Config struct {
	ClientID string
	// ClientSecret stays empty in an application that can't keep a secret, such
	// as a desktop one. The login then rests on the verifier alone.
	ClientSecret string
	RedirectURL  string
	// HTTPClient defaults to one with a 15 second timeout. It shouldn't go
	// through esilimit: the SSO is a different service with its own limits.
	HTTPClient *http.Client
	// Endpoints defaults to [DefaultEndpoints].
	Endpoints Endpoints
}

// Client talks to the SSO. It is safe for concurrent use.
type Client struct {
	cfg  Config
	keys keySet
	now  func() time.Time // tests
}

// New returns a Client.
func New(cfg Config) *Client {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	if cfg.Endpoints == (Endpoints{}) {
		cfg.Endpoints = DefaultEndpoints
	}
	return &Client{cfg: cfg, now: time.Now}
}

// Character is what an access token says about its owner.
type Character struct {
	ID   int64
	Name string
	// Owner is a hash of the character and the EVE account it is on. It changes
	// when the character is transferred, so a different value from the one you
	// stored means that somebody else plays this character now.
	Owner  string
	Scopes []string
}

// HasScopes reports whether the token carries all of the scopes.
func (c Character) HasScopes(scopes ...string) bool {
	for _, s := range scopes {
		if !slices.Contains(c.Scopes, s) {
			return false
		}
	}
	return true
}

// Token is the outcome of a login or a refresh.
type Token struct {
	AccessToken string
	// RefreshToken may differ from the one that was sent. Store this one.
	RefreshToken string
	Expires      time.Time
	Character    Character
}

// Error is a refusal from the SSO.
type Error struct {
	StatusCode int
	// Code is the OAuth error, such as "invalid_grant". It is empty when the SSO
	// answered with a web page, as it does to an unknown client ID and during
	// maintenance.
	Code        string
	Description string
}

func (e *Error) Error() string {
	s := fmt.Sprintf("esisso: %d %s", e.StatusCode, http.StatusText(e.StatusCode))
	if e.Code != "" {
		s += ": " + e.Code
	}
	if e.Description != "" {
		s += " (" + e.Description + ")"
	}
	return s
}

// IsRevoked reports whether the SSO refused the refresh token itself, so that
// the player has to log in again. It is the only failure after which a stored
// refresh token should be thrown away: timeouts and server errors happen, on
// every token at once, during maintenance.
func IsRevoked(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == "invalid_grant"
}

// Random returns a string nobody can guess, for the state and the verifier of a
// login. Use one for each, new every time, and keep both in the player's
// session until they come back.
func Random() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// LoginURL is where to send the player. When they return to RedirectURL, the
// "state" parameter must equal state; otherwise drop the request.
func (c *Client) LoginURL(state, verifier string, scopes ...string) string {
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {c.cfg.ClientID},
		"redirect_uri":          {c.cfg.RedirectURL},
		"scope":                 {strings.Join(scopes, " ")},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	return c.cfg.Endpoints.Authorize + "?" + q.Encode()
}

// Exchange turns the "code" parameter of the redirect into a token. verifier is
// the one LoginURL got.
func (c *Client) Exchange(ctx context.Context, code, verifier string) (*Token, error) {
	return c.token(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {verifier},
	})
}

// Refresh gets a new access token. A [Source] does this when it is needed.
func (c *Client) Refresh(ctx context.Context, refreshToken string) (*Token, error) {
	t, err := c.token(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	})
	if err == nil && t.RefreshToken == "" {
		t.RefreshToken = refreshToken
	}
	return t, err
}

// Revoke makes a refresh token useless, for when a player unlinks a character.
func (c *Client) Revoke(ctx context.Context, refreshToken string) error {
	_, err := c.post(ctx, c.cfg.Endpoints.Revoke, url.Values{
		"token":           {refreshToken},
		"token_type_hint": {"refresh_token"},
	})
	return err
}

func (c *Client) token(ctx context.Context, form url.Values) (*Token, error) {
	raw, err := c.post(ctx, c.cfg.Endpoints.Token, form)
	if err != nil {
		return nil, err
	}
	var body struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("esisso: decode token: %w", err)
	}
	// It came from the token endpoint over TLS, which vouches for it as much as
	// the signature would. Not fetching the keys here means a refresh can't fail
	// on them after the old refresh token was spent.
	t, err := jwt.Decode(body.AccessToken)
	if err != nil {
		return nil, fmt.Errorf("esisso: %w", err)
	}
	character, err := c.check(t)
	if err != nil {
		return nil, err
	}
	return &Token{body.AccessToken, body.RefreshToken, expiry(t), character}, nil
}

func (c *Client) post(ctx context.Context, endpoint string, form url.Values) ([]byte, error) {
	if c.cfg.ClientSecret == "" {
		form.Set("client_id", c.cfg.ClientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("esisso: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if c.cfg.ClientSecret != "" {
		req.SetBasicAuth(url.QueryEscape(c.cfg.ClientID), url.QueryEscape(c.cfg.ClientSecret))
	}
	return c.do(req)
}

func (c *Client) do(req *http.Request) ([]byte, error) {
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("esisso: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("esisso: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		e := &Error{StatusCode: resp.StatusCode}
		var body struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		if json.Unmarshal(raw, &body) == nil {
			e.Code, e.Description = body.Error, body.Description
		}
		return nil, e
	}
	return raw, nil
}

// ErrInvalidToken is in the chain of every refusal by [Client.Verify] that is
// about the token.
var ErrInvalidToken = errors.New("esisso: invalid access token")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidToken, fmt.Sprintf(format, args...))
}

func expiry(t *jwt.Token) time.Time { return time.Unix(int64(t.Claims.Exp), 0) }

// check goes through everything but the signature.
func (c *Client) check(t *jwt.Token) (Character, error) {
	switch strings.TrimSuffix(strings.TrimPrefix(t.Claims.Iss, "https://"), "/") {
	case "login.eveonline.com":
	default:
		return Character{}, invalid("issued by %q", t.Claims.Iss)
	}
	if !slices.Contains(t.Claims.Aud, c.cfg.ClientID) || !slices.Contains(t.Claims.Aud, "EVE Online") {
		return Character{}, invalid("issued to another application")
	}
	if !c.now().Before(expiry(t)) {
		return Character{}, invalid("expired")
	}
	id, ok := strings.CutPrefix(t.Claims.Sub, "CHARACTER:EVE:")
	n, err := strconv.ParseInt(id, 10, 64)
	if !ok || err != nil {
		return Character{}, invalid("subject %q", t.Claims.Sub)
	}
	return Character{ID: n, Name: t.Claims.Name, Owner: t.Claims.Owner, Scopes: t.Claims.Scp}, nil
}
