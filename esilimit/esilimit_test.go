package esilimit

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type fake struct {
	t     *Transport
	clock time.Time
	sent  int
	// next answers a request.
	next func(*http.Request) (*http.Response, error)
}

func (f *fake) RoundTrip(r *http.Request) (*http.Response, error) {
	f.sent++
	return f.next(r)
}

func setup() *fake {
	f := &fake{clock: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
	f.t = &Transport{Base: f, now: func() time.Time { return f.clock }}
	f.answer(200)
	return f
}

func (f *fake) answer(status int, headers ...string) {
	f.next = func(*http.Request) (*http.Response, error) {
		h := http.Header{}
		for i := 0; i < len(headers); i += 2 {
			h.Set(headers[i], headers[i+1])
		}
		return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
}

func token(sub, nonce string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256"}`)) + "." + enc([]byte(`{"sub":"`+sub+`","jti":"`+nonce+`"}`)) + "." + enc([]byte("sig"))
}

var background = WithBackground(context.Background())

// get returns the reason the request was held, or "" if it was sent.
func (f *fake) get(ctx context.Context, path, bearer string) Reason {
	r, _ := http.NewRequestWithContext(ctx, "GET", "https://esi.evetech.net"+path, nil)
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	_, err := f.t.RoundTrip(r)
	if held := As(err); held != nil {
		return held.Reason
	}
	return ""
}

func (f *fake) want(t *testing.T, what string, got, want Reason) {
	t.Helper()
	if got != want {
		t.Errorf("%s: held for %q, want %q", what, got, want)
	}
}

func Test429HoldsOneCharactersGroup(t *testing.T) {
	f := setup()
	ctx := context.Background()
	alice, bob := "CHARACTER:EVE:1", "CHARACTER:EVE:2"
	// Both routes are in one group, which the limiter has to learn.
	f.answer(200, "X-Ratelimit-Group", "char-asset", "X-Ratelimit-Remaining", "1700", "X-Ratelimit-Limit", "1800/15m")
	f.get(ctx, "/characters/1/assets", token(alice, "a"))
	f.get(ctx, "/characters/1/assets/names", token(alice, "a"))
	f.answer(429, "X-Ratelimit-Group", "char-asset", "Retry-After", "40")
	f.get(ctx, "/characters/1/assets", token(alice, "a"))
	f.answer(200)

	f.want(t, "same route, new token", f.get(ctx, "/characters/1/assets", token(alice, "b")), RateLimited)
	f.want(t, "same group", f.get(ctx, "/characters/1/assets/names", token(alice, "a")), RateLimited)
	f.want(t, "other route", f.get(ctx, "/characters/1/mail", token(alice, "a")), "")
	f.want(t, "other character", f.get(ctx, "/characters/2/assets", token(bob, "a")), "")
	f.clock = f.clock.Add(41 * time.Second)
	f.want(t, "after Retry-After", f.get(ctx, "/characters/1/assets", token(alice, "b")), "")
}

func TestLowBucketHoldsBackgroundWork(t *testing.T) {
	f := setup()
	h := []string{"X-Ratelimit-Group", "g", "X-Ratelimit-Limit", "150/15m", "X-Ratelimit-Remaining"}
	f.answer(200, append(h, "15")...)
	f.get(context.Background(), "/incursions", "")
	f.want(t, "background", f.get(background, "/incursions", ""), BucketLow)
	f.want(t, "foreground", f.get(context.Background(), "/incursions", ""), "")
	f.clock = f.clock.Add(91 * time.Second)
	f.answer(200, append(h, "60")...)
	f.want(t, "a tenth of the window later", f.get(background, "/incursions", ""), "")
	f.want(t, "refilled", f.get(background, "/incursions", ""), "")
}

func TestErrorLimit(t *testing.T) {
	for _, tc := range []struct {
		left           string
		wantBg, wantFg Reason
	}{{"21", "", ""}, {"20", ErrorLimited, ""}, {"5", ErrorLimited, ErrorLimited}} {
		f := setup()
		f.answer(404, "X-Esi-Error-Limit-Remain", tc.left, "X-Esi-Error-Limit-Reset", "30")
		f.get(context.Background(), "/a", "")
		f.answer(200)
		f.want(t, tc.left+" left, background", f.get(background, "/b", ""), tc.wantBg)
		f.want(t, tc.left+" left, foreground", f.get(context.Background(), "/b", ""), tc.wantFg)
		if held := f.t.Held(); (held != nil) != (tc.wantBg != "") {
			t.Errorf("%s left: Held() = %v", tc.left, held)
		}
		f.clock = f.clock.Add(32 * time.Second)
		f.want(t, tc.left+" left, next window", f.get(background, "/b", ""), "")
		if _, ok := f.t.ErrorsLeft(); ok {
			t.Error("ErrorsLeft still ok after the reset")
		}
	}
}

func TestBare420HoldsEverything(t *testing.T) {
	f := setup()
	f.answer(420)
	f.get(context.Background(), "/a", "")
	f.answer(200)
	f.want(t, "other route", f.get(context.Background(), "/b", token("x", "")), ErrorLimited)
	f.clock = f.clock.Add(minErrorHold + time.Second)
	f.want(t, "later", f.get(context.Background(), "/b", ""), "")
}

func TestOutage(t *testing.T) {
	f := setup()
	var events []bool
	f.t.OnOutage = func(down bool) { events = append(events, down) }
	ctx := context.Background()
	f.answer(503)
	f.get(ctx, "/a", "")
	f.want(t, "after one failure", f.get(background, "/a", ""), "")
	f.want(t, "background after two", f.get(background, "/a", ""), Outage)
	f.want(t, "foreground, one route down", f.get(ctx, "/b", ""), "")
	f.want(t, "foreground, two routes down", f.get(ctx, "/c", ""), "")
	f.want(t, "foreground, three routes down", f.get(ctx, "/d", ""), Outage)

	f.clock = f.clock.Add(probeInterval + time.Second)
	sent := f.sent
	f.want(t, "probe", f.get(ctx, "/a", ""), "")
	f.want(t, "second one after the probe", f.get(ctx, "/a", ""), Outage)
	if f.sent != sent+1 {
		t.Errorf("%d requests sent, want one probe", f.sent-sent)
	}

	f.answer(404)
	f.clock = f.clock.Add(probeInterval + time.Second)
	f.get(ctx, "/a", "")
	f.want(t, "after ESI answered", f.get(background, "/b", ""), "")
	if len(events) != 2 || !events[0] || events[1] {
		t.Errorf("events = %v, want start and end", events)
	}
}

func TestOutageEndsByItself(t *testing.T) {
	f := setup()
	f.answer(504)
	f.get(background, "/a", "")
	f.get(background, "/a", "")
	if f.t.Held() == nil {
		t.Fatal("no outage after two 504s")
	}
	f.clock = f.clock.Add(outageHold + time.Second)
	if held := f.t.Held(); held != nil {
		t.Errorf("still held: %v", held)
	}
}

func Test500IsNotAnOutage(t *testing.T) {
	f := setup()
	f.answer(500)
	for range 5 {
		f.want(t, "500", f.get(background, "/a", ""), "")
	}
}

func TestImpatientCallerIsNotAnOutage(t *testing.T) {
	for took, want := range map[time.Duration]Reason{5 * time.Second: "", 29 * time.Second: Outage} {
		f := setup()
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		f.next = func(*http.Request) (*http.Response, error) {
			f.clock = f.clock.Add(took)
			return nil, context.DeadlineExceeded
		}
		f.get(ctx, "/a", "")
		f.get(ctx, "/a", "")
		cancel()
		f.want(t, took.String(), f.get(background, "/b", ""), want)
	}
}

func TestMaxWait(t *testing.T) {
	calls := 0
	tr := &Transport{MaxWait: 5 * time.Second}
	tr.Base = roundTripper(func(*http.Request) (*http.Response, error) {
		calls++
		resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody}
		if calls == 1 {
			resp.StatusCode = 429
			resp.Header.Set("Retry-After", "1")
		}
		return resp, nil
	})
	get := func(ctx context.Context) error {
		r, _ := http.NewRequestWithContext(ctx, "GET", "https://esi.evetech.net/a", nil)
		_, err := tr.RoundTrip(r)
		return err
	}
	get(context.Background())
	short, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := get(short); As(err) == nil || time.Since(start) > 100*time.Millisecond {
		t.Errorf("hold longer than the deadline: %v after %s", err, time.Since(start))
	}
	if err := get(context.Background()); err != nil || time.Since(start) < 800*time.Millisecond {
		t.Errorf("hold within MaxWait: %v after %s", err, time.Since(start))
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHeldErrorSurvivesHTTPClient(t *testing.T) {
	f := setup()
	f.answer(420)
	c := &http.Client{Transport: f.t}
	c.Get("https://esi.evetech.net/a")
	_, err := c.Get("https://esi.evetech.net/a")
	var held *HeldError
	if !errors.As(err, &held) || held.RetryAfter <= 0 {
		t.Errorf("err = %v", err)
	}
}

func TestBucketsArePruned(t *testing.T) {
	f := setup()
	f.answer(429, "Retry-After", "1")
	for i := range pruneBuckets + 10 {
		f.clock = f.clock.Add(time.Minute)
		f.get(context.Background(), "/a", token(strings.Repeat("x", 1)+time.Duration(i).String(), ""))
	}
	if n := len(f.t.buckets); n > pruneBuckets {
		t.Errorf("%d buckets", n)
	}
}
