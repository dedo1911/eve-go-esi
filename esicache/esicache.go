// Package esicache caches ESI's responses.
//
// [Transport] is an http.RoundTripper that answers GET requests from a [Store]
// until the response expires. After that it asks ESI again with the ETag, and
// if nothing changed (a 304, which costs half the rate limit tokens of a full
// answer) it returns the stored copy.
//
// Responses to authenticated requests are stored per character and set of
// scopes. The access token itself can't be part of the key: it changes every
// 20 minutes, and with it every stored response would be lost.
//
// That makes one rule for servers. The character is read from the token without
// checking its signature, so a forged token would be answered with another
// character's cached data. Only send tokens that came from EVE SSO, or that
// esisso's Verify accepted.
package esicache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/dedo1911/eve-go-esi/internal/jwt"
)

// FromCacheHeader is set on the responses that came out of the store. Its value
// is "fresh" when ESI was not asked and "revalidated" when it answered 304.
const FromCacheHeader = "X-From-Cache"

// Store keeps the cached responses. It must be safe for concurrent use.
//
// A Store may forget entries whenever it likes. Expired entries are still
// useful, because their ETag saves a full answer; one that has not been written
// for a day or so can go.
//
// Neither method returns an error: a broken store means a slower client, not a
// failed request. An implementation that can fail should log it.
type Store interface {
	Get(ctx context.Context, key string) (value []byte, ok bool)
	Set(ctx context.Context, key string, value []byte)
}

// Transport is the cache. Store is required.
type Transport struct {
	Store Store
	// Base sends the requests the cache can't answer. nil means
	// http.DefaultTransport. An esilimit.Transport belongs here, so that it only
	// sees requests that really go to ESI.
	Base http.RoundTripper

	now func() time.Time // tests
}

// entry is what precedes the body in a stored value, as a line of JSON.
type entry struct {
	Header http.Header `json:"header"`
	// Expires is by our clock.
	Expires time.Time `json:"expires"`
}

func (t *Transport) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

func (t *Transport) base() http.RoundTripper {
	if t.Base != nil {
		return t.Base
	}
	return http.DefaultTransport
}

// RoundTrip answers from the store or from ESI.
func (t *Transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !cacheable(r) {
		return t.base().RoundTrip(r)
	}
	key := key(r)
	cached, body, found := t.load(r.Context(), key)
	if found && t.clock().Before(cached.Expires) {
		return response(r, cached.Header, body, "fresh"), nil
	}

	out := r
	if found {
		out = r.Clone(r.Context())
		out.Header.Set("If-None-Match", cached.Header.Get("ETag"))
	}
	resp, err := t.base().RoundTrip(out)
	if err != nil {
		return nil, err
	}
	switch {
	case found && resp.StatusCode == http.StatusNotModified:
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		h := cached.Header
		// The 304 has the current dates, limits and page count.
		for name, v := range resp.Header {
			if name != "Content-Length" && name != "Content-Type" && name != "Content-Encoding" {
				h[name] = v
			}
		}
		t.save(r.Context(), key, h, body)
		return response(r, h, body, "revalidated"), nil
	case resp.StatusCode == http.StatusOK && storable(resp.Header):
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		t.save(r.Context(), key, resp.Header, body)
		resp.Body = io.NopCloser(bytes.NewReader(body))
		return resp, nil
	}
	return resp, nil
}

// cacheable leaves alone the requests whose caller does its own revalidation,
// or its own decompression.
func cacheable(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	for _, name := range []string{"If-None-Match", "If-Modified-Since", "Range", "Accept-Encoding"} {
		if r.Header.Get(name) != "" {
			return false
		}
	}
	return !strings.Contains(r.Header.Get("Cache-Control"), "no-")
}

func storable(h http.Header) bool {
	return h.Get("ETag") != "" && !strings.Contains(h.Get("Cache-Control"), "no-store")
}

// key hashes everything that decides what ESI answers.
func key(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if sub, scopes, ok := jwt.FromHeader(auth); ok {
		auth = sub + " " + strings.Join(scopes, " ")
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{
		r.URL.String(), auth,
		r.Header.Get("Accept-Language"), r.Header.Get("X-Compatibility-Date"), r.Header.Get("X-Tenant"),
	}, "\n")))
	return hex.EncodeToString(sum[:])
}

func (t *Transport) load(ctx context.Context, key string) (entry, []byte, bool) {
	value, ok := t.Store.Get(ctx, key)
	if !ok {
		return entry{}, nil, false
	}
	head, body, ok := bytes.Cut(value, []byte("\n"))
	var e entry
	if !ok || json.Unmarshal(head, &e) != nil || e.Header.Get("ETag") == "" {
		return entry{}, nil, false
	}
	return e, body, true
}

func (t *Transport) save(ctx context.Context, key string, h http.Header, body []byte) {
	head, err := json.Marshal(entry{Header: h, Expires: t.clock().Add(lifetime(h, t.clock()))})
	if err != nil {
		return
	}
	value := make([]byte, 0, len(head)+1+len(body))
	value = append(append(append(value, head...), '\n'), body...)
	t.Store.Set(ctx, key, value)
}

// lifetime measures Expires against ESI's own Date, so that a wrong local clock
// doesn't matter.
func lifetime(h http.Header, now time.Time) time.Duration {
	expires, err := http.ParseTime(h.Get("Expires"))
	if err != nil {
		return 0
	}
	if date, err := http.ParseTime(h.Get("Date")); err == nil {
		now = date
	}
	return max(expires.Sub(now), 0)
}

func response(r *http.Request, h http.Header, body []byte, from string) *http.Response {
	h = h.Clone()
	h.Set(FromCacheHeader, from)
	return &http.Response{
		Status: "200 OK", StatusCode: http.StatusOK,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: h, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)),
		Request: r,
	}
}
