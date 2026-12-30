package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/box"
)

// freeze_called_off_real_test.go: how long someone waits who opens a box while its folders are being saved, with everything on that path real but the machine itself (a freeze that is called off
// never reaches the host): control, Postgres, boxd, the scripts in /persist, a web server with a file open there. Runs with PERSIST_SCRIPT_TEST=1 as root, like persist_script_test.go.
// PERSIST_SAVE_MB is the size of the folder (it does not compress) and PERSIST_SAVE_MBPS how fast storage takes it.

// slowStorage takes uploads at a given speed.
type slowStorage struct {
	*fakeArtifacts
	srv      *httptest.Server
	taking   atomic.Int64 // bytes of the current upload
	complete atomic.Int32
}

func newSlowStorage(t *testing.T, mbps int) *slowStorage {
	s := &slowStorage{fakeArtifacts: &fakeArtifacts{}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.taking.Store(0)
		began, buf := time.Now(), make([]byte, 256<<10)
		for {
			n, err := r.Body.Read(buf)
			total := s.taking.Add(int64(n))
			if errors.Is(err, io.EOF) {
				s.complete.Add(1)
				return
			}
			if err != nil {
				return
			}
			time.Sleep(time.Until(began.Add(time.Duration(float64(total) / float64(mbps<<20) * float64(time.Second)))))
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *slowStorage) PresignPut(_ context.Context, key string, _ time.Duration) (string, error) {
	return s.srv.URL + "/" + key, nil
}

type noNetOps struct{}

func (noNetOps) AddAddr(string) error         { return nil }
func (noNetOps) DelAddr(string) error         { return nil }
func (noNetOps) SetDNAT([]box.DNATRule) error { return nil }

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// realBoxd puts a real boxd behind a started box, the way a boxd that was restarted comes back: it checks in, and control claims it again.
func realBoxd(t *testing.T, h *harness, b *Box) *Box {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	control := httptest.NewServer(h.internal)
	dir, port := t.TempDir(), freeTCPPort(t)
	user, _ := json.Marshal(box.BootConfig{ControlURL: control.URL, BoxID: b.ID, BootToken: h.signer.BootToken(b.ID)})
	identity, _ := json.Marshal(map[string]any{"instanceId": b.InstanceID, "privateIp": "127.0.0.1", "az": "test", "instanceType": "test", "userData": json.RawMessage(user)})
	if err := os.WriteFile(filepath.Join(dir, "identity.json"), identity, 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := box.New(ctx, box.Config{WorkDir: filepath.Join(dir, "work"), HostsPath: filepath.Join(dir, "etc", "hosts"), APIPort: port, ScenePort: freeTCPPort(t), Version: "test"},
		box.Deps{IMDS: box.NewFileIMDS(filepath.Join(dir, "identity.json")), NetOps: noNetOps{}, DNSReload: func() error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	h.sql(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, b.ID, port)
	stopped := make(chan struct{})
	go func() { defer close(stopped); _ = d.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-stopped; control.Close() })
	for began := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		cur, err := h.store.Get(ctx, b.ID)
		if err != nil {
			t.Fatal(err)
		}
		if health, err := h.svc.boxd.Health(ctx, cur, cur.BoxToken); err == nil && health.State != "spare" && len(cur.BoxdFeatures) > 0 {
			return cur
		} else if time.Since(began) > time.Minute {
			t.Fatalf("control never claimed the real boxd: %+v %v", health, err)
		}
	}
}

func envNumber(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return n
	}
	return def
}

func TestOpeningABoxWhileItsFoldersAreSavedOnARealBox(t *testing.T) {
	name, dir := persistScriptFolder(t)
	mb, mbps := envNumber("PERSIST_SAVE_MB", 300), envNumber("PERSIST_SAVE_MBPS", 20)
	h := newHarness(t)
	ctx := context.Background()
	hosts := setupParkHosts(t, h, "h1")
	storage := newSlowStorage(t, mbps)
	h.svc.boxFiles = storage
	tenant, _ := seedTenant(t, h.pool, "tenant-calloff-real", PlanPro, 5440)
	(&persistBoxd{}).install(h)
	b, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{name}})
	if err != nil {
		t.Fatal(err)
	}
	b = realBoxd(t, h, b)

	random := rand.New(rand.NewSource(1))
	for left, i := mb, 0; left > 0; i++ {
		n := min(left, 64)
		f, err := os.Create(filepath.Join(dir, fmt.Sprintf("blob-%d", i)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.CopyN(f, random, int64(n)<<20); err != nil {
			t.Fatal(err)
		}
		f.Close()
		left -= n
	}
	// The version someone is trying: a web server with a database file open in the folder, which the save asks to end; and a program elsewhere whose memory must stay as it was
	port, program := freeTCPPort(t), filepath.Join(t.TempDir(), "server.py")
	if err := os.WriteFile(program, []byte(`import http.server, os, sys
db = open(sys.argv[1], "a")
db.write("started\n"); db.flush()
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200); self.end_headers(); self.wfile.write(str(os.getpid()).encode())
    def log_message(self, *a): pass
http.server.ThreadingHTTPServer(("127.0.0.1", int(sys.argv[2])), H).serve_forever()
`), 0o600); err != nil {
		t.Fatal(err)
	}
	call := WithToolCall(ctx)
	server, err := h.svc.Exec(call, b, ExecRequest{Cmd: fmt.Sprintf("python3 %s %s/db %d", program, dir, port), Note: "the version to try", Background: true, ReadyPort: port})
	if err != nil {
		t.Fatal(err)
	}
	other, err := h.svc.Exec(call, b, ExecRequest{Cmd: "sleep 3600", Note: "something else", Background: true})
	if err != nil {
		t.Fatal(err)
	}
	page := func() string {
		c := http.Client{Timeout: time.Second}
		res, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
		if err != nil {
			return ""
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return string(body)
	}
	waitFor(t, "the server to answer", func() bool { return page() != "" })
	running := func(id string) bool {
		procs, _, err := h.svc.boxd.Procs(ctx, b, b.BoxToken, -1)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range procs {
			if p.BgID == id {
				return p.Running
			}
		}
		return false
	}
	freeze := func() <-chan error {
		h.sql(`UPDATE boxes SET last_used_at = now() - interval '3 hours' WHERE id = $1`, b.ID)
		cur, _ := h.store.Get(ctx, b.ID)
		done := make(chan error, 1)
		go func() { done <- h.svc.freezeIdle(ctx, cur, time.Now().Add(-10*time.Minute)) }()
		return done
	}
	until := func(what string, ok func() bool) {
		t.Helper()
		for began := time.Now(); !ok(); time.Sleep(20 * time.Millisecond) {
			if time.Since(began) > 3*time.Minute {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	packing := func() bool {
		half, _ := filepath.Glob("/persist/.save-" + name + ".*/a.tgz")
		return len(half) == 1
	}

	for _, when := range []struct {
		what string
		is   func() bool
	}{
		{"right after the programs were asked to end", func() bool { return page() == "" }},
		{"while the files are packed", packing},
		{"while the copy is uploaded", func() bool { return storage.taking.Load() > int64(mb)<<20/10 }},
	} {
		pid := page()
		storage.taking.Store(0)
		done := freeze()
		until(when.what, when.is)
		opened := time.Now()
		cur, _ := h.store.Get(ctx, b.ID)
		fresh, err := h.svc.WakeForPerson(ctx, cur, false)
		awake := time.Since(opened)
		if err != nil || fresh.Status != StatusReady {
			t.Fatalf("%s: %+v %v", when.what, fresh, err)
		}
		until("the page", func() bool { return page() != "" })
		answers := time.Since(opened)
		t.Logf("opened %s: the box is there after %.1fs, its page answers after %.1fs (%d MB folder, storage takes %d MB/s)", when.what, awake.Seconds(), answers.Seconds(), mb, mbps)
		if err := <-done; !errors.Is(err, errFreezeSkipped) {
			t.Fatalf("%s: the freeze gives up: %v", when.what, err)
		}
		if answers > 8*time.Second {
			t.Fatalf("%s: opening took %s", when.what, answers)
		}
		if page() == pid || running(server.BgID) || !running(other.BgID) {
			t.Fatalf("%s: the server was started again, the other program never stopped: page %q (was %q)", when.what, page(), pid)
		}
		if half, _ := filepath.Glob("/persist/.save-" + name + ".??????"); len(half) != 0 {
			t.Fatalf("%s: half-packed files left: %v", when.what, half)
		}
		if f, _ := h.store.GetPersist(ctx, tenant.TenantID, name); f.ObjectKey != "" || storage.complete.Load() != 0 {
			t.Fatalf("%s: nothing was saved: %+v", when.what, f)
		}
		server.BgID = "" // the restarted one has another id; the page tells whether it runs
	}

	began := time.Now()
	if err := <-freeze(); err != nil {
		t.Fatalf("left alone, it freezes: %v", err)
	}
	t.Logf("left alone: the save takes %.1fs, then the machine is frozen", time.Since(began).Seconds())
	if f, _ := h.store.GetPersist(ctx, tenant.TenantID, name); f.ObjectKey == "" || storage.complete.Load() != 1 {
		t.Fatalf("saved before the freeze: %+v", f)
	}
	if n := hosts.called("h1 POST /v1/boxes/" + b.ID + "/freeze"); n != 1 {
		t.Fatalf("only the freeze nobody called off reaches the host: %d", n)
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, "db")); strings.Count(string(raw), "started\n") != 4 {
		t.Fatalf("the server started once, and once more after each of the three: %q", raw)
	}
}
