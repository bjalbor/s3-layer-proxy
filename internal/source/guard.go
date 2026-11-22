package source

import (
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
)

// ErrWriteBlocked wird geliefert, wenn ein nicht lesender Request an die Quelle
// gehen sollte. Das darf nie passieren und weist auf einen Programmfehler hin.
var ErrWriteBlocked = errors.New("schreibender Zugriff auf die Quelle blockiert")

// Guard ist ein http.RoundTripper, der ausschließlich GET und HEAD an die Quelle
// durchlässt. Alle anderen Methoden werden abgewiesen, bevor sie das Netz erreichen.
type Guard struct {
	base    http.RoundTripper
	allowed atomic.Int64
	blocked atomic.Int64
}

// NewGuard umhüllt base (nil = http.DefaultTransport).
func NewGuard(base http.RoundTripper) *Guard {
	if base == nil {
		base = http.DefaultTransport
	}
	return &Guard{base: base}
}

// RoundTrip implementiert http.RoundTripper.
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

// Allowed liefert die Anzahl durchgelassener (lesender) Requests.
func (g *Guard) Allowed() int64 { return g.allowed.Load() }

// Blocked liefert die Anzahl abgewiesener Requests. Muss immer 0 sein.
func (g *Guard) Blocked() int64 { return g.blocked.Load() }
