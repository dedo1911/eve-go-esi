package esi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
)

// ErrMixedSnapshots is returned by [AllPages] when ESI rebuilt the data twice
// while the pages were being read.
var ErrMixedSnapshots = errors.New("esi: pages come from different snapshots")

// AllPages reads every page of a route that has X-Pages and returns the
// entries in page order. get is called once per page, from up to concurrency
// goroutines at a time:
//
//	orders, err := esi.AllPages(ctx, 10, func(ctx context.Context, page int32) ([]esi.MarketsRegionIDOrdersGetItem, *esi.Response, error) {
//		return client.GetMarketsRegionIDOrders(ctx, 10000002, esi.GetMarketsRegionIDOrdersParams{Page: page})
//	})
//
// ESI rebuilds all the pages of a list at once when its cache expires, so a
// read that straddles the rebuild can miss entries or return them twice.
// AllPages compares the Last-Modified of the pages, reads once more if they
// differ, and gives up with [ErrMixedSnapshots] if they differ again. A list
// that shrank in the meantime makes ESI answer 404 for its last pages; that is
// also read once more.
//
// The first page that fails stops the read, and its error is returned.
func AllPages[T any](ctx context.Context, concurrency int, get func(ctx context.Context, page int32) ([]T, *Response, error)) ([]T, error) {
	out, err := readPages(ctx, concurrency, get)
	if errors.Is(err, ErrMixedSnapshots) {
		out, err = readPages(ctx, concurrency, get)
	}
	return out, err
}

func readPages[T any](ctx context.Context, concurrency int, get func(context.Context, int32) ([]T, *Response, error)) ([]T, error) {
	first, resp, err := get(ctx, 1)
	if err != nil {
		return nil, fmt.Errorf("page 1: %w", err)
	}
	if resp.Pages <= 1 {
		return first, nil
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	pages := make([][]T, resp.Pages)
	pages[0] = first
	next := make(chan int32)
	var wg sync.WaitGroup
	for range min(max(concurrency, 1), resp.Pages-1) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for page := range next {
				items, r, err := get(ctx, page)
				var apiErr *Error
				switch {
				case errors.As(err, &apiErr) && apiErr.StatusCode == 404:
					cancel(fmt.Errorf("page %d: %w (%w)", page, ErrMixedSnapshots, err))
					return
				case err != nil:
					cancel(fmt.Errorf("page %d: %w", page, err))
					return
				case !r.LastModified.Equal(resp.LastModified):
					cancel(ErrMixedSnapshots)
					return
				}
				pages[page-1] = items
			}
		}()
	}
feed:
	for page := int32(2); page <= int32(resp.Pages); page++ {
		select {
		case next <- page:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	return slices.Concat(pages...), nil
}
