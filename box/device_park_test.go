package box

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// device_park_test.go — the box half of booting the iPhone simulator only when used: while frozen psbx-ios waits for it to come back before running,
// boxd's own calls do not wake it, and a running command counts as use.

// parkShims installs a fake ssh (sleeps 1.5 s when the last argument contains slow) and swaps shimDir and deviceDir; returns bin.
func parkShims(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	ssh := "#!/bin/sh\ncase \" $* \" in *\" -O \"*) exit 0 ;; esac\nfor a in \"$@\"; do last=$a; done\ncase \"$last\" in *slow*) sleep 1.5 ;; esac\nprintf '%s' \"$last\"\n"
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(ssh), 0o755); err != nil {
		t.Fatal(err)
	}
	oldShim, oldDev := shimDir, deviceDir
	shimDir, deviceDir = bin, filepath.Join(root, "devices")
	t.Cleanup(func() { shimDir, deviceDir = oldShim, oldDev })
	if err := os.MkdirAll(deviceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

// fakeWake is control's POST /v1/internal/boxes/:id/devices/:deviceId/wake: returns replies in order, then keeps returning the last one.
type fakeWake struct {
	mu      sync.Mutex
	replies []DeviceWake
	calls   int
}

func (f *fakeWake) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/internal/boxes/box1/devices/ios1/wake" || r.Header.Get("Authorization") != "Bearer boot1" {
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		reply := f.replies[min(f.calls, len(f.replies)-1)]
		f.calls++
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func iosAttach() DeviceAttachRequest {
	return DeviceAttachRequest{DeviceID: "ios1", Platform: "ios", Host: "203.0.113.7", SSHUser: "psbxtest", SSHKey: "KEY", Serial: "UDID-1"}
}

// runShimAsync runs psbx-ios in the background and returns stdout, stderr and the exit error.
func runShimAsync(bin string, env []string, args ...string) <-chan [3]any {
	done := make(chan [3]any, 1)
	go func() {
		cmd := exec.Command("sh", append([]string{filepath.Join(bin, "psbx-ios")}, args...)...)
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin"}, env...)
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		done <- [3]any{stdout.String(), stderr.String(), err}
	}()
	return done
}

// runBoxdArgv runs the test's psbx-ios from the command line boxd built (env marker… psbx-ios subcommand…): the marker comes only from the command line.
func runBoxdArgv(t *testing.T, bin string, argv []string) <-chan [3]any {
	t.Helper()
	i := slices.Index(argv, "psbx-ios")
	if i < 0 {
		t.Fatalf("not a psbx-ios command: %q", argv)
	}
	var env []string
	if argv[0] == "env" {
		env = argv[1:i]
	}
	return runShimAsync(bin, env, argv[i+1:]...)
}

// plainShell strips the single quotes shellQuoteArg adds, for comparing command contents.
func plainShell(line string) string { return strings.ReplaceAll(line, "'", "") }

func waitFile(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
	}
	t.Fatalf("%s never appeared", path)
}

func TestParkedIPhoneShimWaitsForItToComeBack(t *testing.T) {
	bin := parkShims(t)
	fw := &fakeWake{replies: []DeviceWake{{State: "queued", Ahead: 1}, {State: "waking"}}}
	b := &Box{devices: newDeviceSet(), ctrl: NewControlClient(fw.server(t).URL, "box1", "boot1")}
	if _, err := b.AttachDevice(iosAttach()); err != nil {
		t.Fatal(err)
	}
	if err := b.DetachDevice("ios1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bin, "psbx-ios")); err != nil {
		t.Fatalf("a frozen iPhone's psbx-ios must be kept: %v", err)
	}
	waiting := runShimAsync(bin, nil, "ls", "dd")
	waitFile(t, wantPath("ios1"))
	b.parkWatchOnce(context.Background())
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if raw, _ := os.ReadFile(wakePath("ios1")); strings.Contains(string(raw), "1 ahead") {
			break
		}
	}
	select {
	case r := <-waiting:
		t.Fatalf("the iPhone is not back yet, psbx-ios must wait: %v", r)
	case <-time.After(500 * time.Millisecond):
	}
	// control brings it back and attaches as usual: the new psbx-ios replaces the old, markers go, and the waiting one reruns its command
	if _, err := b.AttachDevice(iosAttach()); err != nil {
		t.Fatal(err)
	}
	var r [3]any
	select {
	case r = <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("psbx-ios must continue after reattach")
	}
	stdout, stderr, err := r[0].(string), r[1].(string), r[2]
	if err != nil || stdout != "ls 'dd'" {
		t.Fatalf("after reattach the original command runs: out=%q err=%v stderr=%q", stdout, err, stderr)
	}
	if !strings.Contains(stderr, "booting it again") || !strings.Contains(stderr, "waiting for one (1 ahead)") {
		t.Fatalf("while waiting it must say it is booting and queued: %q", stderr)
	}
	for _, p := range []string{parkedPath("ios1"), wantPath("ios1"), wakePath("ios1")} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("after reattach %s must be removed: %v", p, err)
		}
	}
}

func TestParkedIPhoneShimStopsWhenItIsGone(t *testing.T) {
	bin := parkShims(t)
	oldLinger := goneLinger
	goneLinger = 0
	t.Cleanup(func() { goneLinger = oldLinger })
	fw := &fakeWake{replies: []DeviceWake{{State: "gone", Message: "the device was released; attach a new one with sandbox_device"}}}
	b := &Box{devices: newDeviceSet(), ctrl: NewControlClient(fw.server(t).URL, "box1", "boot1")}
	if _, err := b.AttachDevice(iosAttach()); err != nil {
		t.Fatal(err)
	}
	if err := b.DetachDevice("ios1"); err != nil {
		t.Fatal(err)
	}
	waiting := runShimAsync(bin, nil, "ls")
	waitFile(t, wantPath("ios1"))
	b.parkWatchOnce(context.Background())
	var r [3]any
	select {
	case r = <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("for an iPhone that will not come back, psbx-ios must exit")
	}
	var exit *exec.ExitError
	if !errors.As(r[2].(error), &exit) || exit.ExitCode() != 1 || !strings.Contains(r[1].(string), "the device was released") {
		t.Fatalf("must print control's reason and exit with 1: %v %q", r[2], r[1])
	}
	b.parkWatchOnce(context.Background())
	if _, err := os.Stat(filepath.Join(bin, "psbx-ios")); !os.IsNotExist(err) {
		t.Fatalf("the psbx-ios of an iPhone that will not come back must be removed: %v", err)
	}
}

func TestBoxdOwnCallsDoNotWakeAParkedIPhone(t *testing.T) {
	bin := parkShims(t)
	b := &Box{devices: newDeviceSet()}
	if _, err := b.AttachDevice(iosAttach()); err != nil {
		t.Fatal(err)
	}
	if err := b.DetachDevice("ios1"); err != nil {
		t.Fatal(err)
	}
	var r [3]any
	select {
	case r = <-runBoxdArgv(t, bin, deviceScreen{platform: platformIOS, serial: "UDID-1"}.deviceSampleCmd()):
	case <-time.After(3 * time.Second):
		t.Fatal("boxd's own calls must not wait for the iPhone to boot")
	}
	var exit *exec.ExitError
	if !errors.As(r[2].(error), &exit) || exit.ExitCode() != 75 {
		t.Fatalf("while frozen boxd's own calls exit with 75: %v", r[2])
	}
	if _, err := os.Stat(wantPath("ios1")); !os.IsNotExist(err) {
		t.Fatalf("boxd's own calls must not leave a want marker: %v", err)
	}
}

// Whether boxd's own iPhone commands run directly, have their Args run elsewhere, or are spliced into a bash -c string (live stream, per-step recording, recording),
// every psbx-ios carries the marker: without it screen sampling would count as use every 10 seconds and the iPhone would never freeze.
func TestBoxdOwnIPhoneCommandLinesCarryTheInternalMark(t *testing.T) {
	ios := deviceScreen{platform: platformIOS, serial: "UDID"}
	stream, _ := ios.streamCmd("mjpeg", 10, 1)
	for what, line := range map[string]string{
		"shot":               strings.Join(ios.shotCmd().Args, " "),
		"burst shot":         strings.Join(ios.streamShotCmd().Args, " "),
		"screen sample":      strings.Join(ios.deviceSampleCmd(), " "),
		"live stream":        strings.Join(stream.Args, " "),
		"per-step recording": iosStepRecordCmd("/work/.sbx/steps/a.mp4"),
		"recording":          iosRecordCmd("/work/.sbx/rec/a.mp4"),
	} {
		plain := plainShell(line)
		n, marked := strings.Count(plain, "psbx-ios "), strings.Count(plain, internalEnv+" psbx-ios ")
		if n == 0 || marked != n {
			t.Errorf("%s: only %d of %d psbx-ios carry %s: %s", what, marked, n, internalEnv, line)
		}
	}
}

func TestRunningShimKeepsTheIPhoneInUse(t *testing.T) {
	bin := parkShims(t)
	b := &Box{devices: newDeviceSet()}
	if _, err := b.AttachDevice(iosAttach()); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(filepath.Join(bin, "psbx-ios"))
	if !strings.Contains(string(body), "8>&- 9>&-") {
		t.Fatal("the SSH master connection must not hold the in-use lock (or it would count as in use while alive)")
	}
	b.devices.mu.Lock()
	b.devices.d["ios1"].attachedAt = time.Now().Add(-time.Hour)
	b.devices.mu.Unlock()
	_ = os.Remove(usedPath("ios1"))
	if u := b.DeviceUses(false); len(u) != 1 || u[0].IdleSec < 3500 {
		t.Fatalf("with no psbx-ios run yet, idle counts from attach: %+v", u)
	}
	// boxd's own calls do not count as use: screen sampling runs every 10 seconds, using the command line it builds
	ios := deviceScreen{platform: platformIOS, serial: "UDID-1"}
	<-runBoxdArgv(t, bin, ios.deviceSampleCmd())
	<-runBoxdArgv(t, bin, ios.shotCmd().Args)
	if u := b.DeviceUses(false); u[0].IdleSec < 3500 {
		t.Fatalf("boxd's own calls do not count as use: %+v", u)
	}
	running := runShimAsync(bin, nil, "xcodebuild", "slow")
	busy := false
	for deadline := time.Now().Add(1200 * time.Millisecond); time.Now().Before(deadline) && !busy; time.Sleep(50 * time.Millisecond) {
		busy = lockBusy(inUsePath("ios1"))
	}
	if !busy || b.DeviceUses(false)[0].IdleSec != 0 {
		t.Fatalf("a running command counts as use: busy=%v %+v", busy, b.DeviceUses(false))
	}
	if r := <-running; r[2] != nil {
		t.Fatalf("slow command: %v %q", r[2], r[1])
	}
	if u := b.DeviceUses(false); u[0].IdleSec > 5 || lockBusy(inUsePath("ios1")) {
		t.Fatalf("after it finishes idle counts from that run: %+v", u)
	}
	if u := b.DeviceUses(true); u[0].IdleSec != 0 {
		t.Fatalf("someone viewing the screen counts as use: %+v", u)
	}
}
