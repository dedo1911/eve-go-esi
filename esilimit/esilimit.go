// Package esilimit keeps an application inside ESI's limits.
//
// [Transport] is an http.RoundTripper that reads the limits off ESI's responses
// and refuses requests that would break them, without sending them. It watches
// three things:
//
//   - Rate limits. ESI gives each character (or IP, for requests without a
//     token) a bucket of tokens per group of routes, and answers 429 when it is
//     empty. A 429 holds that bucket for as long as Retry-After says.
//   - The error limit. Routes without a rate limit share a budget of about 100
//     errors a minute per IP. Once it is spent, ESI answers 420 to everything.
//     Transport stops a little earlier, until the count starts over.
//   - Outages. When ESI stops answering, as it does during the daily downtime,
//     requests fail at once instead of each waiting for its timeout. One in a
//     while goes through to see if ESI is back.
//
// Work that can wait should run under [WithBackground]. It is held earlier, so
// that a job can't use up what someone waiting for a page needs.
//
// The package works with any ESI client that takes an http.Client. The state
// lives in the Transport, so share one between everything that calls ESI from
// the same process. Processes behind the same IP share the error limit but not
// what their Transports know.
package esilimit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dedo1911/eve-go-esi/internal/jwt"
)

const (
	// With this many errors left in the window, background work and then
	// everything is held. Requests already in flight can still fail, and the
	// gap leaves room for them.
	backgroundErrorFloor = 20
	hardErrorFloor       = 5
	// ESI counts the reset in whole seconds.
	resetGrace = time.Second
	// The least a 420 holds everything, for when it comes without headers.
	minErrorHold = 30 * time.Second
	// For a 429 without a Retry-After.
	defaultRetryAfter = time.Minute
	// No header can hold requests for longer.
	maxHold = 15 * time.Minute
	// Background work leaves the last tenth of a bucket alone.
	reserve = 10
	// Above this many buckets, those with nothing left to say are dropped.
	pruneBuckets = 4096

	statusErrorLimited = 420
)

// Reason says why a request was held.
type Reason string

const (
	// RateLimited: ESI answered 429 for this bucket.
	RateLimited Reason = "rate_limited"
	// BucketLow: the bucket is nearly empty. Only background work.
	BucketLow Reason = "bucket_low"
	// ErrorLimited: ESI answered 420, or is close to it.
	ErrorLimited Reason = "error_limited"
	// Outage: ESI is not answering.
	Outage Reason = "outage"
)

// HeldError is the error for a request that was not sent. Get it out of what
// http.Client or an ESI client returns with errors.As.
type HeldError struct {
	Reason Reason
	// RetryAfter is how long until the same request has a chance.
	RetryAfter time.Duration
}

func (e *HeldError) Error() string {
	return fmt.Sprintf("esilimit: request held (%s), retry in %s", e.Reason, e.RetryAfter.Round(time.Second))
}

// NoRetry tells the esi client that repeating the request at once is no use.
func (e *HeldError) NoRetry() bool { return true }

type backgroundKey struct{}

// WithBackground marks requests made with ctx as work that can wait.
func WithBackground(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundKey{}, true)
}

// IsBackground reports whether ctx was marked with [WithBackground].
func IsBackground(ctx context.Context) bool { return ctx.Value(backgroundKey{}) != nil }

// Transport is the limiter. The zero value is ready to use, and must not be
// copied afterwards. Its exported fields must not change once it is in use.
type Transport struct {
	// Base sends the requests. nil means http.DefaultTransport.
	Base http.RoundTripper
	// MaxWait is how long a request may wait for a hold to end before it
	// fails with a [HeldError]. Zero never waits. A request also fails at once
	// when its context, which includes http.Client.Timeout, would end first.
	MaxWait time.Duration
	// OnHeld, if set, is called for every request that fails with a HeldError.
	// It must be safe for concurrent use.
	OnHeld func(*http.Request, *HeldError)
	// OnOutage, if set, is called when an outage starts and when it ends.
	OnOutage func(down bool)

	mu sync.Mutex
	// groups maps a route to the rate limit group ESI put it in, learned from
	// its responses.
	groups  map[string]string
	buckets map[string]*bucket
	// errorsLeft counts only until errorsReset.
	errorsLeft  int
	errorsReset time.Time
	// errorHold is set by a 420.
	errorHold time.Time
	outage    outage

	now func() time.Time // tests
}

type bucket struct {
	// limited holds everything, low only background work.
	limited, low time.Time
}

func (t *Transport) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

// RoundTrip sends the request, or fails with a [HeldError].
func (t *Transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := t.admit(r); err != nil {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, err
	}
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	started := t.clock()
	resp, err := base.RoundTrip(r)
	t.observe(r, resp, err, t.clock().Sub(started))
	return resp, err
}

// admit returns when the request may go, or says why it may not.
func (t *Transport) admit(r *http.Request) error {
	ctx := r.Context()
	giveUp := t.clock().Add(t.MaxWait)
	for {
		t.mu.Lock()
		held := t.check(r, IsBackground(ctx))
		t.mu.Unlock()
		if held == nil {
			return nil
		}
		until := t.clock().Add(held.RetryAfter)
		deadline, ok := ctx.Deadline()
		if until.After(giveUp) || ok && until.After(deadline) {
			if t.OnHeld != nil {
				t.OnHeld(r, held)
			}
			return held
		}
		timer := time.NewTimer(held.RetryAfter)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// check needs t.mu. The outage goes last, so that a request held for another
// reason doesn't use up the probe.
func (t *Transport) check(r *http.Request, background bool) *HeldError {
	now := t.clock()
	if held := t.errorBudget(now, background); held != nil {
		return held
	}
	if b := t.buckets[t.bucketKey(r)]; b != nil {
		if d := b.limited.Sub(now); d > 0 {
			return &HeldError{RateLimited, d}
		}
		if d := b.low.Sub(now); d > 0 && background {
			return &HeldError{BucketLow, d}
		}
	}
	if d := t.outage.admit(now, background); d > 0 {
		return &HeldError{Outage, d}
	}
	return nil
}

func (t *Transport) errorBudget(now time.Time, background bool) *HeldError {
	if d := t.errorHold.Sub(now); d > 0 {
		return &HeldError{ErrorLimited, d}
	}
	floor := hardErrorFloor
	if background {
		floor = backgroundErrorFloor
	}
	if d := t.errorsReset.Sub(now); d > 0 && t.errorsLeft <= floor {
		return &HeldError{ErrorLimited, d}
	}
	return nil
}

// Held reports whether background work would be held right now whatever route
// it asked for, and returns nil if not. A job can call it before it starts and
// between items, instead of failing on each of them.
func (t *Transport) Held() *HeldError {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock()
	if held := t.errorBudget(now, true); held != nil {
		return held
	}
	if t.outage.active(now) {
		return &HeldError{Outage, t.outage.until.Sub(now)}
	}
	return nil
}

// ErrorsLeft is how many errors ESI last said this IP may still cause before
// the count starts over. ok is false when no response said so in the current
// window.
func (t *Transport) ErrorsLeft() (n int, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.errorsLeft, t.clock().Before(t.errorsReset)
}

func (t *Transport) observe(r *http.Request, resp *http.Response, err error, took time.Duration) {
	t.mu.Lock()
	now := t.clock()
	change := t.outage.observe(now, r, resp, err, took)
	if resp != nil {
		t.observeErrors(now, resp)
		t.observeBucket(now, r, resp)
	}
	t.mu.Unlock()
	if change != 0 && t.OnOutage != nil {
		t.OnOutage(change > 0)
	}
}

func (t *Transport) observeErrors(now time.Time, resp *http.Response) {
	reset, resetErr := strconv.Atoi(resp.Header.Get("X-Esi-Error-Limit-Reset"))
	left, leftErr := strconv.Atoi(resp.Header.Get("X-Esi-Error-Limit-Remain"))
	if resetErr == nil && leftErr == nil {
		t.errorsLeft = left
		t.errorsReset = now.Add(clamp(time.Duration(reset)*time.Second + resetGrace))
	}
	if resp.StatusCode == statusErrorLimited {
		wait := max(minErrorHold, retryAfter(now, resp.Header))
		if resetErr == nil {
			wait = max(wait, time.Duration(reset)*time.Second+resetGrace)
		}
		t.errorHold = later(t.errorHold, now.Add(clamp(wait)))
	}
}

func (t *Transport) observeBucket(now time.Time, r *http.Request, resp *http.Response) {
	if group := resp.Header.Get("X-Ratelimit-Group"); group != "" {
		if t.groups == nil {
			t.groups = map[string]string{}
		}
		t.groups[route(r.URL.Path)] = group
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		wait := cmp.Or(retryAfter(now, resp.Header), defaultRetryAfter)
		b := t.bucket(now, r)
		b.limited = later(b.limited, now.Add(clamp(wait)))
		return
	}
	left, err := strconv.Atoi(resp.Header.Get("X-Ratelimit-Remaining"))
	limit, window := parseLimit(resp.Header.Get("X-Ratelimit-Limit"))
	if err != nil || window <= 0 {
		return
	}
	// The window slides: tokens come back one window after they were spent.
	// Had they been spent evenly, a tenth of the window would bring back a
	// tenth of the bucket. If it brings back less, the next response says so.
	switch b := t.buckets[t.bucketKey(r)]; {
	case left <= limit/reserve:
		t.bucket(now, r).low = now.Add(clamp(window / reserve))
	case b != nil:
		b.low = time.Time{}
	}
}

func (t *Transport) bucket(now time.Time, r *http.Request) *bucket {
	if t.buckets == nil {
		t.buckets = map[string]*bucket{}
	}
	key := t.bucketKey(r)
	b := t.buckets[key]
	if b == nil {
		if len(t.buckets) >= pruneBuckets {
			for k, old := range t.buckets {
				if !old.limited.After(now) && !old.low.After(now) {
					delete(t.buckets, k)
				}
			}
		}
		b = &bucket{}
		t.buckets[key] = b
	}
	return b
}

// bucketKey is whose bucket and which. Until a route has answered once, the
// route stands in for its group.
func (t *Transport) bucketKey(r *http.Request) string {
	path := route(r.URL.Path)
	group, ok := t.groups[path]
	if !ok {
		group = path
	}
	return user(r.Header.Get("Authorization")) + " " + group
}

func user(authorization string) string {
	if authorization == "" {
		return ""
	}
	if sub, _, ok := jwt.FromHeader(authorization); ok {
		return sub
	}
	h := fnv.New64a()
	io.WriteString(h, authorization)
	return strconv.FormatUint(h.Sum64(), 16)
}

// route replaces the IDs in a path: every segment with a digit in it.
func route(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i, p := range parts {
		if strings.ContainsAny(p, "0123456789") {
			parts[i] = "{}"
		}
	}
	return strings.Join(parts, "/")
}

// parseLimit reads "150/15m".
func parseLimit(s string) (n int, window time.Duration) {
	count, per, _ := strings.Cut(s, "/")
	n, err := strconv.Atoi(count)
	if err != nil {
		return 0, 0
	}
	window, err = time.ParseDuration(per)
	if err != nil {
		return 0, 0
	}
	return n, window
}

func retryAfter(now time.Time, h http.Header) time.Duration {
	v := h.Get("Retry-After")
	if n, err := strconv.Atoi(v); err == nil {
		return time.Duration(max(n, 0)) * time.Second
	}
	if at, err := http.ParseTime(v); err == nil {
		return max(at.Sub(now), 0)
	}
	return 0
}

func clamp(d time.Duration) time.Duration { return min(d, maxHold) }

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// As returns the [HeldError] in err's chain, or nil.
func As(err error) *HeldError {
	var held *HeldError
	errors.As(err, &held)
	return held
}
