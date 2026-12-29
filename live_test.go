//go:build live

package esi

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// These tests call ESI: go test -tags live -run Live .

func TestLivePublicRoutes(t *testing.T) {
	c := NewClient("eve-go-esi tests (+https://github.com/dedo1911/eve-go-esi)", WithRetries(2))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()

	check := func(name string, n int, resp *Response, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", name, err)
			return
		}
		if n == 0 {
			t.Errorf("%s: empty", name)
		}
		t.Logf("%s: %d, %d pages, modified %s", name, n, resp.Pages, resp.LastModified.Format(time.RFC3339))
	}

	status, resp, err := c.GetStatus(ctx)
	check("status", int(status.Players), resp, err)
	names, resp, err := c.PostUniverseNames(ctx, []int64{30000142, 587})
	check("names", len(names), resp, err)
	prices, resp, err := c.GetMarketsPrices(ctx)
	check("prices", len(prices), resp, err)
	incursions, resp, err := c.GetIncursions(ctx)
	check("incursions", len(incursions), resp, err)
	alliances, resp, err := c.GetAlliances(ctx)
	check("alliances", len(alliances), resp, err)
	systems, resp, err := c.GetIndustrySystems(ctx)
	check("industry systems", len(systems), resp, err)
	attr, resp, err := c.GetDogmaAttributesAttributeID(ctx, 2)
	check("dogma attribute", int(attr.AttributeID), resp, err)
	contracts, resp, err := c.GetContractsPublicRegionID(ctx, 10000002, GetContractsPublicRegionIDParams{})
	check("contracts", len(contracts), resp, err)
	changelog, resp, err := c.GetMetaChangelog(ctx)
	check("changelog", len(changelog.Changelog), resp, err)

	_, resp, err = c.GetMarketsPrices(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.GetMarketsPrices(ctx, WithIfNoneMatch(resp.ETag)); !errors.Is(err, ErrNotModified) {
		t.Errorf("conditional request: %v", err)
	}
	var e *Error
	if _, _, err := c.GetCharactersCharacterIDAssets(ctx, 1, GetCharactersCharacterIDAssetsParams{}); !errors.As(err, &e) || e.StatusCode != http.StatusUnauthorized || e.Message == "" {
		t.Errorf("assets without a token: %v", err)
	}
}

func TestLiveAllPages(t *testing.T) {
	c := NewClient("eve-go-esi tests (+https://github.com/dedo1911/eve-go-esi)", WithRetries(2))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	orders, err := AllPages(ctx, 5, func(ctx context.Context, page int32) ([]MarketsRegionIDOrdersGetItem, *Response, error) {
		return c.GetMarketsRegionIDOrders(ctx, 10000043, GetMarketsRegionIDOrdersParams{Page: page}) // Domain
	})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int64]bool{}
	for _, o := range orders {
		if seen[o.OrderID] {
			t.Fatalf("order %d twice", o.OrderID)
		}
		seen[o.OrderID] = true
	}
	t.Logf("%d orders", len(orders))
}
