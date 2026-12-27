package dockerhost

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDocker keeps containers in memory and answers the docker subcommands the host uses.
type fakeDocker struct {
	mu       sync.Mutex
	boxes    map[string]*container // by name
	hasImage bool
	calls    []string
}

func newFake() *fakeDocker {
	return &fakeDocker{boxes: map[string]*container{}, hasImage: true}
}

func (f *fakeDocker) Docker(_ context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.Join(args, " "))
	switch args[0] {
	case "ps":
		var ids []string
		key, value, _ := strings.Cut(strings.TrimPrefix(args[len(args)-1], "label="), "=")
		for name, c := range f.boxes {
			if c.Config.Labels[key] == value {
				ids = append(ids, name)
			}
		}
		return []byte(strings.Join(ids, "\n")), nil
	case "inspect":
		var out []container
		for _, name := range args[3:] {
			c, ok := f.boxes[name]
			if !ok {
				return nil, fmt.Errorf("no such container %s", name)
			}
			out = append(out, *c)
		}
		return json.Marshal(out)
	case "image":
		if !f.hasImage {
			return nil, errors.New("no such image")
		}
		return []byte("sha256:x"), nil
	case "pull":
		f.hasImage = true
		return nil, nil
	case "run":
		c := &container{Created: time.Now().Add(-time.Hour).Format(time.RFC3339Nano)}
		c.Config.Labels = map[string]string{}
		var name string
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--name":
				name = args[i+1]
			case "--label":
				k, v, _ := strings.Cut(args[i+1], "=")
				c.Config.Labels[k] = v
			}
		}
		c.ID = name
		c.State.Status, c.State.Running = "running", true
		f.boxes[name] = c
		return []byte(name), nil
	case "rm":
		delete(f.boxes, args[len(args)-1])
		return nil, nil
	case "volume", "exec":
		return nil, nil
	case "pause":
		c := f.boxes[args[1]]
		c.State.Paused, c.State.Status = true, "paused"
		return nil, nil
	case "unpause":
		c := f.boxes[args[1]]
		c.State.Paused, c.State.Status = false, "running"
		return nil, nil
	case "start":
		c := f.boxes[args[1]]
		c.State.Running, c.State.Status = true, "running"
		return nil, nil
	}
	return nil, fmt.Errorf("fake docker: %v", args)
}

func newTestServer(t *testing.T, f *fakeDocker, slots Size) (*Server, *httptest.Server) {
	t.Helper()
	s := New(Config{Token: "tok", Slots: slots, Root: t.TempDir(), Network: "boxes-net", BootWait: -1, BoxEnv: []string{"SBX_APP_ORIGINS=http://localhost:8080"}}, f)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts
}

func call(t *testing.T, ts *httptest.Server, method, path string, body any, out any) int {
	t.Helper()
	var rd *strings.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = strings.NewReader(string(raw))
	} else {
		rd = strings.NewReader("")
	}
	req, _ := http.NewRequest(method, ts.URL+path, rd)
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func provisionBody(id string, size Size) map[string]any {
	ud := base64.StdEncoding.EncodeToString([]byte(`{"controlUrl":"http://x","boxId":"` + id + `","bootToken":"t"}`))
	return map[string]any{"boxId": id, "imageId": "local", "size": size, "userData": ud}
}

func TestProvisionFreezeThawDelete(t *testing.T) {
	f := newFake()
	_, ts := newTestServer(t, f, 2)
	var res ProvisionResult
	if code := call(t, ts, "POST", "/v1/boxes", provisionBody("box-a", 1), &res); code != 200 {
		t.Fatalf("provision: %d", code)
	}
	if res.VMID != "box-a" || res.State != "running" || res.Endpoint != (Endpoint{IP: "ppbox-box-a", BoxdPort: 9095, ScenePort: 80}) {
		t.Fatalf("provision result: %+v", res)
	}
	run := f.calls[len(f.calls)-2]
	for _, want := range []string{"--cap-add NET_ADMIN", "--network boxes-net", "-e PP_USER_DATA=", "--memory 4096m", "ppbox-box-a-work:/work", "-e SBX_APP_ORIGINS=http://localhost:8080", "parallelpreview/box:latest"} {
		if !strings.Contains(run, want) {
			t.Errorf("docker run lacks %q: %s", want, run)
		}
	}
	if strings.Contains(run, " -p ") {
		t.Errorf("a box published a port on this machine: %s", run)
	}
	if code := call(t, ts, "POST", "/v1/boxes", provisionBody("box-a", 1), nil); code != 409 {
		t.Fatalf("second provision of the same box: %d", code)
	}
	if code := call(t, ts, "POST", "/v1/boxes/box-a/freeze", nil, nil); code != 200 {
		t.Fatalf("freeze: %d", code)
	}
	var st Slot
	call(t, ts, "GET", "/v1/boxes/box-a", nil, &st)
	if st.State != "frozen" || !st.FirecrackerAlive {
		t.Fatalf("after freeze: %+v", st)
	}
	var thawed ProvisionResult
	if code := call(t, ts, "POST", "/v1/boxes/box-a/thaw", nil, &thawed); code != 200 || thawed.State != "running" || thawed.Endpoint != res.Endpoint {
		t.Fatalf("thaw: %d %+v", code, thawed)
	}
	if code := call(t, ts, "DELETE", "/v1/boxes/box-a", nil, nil); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	if code := call(t, ts, "GET", "/v1/boxes/box-a", nil, nil); code != 404 {
		t.Fatalf("get after delete: %d", code)
	}
	if code := call(t, ts, "DELETE", "/v1/boxes/box-a", nil, nil); code != 404 {
		t.Fatalf("delete twice: %d", code)
	}
}

func TestCapacityAndEvict(t *testing.T) {
	f := newFake()
	_, ts := newTestServer(t, f, 2)
	if code := call(t, ts, "POST", "/v1/boxes", provisionBody("warm-1", 1), nil); code != 200 {
		t.Fatal(code)
	}
	if code := call(t, ts, "POST", "/v1/boxes", provisionBody("box-b", 1), nil); code != 200 {
		t.Fatal(code)
	}
	var e map[string]string
	if code := call(t, ts, "POST", "/v1/boxes", provisionBody("box-c", 0.5), &e); code != 409 || e["error"] != "no_capacity" {
		t.Fatalf("full host: %d %v", code, e)
	}
	// A frozen box still holds its room.
	call(t, ts, "POST", "/v1/boxes/box-b/freeze", nil, nil)
	if code := call(t, ts, "POST", "/v1/boxes", provisionBody("box-c", 0.5), nil); code != 409 {
		t.Fatalf("frozen box released its room: %d", code)
	}
	body := provisionBody("box-c", 1)
	body["evict"] = []string{"warm-1"}
	var res ProvisionResult
	if code := call(t, ts, "POST", "/v1/boxes", body, &res); code != 200 {
		t.Fatalf("provision with evict: %d", code)
	}
	if res.Slot != 0 {
		t.Fatalf("box-c should take warm-1's slot 0, got %d", res.Slot)
	}
	var rep HostReport
	call(t, ts, "GET", "/v1/host", nil, &rep)
	if rep.Slots.Total != 2 || rep.Slots.Used != 1 || rep.Slots.Frozen != 1 || rep.Slots.Free != 0 || len(rep.VMs) != 2 {
		t.Fatalf("report: %+v", rep.Slots)
	}
	if len(rep.Images) != 1 || !rep.Images[0].GoldenReady || len(rep.Images[0].GoldenSizes) != 4 || rep.Features == nil {
		t.Fatalf("report images/features: %+v %v", rep.Images, rep.Features)
	}
}

func TestImageMissingAndUnsupported(t *testing.T) {
	f := newFake()
	f.hasImage = false
	_, ts := newTestServer(t, f, 2)
	var e map[string]string
	if code := call(t, ts, "POST", "/v1/boxes", provisionBody("box-a", 1), &e); code != 503 || e["error"] != "golden_not_ready" {
		t.Fatalf("missing image: %d %v", code, e)
	}
	body := provisionBody("box-a", 1)
	body["imageId"] = "other"
	if code := call(t, ts, "POST", "/v1/boxes", body, &e); code != 503 {
		t.Fatalf("other image: %d", code)
	}
	if code := call(t, ts, "POST", "/v1/boxes/x/export", nil, &e); code != 409 || e["error"] != "not_parked" {
		t.Fatalf("export: %d %v", code, e)
	}
	if code := call(t, ts, "POST", "/v1/boxes/x/coldsnap", nil, nil); code != 404 {
		t.Fatalf("coldsnap: %d", code)
	}
	if code := call(t, ts, "POST", "/v1/boxes/x/thaw", map[string]string{"source": "s3://x"}, &e); code != 409 || e["error"] != "incompatible" {
		t.Fatalf("thaw from export: %d %v", code, e)
	}
	req, _ := http.NewRequest("GET", ts.URL+"/v1/host", nil)
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
}

func TestReportAndReapUnknown(t *testing.T) {
	f := newFake()
	var mu sync.Mutex
	var paths []string
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		var rep HostReport
		_ = json.NewDecoder(r.Body).Decode(&rep)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "unknown": []string{"stray"}})
	}))
	defer control.Close()
	s := New(Config{Token: "tok", Slots: 2, Root: t.TempDir(), ControlURL: control.URL, HeartbeatEvery: 20 * time.Millisecond, BootWait: -1}, f)
	if _, err := s.provision(context.Background(), "stray", 1, []byte(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	s.RunControlLoop(ctx)
	mu.Lock()
	defer mu.Unlock()
	if len(paths) < 2 || paths[0] != "/v1/internal/hosts/local/report" || paths[1] != "/v1/internal/hosts/local/heartbeat" {
		t.Fatalf("paths: %v", paths)
	}
	if _, ok, _ := s.find(context.Background(), "stray"); ok {
		t.Fatal("a box the server does not know was kept")
	}
}

// Two ParallelPreviews on one computer (one in use, one being tried out) share its Docker. The other one's server does
// not know this one's boxes and says so about any box it is told of, so a host must never report or remove them.
func TestTwoInstallsOnOneDockerKeepTheirBoxes(t *testing.T) {
	f := newFake()
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rep HostReport
		_ = json.NewDecoder(r.Body).Decode(&rep)
		var ids []string
		for _, vm := range rep.VMs {
			ids = append(ids, vm.VMID)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "unknown": ids})
	}))
	defer control.Close()
	mine := New(Config{Token: "mine", Slots: 1, Root: t.TempDir(), BootWait: -1}, f)
	other := New(Config{Token: "other", Slots: 1, Root: t.TempDir(), ControlURL: control.URL, HeartbeatEvery: 10 * time.Millisecond, BootWait: -1}, f)
	if _, err := mine.provision(context.Background(), "kept", 1, []byte(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	other.RunControlLoop(ctx)
	if _, ok, _ := mine.find(context.Background(), "kept"); !ok {
		t.Fatal("another install removed this one's box")
	}
	if _, err := other.provision(context.Background(), "own", 1, []byte(`{}`), nil); err != nil {
		t.Fatalf("another install's box took this one's slot: %v", err)
	}
}

func TestRegisterKeepsToken(t *testing.T) {
	n := 0
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if r.URL.Path != "/internal/hosts" || r.Header.Get("X-Internal-Token") != "internal" {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(201)
		_, _ = w.Write([]byte(`{"hostId":"local","token":"host-token"}`))
	}))
	defer control.Close()
	root := t.TempDir()
	for i := 0; i < 2; i++ {
		tok, err := Register(context.Background(), control.URL, "internal", "local", root)
		if err != nil || tok != "host-token" {
			t.Fatalf("register: %q %v", tok, err)
		}
	}
	if n != 1 {
		t.Fatalf("registered %d times; the second start should reuse the saved token", n)
	}
}

func TestSlotsFollowTheScarcerOfCPUsAndMemory(t *testing.T) {
	for _, c := range []struct {
		name         string
		cpus, memMiB int
		want         Size
	}{
		{"a Mac with many cores and Docker Desktop's 8 GB", 14, 7837, 2},
		{"16 GB for Docker", 14, 15990, 4},
		{"few cores, much memory", 4, 64000, 2},
		{"an odd core is half a slot", 5, 64000, 2.5},
		{"a small machine still takes one box", 1, 1000, 1},
		{"memory unknown", 8, 0, 4},
	} {
		if got := slotsFor(c.cpus, c.memMiB, 2, 4096); got != c.want {
			t.Errorf("%s: %s slots, want %s", c.name, got, c.want)
		}
	}
}
