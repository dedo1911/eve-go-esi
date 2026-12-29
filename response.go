package esi

import (
	"net/http"
	"strconv"
	"time"
)

// Response is what ESI said around the data. Fields whose header was missing
// are zero, except the two Remain counters, which are -1.
type Response struct {
	StatusCode int
	Header     http.Header

	// Pages is X-Pages, the number of pages a paged route has.
	Pages int
	// ETag goes into [WithIfNoneMatch].
	ETag string
	// LastModified is when ESI built this snapshot of the data.
	LastModified time.Time
	// Expires is when ESI will have newer data. Asking earlier returns the
	// same snapshot.
	Expires time.Time

	// RetryAfter is how long ESI asks to wait, on a 420, 429 or 503.
	RetryAfter time.Duration
	// ErrorLimitRemain is how many more errors this IP may cause before ESI
	// answers 420 to everything, and ErrorLimitReset when that count starts over.
	ErrorLimitRemain int
	ErrorLimitReset  time.Duration
	// RateLimitGroup and RateLimitRemaining describe the token bucket the
	// request drew from.
	RateLimitGroup     string
	RateLimitRemaining int
}

func newResponse(r *http.Response) *Response {
	h := r.Header
	return &Response{
		StatusCode:         r.StatusCode,
		Header:             h,
		Pages:              intHeader(h, "X-Pages", 0),
		ETag:               h.Get("ETag"),
		LastModified:       timeHeader(h, "Last-Modified"),
		Expires:            timeHeader(h, "Expires"),
		RetryAfter:         retryAfter(h),
		ErrorLimitRemain:   intHeader(h, "X-Esi-Error-Limit-Remain", -1),
		ErrorLimitReset:    time.Duration(intHeader(h, "X-Esi-Error-Limit-Reset", 0)) * time.Second,
		RateLimitGroup:     h.Get("X-Ratelimit-Group"),
		RateLimitRemaining: intHeader(h, "X-Ratelimit-Remaining", -1),
	}
}

func intHeader(h http.Header, name string, missing int) int {
	n, err := strconv.Atoi(h.Get(name))
	if err != nil {
		return missing
	}
	return n
}

func timeHeader(h http.Header, name string) time.Time {
	t, err := http.ParseTime(h.Get(name))
	if err != nil {
		return time.Time{}
	}
	return t
}

func retryAfter(h http.Header) time.Duration {
	if n := intHeader(h, "Retry-After", 0); n > 0 {
		return time.Duration(n) * time.Second
	}
	if t := timeHeader(h, "Retry-After"); !t.IsZero() {
		return max(time.Until(t), 0)
	}
	return 0
}
