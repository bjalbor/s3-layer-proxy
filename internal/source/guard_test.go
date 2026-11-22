package source

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGuardAllowsOnlyGetAndHead(t *testing.T) {
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.Method)
	}))
	defer srv.Close()

	g := NewGuard(nil)
	client := &http.Client{Transport: g}

	for _, m := range []string{http.MethodGet, http.MethodHead} {
		req, _ := http.NewRequest(m, srv.URL, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s sollte durchgehen: %v", m, err)
		}
		resp.Body.Close()
	}
	for _, m := range []string{http.MethodPut, http.MethodPost, http.MethodDelete, http.MethodPatch, http.MethodOptions, "COPY"} {
		req, _ := http.NewRequest(m, srv.URL+"/bucket/key", strings.NewReader("data"))
		_, err := client.Do(req)
		if !errors.Is(err, ErrWriteBlocked) {
			t.Errorf("%s sollte blockiert werden, err=%v", m, err)
		}
	}

	if len(hits) != 2 {
		t.Errorf("Server hat %d Requests gesehen (%v), erwartet 2", len(hits), hits)
	}
	if g.Allowed() != 2 || g.Blocked() != 6 {
		t.Errorf("Zähler falsch: allowed=%d blocked=%d", g.Allowed(), g.Blocked())
	}
}
