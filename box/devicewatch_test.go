package box

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// devicewatch_test.go — the box reconnects adb itself when it drops: only after two failed checks in a row, at most once every 30 seconds; no lock is held while reconnecting, and a detached device is cleaned up.

// fakeAdbPath swaps PATH for a folder holding only a fake adb: tests must not touch the box's real adb server.
func fakeAdbPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "adb.log")
	if err := os.WriteFile(filepath.Join(dir, "adb"), []byte("#!/bin/sh\necho \"$*\" >> "+log+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	return log
}

func androidAttached(id, serial string) *attachedDevice {
	return &attachedDevice{req: DeviceAttachRequest{DeviceID: id, Platform: "android", Serial: serial, LocalPort: 5555},
		tunnelDone: make(chan struct{})}
}

func TestDeviceWatchReconnectsAnAndroidThatStaysOffline(t *testing.T) {
	b := &Box{devices: newDeviceSet()}
	att := androidAttached("a1", "emulator-5554")
	b.devices.d["a1"] = att
	b.devices.d["i1"] = &attachedDevice{req: DeviceAttachRequest{DeviceID: "i1", Platform: "ios", Serial: "UDID"}}
	state := "offline"
	asked := 0
	states := func() map[string]string { asked++; return map[string]string{"emulator-5554": state} }
	t0 := time.Unix(1000, 0)
	if due := b.checkDevices(t0, states); len(due) != 0 {
		t.Fatalf("one failed check is not enough to reconnect (it may be a blip): %v", due)
	}
	if due := b.checkDevices(t0.Add(deviceWatchEvery), states); len(due) != 1 || due[0] != "a1" {
		t.Fatalf("two failed checks in a row must reconnect: %v", due)
	}
	if due := b.checkDevices(t0.Add(2*deviceWatchEvery), states); len(due) != 0 {
		t.Fatalf("no retry within %s: %v", deviceRetryEvery, due)
	}
	if due := b.checkDevices(t0.Add(deviceWatchEvery+deviceRetryEvery), states); len(due) != 1 {
		t.Fatalf("retry every %s until reconnected: %v", deviceRetryEvery, due)
	}
	state = "device"
	att.lastReconnectErr = "old"
	if due := b.checkDevices(t0.Add(time.Hour), states); len(due) != 0 || att.bad != 0 || att.lastReconnectErr != "" {
		t.Fatalf("reconnected must reset the counters: %v bad=%d err=%q", due, att.bad, att.lastReconnectErr)
	}
	// a dropped tunnel counts as dropped too
	close(att.tunnelDone)
	b.checkDevices(t0.Add(2*time.Hour), states)
	if due := b.checkDevices(t0.Add(3*time.Hour), states); len(due) != 1 {
		t.Fatalf("a dropped tunnel must reconnect: %v", due)
	}
	// devices reconnecting or restarting are left alone, and adb need not be asked
	att.reconnecting = true
	before := asked
	if due := b.checkDevices(t0.Add(4*time.Hour), states); len(due) != 0 || asked != before {
		t.Fatalf("a device being reconnected is left alone: %v asked=%d", due, asked-before)
	}
}

func TestReconnectDoesNotHoldTheLockAndCleansUpAfterDetach(t *testing.T) {
	adbLog := fakeAdbPath(t)
	old := reconnectWith
	defer func() { reconnectWith = old }()
	b := &Box{devices: newDeviceSet()}
	att := androidAttached("a1", "emulator-5554")
	att.tunnelDone = nil // no old tunnel to wait for
	b.devices.d["a1"] = att

	entered, release := make(chan struct{}), make(chan struct{})
	reconnectWith = func(work *attachedDevice, settle time.Duration) (DeviceAttachResult, error) {
		close(entered)
		<-release
		work.req.Serial = "emulator-5554"
		return DeviceAttachResult{DeviceID: work.req.DeviceID, Serial: work.req.Serial}, nil
	}
	done := make(chan error, 1)
	go func() { _, err := b.reconnectAndroid("a1", time.Minute); done <- err }()
	<-entered
	// while waiting on adb, list still answers and shows the reconnect in progress
	got := make(chan []DeviceState, 1)
	go func() { got <- b.DeviceStates() }()
	select {
	case st := <-got:
		if len(st) != 1 || !st[0].Reconnecting {
			t.Fatalf("the reconnect in progress must be visible: %+v", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reconnect must not hold the lock while waiting on adb")
	}
	if _, err := b.reconnectAndroid("a1", time.Minute); err == nil {
		t.Fatal("the same device must not reconnect twice at once")
	}
	if _, err := b.RestartDevice("a1"); err == nil {
		t.Fatal("no restart while reconnecting")
	}
	if err := b.DetachDevice("a1"); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "detached") {
		t.Fatalf("finding the device detached after reconnecting must return an error: %v", err)
	}
	if raw, _ := os.ReadFile(adbLog); !strings.Contains(string(raw), "-s emulator-5554 reconnect") {
		t.Fatalf("before reconnecting, the connection adb remembers must be disconnected: %q", raw)
	}
}

func TestAutoReconnectRecordsTheOutcome(t *testing.T) {
	fakeAdbPath(t)
	old := reconnectWith
	defer func() { reconnectWith = old }()
	b := &Box{devices: newDeviceSet()}
	att := androidAttached("a1", "emulator-5554")
	att.tunnelDone = nil
	b.devices.d["a1"] = att
	reconnectWith = func(*attachedDevice, time.Duration) (DeviceAttachResult, error) {
		return DeviceAttachResult{}, errors.New("adb did not see emulator-5554")
	}
	b.autoReconnect("a1")
	st := b.DeviceStates()
	if att.autoReconnects != 1 || len(st) != 1 || st[0].AutoReconnects != 1 || st[0].LastReconnectAt == nil ||
		!strings.Contains(st[0].LastReconnectError, "adb did not see") || st[0].Reconnecting {
		t.Fatalf("a failed reconnect must record the count and reason: %+v", st)
	}
	reconnectWith = func(work *attachedDevice, _ time.Duration) (DeviceAttachResult, error) {
		return DeviceAttachResult{DeviceID: "a1", Serial: work.req.Serial}, nil
	}
	b.autoReconnect("a1")
	if att.autoReconnects != 2 || att.lastReconnectErr != "" || att.bad != 0 {
		t.Fatalf("a successful reconnect must clear the reason: %+v", att)
	}
	if _, err := b.RestartDevice("nope"); err == nil {
		t.Fatal("a device that is not attached cannot be restarted")
	}
}

// psbx-webview: finds the WebView DevTools socket for a package, runs adb forward and prints each page's ws; without a package it lists the visible apps.
func TestWebviewShimForwardsAnAppsDevTools(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	dir := t.TempDir()
	old := shimDir
	shimDir = dir
	defer func() { shimDir = old }()
	if err := installAndroidShims(); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "adb.log")
	fake := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fake("adb", `echo "$*" >> `+log+`
case "$*" in
  devices) printf 'List of devices attached\nemulator-5554\tdevice\n' ;;
  *"cat /proc/net/unix") printf '00000000: 00000002 00000000 00010000 0001 01 1234 @webview_devtools_remote_4242\r\n00000000: 00000002 00000000 00010000 0001 01 1235 @chrome_devtools_remote\r\n' ;;
  *"pidof com.example.app") printf '4242\r\n' ;;
  *"pidof com.example.gone") ;;
  *"cat /proc/4242/cmdline") printf 'com.example.app\000' ;;
esac
`)
	fake("curl", `printf '[{"type":"page","url":"https://localhost/","webSocketDebuggerUrl":"ws://127.0.0.1:9333/devtools/page/AB"}]'`+"\n")
	run := func(args ...string) (string, int) {
		os.Remove(log)
		cmd := exec.Command(sh, append([]string{filepath.Join(dir, "psbx-webview")}, args...)...)
		cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return string(out), code
	}
	out, code := run("com.example.app", "9333")
	adb, _ := os.ReadFile(log)
	if code != 0 || !strings.Contains(string(adb), "-s emulator-5554 forward tcp:9333 localabstract:webview_devtools_remote_4242") ||
		!strings.Contains(out, "ws://127.0.0.1:9333/devtools/page/AB") || !strings.Contains(out, "connectOverCDP") {
		t.Fatalf("must forward that app's WebView and print the page's ws:\n%s\nadb: %s", out, adb)
	}
	if out, code := run(); code != 0 || !strings.Contains(out, "com.example.app  (psbx-webview com.example.app)") || !strings.Contains(out, "psbx-webview chrome") {
		t.Fatalf("without a package it must list the visible apps: %d\n%s", code, out)
	}
	if out, code := run("com.example.gone"); code == 0 || !strings.Contains(out, "is not running") {
		t.Fatalf("it must say when the app is not running: %d %s", code, out)
	}
	if _, code := run("com.example.app", "x;id"); code != 2 {
		t.Fatalf("port must be a number: %d", code)
	}
}
