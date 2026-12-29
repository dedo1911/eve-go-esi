// Package esi is a client for ESI, the public API of EVE Online.
//
// The methods of [Client], their types and the scope constants are generated
// from ESI's OpenAPI document; there is one method per route. Every call sends
// [SpecVersion], so ESI answers with the shapes the types were generated
// from even after it changes a route.
//
// This package only makes the calls. The packages next to it add what an
// application usually needs around them, and each works without the others:
// esisso logs characters in and refreshes their tokens, esilimit stays inside
// ESI's limits, esicache keeps responses until they expire. The last two go into
// the http.Client given to [WithHTTPClient].
package esi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultBaseURL is where ESI lives.
const DefaultBaseURL = "https://esi.evetech.net"

// defaultTimeout applies when the caller brings no http.Client.
const defaultTimeout = 30 * time.Second

// Client calls ESI. Build it with [NewClient]. It is safe for concurrent use.
type Client struct {
	http       *http.Client
	baseURL    string
	userAgent  string
	language   string
	tenant     string
	retries    int
	retryDelay time.Duration
}

// Option configures a [Client].
type Option func(*Client)

// WithHTTPClient sets the http.Client requests go through. Without it, the
// client uses one with a 30 second timeout.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// WithBaseURL replaces [DefaultBaseURL], for a proxy or a test server.
func WithBaseURL(u string) Option {
	return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") }
}

// WithLanguage sets Accept-Language, which some routes use to localize names.
func WithLanguage(lang string) Option { return func(c *Client) { c.language = lang } }

// WithTenant sets X-Tenant. ESI's default is "tranquility".
func WithTenant(tenant string) Option { return func(c *Client) { c.tenant = tenant } }

// WithRetries repeats a GET up to n more times when it fails with a 500, 502,
// 503 or 504 or without any response, waiting 500 ms before the first retry
// and twice as long before each one after. Rate limiting (420 and 429) is
// never retried, and neither are writes. The default is no retries.
//
// Failed requests count against ESI's error limit, so keep n small.
func WithRetries(n int) Option { return func(c *Client) { c.retries = max(n, 0) } }

// NewClient returns a client that identifies itself as userAgent. ESI asks for
// an application name and a way to reach its author.
func NewClient(userAgent string, opts ...Option) *Client {
	c := &Client{
		http:       &http.Client{Timeout: defaultTimeout},
		baseURL:    DefaultBaseURL,
		userAgent:  userAgent,
		retryDelay: 500 * time.Millisecond,
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// RequestOption changes a single request.
type RequestOption func(http.Header)

// WithToken authorizes the request with an EVE SSO access token.
func WithToken(accessToken string) RequestOption {
	return WithHeader("Authorization", "Bearer "+accessToken)
}

// WithIfNoneMatch makes the request conditional on the ETag of an earlier
// response. If nothing changed the call returns [ErrNotModified].
func WithIfNoneMatch(etag string) RequestOption { return WithHeader("If-None-Match", etag) }

// WithIfModifiedSince makes the request conditional on the Last-Modified of an
// earlier response. If nothing changed the call returns [ErrNotModified].
func WithIfModifiedSince(t time.Time) RequestOption {
	return WithHeader("If-Modified-Since", t.UTC().Format(http.TimeFormat))
}

// WithHeader sets a request header.
func WithHeader(name, value string) RequestOption {
	return func(h http.Header) { h.Set(name, value) }
}

// ErrNotModified is returned for a 304, the answer to a conditional request
// whose data has not changed. The [Response] is still there.
var ErrNotModified = errors.New("esi: not modified")

// Error is an answer from ESI with a failure status.
type Error struct {
	StatusCode int
	// Message is ESI's own explanation, or "" when the body had none.
	Message string
	// Body is the raw response body.
	Body   []byte
	Method string
	// URL is the requested URL.
	URL string
}

func (e *Error) Error() string {
	s := fmt.Sprintf("esi: %s %s: %d %s", e.Method, e.URL, e.StatusCode, http.StatusText(e.StatusCode))
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// send performs a request whose answer has no body.
func send(ctx context.Context, c *Client, method, path string, query url.Values, body any, opts []RequestOption) (*Response, error) {
	_, resp, err := c.do(ctx, method, path, query, body, opts)
	return resp, err
}

// fetch performs a request and decodes its answer. A 204 leaves the zero value.
func fetch[T any](ctx context.Context, c *Client, method, path string, query url.Values, body any, opts []RequestOption) (T, *Response, error) {
	var out T
	raw, resp, err := c.do(ctx, method, path, query, body, opts)
	if err != nil || resp.StatusCode == http.StatusNoContent {
		return out, resp, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		var zero T
		return zero, resp, fmt.Errorf("esi: decode %s %s: %w", method, path, err)
	}
	return out, resp, nil
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any, opts []RequestOption) ([]byte, *Response, error) {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, nil, fmt.Errorf("esi: encode %s %s: %w", method, path, err)
		}
	}
	target := c.baseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	for attempt := 0; ; attempt++ {
		raw, resp, err := c.once(ctx, method, target, payload, opts)
		if attempt >= c.retries || method != http.MethodGet || !retryable(resp, err) {
			return raw, resp, err
		}
		timer := time.NewTimer(c.retryDelay << attempt)
		select {
		case <-ctx.Done():
			timer.Stop()
			return raw, resp, err
		case <-timer.C:
		}
	}
}

func retryable(resp *Response, err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	// esilimit held the request back.
	var held interface{ NoRetry() bool }
	if errors.As(err, &held) && held.NoRetry() {
		return false
	}
	if resp == nil {
		return true
	}
	switch resp.StatusCode {
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	// The connection broke while the body was coming in.
	var apiErr *Error
	return resp.StatusCode == http.StatusOK && !errors.As(err, &apiErr)
}

func (c *Client) once(ctx context.Context, method, target string, payload []byte, opts []RequestOption) ([]byte, *Response, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, nil, fmt.Errorf("esi: %w", err)
	}
	h := req.Header
	h.Set("Accept", "application/json")
	h.Set("User-Agent", c.userAgent)
	h.Set("X-Compatibility-Date", SpecVersion)
	if payload != nil {
		h.Set("Content-Type", "application/json")
	}
	if c.language != "" {
		h.Set("Accept-Language", c.language)
	}
	if c.tenant != "" {
		h.Set("X-Tenant", c.tenant)
	}
	for _, o := range opts {
		o(h)
	}

	res, err := c.http.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("esi: %w", err)
	}
	defer res.Body.Close()
	resp := newResponse(res)
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, resp, fmt.Errorf("esi: read %s %s: %w", method, target, err)
	}
	switch {
	case res.StatusCode == http.StatusNotModified:
		return nil, resp, ErrNotModified
	case res.StatusCode < 200 || res.StatusCode > 299:
		e := &Error{StatusCode: res.StatusCode, Body: raw, Method: method, URL: target}
		var msg struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &msg) == nil {
			e.Message = msg.Error
		}
		return nil, resp, e
	}
	return raw, resp, nil
}

// Ptr returns a pointer to v, for the optional fields of request bodies.
func Ptr[T any](v T) *T { return &v }

func pathValue[T any](v T) string { return url.PathEscape(fmt.Sprint(v)) }

func set[T any](q url.Values, name string, v T) { q.Set(name, fmt.Sprint(v)) }

func setOptional[T comparable](q url.Values, name string, v T) {
	var zero T
	if v != zero {
		set(q, name, v)
	}
}

func setList[T any](q url.Values, name string, vs []T) {
	for _, v := range vs {
		q.Add(name, fmt.Sprint(v))
	}
}

func orDefault[T ~string](v T, def T) T { return cmp.Or(v, def) }
