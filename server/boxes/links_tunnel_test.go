package boxes

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/lib/pq"

	"github.com/parallel-preview/parallelpreview/server/placement"
	"github.com/parallel-preview/parallelpreview/server/tunnel"
)

// fakeLinkBoxd is GET /link of A's boxd: accepts A's box token; nobody listens on port 5999 (502, returned before the upgrade like
// the real boxd);
// on other ports, after the upgrade it reads everything received (until half-close), replies "from <port>: <received>" and half-closes.
// missing simulates an old boxd without /link (404).
type fakeLinkBoxd struct {
	token   string
	mu      sync.Mutex
	missing bool
	dials   int
}

func (f *fakeLinkBoxd) handler() http.Handler {
	up := websocket.Upgrader{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		missing := f.missing
		f.dials++
		f.mu.Unlock()
		if r.URL.Path != "/link" || missing {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+f.token {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":"this needs the boxToken issued at claim"}`))
			return
		}
		port := r.URL.Query().Get("port")
		if port == "5999" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(502)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "nothing listens on port 5999 in box A"})
			return
		}
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		c := tunnel.NewConn(ws, 30*time.Second)
		defer c.Close()
		got, _ := io.ReadAll(c)
		_, _ = c.Write(append([]byte("from "+port+": "), got...))
		_ = c.CloseWrite()
		_, _ = io.Copy(io.Discard, c)
	})
}

func (f *fakeLinkBoxd) dialCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dials
}

// tunnelDial plays B's boxd calling control's tunnel; on failure it returns the HTTP status and error message (the pre-upgrade response).
func tunnelDial(t *testing.T, srv *httptest.Server, b *Box, host string, port int) (net.Conn, int, string) {
	t.Helper()
	q := url.Values{"host": {host}, "port": {strconv.Itoa(port)}}
	h := http.Header{}
	h.Set("Authorization", "Bearer "+b.BoxToken)
	ws, resp, err := websocket.DefaultDialer.Dial(strings.Replace(srv.URL, "http://", "ws://", 1)+"/v1/internal/boxes/"+b.ID+"/tunnel?"+q.Encode(), h)
	if err != nil {
		if resp == nil {
			t.Fatalf("tunnel dial: %v", err)
		}
		defer resp.Body.Close()
		var body map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return nil, resp.StatusCode, body["error"]
	}
	return tunnel.NewConn(ws, 30*time.Second), 101, ""
}

// roundTrip sends msg, half-closes, and reads the whole reply.
func roundTrip(t *testing.T, c net.Conn, msg string) string {
	t.Helper()
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Write([]byte(msg)); err != nil {
		t.Fatal(err)
	}
	_ = c.(interface{ CloseWrite() error }).CloseWrite()
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(got)
}

// fakeEnvDialer is the environment's relay: records the host:port called and returns an echo.
type fakeEnvDialer struct {
	mu    sync.Mutex
	calls []string
	echo  string
}

func (f *fakeEnvDialer) DialForBox(ctx context.Context, tenantID, environmentID, host string, port int) (net.Conn, error) {
	f.mu.Lock()
	f.calls = append(f.calls, environmentID+" "+net.JoinHostPort(host, strconv.Itoa(port)))
	f.mu.Unlock()
	var d net.Dialer
	return d.DialContext(ctx, "tcp", f.echo)
}

// The tunnel recognizes a link and connects to A's /link: both directions work and half-close is correct; nobody listening on A, old
// image, no link reported, thawing (5 concurrent connections thaw once),
// removed (410); non-link targets still go through the environment (403 without one). B's sandbox_status merges the connection
// counts boxd reports, and A's lists who linked to it.
func TestLinkTunnel(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	t1, _ := seedTenant(t, h.pool, "tenant-link-tun", PlanPro, 8201)
	a := h.readyBox(t1, []ServiceSpec{{Name: "api.test.internal", Port: 80, TargetPort: 8080}}, linkFeatures)
	b := h.readyBox(t1, []ServiceSpec{{Name: "api.test.internal", Port: 80, FromBox: a.ID}}, linkFeatures)
	fakeA := &fakeLinkBoxd{token: a.BoxToken}
	srvA := httptest.NewServer(fakeA.handler())
	defer srvA.Close()
	pa, _ := strconv.Atoi(srvA.URL[strings.LastIndex(srvA.URL, ":")+1:])
	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, a.ID, pa); err != nil {
		t.Fatal(err)
	}
	echo := startTCPEcho(t)
	env := &fakeEnvDialer{echo: echo}
	api := NewInternalAPI(h.svc, fakeKeyAuth{}, "event-token", "internal-token")
	api.SetTunnels(env)
	g := gin.New()
	api.Register(g)
	internal := httptest.NewServer(g)
	defer internal.Close()

	c, code, msg := tunnelDial(t, internal, b, "api.test.internal", 80)
	if code != 101 {
		t.Fatalf("link dial: %d %s", code, msg)
	}
	if got := roundTrip(t, c, "hello"); got != "from 8080: hello" {
		t.Fatalf("both directions with half-close, fromPort defaulted to a's targetPort: %q", got)
	}
	// Nobody listens on that port of A: A's boxd returns 502 before the upgrade, passed to B verbatim
	repoint := func(fromPort int) {
		t.Helper()
		if _, err := h.svc.WireLink(ctx, b, ServiceSpec{Name: "api.test.internal", Port: 80, FromBox: a.ID, FromPort: fromPort}); err != nil {
			t.Fatal(err)
		}
	}
	repoint(5999)
	if _, code, msg := tunnelDial(t, internal, b, "api.test.internal", 80); code != 502 || !strings.Contains(msg, "nothing listens on port 5999") {
		t.Fatalf("nothing listening: %d %s", code, msg)
	}
	repoint(8080)
	// Old image: A's boxd has no /link (404)
	fakeA.mu.Lock()
	fakeA.missing = true
	fakeA.mu.Unlock()
	if _, code, msg := tunnelDial(t, internal, b, "api.test.internal", 80); code != 409 || !strings.Contains(msg, "older image") {
		t.Fatalf("old image: %d %s", code, msg)
	}
	fakeA.mu.Lock()
	fakeA.missing = false
	fakeA.mu.Unlock()
	// A's reported features have no link: refused without calling it
	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_features = '{targetport}' WHERE id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	before := fakeA.dialCount()
	if _, code, msg := tunnelDial(t, internal, b, "api.test.internal", 80); code != 409 || !strings.Contains(msg, "older image") || fakeA.dialCount() != before {
		t.Fatalf("an A without link must be refused without dialing: %d %s", code, msg)
	}
	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_features = $2 WHERE id = $1`, a.ID, pq.Array(linkFeatures)); err != nil {
		t.Fatal(err)
	}
	// Non-link targets still go through the environment: 403 without one, via the environment's relay with one
	if _, code, msg := tunnelDial(t, internal, b, "db.internal", 5432); code != 403 || !strings.Contains(msg, "not one of its links") {
		t.Fatalf("no environment: %d %s", code, msg)
	}
	if _, err := h.pool.Exec(`UPDATE boxes SET environment_id = 'env-1' WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	b, _ = h.store.Get(ctx, b.ID)
	c, code, msg = tunnelDial(t, internal, b, "db.internal", 5432)
	if code != 101 || roundTrip(t, c, "via env") != "via env" || len(env.calls) != 1 || env.calls[0] != "env-1 db.internal:5432" {
		t.Fatalf("environment fallback: %d %s %v", code, msg, env.calls)
	}
	if c, code, _ := tunnelDial(t, internal, b, "api.test.internal", 80); code != 101 || roundTrip(t, c, "x") != "from 8080: x" {
		t.Fatalf("a link wins over the environment: %d", code)
	}

	thawFrozenOnce(t, h, internal, a, b)

	// A removed: 410, with the reason and how to fix it
	fresh, _ := h.store.Get(ctx, a.ID)
	if err := h.svc.Stop(ctx, fresh, "test stop"); err != nil {
		t.Fatal(err)
	}
	if _, code, msg := tunnelDial(t, internal, b, "api.test.internal", 80); code != 410 || !strings.Contains(msg, "test stop") || !strings.Contains(msg, "re-point the link with sandbox_wire") {
		t.Fatalf("terminated a: %d %s", code, msg)
	}
	// B's status merges the link connection counts and reasons boxd reports; A's status lists B linking to it
	h.boxd.mu.Lock()
	h.boxd.privateEndpoints = []PrivateEndpointStatus{{Host: "api.test.internal", Port: 80, LocalIP: "198.18.0.1", LocalPort: 40000, Active: 1, Opened: 7, Failed: 2, LastError: "HTTP 410: link api.test.internal: box gone"}}
	h.boxd.mu.Unlock()
	view := h.svc.Status(ctx, b)
	if len(view.Links) != 1 || view.Links[0].FromStatus != StatusTerminated || view.Links[0].Opened != 7 || view.Links[0].Failed != 2 || !strings.Contains(view.Links[0].LastError, "HTTP 410") || view.Links[0].FromPort != 8080 {
		t.Fatalf("b's links: %+v", view.Links)
	}
	aView := h.svc.Status(ctx, fresh)
	if len(aView.LinkedFrom) != 1 || aView.LinkedFrom[0].BoxID != b.ID || aView.LinkedFrom[0].Name != "api.test.internal" {
		t.Fatalf("a's linkedFrom: %+v", aView.LinkedFrom)
	}
}

func startTCPEcho(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	return ln.Addr().String()
}

// tunnelTry is tunnelDial + roundTrip for use in a goroutine: returns an error on failure instead of calling t.Fatal.
func tunnelTry(srv *httptest.Server, b *Box, host string, port int, msg string) (string, error) {
	q := url.Values{"host": {host}, "port": {strconv.Itoa(port)}}
	h := http.Header{}
	h.Set("Authorization", "Bearer "+b.BoxToken)
	ws, resp, err := websocket.DefaultDialer.Dial(strings.Replace(srv.URL, "http://", "ws://", 1)+"/v1/internal/boxes/"+b.ID+"/tunnel?"+q.Encode(), h)
	if err != nil {
		if resp != nil {
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, raw)
		}
		return "", err
	}
	c := tunnel.NewConn(ws, 30*time.Second)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	if _, err := c.Write([]byte(msg)); err != nil {
		return "", err
	}
	_ = c.CloseWrite()
	got, err := io.ReadAll(c)
	return string(got), err
}

// thawFrozenOnce: A is frozen (microVM) and 5 links come in at once: it thaws only once and all 5 work.
func thawFrozenOnce(t *testing.T, h *harness, internal *httptest.Server, a, b *Box) {
	t.Helper()
	ctx := context.Background()
	fh := &fakeHostd{h: h}
	hostd := httptest.NewServer(fh.handler())
	t.Cleanup(hostd.Close)
	u, _ := url.Parse(hostd.URL)
	hostdPort, _ := strconv.Atoi(u.Port())
	h.svc.microvm = NewMicroVM(h.store, placement.NewHostdClient(), h.signer, "img1", hostdPort, "https://api.example.com")
	if err := h.store.InsertHost(ctx, "h1"); err != nil {
		t.Fatal(err)
	}
	rep := HostReportBody{HostID: "h1", InstanceID: "i-host", InstanceType: "r8id.4xlarge", AZ: "ap-northeast-1a", IP: "127.0.0.1"}
	rep.Slots.Total, rep.Slots.Free = 5, 4
	rep.Images = append(rep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1}})
	raw, _ := json.Marshal(rep)
	if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/h1/report", h.signer.HostToken("h1"), raw, nil); code != 200 {
		t.Fatalf("host report: %d %s", code, body)
	}
	if _, err := h.pool.Exec(`UPDATE boxes SET placement_kind = 'microvm', placement_ref = 'h1/0', status = 'frozen', frozen_at = now() WHERE id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make([]string, 5)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got, err := tunnelTry(internal, b, "api.test.internal", 80, fmt.Sprintf("wake %d", i))
			if err != nil {
				got = err.Error()
			}
			results[i] = got
		}(i)
	}
	wg.Wait()
	for i, got := range results {
		if got != fmt.Sprintf("from 8080: wake %d", i) {
			t.Fatalf("dial %d through a frozen box: %q", i, got)
		}
	}
	thaws := 0
	fh.mu.Lock()
	for _, c := range fh.calls {
		if c == "POST /v1/boxes/"+a.ID+"/thaw" {
			thaws++
		}
	}
	fh.mu.Unlock()
	if cur, _ := h.store.Get(ctx, a.ID); thaws != 1 || cur.Status != StatusReady {
		t.Fatalf("5 concurrent links must thaw a once: thaws=%d status=%s", thaws, cur.Status)
	}
}
