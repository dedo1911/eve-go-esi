package esicache

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// origin is an ESI with one resource that expires every 5 minutes.
type origin struct {
	clock    time.Time
	etag     string
	body     string
	full     int
	notMod   int
	noStore  bool
	lastAuth string
}

func (o *origin) RoundTrip(r *http.Request) (*http.Response, error) {
	h := http.Header{}
	// ESI's clock is an hour ahead of ours.
	at := o.clock.Add(time.Hour)
	h.Set("Date", at.Format(http.TimeFormat))
	h.Set("Expires", at.Add(5*time.Minute).Format(http.TimeFormat))
	h.Set("ETag", o.etag)
	h.Set("X-Pages", fmt.Sprint(o.full+o.notMod+1))
	if o.noStore {
		h.Set("Cache-Control", "no-store")
	}
	o.lastAuth = r.Header.Get("Authorization")
	resp := &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(o.body)), Request: r}
	if r.Header.Get("If-None-Match") == o.etag {
		o.notMod++
		resp.StatusCode, resp.Body = 304, http.NoBody
		return resp, nil
	}
	o.full++
	return resp, nil
}

func setup() (*origin, *Transport) {
	o := &origin{clock: time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC), etag: `"v1"`, body: "one"}
	return o, &Transport{Store: NewMemory(1 << 20), Base: o, now: func() time.Time { return o.clock }}
}

func get(t *testing.T, tr *Transport, url string, headers ...string) (body, from string, resp *http.Response) {
	t.Helper()
	r, _ := http.NewRequest("GET", url, nil)
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	resp, err := tr.RoundTrip(r)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	if r.Header.Get("If-None-Match") != "" && len(headers) == 0 {
		t.Error("the caller's request was modified")
	}
	return string(b), resp.Header.Get(FromCacheHeader), resp
}

const url = "https://esi.evetech.net/a"

func TestLifecycle(t *testing.T) {
	o, tr := setup()
	step := func(name, wantBody, wantFrom string, full, notMod int) *http.Response {
		t.Helper()
		body, from, resp := get(t, tr, url)
		if body != wantBody || from != wantFrom || o.full != full || o.notMod != notMod {
			t.Errorf("%s: body %q from %q, %d full and %d not modified", name, body, from, o.full, o.notMod)
		}
		return resp
	}
	step("empty", "one", "", 1, 0)
	o.clock = o.clock.Add(4 * time.Minute)
	step("fresh", "one", "fresh", 1, 0)
	o.clock = o.clock.Add(2 * time.Minute)
	resp := step("expired", "one", "revalidated", 1, 1)
	if resp.StatusCode != 200 || resp.Header.Get("X-Pages") != "2" {
		t.Errorf("revalidated: %d, X-Pages %s; want the headers of the 304", resp.StatusCode, resp.Header.Get("X-Pages"))
	}
	o.clock = o.clock.Add(4 * time.Minute)
	step("fresh after the 304", "one", "fresh", 1, 1)
	o.clock = o.clock.Add(2 * time.Minute)
	o.etag, o.body = `"v2"`, "two"
	step("changed", "two", "", 2, 1)
	step("changed, again", "two", "fresh", 2, 1)
}

func bearer(sub, scp, nonce string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return "Bearer " + enc([]byte(`{}`)) + "." + enc([]byte(`{"sub":"`+sub+`","scp":`+scp+`,"jti":"`+nonce+`"}`)) + "." + enc([]byte("s"))
}

func TestKeyFollowsTheCharacter(t *testing.T) {
	_, tr := setup()
	get(t, tr, url, "Authorization", bearer("CHARACTER:EVE:1", `["b","a"]`, "x"))
	for _, tc := range []struct {
		name, auth, from string
	}{
		{"refreshed token", bearer("CHARACTER:EVE:1", `["a","b"]`, "y"), "fresh"},
		{"fewer scopes", bearer("CHARACTER:EVE:1", `"a"`, "x"), ""},
		{"other character", bearer("CHARACTER:EVE:2", `["a","b"]`, "x"), ""},
		{"opaque token", "Bearer abc", ""},
	} {
		if _, from, _ := get(t, tr, url, "Authorization", tc.auth); from != tc.from {
			t.Errorf("%s: from %q, want %q", tc.name, from, tc.from)
		}
	}
	if _, from, _ := get(t, tr, url); from != "" {
		t.Error("a request without a token was answered with a character's data")
	}
	if _, from, _ := get(t, tr, url, "Accept-Language", "de"); from != "" {
		t.Error("language is not in the key")
	}
}

func TestLeftAlone(t *testing.T) {
	o, tr := setup()
	get(t, tr, url)
	if _, _, resp := get(t, tr, url, "If-None-Match", `"v1"`); resp.StatusCode != 304 {
		t.Errorf("the caller's conditional request got %d", resp.StatusCode)
	}
	if _, from, _ := get(t, tr, url, "Cache-Control", "no-cache"); from != "" {
		t.Error("no-cache was answered from the store")
	}
	r, _ := http.NewRequest("POST", url, strings.NewReader("[]"))
	if resp, _ := tr.RoundTrip(r); resp.Header.Get(FromCacheHeader) != "" {
		t.Error("POST was answered from the store")
	}
	o.noStore = true
	get(t, tr, url+"/secret")
	if _, from, _ := get(t, tr, url+"/secret"); from != "" {
		t.Error("no-store was stored")
	}
}

func TestMemoryDropsLeastRecentlyUsed(t *testing.T) {
	ctx := context.Background()
	m := NewMemory(30) // three entries of 1+9 bytes
	v := []byte("123456789")
	for _, k := range []string{"a", "b", "c"} {
		m.Set(ctx, k, v)
	}
	m.Get(ctx, "a")
	m.Set(ctx, "d", v)
	m.Set(ctx, "d", v)
	m.Set(ctx, "huge", make([]byte, 100))
	got := ""
	for _, k := range []string{"a", "b", "c", "d", "huge"} {
		if _, ok := m.Get(ctx, k); ok {
			got += k
		}
	}
	if got != "acd" || m.size != 30 {
		t.Errorf("kept %s, %d bytes", got, m.size)
	}
}
