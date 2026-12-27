package box

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// psbx-ios on the box side quotes each argument before sending, so an argument with spaces arrives as one argument.
func TestIOSShimQuotesEachArgument(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// Fake ssh: prints the last argument it got (the line to run on the Mac).
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\nfor a in \"$@\"; do last=$a; done\nprintf '%s' \"$last\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := shimDir
	shimDir = bin
	defer func() { shimDir = old }()
	if err := installIOSShims(DeviceAttachRequest{SSHUser: "psbxtest", Host: "203.0.113.7"}, filepath.Join(root, "key")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sh, filepath.Join(bin, "psbx-ios"),
		"xcodebuild", "-destination", "platform=iOS Simulator,id=ABC", "-scheme", "App")
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	want := `xcodebuild '-destination' 'platform=iOS Simulator,id=ABC' '-scheme' 'App'`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("the sent line must quote each argument:\n got %q\nwant %q", string(out), want)
	}
}

// Opening a new SSH connection per call costs 3–4 seconds of handshake; continuous screen capture would spend all its time there.
func TestIOSShimReusesOneSSHConnection(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	old := shimDir
	shimDir = bin
	defer func() { shimDir = old }()
	if err := installIOSShims(DeviceAttachRequest{DeviceID: "dev123", SSHUser: "psbxtest", Host: "203.0.113.7"}, filepath.Join(root, "key")); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(bin, "psbx-ios"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ControlMaster=auto", "ControlPersist=", "dev123.sock"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("psbx-ios is missing %q:\n%s", want, body)
		}
	}
}

// Single quotes themselves must be escaped, or eval on the other side splits wrongly.
func TestIOSShimEscapesSingleQuotes(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\nfor a in \"$@\"; do last=$a; done\nprintf '%s' \"$last\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := shimDir
	shimDir = bin
	defer func() { shimDir = old }()
	if err := installIOSShims(DeviceAttachRequest{SSHUser: "psbxtest", Host: "203.0.113.7"}, filepath.Join(root, "key")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sh, filepath.Join(bin, "psbx-ios"), "ls", "it's here")
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(out))
	if line != `ls 'it'\''s here'` {
		t.Fatalf("single quotes must be escaped: %q", line)
	}
	// The other side (psbx-lease) restores argv with eval: 'it'\''s here' must become the single argument it's here.
	back := filepath.Join(root, "back.sh")
	if err := os.WriteFile(back, []byte("#!/bin/sh\neval \"set -- $1\"\nprintf '%s' \"$2\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := exec.Command(sh, back, line).Output()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "it's here" {
		t.Fatalf("eval did not restore it: %q", string(got))
	}
}

// After a freeze, the phone reconnects with the same device id: the previous SSH master connection's socket must be
// removed first, or ssh reports ControlSocket already exists and stops sharing the connection.
func TestStopSSHMasterRemovesAStaleSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "dev.sock")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stopSSHMaster(sock)
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("stale ControlMaster socket should be gone: %v", err)
	}
	stopSSHMaster(sock) // no-op without a socket
}

// fakeMacShims installs psbx-ios with fake ssh and rsync: ssh answers pwd with the lease's work/, answers type with the
// text it read, and otherwise prints the line to run on the Mac; rsync logs its arguments one per line and prints one
// progress2 line.
func fakeMacShims(t *testing.T) (bin, log string) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil || sh == "" {
		t.Skip("no sh")
	}
	root := t.TempDir()
	bin = filepath.Join(root, "bin")
	log = filepath.Join(root, "calls.log")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// The master connection check (ssh -O check) reports the master as running and is not logged.
	ssh := `#!/bin/sh
case " $* " in *" -O "*) exit 0 ;; esac
for a in "$@"; do last=$a; done
echo "ssh $last" >> "` + log + `"
case "$last" in
  pwd) echo /Users/psbx0123456789abcdef0123/work ;;
  type) printf 'TYPED<%s>' "$(cat)" ;;
  screenshot) printf PNG ;;
  *) printf '%s' "$last" ;;
esac
`
	rsync := `#!/bin/sh
echo "rsync $*" >> "` + log + `"
printf '          1,024 100%%    1.00MB/s    0:00:00 (xfr#1, to-chk=0/1)\r'
`
	for name, body := range map[string]string{"ssh": ssh, "rsync": rsync} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldShim, oldDev := shimDir, deviceDir
	shimDir, deviceDir = bin, filepath.Join(root, "devices")
	t.Cleanup(func() { shimDir, deviceDir = oldShim, oldDev })
	if err := os.MkdirAll(deviceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := installIOSShims(DeviceAttachRequest{DeviceID: "dev123", SSHUser: "psbxtest", Host: "203.0.113.7"}, filepath.Join(root, "key")); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

func runShim(t *testing.T, bin, stdin string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command("sh", append([]string{filepath.Join(bin, "psbx-ios")}, args...)...)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func readCalls(t *testing.T, log string) []string {
	t.Helper()
	raw, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	os.Remove(log)
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// The box's /work/x goes to work/x on the Mac (intermediate directories created first); --delete leaves dd/, build/,
// DerivedData/ and recordings created on the Mac alone; at the end it prints the full path on the Mac and clears the
// Unicode helper marker.
func TestIOSShimSyncKeepsTheWorkPathAndBuildProducts(t *testing.T) {
	if _, err := os.Stat("/work"); err != nil {
		t.Skip("no /work (run in a box)")
	}
	bin, log := fakeMacShims(t)
	top, err := os.MkdirTemp("/work", ".psbx-ios-sync-test-")
	if err != nil {
		t.Skip("/work is not writable")
	}
	defer os.RemoveAll(top)
	src := filepath.Join(top, "app", "ios")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(deviceDir, "dev123.unicode-synced")
	if err := os.WriteFile(marker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	rel := strings.TrimPrefix(src, "/work/")
	out, stderr, err := runShim(t, bin, "", "sync", src)
	if err != nil {
		t.Fatalf("sync: %v %s", err, stderr)
	}
	calls := readCalls(t, log)
	var skel, main string
	for _, c := range calls {
		if strings.HasPrefix(c, "rsync -r ") {
			skel = c
		}
		if strings.HasPrefix(c, "rsync -az --delete") {
			main = c
		}
	}
	if skel == "" || !strings.HasSuffix(skel, "psbxtest@203.0.113.7:.") {
		t.Fatalf("intermediate directories must be created from an empty skeleton first: %q", calls)
	}
	for _, want := range []string{"--exclude=dd/", "--exclude=/build/", "--exclude=DerivedData/", "--exclude=/*.mp4", "--exclude=/*.mov", "--info=progress2",
		" " + src + "/ psbxtest@203.0.113.7:" + rel + "/"} {
		if !strings.Contains(main, want) {
			t.Fatalf("sync's rsync is missing %q:\n%s", want, main)
		}
	}
	if !strings.Contains(out, "psbx-ios sync: 1,024 bytes 100%") {
		t.Fatalf("must print transfer progress (line by line, not \\r): %q", out)
	}
	if !strings.Contains(out, "/Users/psbx0123456789abcdef0123/work/"+rel) {
		t.Fatalf("must print the full path on the Mac: %q", out)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("the Unicode helper marker must be cleared after sync: %v", err)
	}

	// All of /work: no intermediate directories, mirrored straight to work/ on the Mac.
	if _, stderr, err := runShim(t, bin, "", "sync"); err != nil {
		t.Fatalf("sync: %v %s", err, stderr)
	}
	calls = readCalls(t, log)
	for _, c := range calls {
		if strings.HasPrefix(c, "rsync -r ") {
			t.Fatalf("all of /work needs no skeleton: %q", calls)
		}
	}
	if !strings.Contains(strings.Join(calls, "\n"), " /work/ psbxtest@203.0.113.7:./") {
		t.Fatalf("all of /work must mirror to work/: %q", calls)
	}
}

// type sends CJK and emoji through the Unicode helper (kept in the lease's home directory, outside the work/ that sync deletes from); ASCII still goes to AXe.
func TestIOSShimTypeRoutesNonASCIIToUnicode(t *testing.T) {
	bin, log := fakeMacShims(t)
	out, stderr, err := runShim(t, bin, "hello", "type")
	if err != nil || out != "TYPED<hello>" {
		t.Fatalf("ASCII must go to type: %q %v %s", out, err, stderr)
	}
	readCalls(t, log)
	if _, stderr, err := runShim(t, bin, "你好🙂", "type"); err != nil {
		t.Fatalf("CJK text must be typed: %v %s", err, stderr)
	}
	calls := strings.Join(readCalls(t, log), "\n")
	if !strings.Contains(calls, "psbxtest@203.0.113.7:/Users/psbx0123456789abcdef0123/.psbx-iosunicode") {
		t.Fatalf("the helper must go to the lease's home directory (outside work/): %s", calls)
	}
	b64 := "5L2g5aW98J+Zgg=="
	if !strings.Contains(calls, "ssh simctl 'spawn' '{udid}' '/Users/psbx0123456789abcdef0123/.psbx-iosunicode' '"+b64+"'") {
		t.Fatalf("CJK text must go through the unicode helper: %s", calls)
	}
	if strings.Contains(calls, "ssh type") {
		t.Fatalf("CJK text must not go to AXe type: %s", calls)
	}
	if _, _, err := runShim(t, bin, "", "type", "hello"); err == nil {
		t.Fatal("type's text comes from stdin; an argument must be an error")
	}
}

// screenshot with a file name writes that file instead of printing the PNG to stdout; pull fetches a file from the Mac into the box, resolving /work/ paths relative to the Mac's work/.
func TestIOSShimScreenshotFileAndPull(t *testing.T) {
	bin, log := fakeMacShims(t)
	shot := filepath.Join(t.TempDir(), "phone.png")
	out, stderr, err := runShim(t, bin, "", "screenshot", shot)
	if err != nil || out != "" {
		t.Fatalf("screenshot file: %q %v %s", out, err, stderr)
	}
	if raw, _ := os.ReadFile(shot); string(raw) != "PNG" {
		t.Fatalf("the PNG must be written to %s: %q", shot, raw)
	}
	readCalls(t, log)
	dest := t.TempDir() + "/"
	if _, stderr, err := runShim(t, bin, "", "pull", "/work/dd/Build/Products/Debug-iphonesimulator/Hello.app", dest); err != nil {
		t.Fatalf("pull: %v %s", err, stderr)
	}
	calls := strings.Join(readCalls(t, log), "\n")
	if !strings.Contains(calls, "psbxtest@203.0.113.7:dd/Build/Products/Debug-iphonesimulator/Hello.app "+dest) {
		t.Fatalf("pull must fetch from the Mac's work/: %s", calls)
	}
	help, _, _ := runShim(t, bin, "", "help")
	for _, want := range []string{"pull <path>", "xcodegen <dir>", "id={udid}", "-derivedDataPath dd", "dd/Build/Products/Debug-iphonesimulator/Hello.app", "Chinese and emoji"} {
		if !strings.Contains(help, want) {
			t.Fatalf("help is missing %q:\n%s", want, help)
		}
	}
}

func TestParseAdbDevices(t *testing.T) {
	got := parseAdbDevices("List of devices attached\nemulator-5554\tdevice\nemulator-5556\toffline\n\n")
	if got["emulator-5554"] != "device" || got["emulator-5556"] != "offline" || len(got) != 2 {
		t.Fatalf("adb devices parsing: %v", got)
	}
}

// reconnect errors for a device that is not attached; an iPhone has no tunnel, so it only closes psbx-ios's SSH master connection.
func TestReconnectDevice(t *testing.T) {
	old := deviceDir
	deviceDir = t.TempDir()
	defer func() { deviceDir = old }()
	b := &Box{devices: newDeviceSet()}
	if _, err := b.ReconnectDevice("nope"); err == nil {
		t.Fatal("a device that is not attached must be an error")
	}
	sock := filepath.Join(deviceDir, "ios1.sock")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	b.devices.d["ios1"] = &attachedDevice{req: DeviceAttachRequest{DeviceID: "ios1", Platform: "ios", Serial: "UDID-1"}}
	res, err := b.ReconnectDevice("ios1")
	if err != nil || res.Serial != "UDID-1" {
		t.Fatalf("iPhone reconnect: %+v %v", res, err)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("the SSH master connection's socket must be removed: %v", err)
	}
	states := b.DeviceStates()
	if len(states) != 1 || states[0].Platform != "ios" || !states[0].Tunnel || states[0].ADB != "" {
		t.Fatalf("iPhone state: %+v", states)
	}
}

// psbx-ios type/unicode accept --wait (settle on the Mac after typing); record writes the mp4 returned by the Mac to a file in the box.
func TestIOSShimTypeWaitAndRecord(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(root, "ssh.log")
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\ncase \" $* \" in *\" -O \"*) exit 0 ;; esac\nfor a in \"$@\"; do last=$a; done\necho \"$last\" >> "+log+"\ncase \"$last\" in record*) printf MP4 ;; type*) cat >/dev/null ;; esac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := shimDir
	shimDir = bin
	defer func() { shimDir = old }()
	if err := installIOSShims(DeviceAttachRequest{DeviceID: "dev9", SSHUser: "psbxtest", Host: "203.0.113.7"}, filepath.Join(root, "key")); err != nil {
		t.Fatal(err)
	}
	run := func(stdin string, args ...string) int {
		os.Remove(log)
		cmd := exec.Command(sh, append([]string{filepath.Join(bin, "psbx-ios")}, args...)...)
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		cmd.Stdin = strings.NewReader(stdin)
		if err := cmd.Run(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode()
			}
			t.Fatal(err)
		}
		return 0
	}
	sent := func() string {
		raw, _ := os.ReadFile(log)
		return strings.TrimSpace(string(raw))
	}
	if code := run("hello", "type", "--wait", "800"); code != 0 || sent() != "type\nsettle '800'" {
		t.Fatalf("type --wait 800 must settle after typing: exit %d %q", code, sent())
	}
	if code := run("hello", "type"); code != 0 || sent() != "type" {
		t.Fatalf("without --wait it must not wait: exit %d %q", code, sent())
	}
	if code := run("hello", "type", "--wait"); code != 0 || sent() != "type\nsettle '500'" {
		t.Fatalf("--wait defaults to 500: exit %d %q", code, sent())
	}
	for _, args := range [][]string{{"type", "hello"}, {"type", "--wait", "x"}, {"type", "--wait", "1", "2"}} {
		if code := run("", args...); code != 2 || sent() != "" {
			t.Fatalf("%v must be a usage error and send nothing: exit %d %q", args, code, sent())
		}
	}
	out := filepath.Join(root, "launch.mp4")
	if code := run("", "record", "3", out); code != 0 || sent() != "record '3'" {
		t.Fatalf("record: exit %d %q", code, sent())
	}
	if raw, _ := os.ReadFile(out); string(raw) != "MP4" {
		t.Fatalf("record must write the video to a file in the box: %q", raw)
	}
	if code := run("", "record", "3"); code != 2 {
		t.Fatalf("record without a file name must be a usage error: %d", code)
	}
}
