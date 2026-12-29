//go:build live

package esi_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	esi "github.com/dedo1911/eve-go-esi"
	"github.com/dedo1911/eve-go-esi/esicache"
	"github.com/dedo1911/eve-go-esi/esilimit"
)

type counter struct{ statuses []int }

func (c *counter) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		c.statuses = append(c.statuses, resp.StatusCode)
	}
	return resp, err
}

func TestLiveStack(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	net := &counter{}
	limits := &esilimit.Transport{Base: net}
	client := esi.NewClient("eve-go-esi tests (+https://github.com/dedo1911/eve-go-esi)", esi.WithHTTPClient(&http.Client{
		Timeout:   20 * time.Second,
		Transport: &esicache.Transport{Store: esicache.NewMemory(10 << 20), Base: limits},
	}))
	first, a, err := client.GetIncursions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	second, b, err := client.GetIncursions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(net.statuses) != 1 || len(first) != len(second) || b.Header.Get(esicache.FromCacheHeader) != "fresh" {
		t.Errorf("statuses %v, %d and %d incursions, headers %v", net.statuses, len(first), len(second), b.Header)
	}
	if a.Expires != b.Expires || b.ETag == "" {
		t.Errorf("metadata lost: %+v", b)
	}
	if held := limits.Held(); held != nil {
		t.Errorf("held: %v", held)
	}
	t.Logf("group %s, %d tokens left, expires in %s", a.RateLimitGroup, a.RateLimitRemaining, time.Until(a.Expires).Round(time.Second))
	_, resp, err := client.GetIncursions(ctx, esi.WithIfNoneMatch(a.ETag))
	if err != esi.ErrNotModified {
		t.Errorf("conditional: %v", err)
	}
	t.Logf("304 headers: %v", resp.Header)
}
