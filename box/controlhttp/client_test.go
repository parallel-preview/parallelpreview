package controlhttp

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newTLSControl is a fake control over HTTPS and HTTP/2 (like the load balancer); call trust first so the client accepts its certificate.
func newTLSControl(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func trust(c *Client, srv *httptest.Server) {
	c.transport.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
}

func post(t *testing.T, c *Client, url string) (int, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	code, _, err := c.Do(req, 1<<10)
	return code, err
}

// stallProxy forwards TCP in front of control. After stall, connections already open stop forwarding in both directions
// but are not closed: the peer sees only silence, like a dead load balancer node or lost NAT state on the path.
// Connections opened afterwards forward normally.
type stallProxy struct {
	ln      net.Listener
	backend string
	done    chan struct{}

	mu      sync.Mutex
	stalled []*atomic.Bool
}

func newStallProxy(t *testing.T, backend string) *stallProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &stallProxy{ln: ln, backend: backend, done: make(chan struct{})}
	t.Cleanup(func() {
		close(p.done)
		_ = ln.Close()
	})
	go p.serve()
	return p
}

func (p *stallProxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		up, err := net.Dial("tcp", p.backend)
		if err != nil {
			_ = c.Close()
			continue
		}
		stalled := new(atomic.Bool)
		p.mu.Lock()
		p.stalled = append(p.stalled, stalled)
		p.mu.Unlock()
		go p.pump(up, c, stalled)
		go p.pump(c, up, stalled)
	}
}

func (p *stallProxy) pump(dst, src net.Conn, stalled *atomic.Bool) {
	defer func() {
		_ = dst.Close()
		_ = src.Close()
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if stalled.Load() {
			<-p.done
			return
		}
		if n > 0 {
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// stall makes every connection already open go silent from now on.
func (p *stallProxy) stall() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.stalled {
		s.Store(true)
	}
}

func (p *stallProxy) conns() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.stalled)
}

// Control accepted the connection but stops answering and never sends RST: the request on that connection fails within
// the PING check (not at the request timeout), and the next request succeeds on a new connection.
func TestDeadConnectionIsReplacedWithinPingCheck(t *testing.T) {
	var h2 atomic.Bool
	srv := newTLSControl(t, func(w http.ResponseWriter, r *http.Request) {
		h2.Store(r.ProtoMajor == 2)
		_, _ = w.Write([]byte(`{}`))
	})
	px := newStallProxy(t, srv.Listener.Addr().String())
	c := newClient(10*time.Second, 200*time.Millisecond, 200*time.Millisecond)
	trust(c, srv)
	url := "https://" + px.ln.Addr().String() + "/v1/internal/boxes/b1/heartbeat"

	if code, err := post(t, c, url); err != nil || code != http.StatusOK {
		t.Fatalf("first call: %d %v", code, err)
	}
	if !h2.Load() {
		t.Fatal("control over HTTPS should use HTTP/2")
	}

	px.stall()
	start := time.Now()
	if _, err := post(t, c, url); err == nil {
		t.Fatal("a request on a silent connection should fail")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("a dead connection should be dropped within the PING check, not at the request timeout: took %s", took)
	}

	if code, err := post(t, c, url); err != nil || code != http.StatusOK {
		t.Fatalf("the next request should succeed on a new connection: %d %v", code, err)
	}
	if n := px.conns(); n != 2 {
		t.Fatalf("the dead connection should be replaced by exactly one new one: %d connections", n)
	}
}

// A node answering 5xx (one broken load balancer node): drop that connection and redial next time; after a 200 the same
// connection is reused. Same for HTTP/1.1 and HTTP/2.
func TestServerErrorDropsTheConnection(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		var mu sync.Mutex
		conns, calls := 0, 0
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if (r.ProtoMajor == 2) != h2 {
				w.WriteHeader(http.StatusHTTPVersionNotSupported)
				return
			}
			if n == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("<html>500 Internal Server Error</html>"))
				return
			}
			_, _ = w.Write([]byte(`{}`))
		}))
		srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
			if st == http.StateNew {
				mu.Lock()
				conns++
				mu.Unlock()
			}
		}
		c := New(10 * time.Second)
		if h2 {
			srv.EnableHTTP2 = true
			srv.StartTLS()
			trust(c, srv)
		} else {
			srv.Start()
		}
		if code, err := post(t, c, srv.URL); err != nil || code != http.StatusInternalServerError {
			t.Fatalf("h2=%v first call: %d %v", h2, code, err)
		}
		for i := 0; i < 2; i++ {
			if code, err := post(t, c, srv.URL); err != nil || code != http.StatusOK {
				t.Fatalf("h2=%v call %d: %d %v", h2, i+2, code, err)
			}
		}
		srv.Close()
		mu.Lock()
		if conns != 2 {
			t.Fatalf("h2=%v: a 5xx must drop its connection and later successes reuse the new one: %d connections for %d calls", h2, conns, calls)
		}
		mu.Unlock()
	}
}
