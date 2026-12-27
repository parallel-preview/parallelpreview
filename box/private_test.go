package box

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type fakeNetOps struct {
	mu    sync.Mutex
	added []string
	del   []string
	dnat  [][]DNATRule
	// When failDNAT is not nil, SetDNAT returns it (simulating an iptables failure) and the rules do not count as applied.
	failDNAT error
}

func (f *fakeNetOps) AddAddr(ip string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.added = append(f.added, ip)
	return nil
}

func (f *fakeNetOps) DelAddr(ip string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.del = append(f.del, ip)
	return nil
}

func (f *fakeNetOps) SetDNAT(rules []DNATRule) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failDNAT != nil {
		return f.failDNAT
	}
	f.dnat = append(f.dnat, rules)
	return nil
}

// lastDNAT is the most recently applied full rule set.
func (f *fakeNetOps) lastDNAT() []DNATRule {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.dnat) == 0 {
		return nil
	}
	return f.dnat[len(f.dnat)-1]
}

func startEchoServer(t *testing.T) string {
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
			go func() {
				_, _ = io.Copy(c, c)
				_ = c.Close()
			}()
		}
	}()
	return ln.Addr().String()
}

func newPrivateTestBox(t *testing.T, ops *fakeNetOps, dial PrivateTunnel) *testEnv {
	t.Helper()
	dir := t.TempDir()
	env := &testEnv{hostsPath: filepath.Join(dir, "etc", "hosts"), now: time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC)}
	env.control = newFakeControl(t)
	env.imds = newFakeIMDS(env.control.srv.URL)
	cfg := Config{WorkDir: filepath.Join(dir, "work"), HostsPath: env.hostsPath, Version: "test"}
	b, err := New(context.Background(), cfg, Deps{
		IMDS: env.imds, DNSReload: func() error { return nil }, DockerLogin: func(string, string, string) error { return nil },
		Now: func() time.Time { return env.now }, NetOps: ops, PrivateTunnel: dial,
	})
	if err != nil {
		t.Fatal(err)
	}
	b.router = testRouter(ops)
	env.ops = ops
	env.box = b
	return env
}

func readAllWithin(t *testing.T, c net.Conn) string {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	all, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(all)
}

// Claim with an environment: each private host gets its own address, the tunnel entry listens on a random port
// at that address (not the real port), and both host:port and IP:port are redirected to the entry by rule.
// Connections reach the target through the tunnel (half-close works too), the reason for failed connections
// goes to the log and health, service config is written as .env and .sh, and everything is removed on release.
func TestClaimWithEnvironment(t *testing.T) {
	echo := startEchoServer(t)
	ops := &fakeNetOps{}
	var dialed []string
	var mu sync.Mutex
	dial := func(ctx context.Context, host string, port int) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, net.JoinHostPort(host, strconv.Itoa(port)))
		mu.Unlock()
		if host == "down.internal" {
			return nil, errors.New(`HTTP 503: the connector "office" of this environment is offline`)
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", echo)
	}
	env := newPrivateTestBox(t, ops, dial)
	req := claimRequest([]ServiceSpec{{Name: "web", Port: 3000}}, "")
	req.Endpoints = []PrivateEndpoint{{"db.internal", 5432}, {"db.internal", 6379}, {"10.9.8.7", 6379}, {"down.internal", 80}, {"alb.internal", 80}}
	req.Env = map[string]map[string]string{"api": {"DATABASE_URL": "postgres://app:pw@db.internal:5432/app", "MULTI": "a\nb", "QUOTE": "it's"}}
	h, err := env.box.Claim(req)
	if err != nil {
		t.Fatal(err)
	}
	if h.State != StateReady || len(h.PrivateEndpoints) != 5 {
		t.Fatalf("health: %+v", h)
	}

	// Services are assigned first (web), then the environment's hosts in name order: 10.9.8.7, alb.internal, db.internal, down.internal
	hosts := readHosts(t, env.hostsPath)
	for _, want := range []string{"127.0.100.1 web", "127.0.100.3 alb.internal", "127.0.100.4 db.internal", "127.0.100.5 down.internal"} {
		if !strings.Contains(hosts, want+"\n") {
			t.Fatalf("hosts must contain %q:\n%s", want, hosts)
		}
	}
	if strings.Contains(hosts, "10.9.8.7") {
		t.Fatalf("IP addresses do not go in hosts; they go through rules:\n%s", hosts)
	}
	if !reflect.DeepEqual(ops.added, []string{"127.0.100.1", "127.0.100.2", "127.0.100.3", "127.0.100.4", "127.0.100.5"}) {
		t.Fatalf("bound addresses: %v", ops.added)
	}
	byTarget := map[string]PrivateEndpointStatus{}
	for _, st := range h.PrivateEndpoints {
		byTarget[net.JoinHostPort(st.Host, strconv.Itoa(st.Port))] = st
		if st.LocalPort == st.Port || st.LocalPort == 0 {
			t.Fatalf("the tunnel entry must not listen on the real port (:80 is boxd's scene entry): %+v", st)
		}
	}
	// Rules are applied in one go: hostname address:port and IP:port each redirect to their own entry
	if len(ops.dnat) != 1 {
		t.Fatalf("rules must be applied in one go: %v", ops.dnat)
	}
	var want []DNATRule
	for _, k := range []string{"10.9.8.7:6379", "alb.internal:80", "db.internal:5432", "db.internal:6379", "down.internal:80"} {
		st := byTarget[k]
		dest := st.LocalIP + "/32"
		if st.Host == "10.9.8.7" {
			dest = "10.9.8.7/32"
		}
		want = append(want, DNATRule{Dest: dest, Port: st.Port, ToIP: st.LocalIP, ToPort: st.LocalPort})
	}
	if !reflect.DeepEqual(ops.dnat[0], want) {
		t.Fatalf("rules:\n got %+v\nwant %+v", ops.dnat[0], want)
	}

	for _, k := range []string{"db.internal:5432", "db.internal:6379", "10.9.8.7:6379", "alb.internal:80"} {
		st := byTarget[k]
		addr := net.JoinHostPort(st.LocalIP, strconv.Itoa(st.LocalPort))
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte("ping " + k)); err != nil {
			t.Fatal(err)
		}
		_ = c.(*net.TCPConn).CloseWrite()
		if got := readAllWithin(t, c); got != "ping "+k {
			t.Fatalf("%s must receive the whole reply after half-close: %q", k, got)
		}
		c.Close()
	}
	mu.Lock()
	if !reflect.DeepEqual(dialed, []string{"db.internal:5432", "db.internal:6379", "10.9.8.7:6379", "alb.internal:80"}) {
		t.Fatalf("the tunnel must use the original hostname and port: %v", dialed)
	}
	mu.Unlock()

	beforeDown := time.Now()
	down := byTarget["down.internal:80"]
	c, err := net.Dial("tcp", net.JoinHostPort(down.LocalIP, strconv.Itoa(down.LocalPort)))
	if err != nil {
		t.Fatal(err)
	}
	if got := readAllWithin(t, c); got != "" {
		t.Fatalf("a failed connection must close right away: %q", got)
	}
	c.Close()
	for _, st := range env.box.Health().PrivateEndpoints {
		if st.Host == "down.internal" {
			down = st
		}
	}
	if down.Failed != 1 || !strings.Contains(down.LastError, "offline") {
		t.Fatalf("health must show why the connection failed: %+v", down)
	}
	// The sandbox_exec result carries the reasons for failed connections during the command; the program itself only sees the connection closed.
	fails := env.box.privateFailuresSince(beforeDown)
	if len(fails) != 1 || fails[0].Target != "down.internal:80" || fails[0].Count != 1 || !strings.Contains(fails[0].Error, "offline") {
		t.Fatalf("failures during exec: %+v", fails)
	}
	if later := env.box.privateFailuresSince(time.Now()); len(later) != 0 {
		t.Fatalf("a command started later must not carry earlier failures: %+v", later)
	}
	logRaw, _ := os.ReadFile(filepath.Join(env.box.cfg.WorkDir, ".sbx", "logs", "private-endpoints.log"))
	if !strings.Contains(string(logRaw), "down.internal:80: HTTP 503") {
		t.Fatalf("log: %s", logRaw)
	}

	envDir := filepath.Join(env.box.cfg.WorkDir, ".sbx", "env")
	envFile, _ := os.ReadFile(filepath.Join(envDir, "api.env"))
	shFile, _ := os.ReadFile(filepath.Join(envDir, "api.sh"))
	// DATABASE_URL points at an environment private address and must be flagged (see envfiles.go): dumping the whole config in as-is would write to real data.
	if string(envFile) != "# DATABASE_URL points at db.internal — that is the environment itself, not this box; writing through it changes real data\nDATABASE_URL=postgres://app:pw@db.internal:5432/app\n# MULTI has a multi-line value; it is only in api.sh\nQUOTE=it's\n" {
		t.Fatalf("api.env:\n%s", envFile)
	}
	if string(shFile) != "# DATABASE_URL points at db.internal — that is the environment itself, not this box; writing through it changes real data\nexport DATABASE_URL='postgres://app:pw@db.internal:5432/app'\nexport MULTI='a\nb'\nexport QUOTE='it'\\''s'\n" {
		t.Fatalf("api.sh:\n%s", shFile)
	}
	if fi, _ := os.Stat(filepath.Join(envDir, "api.env")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("the config file must be readable by root only: %v", fi.Mode())
	}
	if env.box.claim.Env != nil {
		t.Fatal("config values must not stay in the in-memory claim record")
	}

	env.box.Shutdown("test")
	if !reflect.DeepEqual(ops.del, ops.added) || len(ops.dnat) != 2 || ops.dnat[1] != nil {
		t.Fatalf("release must remove addresses and rules: del=%v dnat=%v", ops.del, ops.dnat)
	}
	if _, err := os.Stat(envDir); !os.IsNotExist(err) {
		t.Fatalf("release must delete the config files: %v", err)
	}
	if strings.Contains(readHosts(t, env.hostsPath), "db.internal") {
		t.Fatal("release must clear hosts")
	}
	st := byTarget["db.internal:5432"]
	if _, err := net.DialTimeout("tcp", net.JoinHostPort(st.LocalIP, strconv.Itoa(st.LocalPort)), time.Second); err == nil {
		t.Fatal("must stop listening after release")
	}
}

func TestClaimRejectsBadEnvironment(t *testing.T) {
	env := newPrivateTestBox(t, &fakeNetOps{}, nil)
	for _, c := range []struct {
		name string
		mod  func(*ClaimRequest)
	}{
		{"service name is also a private address", func(r *ClaimRequest) { r.Endpoints = []PrivateEndpoint{{"web", 80}} }},
		{"bad hostname", func(r *ClaimRequest) { r.Endpoints = []PrivateEndpoint{{"Bad_Host", 80}} }},
		{"IPv6", func(r *ClaimRequest) { r.Endpoints = []PrivateEndpoint{{"fd00::1", 80}} }},
		{"port", func(r *ClaimRequest) { r.Endpoints = []PrivateEndpoint{{"db.internal", 0}} }},
		{"duplicate", func(r *ClaimRequest) { r.Endpoints = []PrivateEndpoint{{"db.internal", 1}, {"db.internal", 1}} }},
		{"variable name", func(r *ClaimRequest) { r.Env = map[string]map[string]string{"api": {"1BAD": "x"}} }},
		{"service name", func(r *ClaimRequest) { r.Env = map[string]map[string]string{"../api": {"A": "x"}} }},
	} {
		req := claimRequest([]ServiceSpec{{Name: "web", Port: 3000}}, "")
		c.mod(&req)
		_, err := env.box.Claim(req)
		var ce *ClaimError
		if !errors.As(err, &ce) || ce.Status != http.StatusBadRequest {
			t.Errorf("%s: want 400, got %v", c.name, err)
		}
	}
	if env.box.State() != StateBooting && env.box.State() != StateSpare {
		t.Fatalf("a failed validation must not change state: %s", env.box.State())
	}
}

// ControlTunnel: calls control with the claim token; errors control returns before the upgrade become the message; an empty binary message is a half-close.
func TestControlTunnel(t *testing.T) {
	up := websocket.Upgrader{}
	var gotAuth, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotQuery = r.Header.Get("Authorization"), r.URL.RawQuery
		if r.URL.Path != "/v1/internal/boxes/"+testBoxID+"/tunnel" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("port") == "1" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": `the connector "office" of this environment is offline`})
			return
		}
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		var got []byte
		for {
			_, msg, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if len(msg) == 0 {
				_ = ws.WriteMessage(websocket.BinaryMessage, append([]byte("echo:"), got...))
				_ = ws.WriteMessage(websocket.BinaryMessage, nil)
				continue
			}
			got = append(got, msg...)
		}
	}))
	defer srv.Close()
	dial := ControlTunnel(srv.URL, testBoxID, func() string { return "claim-token" })

	_, err := dial(context.Background(), "db.internal", 1)
	if err == nil || err.Error() != `HTTP 503: the connector "office" of this environment is offline` {
		t.Fatalf("the error must carry control's reason: %v", err)
	}
	c, err := dial(context.Background(), "db.internal", 5432)
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer claim-token" || gotQuery != "host=db.internal&port=5432" {
		t.Fatalf("auth=%q query=%q", gotAuth, gotQuery)
	}
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := c.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got := readAllWithin(t, c); got != "echo:hello" {
		t.Fatalf("after half-close, must read the reply and then EOF: %q", got)
	}
	c.Close()
}

// dialWS connects to the test WebSocket server and wraps it as a tunnel, with short test values for pingEvery and pongWait.
func dialWS(t *testing.T, srv *httptest.Server, pingEvery, pongWait time.Duration) *wsConn {
	t.Helper()
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return newWSConnTimed(ws, pingEvery, pongWait)
}

// The peer accepts the tunnel but stops responding (a failed ALB node in between, lost NAT state, and no RST): the side
// waiting on the peer receives nothing within pongWait, the read times out, and pipe closes both sides, so the program in
// the box learns at once that it broke; a write stuck halfway (peer not reading) can also be closed.
func TestTunnelClosesWhenPeerStopsAnswering(t *testing.T) {
	release := make(chan struct{})
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		<-release // neither read nor write: nobody answers pings or receives the data sent
	}))
	defer srv.Close()
	defer close(release)
	tunnel := dialWS(t, srv, 20*time.Millisecond, 300*time.Millisecond)

	app, local := net.Pipe()
	done := make(chan struct{})
	go func() {
		pipe(local, tunnel)
		close(done)
	}()
	go func() {
		chunk := make([]byte, 32<<10)
		for {
			if _, err := app.Write(chunk); err != nil {
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("when the peer does not respond, the tunnel must close itself after pongWait")
	}
	if _, err := app.Read(make([]byte, 1)); err == nil {
		t.Fatal("after the tunnel closes, the program in the box must see the disconnect")
	}
}

// When the peer responds (pongs), the tunnel stays open: even idling for several times pongWait does not close it, and
// time when this side is not reading (received data piling up) does not count as the peer not responding.
// A read deadline set by the caller still applies.
func TestTunnelStaysOpenWhilePeerAnswers(t *testing.T) {
	send := make(chan string)
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		go func() {
			for msg := range send {
				_ = ws.WriteMessage(websocket.BinaryMessage, []byte(msg))
			}
		}()
		for {
			if _, _, err := ws.ReadMessage(); err != nil { // pongs are only sent while reading
				return
			}
		}
	}))
	defer srv.Close()
	defer close(send)
	c := dialWS(t, srv, 20*time.Millisecond, 200*time.Millisecond)
	defer c.Close()
	read := func() (string, error) {
		buf := make([]byte, 16)
		n, err := c.Read(buf)
		return string(buf[:n]), err
	}

	go func() {
		time.Sleep(time.Second)
		send <- "late"
	}()
	if got, err := read(); err != nil || got != "late" {
		t.Fatalf("the peer keeps answering pong, so idling any length must not disconnect: %q %v", got, err)
	}

	send <- "queued"
	time.Sleep(time.Second)
	if got, err := read(); err != nil || got != "queued" {
		t.Fatalf("time when this side is not reading must not count as the peer not responding: %q %v", got, err)
	}

	_ = c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	start := time.Now()
	_, err := read()
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("must time out when the caller's deadline passes: %v", err)
	}
	if took := time.Since(start); took > 150*time.Millisecond {
		t.Fatalf("the caller's deadline is earlier than pongWait, so it must time out on that deadline: waited %s", took)
	}
}

// An environment private address inside a service's declared address range is a conflict and must be refused before claim (only on the same port).
func TestPrivateEndpointInsideServiceAddrRange(t *testing.T) {
	svcs := []ServiceSpec{{Name: "172.16.0.0/16", Port: 9090}}
	if err := ValidatePrivateEndpoints([]PrivateEndpoint{{"172.16.18.58", 9090}}, svcs); err == nil {
		t.Error("the same port inside the range must be refused")
	}
	if err := ValidatePrivateEndpoints([]PrivateEndpoint{{"172.16.18.58", 5432}}, svcs); err != nil {
		t.Errorf("a different port still goes through the connector: %v", err)
	}
}

// With only an address range declared and no private addresses, DNAT is still set and is cleared on release.
func TestClaimWithAddrRangeOnly(t *testing.T) {
	ops := &fakeNetOps{}
	dial := func(ctx context.Context, host string, port int) (net.Conn, error) { return nil, errors.New("not used") }
	env := newPrivateTestBox(t, ops, dial)
	req := claimRequest([]ServiceSpec{{Name: "web", Port: 3000}, {Name: "172.16.0.0/16", Port: 9090}}, "")
	if _, err := env.box.Claim(req); err != nil {
		t.Fatal(err)
	}
	want := []DNATRule{{Dest: "172.16.0.0/16", Port: 9090, ToIP: env.box.ident.PrivateIP, ToPort: 9090}}
	if len(ops.dnat) != 1 || !reflect.DeepEqual(ops.dnat[0], want) {
		t.Fatalf("DNAT: %+v", ops.dnat)
	}
	hosts := readHosts(t, env.hostsPath)
	if strings.Contains(hosts, "172.16.0.0") {
		t.Fatalf("address ranges do not go in hosts:\n%s", hosts)
	}
	env.box.Shutdown("test")
	if len(ops.dnat) != 2 || ops.dnat[1] != nil {
		t.Fatalf("release must clear DNAT: %+v", ops.dnat)
	}
}

// While frozen, the WebSocket to control under each private connection broke long ago; after thaw, programs in the box
// still hold the same socket, which accepts writes but never gets a reply. DropStale must close them so callers reconnect.
func TestDropStaleClosesTrackedConnections(t *testing.T) {
	p := NewPrivateNet(nil, filepath.Join(t.TempDir(), "private.log"))
	// track only accepts connections while not stopped.
	_, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	defer cancel()

	a1, b1 := net.Pipe()
	a2, b2 := net.Pipe()
	defer func() { _ = b1.Close(); _ = b2.Close() }()
	if !p.track(a1, a2) {
		t.Fatal("track should accept the connection")
	}
	if n := p.DropStale(time.Now().Add(-time.Minute)); n != 0 {
		t.Fatalf("connections opened after the freeze must be left alone, closed %d", n)
	}
	if n := p.DropStale(time.Now().Add(time.Second)); n != 2 {
		t.Fatalf("want 2 closed, closed %d", n)
	}
	if _, err := a1.Write([]byte("x")); err == nil {
		t.Fatal("a closed connection still accepts writes")
	}
	if n := p.DropStale(time.Now().Add(time.Second)); n != 2 {
		t.Fatalf("DropStale does not change the conns table, so the second call still returns 2, got %d", n)
	}
}

// A running box adds private addresses (gaining a link): new hosts get new addresses, tunnel entries listen on random
// ports, rules are reapplied as a whole, and DNS is updated; resending an existing host:port is a no-op; a name used by a
// service is refused; when the rules cannot be applied, the whole batch is released and the old ones stay.
func TestAddEndpointsAtRuntime(t *testing.T) {
	echo := startEchoServer(t)
	ops := &fakeNetOps{}
	var mu sync.Mutex
	var dialed []string
	dial := func(ctx context.Context, host string, port int) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, net.JoinHostPort(host, strconv.Itoa(port)))
		mu.Unlock()
		var d net.Dialer
		return d.DialContext(ctx, "tcp", echo)
	}
	env := newPrivateTestBox(t, ops, dial)
	if _, err := env.box.AddEndpoints([]PrivateEndpoint{{"api.link.internal", 80}}); !errors.Is(err, errNotClaimed) {
		t.Fatalf("before the claim: %v", err)
	}
	req := claimRequest([]ServiceSpec{{Name: "web", Port: 3000}}, "")
	req.Endpoints = []PrivateEndpoint{{"db.internal", 5432}}
	if _, err := env.box.Claim(req); err != nil {
		t.Fatal(err)
	}
	st, err := env.box.AddEndpoints([]PrivateEndpoint{{"api.link.internal", 80}, {"db.internal", 5432}})
	if err != nil {
		t.Fatal(err)
	}
	var link PrivateEndpointStatus
	for _, s := range st {
		if s.Host == "api.link.internal" {
			link = s
		}
	}
	if len(st) != 2 || link.LocalIP != "127.0.100.3" || link.LocalPort == 80 || link.LocalPort == 0 {
		t.Fatalf("statuses after add: %+v", st)
	}
	if hosts := readHosts(t, env.hostsPath); !strings.Contains(hosts, "127.0.100.3 api.link.internal\n") || !strings.Contains(hosts, "127.0.100.2 db.internal\n") {
		t.Fatalf("hosts after add:\n%s", hosts)
	}
	last := ops.lastDNAT()
	if len(last) != 2 || last[1] != (DNATRule{Dest: "127.0.100.3/32", Port: 80, ToIP: "127.0.100.3", ToPort: link.LocalPort}) {
		t.Fatalf("rules must be the whole set, old and new: %+v", last)
	}
	c, err := net.Dial("tcp", net.JoinHostPort(link.LocalIP, strconv.Itoa(link.LocalPort)))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Write([]byte("via link"))
	_ = c.(*net.TCPConn).CloseWrite()
	if got := readAllWithin(t, c); got != "via link" {
		t.Fatalf("tunnel through the added endpoint: %q", got)
	}
	c.Close()
	mu.Lock()
	if len(dialed) != 1 || dialed[0] != "api.link.internal:80" {
		t.Fatalf("the tunnel must carry the link's own host:port: %v", dialed)
	}
	mu.Unlock()
	if _, err := env.box.AddEndpoints([]PrivateEndpoint{{"api.link.internal", 80}}); err != nil || len(ops.dnat) != 2 {
		t.Fatalf("re-adding the same host:port is a no-op: %v, applied %d times", err, len(ops.dnat))
	}
	if _, err := env.box.AddEndpoints([]PrivateEndpoint{{"web", 80}}); err == nil || !strings.Contains(err.Error(), "both a service") {
		t.Fatalf("a name already used by a service must be refused: %v", err)
	}
	// Rules cannot be applied: the new entries and addresses are released, the old ones stay
	ops.failDNAT = errors.New("iptables-restore: exit status 1")
	if _, err := env.box.AddEndpoints([]PrivateEndpoint{{"other.link.internal", 8080}}); !errors.Is(err, ErrApplyRoutes) {
		t.Fatalf("want ErrApplyRoutes, got %v", err)
	}
	ops.failDNAT = nil
	if n := len(env.box.private.Endpoints()); n != 2 || !contains(ops.del, "127.0.100.4") {
		t.Fatalf("a failed add must leave the old endpoints and release its address: %d endpoints, del=%v", n, ops.del)
	}
	if strings.Contains(readHosts(t, env.hostsPath), "other.link.internal") {
		t.Fatal("a failed add must not reach DNS")
	}
	env.box.Shutdown("test")
}

// take-over: a link (private address) is replaced by a service in the box, and the name keeps its original address;
// connections open through it are closed; DNS keeps only the service's entry; the address is not returned to the router.
// A name that is not a private address behaves like AddService; a name that still goes out on another port is refused.
func TestTakeOverALinkKeepsItsAddress(t *testing.T) {
	echo := startEchoServer(t)
	ops := &fakeNetOps{}
	dial := func(ctx context.Context, host string, port int) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", echo)
	}
	env := newPrivateTestBox(t, ops, dial)
	req := claimRequest([]ServiceSpec{{Name: "web", Port: 3000}}, "")
	req.Endpoints = []PrivateEndpoint{{"billing.acme.internal", 8080}, {"db.internal", 5432}, {"db.internal", 6432}}
	if _, err := env.box.Claim(req); err != nil {
		t.Fatal(err)
	}
	var link PrivateEndpointStatus
	for _, s := range env.box.private.Status() {
		if s.Host == "billing.acme.internal" {
			link = s
		}
	}
	c, err := net.Dial("tcp", net.JoinHostPort(link.LocalIP, strconv.Itoa(link.LocalPort)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	buf := make([]byte, 5)
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("through the link before the take-over: %q %v", buf, err)
	}

	table, err := env.box.TakeOver(ServiceSpec{Name: "billing.acme.internal", Port: 8080, TargetPort: 20000})
	if err != nil {
		t.Fatal(err)
	}
	var svc WiredService
	for _, s := range table.Services {
		if s.Name == "billing.acme.internal" {
			svc = s
		}
	}
	if svc.Address != link.LocalIP || svc.TargetPort != 20000 || svc.Mode != ModeBox {
		t.Fatalf("the service keeps the link's address %s: %+v", link.LocalIP, svc)
	}
	for _, s := range env.box.private.Status() {
		if s.Host == "billing.acme.internal" {
			t.Fatalf("still a private endpoint: %+v", s)
		}
	}
	if hosts := readHosts(t, env.hostsPath); strings.Count(hosts, "billing.acme.internal") != 1 || !strings.Contains(hosts, link.LocalIP+" billing.acme.internal\n") {
		t.Fatalf("DNS must name the address once:\n%s", hosts)
	}
	var toService bool
	for _, r := range ops.lastDNAT() {
		if r.ToIP == link.LocalIP && r.ToPort == link.LocalPort {
			t.Fatalf("the tunnel rule is left: %+v", ops.lastDNAT())
		}
		toService = toService || r == (DNATRule{Dest: link.LocalIP + "/32", Port: 8080, ToIP: link.LocalIP, ToPort: 20000})
	}
	if !toService {
		t.Fatalf("no rule to the service's targetPort: %+v", ops.lastDNAT())
	}
	if contains(ops.del, link.LocalIP) {
		t.Fatal("the address must stay bound for the service")
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var ne net.Error
	if _, err := c.Read(buf); err == nil || (errors.As(err, &ne) && ne.Timeout()) {
		t.Fatalf("the connection through the link must be closed: %v", err)
	}

	// Not a private address: same as AddService
	if table, err := env.box.TakeOver(ServiceSpec{Name: "new.internal", Port: 9000}); err != nil || len(table.Services) != 3 {
		t.Fatalf("a new name: %v %+v", err, table)
	}
	// The name goes out on another port: refused and left as is
	if _, err := env.box.TakeOver(ServiceSpec{Name: "db.internal", Port: 7000}); err == nil || !strings.Contains(err.Error(), "[5432 6432]") {
		t.Fatalf("a name that goes out on other ports: %v", err)
	}
	if _, err := env.box.TakeOver(ServiceSpec{Name: "db.internal", Port: 5432, TargetPort: 15432}); err == nil || !strings.Contains(err.Error(), "[6432]") {
		t.Fatalf("a name with another private port: %v", err)
	}
	if n := len(env.box.private.Has("db.internal")); n != 2 {
		t.Fatalf("a refused take-over must leave the endpoints: %d", n)
	}
	env.box.Shutdown("test")
}

// Several failures to the same address: one entry, count accumulated, latest reason kept, ordered by first failure; failures before since do not count.
func TestPrivateFailuresSinceGroupsByTarget(t *testing.T) {
	p := NewPrivateNet(nil, "")
	p.noteFailure("old.internal:80", "before the command")
	since := time.Now()
	p.noteFailure("chatbot-dev.corp.internal:8000", "the connector could not reach chatbot-dev.corp.internal:8000: lookup chatbot-dev.corp.internal: no such host")
	p.noteFailure("db.internal:5432", `HTTP 503: the connector "office" of this environment is offline`)
	p.noteFailure("chatbot-dev.corp.internal:8000", "the connector could not reach chatbot-dev.corp.internal:8000: connection refused")
	got := p.FailuresSince(since)
	want := []PrivateFailure{
		{Target: "chatbot-dev.corp.internal:8000", Error: "the connector could not reach chatbot-dev.corp.internal:8000: connection refused", Count: 2},
		{Target: "db.internal:5432", Error: `HTTP 503: the connector "office" of this environment is offline`, Count: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	for i := 0; i < maxRecentFailures+10; i++ {
		p.noteFailure("flood.internal:1", "x")
	}
	if n := len(p.recent); n != maxRecentFailures {
		t.Fatalf("keeps at most %d entries, kept %d", maxRecentFailures, n)
	}
}
