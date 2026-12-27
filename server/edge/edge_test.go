package edge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// fakeResolver returns the target by box id and counts lookups (to check caching).
type fakeResolver struct {
	mu      sync.Mutex
	targets map[string]boxes.EdgeTarget
	calls   int
}

func (r *fakeResolver) EdgeTarget(_ context.Context, id string) (boxes.EdgeTarget, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	t, ok := r.targets[id]
	if !ok {
		return boxes.EdgeTarget{}, boxes.ErrNotFound
	}
	return t, nil
}

func (r *fakeResolver) lookups() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// testLog collects edge's log lines (the handler runs in another goroutine).
type testLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *testLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *testLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return fmt.Sprintf("%q", l.lines)
}

// clock is the time the test sets; the handler reads it from another goroutine.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func TestSceneFromHost(t *testing.T) {
	type want struct{ id, key string }
	const domain = "box.example.com"
	cases := map[string]*want{
		// Current URL <id>-<key>
		"abc123abc123-k3y9x2m8p1.box.example.com":                {"abc123abc123", "k3y9x2m8p1"},
		"ABC123abc123-K3Y9X2M8P1.box.example.com:443":            {"abc123abc123", "k3y9x2m8p1"},
		"abc123abc123-k3y9x2m8p1.box.example.com.":               {"abc123abc123", "k3y9x2m8p1"},
		"abc123-12345678.box.example.com":                        {"abc123", "12345678"},
		"abc123abc123-" + strings.Repeat("k", 32) + "." + domain: {"abc123abc123", strings.Repeat("k", 32)},
		// Other web services in the box <id>-<key>-<port>: id and key are taken; the box handles the port via Host
		"abc123abc123-k3y9x2m8p1-5173.box.example.com":      {"abc123abc123", "k3y9x2m8p1"},
		"abc123abc123-k3y9x2m8p1-1.box.example.com":         {"abc123abc123", "k3y9x2m8p1"},
		"ABC123abc123-K3Y9X2M8P1-65535.box.example.com:443": {"abc123abc123", "k3y9x2m8p1"},
		// Legacy URL <id>
		"abc123abc123.box.example.com":     {"abc123abc123", ""},
		"ABC123abc123.box.example.com:443": {"abc123abc123", ""},
		"abc123abc123.box.example.com.":    {"abc123abc123", ""},
		// Invalid
		"box.example.com":                                        nil,
		"x.abc123.box.example.com":                               nil,
		"abc.box.example.com":                                    nil,
		"abc123abc123.box.parallelsandbox.com":                   nil,
		"abc123abc123.box.example.com.evil":                      nil,
		"abc123abc123-k3y9x2m.box.example.com":                   nil, // key too short
		"abc123abc123-" + strings.Repeat("k", 33) + "." + domain: nil, // key too long
		"abc12-k3y9x2m8p1.box.example.com":                       nil, // id too short
		"abc123abc123-.box.example.com":                          nil,
		"-k3y9x2m8p1.box.example.com":                            nil,
		"abc123abc123-k3y9x2m8p1-x.box.example.com":              nil,
		"abc123abc123--k3y9x2m8p1.box.example.com":               nil,
		"abc123abc123-k3y9_x2m8p1.box.example.com":               nil,
		"abc123abc123.k3y9x2m8p1.box.example.com":                nil,
		"abc123abc123-k3y9x2m8p1.box.example.com.evil":           nil,
		"abc123abc123-5173.box.example.com":                      nil, // the port always follows a key
		"abc123abc123-k3y9x2m8p1-0.box.example.com":              nil,
		"abc123abc123-k3y9x2m8p1-05173.box.example.com":          nil, // leading zero: a service can't have two URLs
		"abc123abc123-k3y9x2m8p1-65536.box.example.com":          nil,
		"abc123abc123-k3y9x2m8p1-99999.box.example.com":          nil,
		"abc123abc123-k3y9x2m8p1-123456.box.example.com":         nil,
		"abc123abc123-k3y9x2m8p1-5173-1.box.example.com":         nil,
		"abc123abc123-k3y9x2m8p1-5173.box.example.com.evil":      nil,
		"": nil,
	}
	for host, w := range cases {
		id, key, ok := SceneFromHost(host, domain)
		if w == nil {
			if ok || id != "" || key != "" {
				t.Errorf("%q: want rejected, got %q %q %v", host, id, key, ok)
			}
			continue
		}
		if !ok || id != w.id || key != w.key {
			t.Errorf("%q: got %q %q %v want %q %q", host, id, key, ok, w.id, w.key)
		}
	}
}

// upstream is a fake box: it echoes Host and more, and deliberately sends its own Referrer-Policy and X-Robots-Tag to check
// that edge overrides them.
func upstream(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
			c, err := upgrader.Upgrade(w, r, http.Header{"Referrer-Policy": {"unsafe-url"}})
			if err != nil {
				return
			}
			defer c.Close()
			for {
				kind, msg, err := c.ReadMessage()
				if err != nil {
					return
				}
				_ = c.WriteMessage(kind, append([]byte("echo:"), msg...))
			}
		}
		w.Header().Set("Referrer-Policy", "unsafe-url")
		w.Header().Set("X-Robots-Tag", "all")
		_ = json.NewEncoder(w).Encode(map[string]string{"host": r.Host, "proto": r.Header.Get("X-Forwarded-Proto"), "for": r.Header.Get("X-Forwarded-For"), "path": r.URL.Path})
	}))
	u, _ := url.Parse(srv.URL)
	return srv, u.Host
}

type response struct {
	code   int
	header http.Header
	body   string
}

func (r response) json() map[string]string {
	var m map[string]string
	_ = json.Unmarshal([]byte(r.body), &m)
	return m
}

func get(t *testing.T, edgeURL, host, path string) response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, edgeURL+path, nil)
	req.Host = host
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	resp.Header.Del("Date")
	return response{code: resp.StatusCode, header: resp.Header, body: string(body)}
}

func assertSceneHeaders(t *testing.T, what string, h http.Header) {
	t.Helper()
	if got := h.Values("Referrer-Policy"); len(got) != 1 || got[0] != "same-origin" {
		t.Errorf("%s: Referrer-Policy %v", what, got)
	}
	if got := h.Values("X-Robots-Tag"); len(got) != 1 || got[0] != "noindex, nofollow" {
		t.Errorf("%s: X-Robots-Tag %v", what, got)
	}
}

const (
	keyedID   = "keyedbox0001"
	sceneKey  = "k3y9x2m8p1"
	oldID     = "oldbox000001"
	claimedID = "claimedbox01"
)

func sceneTargets(ip string) map[string]boxes.EdgeTarget {
	return map[string]boxes.EdgeTarget{
		keyedID:   {BoxID: keyedID, Status: boxes.StatusReady, PrivateIP: ip, SceneKey: sceneKey},
		oldID:     {BoxID: oldID, Status: boxes.StatusReady, PrivateIP: ip},
		claimedID: {BoxID: claimedID, Status: boxes.StatusClaimed, PrivateIP: ip, SceneKey: sceneKey},
	}
}

func TestServeHTTPSceneKeyRules(t *testing.T) {
	up, hostPort := upstream(t)
	defer up.Close()
	ip, port, _ := strings.Cut(hostPort, ":")
	for _, legacyHosts := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacyHosts=%v", legacyHosts), func(t *testing.T) {
			e := New(&fakeResolver{targets: sceneTargets(ip)}, "box.test", atoiOr(port), legacyHosts)
			logged := &testLog{}
			e.logf = logged.logf
			srv := httptest.NewServer(e)
			defer srv.Close()

			// Missing box: the baseline 404; every wrong-key case must match it exactly (status, body, headers)
			unknown := get(t, srv.URL, "nosuchbox001.box.test", "/")
			if unknown.code != 404 || unknown.json()["error"] != "no such box" {
				t.Fatalf("unknown box: %+v", unknown)
			}
			assertSceneHeaders(t, "unknown box", unknown.header)
			same := func(what string, r response) {
				t.Helper()
				if r.code != unknown.code || r.body != unknown.body || fmt.Sprint(r.header) != fmt.Sprint(unknown.header) {
					t.Errorf("%s: must look exactly like an unknown box\n got  %d %v %q\n want %d %v %q", what, r.code, r.header, r.body, unknown.code, unknown.header, unknown.body)
				}
			}
			same("unknown box with a key", get(t, srv.URL, "nosuchbox001-"+sceneKey+".box.test", "/"))

			// Box with a key, right key: forwarded, Host passed through, the box's own Referrer-Policy and X-Robots-Tag overridden
			ok := get(t, srv.URL, keyedID+"-"+sceneKey+".box.test", "/app/index.html")
			if b := ok.json(); ok.code != 200 || b["host"] != keyedID+"-"+sceneKey+".box.test" || b["proto"] != "https" || b["path"] != "/app/index.html" || b["for"] == "" {
				t.Fatalf("proxy: %+v", ok)
			}
			assertSceneHeaders(t, "proxied", ok.header)

			// Wrong key: same as a missing box
			same("wrong key", get(t, srv.URL, keyedID+"-zzzzzzzzzz.box.test", "/"))
			same("key of another length", get(t, srv.URL, keyedID+"-"+sceneKey+"x.box.test", "/"))
			same("key prefix", get(t, srv.URL, keyedID+"-"+sceneKey[:8]+".box.test", "/"))

			// Box with a key via the legacy URL: forwarded only with the switch on; otherwise same as a missing box
			legacy := get(t, srv.URL, keyedID+".box.test", "/")
			if legacyHosts {
				if legacy.code != 200 || legacy.json()["host"] != keyedID+".box.test" {
					t.Fatalf("legacy host with the switch on: %+v", legacy)
				}
				assertSceneHeaders(t, "legacy proxied", legacy.header)
			} else {
				same("legacy host with the switch off", legacy)
			}

			// URL of another web service in the box <id>-<key>-<port>: the key must still match; Host is passed through (the box finds the service by port)
			svc := get(t, srv.URL, keyedID+"-"+sceneKey+"-5173.box.test", "/api/cart")
			if b := svc.json(); svc.code != 200 || b["host"] != keyedID+"-"+sceneKey+"-5173.box.test" || b["path"] != "/api/cart" {
				t.Fatalf("service host: %+v", svc)
			}
			assertSceneHeaders(t, "service proxied", svc.header)
			same("service host, wrong key", get(t, srv.URL, keyedID+"-zzzzzzzzzz-5173.box.test", "/"))
			same("service host of an unknown box", get(t, srv.URL, "nosuchbox001-"+sceneKey+"-5173.box.test", "/"))
			if r := get(t, srv.URL, keyedID+"-5173.box.test", "/"); r.code != 404 || r.json()["error"] != "unknown host" {
				t.Fatalf("port without a key: %+v", r)
			}

			// Box without a key (opened before scene keys existed): only the legacy URL works
			if r := get(t, srv.URL, oldID+".box.test", "/"); r.code != 200 || r.json()["host"] != oldID+".box.test" {
				t.Fatalf("keyless box, legacy host: %+v", r)
			}
			same("keyless box with a key in the host", get(t, srv.URL, oldID+"-"+sceneKey+".box.test", "/"))
			same("keyless box with a service host", get(t, srv.URL, oldID+"-"+sceneKey+"-5173.box.test", "/"))

			// Not ready yet: right key gets 503, wrong key still 404
			notReady := get(t, srv.URL, claimedID+"-"+sceneKey+".box.test", "/")
			if notReady.code != 503 || notReady.json()["status"] != boxes.StatusClaimed {
				t.Fatalf("not ready box: %+v", notReady)
			}
			assertSceneHeaders(t, "503", notReady.header)
			same("not ready box, wrong key", get(t, srv.URL, claimedID+"-zzzzzzzzzz.box.test", "/"))

			if r := get(t, srv.URL, "other.example.com", "/"); r.code != 404 || r.json()["error"] != "unknown host" {
				t.Fatalf("foreign host: %+v", r)
			}
			if r := get(t, srv.URL, "10.0.0.5", "/healthz"); r.code != 200 || r.json()["error"] != "" {
				t.Fatalf("healthz without box host: %+v", r)
			}

			wantLog := []string(nil)
			if legacyHosts {
				wantLog = []string{"[edge] legacy scene host box=" + keyedID}
			}
			if got, want := logged.String(), fmt.Sprintf("%q", wantLog); got != want {
				t.Fatalf("legacy log lines: %s want %s", got, want)
			}
		})
	}
}

// Legacy URL use is logged at most once an hour per box, again after an hour; each box is logged separately.
func TestLegacyHostLoggedOncePerBoxPerHour(t *testing.T) {
	up, hostPort := upstream(t)
	defer up.Close()
	ip, port, _ := strings.Cut(hostPort, ":")
	targets := sceneTargets(ip)
	targets["keyedbox0002"] = boxes.EdgeTarget{BoxID: "keyedbox0002", Status: boxes.StatusReady, PrivateIP: ip, SceneKey: "abcdefgh12"}
	e := New(&fakeResolver{targets: targets}, "box.test", atoiOr(port), true)
	clk := &clock{t: time.Unix(1_700_000_000, 0)}
	e.now = clk.now
	logged := &testLog{}
	e.logf = logged.logf
	srv := httptest.NewServer(e)
	defer srv.Close()

	for range 3 {
		if r := get(t, srv.URL, keyedID+".box.test", "/"); r.code != 200 {
			t.Fatalf("legacy host: %+v", r)
		}
	}
	get(t, srv.URL, "keyedbox0002.box.test", "/")
	get(t, srv.URL, keyedID+"-"+sceneKey+".box.test", "/") // the current URL isn't logged
	get(t, srv.URL, oldID+".box.test", "/")                // a box without a key only has the legacy URL; not counted
	clk.add(59 * time.Minute)
	get(t, srv.URL, keyedID+".box.test", "/")
	clk.add(time.Minute)
	get(t, srv.URL, keyedID+".box.test", "/")
	want := []string{"[edge] legacy scene host box=" + keyedID, "[edge] legacy scene host box=keyedbox0002", "[edge] legacy scene host box=" + keyedID}
	if got := logged.String(); got != fmt.Sprintf("%q", want) {
		t.Fatalf("log lines:\n got  %s\n want %q", got, want)
	}
}

// The current and legacy domains point at the same services: box URLs under an alias suffix work like the main suffix (same
// box, same key), with Host passed through; a wrong key or another domain still gets 404, and healthz lists the suffixes.
func TestAliasDomainServesTheSameBoxes(t *testing.T) {
	up, hostPort := upstream(t)
	defer up.Close()
	ip, port, _ := strings.Cut(hostPort, ":")
	e := New(&fakeResolver{targets: sceneTargets(ip)}, "box.test", atoiOr(port), false, "BOX.alias.test", "box.test", "")
	srv := httptest.NewServer(e)
	defer srv.Close()
	for _, host := range []string{keyedID + "-" + sceneKey + ".box.test", keyedID + "-" + sceneKey + ".box.alias.test", keyedID + "-" + sceneKey + "-5173.box.alias.test"} {
		if r := get(t, srv.URL, host, "/"); r.code != 200 || r.json()["host"] != host {
			t.Fatalf("%s: %+v", host, r)
		}
	}
	if r := get(t, srv.URL, keyedID+"-zzzzzzzzzz.box.alias.test", "/"); r.code != 404 || r.json()["error"] != "no such box" {
		t.Fatalf("wrong key on the alias: %+v", r)
	}
	if r := get(t, srv.URL, keyedID+"-"+sceneKey+".box.other.test", "/"); r.code != 404 || r.json()["error"] != "unknown host" {
		t.Fatalf("foreign suffix: %+v", r)
	}
	var h map[string]any
	if err := json.Unmarshal([]byte(get(t, srv.URL, "10.0.0.5", "/healthz").body), &h); err != nil || h["domain"] != "box.test" || fmt.Sprint(h["domains"]) != "[box.test box.alias.test]" {
		t.Fatalf("healthz: %+v %v", h, err)
	}
}

// The cache is per box id: a wrong-key request neither overwrites the cache nor causes an extra lookup for the right key;
// it is only looked up again after the TTL.
func TestCacheIsPerBoxAndKeyIsComparedAfterLookup(t *testing.T) {
	up, hostPort := upstream(t)
	defer up.Close()
	ip, port, _ := strings.Cut(hostPort, ":")
	res := &fakeResolver{targets: sceneTargets(ip)}
	e := New(res, "box.test", atoiOr(port), false)
	clk := &clock{t: time.Unix(1_700_000_000, 0)}
	e.now = clk.now
	srv := httptest.NewServer(e)
	defer srv.Close()

	if r := get(t, srv.URL, keyedID+"-zzzzzzzzzz.box.test", "/"); r.code != 404 {
		t.Fatalf("wrong key: %+v", r)
	}
	if r := get(t, srv.URL, keyedID+"-"+sceneKey+".box.test", "/"); r.code != 200 {
		t.Fatalf("right key after a wrong one: %+v", r)
	}
	if r := get(t, srv.URL, keyedID+".box.test", "/"); r.code != 404 {
		t.Fatalf("legacy host with the switch off: %+v", r)
	}
	if n := res.lookups(); n != 1 {
		t.Fatalf("one lookup per box within the TTL, got %d", n)
	}
	clk.add(3*time.Second + time.Millisecond)
	if r := get(t, srv.URL, keyedID+"-"+sceneKey+".box.test", "/"); r.code != 200 || res.lookups() != 2 {
		t.Fatalf("after the TTL: %d, lookups %d", r.code, res.lookups())
	}
	// Missing boxes are cached too: one lookup per id whatever key is sent
	get(t, srv.URL, "nosuchbox001-"+sceneKey+".box.test", "/")
	get(t, srv.URL, "nosuchbox001-zzzzzzzzzz.box.test", "/")
	get(t, srv.URL, "nosuchbox001.box.test", "/")
	if n := res.lookups(); n != 3 {
		t.Fatalf("unknown box is cached too, lookups %d", n)
	}
}

func TestServeHTTPProxiesWebSocket(t *testing.T) {
	up, hostPort := upstream(t)
	defer up.Close()
	ip, port, _ := strings.Cut(hostPort, ":")
	targets := sceneTargets(ip)
	targets[keyedID] = boxes.EdgeTarget{BoxID: keyedID, Status: boxes.StatusTakeover, PrivateIP: ip, SceneKey: sceneKey}
	e := New(&fakeResolver{targets: targets}, "box.test", atoiOr(port), false)
	edgeSrv := httptest.NewServer(e)
	defer edgeSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(edgeSrv.URL, "http") + "/ws"
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Host": []string{keyedID + "-" + sceneKey + ".box.test"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	assertSceneHeaders(t, "websocket handshake", resp.Header)
	if err := conn.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	_, msg, err := conn.ReadMessage()
	if err != nil || string(msg) != "echo:ping" {
		t.Fatalf("websocket through edge: %q %v", msg, err)
	}
	// A WebSocket upgrade with a wrong key isn't forwarded to the box
	if _, resp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Host": []string{keyedID + "-zzzzzzzzzz.box.test"}}); err == nil || resp == nil || resp.StatusCode != 404 {
		t.Fatalf("websocket with a wrong key must be 404: %v %v", resp, err)
	}
}

// One connection pool to boxes is shared by the whole edge: connections to a box don't grow with the number of requests (a
// Transport per request leaves an extra connection behind for every request and can exhaust edge's memory). When one
// connection carries URLs for different ports of the same box, Host must be passed through per request (boxd uses it to pick
// the service).
func TestProxySharesConnectionsToTheBox(t *testing.T) {
	var opened, closed atomic.Int64
	box := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"host": r.Host})
	}))
	box.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			opened.Add(1)
		case http.StateClosed, http.StateHijacked:
			closed.Add(1)
		}
	}
	box.Start()
	defer box.Close()
	u, _ := url.Parse(box.URL)
	ip, port, _ := strings.Cut(u.Host, ":")
	e := New(&fakeResolver{targets: sceneTargets(ip)}, "box.test", atoiOr(port), false)
	srv := httptest.NewServer(e)
	defer srv.Close()

	hosts := []string{keyedID + "-" + sceneKey + ".box.test", keyedID + "-" + sceneKey + "-8080.box.test"}
	for i := 0; i < 200; i++ {
		host := hosts[i%len(hosts)]
		if r := get(t, srv.URL, host, "/"); r.code != 200 || r.json()["host"] != host {
			t.Fatalf("request %d for %s: %+v", i, host, r)
		}
	}
	if n := opened.Load(); n != 1 {
		t.Errorf("200 requests one after another opened %d connections to the box, want 1", n)
	}

	// More concurrent requests than the limit: extra connections may open, but no more than the limit stay idle afterwards
	var wg sync.WaitGroup
	for worker := 0; worker < sceneIdlePerBox*2; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				req, _ := http.NewRequest(http.MethodGet, srv.URL+"/", nil)
				req.Host = hosts[i%len(hosts)]
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Errorf("status %d", resp.StatusCode)
				}
			}
		}()
	}
	wg.Wait()
	deadline := time.Now().Add(3 * time.Second)
	for opened.Load()-closed.Load() > sceneIdlePerBox && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if open := opened.Load() - closed.Load(); open > sceneIdlePerBox {
		t.Errorf("%d connections stay open to the box after the burst, want at most %d", open, sceneIdlePerBox)
	}
}

func atoiOr(s string) int {
	n := 0
	for _, c := range s {
		n = n*10 + int(c-'0')
	}
	return n
}

type mutableResolver struct {
	mu     sync.Mutex
	target boxes.EdgeTarget
}

func (r *mutableResolver) EdgeTarget(context.Context, string) (boxes.EdgeTarget, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.target, nil
}

// Each edge task has its own lookup cache: after a box stops, every task stops forwarding within the cache TTL (3 seconds)
// however many are running; edge only reads the boxes table and writes nothing, so tasks have no state to coordinate.
func TestEachEdgeTaskCacheExpiresOnItsOwn(t *testing.T) {
	res := &mutableResolver{target: boxes.EdgeTarget{BoxID: "stopbox00001", Status: boxes.StatusReady, PrivateIP: "10.0.0.7", SceneKey: sceneKey}}
	now := time.Unix(1_700_000_000, 0)
	edges := []*Edge{New(res, "box.test", 80, false), New(res, "box.test", 80, false)}
	for _, e := range edges {
		e.now = func() time.Time { return now }
	}
	status := func(e *Edge) string {
		t.Helper()
		target, err := e.lookup(context.Background(), "stopbox00001")
		if err != nil {
			t.Fatal(err)
		}
		return target.Status
	}
	for _, e := range edges {
		if s := status(e); s != boxes.StatusReady {
			t.Fatalf("first lookup should be ready: %s", s)
		}
	}
	res.mu.Lock()
	res.target.Status = boxes.StatusTerminated
	res.mu.Unlock()
	now = now.Add(2 * time.Second)
	for _, e := range edges {
		if s := status(e); s != boxes.StatusReady {
			t.Fatalf("within the TTL it should still be the cached ready: %s", s)
		}
	}
	now = now.Add(time.Second + time.Millisecond)
	for i, e := range edges {
		if s := status(e); s != boxes.StatusTerminated {
			t.Fatalf("task %d should see the box stopped after the TTL: %s", i+1, s)
		}
	}
}

// edge must recognize service URLs built by control (boxes.ServiceHost) and take id and key, or services[].url would open
// as unknown host.
func TestServiceHostsFromControlPassTheEdge(t *testing.T) {
	for range 300 {
		id, key := boxes.NewBoxID(), boxes.NewSceneKey()
		for _, port := range []int{1, 80, 5173, 18080, 65535} {
			host := boxes.ServiceHost(id, key, port, "box.test")
			gotID, gotKey, ok := SceneFromHost(host, "box.test")
			if !ok || gotID != id || gotKey != key {
				t.Fatalf("%s: got %q %q %v", host, gotID, gotKey, ok)
			}
		}
	}
}
