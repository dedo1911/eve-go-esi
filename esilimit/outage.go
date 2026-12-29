package esilimit

import (
	"context"
	"errors"
	"net/http"
	"time"
)

const (
	// Consecutive failures it takes to believe in an outage. One 503 is a bad
	// edge node.
	outageThreshold = 2
	// How long an outage holds requests after the last failure. It has to end
	// by itself: if nothing asks ESI, nothing can notice it is back.
	outageHold = 4 * time.Minute
	// How often a request goes through during an outage.
	probeInterval = 15 * time.Second
	// How many different routes have to fail before requests that aren't
	// background work are held too. A single broken route is no reason to
	// refuse the others.
	outageRoutes = 3
	// A request cut off by its deadline says something about ESI only if it
	// waited this long. A caller with less patience proves nothing.
	slowAnswer = 10 * time.Second
)

// outage tells ESI being down from ESI refusing something. Transport's mutex
// guards it.
type outage struct {
	failures  int
	until     time.Time
	nextProbe time.Time
	routes    map[string]bool
	// noAnswer: a request got no response at all, so it isn't about a route.
	noAnswer bool
	reported bool
}

func (o *outage) active(now time.Time) bool {
	return o.failures >= outageThreshold && now.Before(o.until)
}

// admit returns how long to hold a request; zero lets it through.
func (o *outage) admit(now time.Time, background bool) time.Duration {
	if !o.active(now) {
		return 0
	}
	if !background && !o.noAnswer && len(o.routes) < outageRoutes {
		return 0
	}
	if d := o.nextProbe.Sub(now); d > 0 {
		return d
	}
	o.nextProbe = now.Add(probeInterval)
	return 0
}

// observe returns 1 when an outage starts, -1 when it ends, 0 otherwise.
func (o *outage) observe(now time.Time, r *http.Request, resp *http.Response, err error, took time.Duration) int {
	switch {
	case err != nil:
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil && took < slowAnswer {
			return 0
		}
		o.noAnswer = true
	case isDown(resp.StatusCode):
		if o.routes == nil {
			o.routes = map[string]bool{}
		}
		o.routes[route(r.URL.Path)] = true
	default:
		// ESI answered, if only to say no.
		ended := o.reported
		*o = outage{}
		if ended {
			return -1
		}
		return 0
	}
	if o.failures >= outageThreshold && !now.Before(o.until) {
		// The hold ran out in the meantime: count again.
		o.failures = 0
	}
	o.failures++
	if o.failures < outageThreshold {
		return 0
	}
	o.until = now.Add(outageHold)
	if o.failures == outageThreshold {
		o.nextProbe = now.Add(probeInterval)
	}
	if o.reported {
		return 0
	}
	o.reported = true
	return 1
}

// isDown leaves out 500, which ESI sends when it is up and one route is broken.
func isDown(status int) bool {
	switch status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return status >= 520 && status <= 527 // Cloudflare
}
