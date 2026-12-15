package source

import (
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
)

// ErrWriteBlocked is returned when a non-read request was about to be sent to
// the source. This must never happen and indicates a programming error.
var ErrWriteBlocked = errors.New("write access to the source blocked")

// Guard is an http.RoundTripper that lets only GET and HEAD through to the
// source. All other methods are rejected before they reach the network.
type Guard struct {
	base    http.RoundTripper
	allowed atomic.Int64
	blocked atomic.Int64
}

// NewGuard wraps base (nil = http.DefaultTransport).
func NewGuard(base http.RoundTripper) *Guard {
	if base == nil {
		base = http.DefaultTransport
	}
	return &Guard{base: base}
}

// RoundTrip implements http.RoundTripper.
func (g *Guard) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.Method {
	case http.MethodGet, http.MethodHead:
		g.allowed.Add(1)
		return g.base.RoundTrip(req)
	default:
		g.blocked.Add(1)
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("%w: %s %s", ErrWriteBlocked, req.Method, req.URL.Path)
	}
}

// Allowed returns the number of requests let through (reads).
func (g *Guard) Allowed() int64 { return g.allowed.Load() }

// Blocked returns the number of rejected requests. Must always be 0.
func (g *Guard) Blocked() int64 { return g.blocked.Load() }
