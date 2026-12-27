package box

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// When a name is not declared on port 80, name:80 would land on the scene entry: answer 502 with a clear
// message instead of silently opening the first service. Requests from edge (the box IP), localhost and the
// docker bridge still go to the scene entry.
func TestNameAddrGuardRefusesPort80OnNameAddresses(t *testing.T) {
	reached := 0
	h := nameAddrGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached++
		w.WriteHeader(http.StatusOK)
	}))
	serve := func(local string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://billing.test.internal/", nil)
		req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP(local), Port: 80}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, local := range []string{"198.18.0.5", "198.19.255.254"} {
		rec := serve(local)
		if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "nothing listens on billing.test.internal:80 in this box") {
			t.Fatalf("%s: %d %s", local, rec.Code, rec.Body.String())
		}
	}
	for _, local := range []string{"10.61.18.100", "127.0.0.1", "172.17.0.1"} {
		if rec := serve(local); rec.Code != http.StatusOK {
			t.Fatalf("%s must reach the scene entry: %d %s", local, rec.Code, rec.Body.String())
		}
	}
	if reached != 3 {
		t.Fatalf("scene entry reached %d times, want 3", reached)
	}
}
