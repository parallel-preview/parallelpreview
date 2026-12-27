package boxes

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
)

// Connections to boxes are not reused: once the same IP:port belongs to a different box (after a freeze frees the slot, or a new box
// after a stop), an old pooled connection would hit the new box and get RST. Three calls to the same endpoint must open three connections.
func TestBoxdClientDoesNotReuseConnections(t *testing.T) {
	var mu sync.Mutex
	conns := 0
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":"ready"}`))
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			mu.Lock()
			conns++
			mu.Unlock()
		}
	}
	srv.Start()
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	c := NewBoxdClient(port, port)
	b := &Box{ID: "b1", PrivateIP: "127.0.0.1", BoxdPort: port}
	for i := 0; i < 3; i++ {
		if _, err := c.Health(context.Background(), b, "tok"); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if conns != 3 {
		t.Fatalf("each call to a box must open its own connection: %d connections for 3 calls", conns)
	}
}
