package esi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func testClient(t *testing.T, h http.HandlerFunc, opts ...Option) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := NewClient("eve-go-esi tests", append([]Option{WithBaseURL(srv.URL + "/")}, opts...)...)
	c.retryDelay = time.Millisecond
	return c
}

func TestRequest(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Method + " " + r.URL.String(); got != "GET /markets/10000002/orders?order_type=all&page=3" {
			t.Errorf("request = %s", got)
		}
		for name, want := range map[string]string{
			"User-Agent": "eve-go-esi tests", "X-Compatibility-Date": SpecVersion,
			"Authorization": "Bearer tok", "Accept-Language": "de", "X-Tenant": "singularity",
			"If-None-Match": `"abc"`,
		} {
			if got := r.Header.Get(name); got != want {
				t.Errorf("%s = %q, want %q", name, got, want)
			}
		}
		w.Header().Set("X-Pages", "7")
		w.Header().Set("ETag", `"def"`)
		w.Header().Set("Last-Modified", "Tue, 29 Dec 2026 08:40:34 GMT")
		io.WriteString(w, `[{"order_id":1,"price":2.5,"issued":"2026-12-28T08:02:22Z","range":"station"}]`)
	}, WithLanguage("de"), WithTenant("singularity"))

	orders, resp, err := c.GetMarketsRegionIDOrders(context.Background(), 10000002,
		GetMarketsRegionIDOrdersParams{Page: 3}, WithToken("tok"), WithIfNoneMatch(`"abc"`))
	if err != nil {
		t.Fatal(err)
	}
	if len(orders) != 1 || orders[0].Price != 2.5 || orders[0].Range != MarketsRegionIDOrdersGetItemRangeStation {
		t.Errorf("orders = %+v", orders)
	}
	if resp.Pages != 7 || resp.ETag != `"def"` || resp.LastModified.Unix() != 1798533634 || resp.ErrorLimitRemain != -1 {
		t.Errorf("response = %+v", resp)
	}
}

func TestListParameterRepeatsTheKey(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "contact_ids=1&contact_ids=2" {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	if _, err := c.DeleteCharactersCharacterIDContacts(context.Background(), 5,
		DeleteCharactersCharacterIDContactsParams{ContactIDs: []int64{1, 2}}); err != nil {
		t.Fatal(err)
	}
}

func TestBodyKeepsEmptyListAndDropsNil(t *testing.T) {
	var got string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
		w.WriteHeader(http.StatusNoContent)
	})
	for want, body := range map[string]PutCharactersCharacterIDMailMailIDBody{
		`{"labels":[]}`: {Labels: []int64{}},
		`{"read":true}`: {Read: Ptr(true)},
	} {
		if _, err := c.PutCharactersCharacterIDMailMailID(context.Background(), 1, 2, body); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("body = %s, want %s", got, want)
		}
	}
}

func TestErrors(t *testing.T) {
	status := 0
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "12")
		w.WriteHeader(status)
		if status != http.StatusNotModified {
			io.WriteString(w, `{"error":"slow down"}`)
		}
	})
	status = http.StatusTooManyRequests
	_, resp, err := c.GetStatus(context.Background())
	var e *Error
	if !errors.As(err, &e) || e.StatusCode != 429 || e.Message != "slow down" {
		t.Fatalf("err = %v", err)
	}
	if resp.RetryAfter != 12*time.Second {
		t.Errorf("RetryAfter = %s", resp.RetryAfter)
	}
	status = http.StatusNotModified
	if _, resp, err := c.GetStatus(context.Background()); !errors.Is(err, ErrNotModified) || resp == nil {
		t.Errorf("304: resp %v, err %v", resp, err)
	}
}

func TestRetries(t *testing.T) {
	var calls atomic.Int32
	status := 0
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			w.WriteHeader(status)
			return
		}
		io.WriteString(w, `{"players":1}`)
	}, WithRetries(2))
	get := func() error { _, _, err := c.GetStatus(context.Background()); return err }

	status = 500
	if err := get(); err != nil || calls.Load() != 3 {
		t.Errorf("500: err %v after %d calls", err, calls.Load())
	}
	for _, status = range []int{404, 420, 429} {
		calls.Store(0)
		if err := get(); err == nil || calls.Load() != 1 {
			t.Errorf("%d: err %v after %d calls", status, err, calls.Load())
		}
	}
	status = 500
	calls.Store(0)
	if _, _, err := c.PostUniverseNames(context.Background(), []int64{1}); err == nil || calls.Load() != 1 {
		t.Errorf("POST: err %v after %d calls", err, calls.Load())
	}
	c.retryDelay = time.Hour
	calls.Store(0)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := c.GetStatus(ctx); err == nil || calls.Load() != 1 {
		t.Errorf("cancelled wait: err %v after %d calls", err, calls.Load())
	}
}

func TestAllPages(t *testing.T) {
	t0 := time.Unix(1000, 0)
	run := func(get func(read, page int32) ([]int, *Response, error)) ([]int, error, int32) {
		var reads atomic.Int32
		out, err := AllPages(context.Background(), 4, func(_ context.Context, page int32) ([]int, *Response, error) {
			if page == 1 {
				reads.Add(1)
			}
			return get(reads.Load(), page)
		})
		return out, err, reads.Load()
	}
	ok := func(page int32, at time.Time) ([]int, *Response, error) {
		return []int{int(page)}, &Response{Pages: 20, LastModified: at}, nil
	}

	out, err, reads := run(func(_, page int32) ([]int, *Response, error) { return ok(page, t0) })
	if err != nil || reads != 1 || len(out) != 20 {
		t.Fatalf("%v, %v, %d reads", out, err, reads)
	}
	for i, v := range out {
		if v != i+1 {
			t.Fatalf("out of order: %v", out)
		}
	}

	_, err, reads = run(func(read, page int32) ([]int, *Response, error) {
		if read == 1 && page > 10 {
			return ok(page, t0.Add(time.Minute))
		}
		return ok(page, t0)
	})
	if err != nil || reads != 2 {
		t.Errorf("one rebuild: %v after %d reads", err, reads)
	}

	_, err, reads = run(func(_, page int32) ([]int, *Response, error) {
		return ok(page, t0.Add(time.Duration(page)*time.Second))
	})
	if !errors.Is(err, ErrMixedSnapshots) || reads != 2 {
		t.Errorf("always mixed: %v after %d reads", err, reads)
	}

	_, err, reads = run(func(read, page int32) ([]int, *Response, error) {
		if read == 1 && page == 20 {
			return nil, &Response{StatusCode: 404}, &Error{StatusCode: 404}
		}
		return ok(page, t0)
	})
	if err != nil || reads != 2 {
		t.Errorf("shrunk list: %v after %d reads", err, reads)
	}

	boom := errors.New("boom")
	_, err, reads = run(func(_, page int32) ([]int, *Response, error) {
		if page == 7 {
			return nil, nil, boom
		}
		return ok(page, t0)
	})
	if !errors.Is(err, boom) || err.Error() != "page 7: boom" || reads != 1 {
		t.Errorf("failed page: %v after %d reads", err, reads)
	}
}

func ExampleAllPages() {
	ctx := context.Background()
	client := NewClient("my-app/1.0 (me@example.com)", WithRetries(2))
	orders, err := AllPages(ctx, 10, func(ctx context.Context, page int32) ([]MarketsRegionIDOrdersGetItem, *Response, error) {
		return client.GetMarketsRegionIDOrders(ctx, 10000002, GetMarketsRegionIDOrdersParams{Page: page})
	})
	if err != nil {
		panic(err)
	}
	println(strconv.Itoa(len(orders)) + " orders in The Forge")
}
