package box

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testBootToken = "boot-token-0123456789abcdef"
	testBoxToken  = "box-token-0123456789abcdef"
	testBoxID     = "b1abc"
)

type fakeIMDS struct {
	mu   sync.Mutex
	data map[string]string
}

func (f *fakeIMDS) Get(_ context.Context, path string) (string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.data[path]; ok {
		return v, http.StatusOK, nil
	}
	return "", http.StatusNotFound, nil
}

func (f *fakeIMDS) set(path, v string) {
	f.mu.Lock()
	f.data[path] = v
	f.mu.Unlock()
}

func newFakeIMDS(controlURL string) *fakeIMDS {
	ud, _ := json.Marshal(BootConfig{ControlURL: controlURL, BoxID: testBoxID, BootToken: testBootToken})
	return &fakeIMDS{data: map[string]string{
		"user-data":                             string(ud),
		"meta-data/instance-id":                 "i-0123456789abcdef0",
		"meta-data/local-ipv4":                  "10.0.1.23",
		"meta-data/public-ipv4":                 "54.1.2.3",
		"meta-data/placement/availability-zone": "ap-northeast-1a",
		"meta-data/instance-type":               "r8id.large",
	}}
}

// fakeControl records the reports and heartbeats the box sends.
type fakeControl struct {
	srv        *httptest.Server
	mu         sync.Mutex
	reports    []ReportBody
	heartbeats []Health
	auths      []string
	failFirst  int32
}

func newFakeControl(t *testing.T) *fakeControl {
	fc := &fakeControl{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/internal/boxes/{id}/report", func(w http.ResponseWriter, r *http.Request) {
		if atomic.LoadInt32(&fc.failFirst) > 0 {
			atomic.AddInt32(&fc.failFirst, -1)
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		var body ReportBody
		_ = json.NewDecoder(r.Body).Decode(&body)
		fc.mu.Lock()
		fc.reports = append(fc.reports, body)
		fc.auths = append(fc.auths, r.Header.Get("Authorization"))
		fc.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /v1/internal/boxes/{id}/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		var body Health
		_ = json.NewDecoder(r.Body).Decode(&body)
		fc.mu.Lock()
		fc.heartbeats = append(fc.heartbeats, body)
		fc.auths = append(fc.auths, r.Header.Get("Authorization"))
		fc.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	fc.srv = httptest.NewServer(mux)
	t.Cleanup(fc.srv.Close)
	return fc
}

type testEnv struct {
	box       *Box
	ops       *fakeNetOps
	control   *fakeControl
	imds      *fakeIMDS
	hostsPath string
	reloads   int32
	logins    []RegistryLogin
	loginErr  error
	now       time.Time
	nowMu     sync.Mutex
}

func (e *testEnv) advance(d time.Duration) {
	e.nowMu.Lock()
	e.now = e.now.Add(d)
	e.nowMu.Unlock()
}

func newTestBox(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	env := &testEnv{hostsPath: filepath.Join(dir, "etc", "hosts"), now: time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)}
	env.control = newFakeControl(t)
	env.imds = newFakeIMDS(env.control.srv.URL)
	cfg := Config{WorkDir: filepath.Join(dir, "work"), HostsPath: env.hostsPath, APIPort: 0, ScenePort: 0, Version: "test", Display: false}
	env.ops = &fakeNetOps{}
	deps := Deps{
		IMDS:      env.imds,
		NetOps:    env.ops,
		DNSReload: func() error { atomic.AddInt32(&env.reloads, 1); return nil },
		DockerLogin: func(server, user, pass string) error {
			env.logins = append(env.logins, RegistryLogin{Server: server, Username: user, Password: pass})
			return env.loginErr
		},
		Now: func() time.Time { env.nowMu.Lock(); defer env.nowMu.Unlock(); return env.now },
	}
	b, err := New(context.Background(), cfg, deps)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	b.router = testRouter(env.ops)
	env.box = b
	return env
}

// testRouter uses 127.0.100.x as name addresses and 127.0.100.254 as the forwarder: on Linux all of 127/8 is on lo,
// so nothing needs binding (NetOps is fake) and no root is needed; they can be listened on and dialed.
func testRouter(ops NetOps) *Router {
	return newRouter(ops, "127.0.100.1", "127.0.100.250", "127.0.100.254")
}

func testTakeoverKey() ([]byte, string) {
	key := []byte("0123456789abcdef0123456789abcdef")
	return key, base64.StdEncoding.EncodeToString(key)
}

func claimRequest(services []ServiceSpec, external string) ClaimRequest {
	_, keyB64 := testTakeoverKey()
	return ClaimRequest{
		BoxID: testBoxID, BoxToken: testBoxToken, TakeoverKey: keyB64, TenantID: "t1",
		SceneHost: testBoxID + ".box.example.com", Services: services, ExternalBaseURL: external,
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

// serveOnPort starts an HTTP server on the given port, standing in for a container the tenant starts in the box (docker publishes ports on 0.0.0.0).
func serveOnPort(t *testing.T, port int, h http.Handler) *httptest.Server {
	t.Helper()
	ln, err := net.Listen("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		t.Fatalf("listen %d: %v", port, err)
	}
	s := httptest.NewUnstartedServer(h)
	s.Listener = ln
	s.Start()
	t.Cleanup(s.Close)
	return s
}

func echoHandler(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"upstream": name, "path": r.URL.Path, "query": r.URL.RawQuery, "host": r.Host,
			"proto": r.Header.Get("X-Forwarded-Proto"), "fhost": r.Header.Get("X-Forwarded-Host"), "ffor": r.Header.Get("X-Forwarded-For"),
		})
	})
}

func readHosts(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read hosts: %v", err)
	}
	return string(b)
}

func decodeBody(t *testing.T, resp *http.Response, v any) {
	t.Helper()
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatalf("decode: %v", err)
	}
}
