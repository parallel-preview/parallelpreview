package box

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// device.go — attaches a remote emulator. The box is a Firecracker guest without /dev/kvm, so emulators run on other machines.
// It does two things:
//   1. Opens an SSH tunnel that brings the emulator's adbd port on the device host to local port 5555/5557/... in the box;
//      those ports are in the emulator range adb scans itself, so adb devices in the box sees emulator-5554 exactly
//      like a local emulator, and Gradle's connectedAndroidTest, uiautomator and Appium need no config changes.
//   2. Starts scrcpy to draw the device screen into DISPLAY=:99. Screenshots, recordings and takeover all read that
//      Xvfb, so the device screen shows up in sandbox_shot, mp4s and the takeover view, and a person taking over can
//      click the emulator with the mouse.

// deviceDir holds lease keys, psbx-ios's SSH master connection and the Mac path it records; tests replace it.
var deviceDir = "/run/sbx/devices"

const (
	tunnelWaitMax   = 20 * time.Second
	adbSettleMax    = 30 * time.Second
	adbPollInterval = 500 * time.Millisecond
	reannounceEvery = 3 * time.Second
)

// DeviceAttachRequest is sent by control and matches control's type of the same name field for field.
type DeviceAttachRequest struct {
	DeviceID   string `json:"deviceId"`
	Platform   string `json:"platform"`
	Host       string `json:"host"`
	SSHUser    string `json:"sshUser"`
	SSHKey     string `json:"sshKey"`
	RemotePort int    `json:"remotePort"`
	LocalPort  int    `json:"localPort"`
	Serial     string `json:"serial"`
}

type DeviceAttachResult struct {
	DeviceID  string `json:"deviceId"`
	Serial    string `json:"serial"`
	LocalPort int    `json:"localPort"`
	Screen    bool   `json:"screen"`
}

type attachedDevice struct {
	req    DeviceAttachRequest
	tunnel *exec.Cmd
	// tunnelDone is closed when the tunnel's ssh exits: sandbox_device list uses it to tell whether the tunnel is up.
	tunnelDone chan struct{}
	screen     *exec.Cmd
	keyPath    string
	// attachedAt is when it attached; before an iPhone has run psbx-ios, idle time counts from here (DeviceUses).
	attachedAt time.Time

	// Maintained by deviceWatch and reconnectAndroid (under devices.mu). deviceWatch leaves it alone while reconnecting/restarting.
	reconnecting bool
	restarting   bool
	bad          int       // consecutive checks where adb was not in device state or the tunnel was down
	lastTry      time.Time // last automatic reconnect attempt
	// Automatic reconnect count, time of the last one, and why it failed (cleared on success), for sandbox_device list.
	autoReconnects   int
	lastReconnectAt  time.Time
	lastReconnectErr string
}

type deviceSet struct {
	mu sync.Mutex
	d  map[string]*attachedDevice
	// parked holds detached iPhones whose psbx-ios stays installed, waiting to be brought back (device_park.go).
	parked map[string]*parkedDevice
}

func newDeviceSet() *deviceSet { return &deviceSet{d: map[string]*attachedDevice{}} }

func (b *Box) AttachDevice(req DeviceAttachRequest) (DeviceAttachResult, error) {
	if req.DeviceID == "" || req.Host == "" || req.SSHUser == "" || req.SSHKey == "" {
		return DeviceAttachResult{}, errors.New("deviceId, host, sshUser and sshKey are required")
	}
	if req.Platform != "ios" && (req.RemotePort <= 0 || req.LocalPort <= 0) {
		return DeviceAttachResult{}, errors.New("remotePort and localPort are required")
	}
	b.devices.mu.Lock()
	defer b.devices.mu.Unlock()
	if _, ok := b.devices.d[req.DeviceID]; ok {
		return DeviceAttachResult{}, fmt.Errorf("device %s is already attached", req.DeviceID)
	}

	if err := os.MkdirAll(deviceDir, 0o700); err != nil {
		return DeviceAttachResult{}, err
	}
	keyPath := filepath.Join(deviceDir, req.DeviceID+".key")
	if err := os.WriteFile(keyPath, []byte(req.SSHKey), 0o600); err != nil {
		return DeviceAttachResult{}, err
	}

	att := &attachedDevice{req: req, keyPath: keyPath}
	cleanup := func() {
		stopCmd(att.screen)
		stopCmd(att.tunnel)
		os.Remove(keyPath)
		os.Remove(filepath.Join(deviceDir, req.DeviceID+".sock"))
	}

	// iOS has no adb and Xcode exists only on the Mac, so building and the device both live there.
	// No port tunnel here: install wrappers that run commands on the Mac instead. The lease key is bound to a forced
	// command on the Mac, so the box cannot open a shell or reach other simulators.
	if req.Platform == "ios" {
		// After a freeze the same phone attaches again: the previous SSH master connection is long gone (closed on the
		// Mac at freeze). A leftover socket makes ssh report ControlSocket already exists and stop sharing the
		// connection, so every psbx-ios would handshake again.
		stopSSHMaster(filepath.Join(deviceDir, req.DeviceID+".sock"))
		if err := installIOSShims(req, keyPath); err != nil {
			cleanup()
			return DeviceAttachResult{}, err
		}
		att.attachedAt = b.deviceNow()
		b.devices.d[req.DeviceID] = att
		b.unparkIOSLocked(req.DeviceID)
		return DeviceAttachResult{DeviceID: req.DeviceID, Serial: req.Serial}, nil
	}

	res, err := connectAndroid(att)
	if err != nil {
		cleanup()
		return DeviceAttachResult{}, err
	}
	if err := installAndroidShims(); err != nil {
		log.Printf("[device] %v", err)
	}
	b.devices.d[req.DeviceID] = att
	return res, nil
}

// connectAndroid opens a tunnel bringing the emulator's adbd on the device host to a local port in the box, registers
// it with adb, waits for adb to see it, then starts scrcpy. Both attach and reconnect use it: on attach the caller holds
// devices.mu; on reconnect att is a working copy and no lock is held (see reconnectAndroid).
func connectAndroid(att *attachedDevice) (DeviceAttachResult, error) {
	return connectAndroidWithin(att, adbSettleMax)
}

// reconnectWith is the connectAndroidWithin used for reconnects; tests replace it to avoid real ssh and adb.
var reconnectWith = connectAndroidWithin

func connectAndroidWithin(att *attachedDevice, settle time.Duration) (DeviceAttachResult, error) {
	req := att.req
	// adb starts its own local server; if that server takes 5555 first the tunnel cannot bind, so open the tunnel first.
	fwd := fmt.Sprintf("%d:127.0.0.1:%d", req.LocalPort, req.RemotePort)
	tunnel := exec.Command("ssh", "-N",
		"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null",
		"-o", "ExitOnForwardFailure=yes", "-o", "ServerAliveInterval=30", "-o", "ServerAliveCountMax=3",
		"-o", "BatchMode=yes", "-i", att.keyPath, "-L", fwd, req.SSHUser+"@"+req.Host)
	tunnel.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := tunnel.Start(); err != nil {
		return DeviceAttachResult{}, fmt.Errorf("open the tunnel: %w", err)
	}
	done := make(chan struct{})
	att.tunnel, att.tunnelDone = tunnel, done
	go func() {
		tunnel.Wait()
		close(done)
	}()

	start := time.Now()
	if err := waitPort(req.LocalPort, tunnelWaitMax); err != nil {
		log.Printf("[device] %s tunnel to %s:%d did not come up: %v", req.DeviceID, req.Host, req.RemotePort, err)
		return DeviceAttachResult{}, fmt.Errorf("the tunnel did not come up: %w", err)
	}
	log.Printf("[device] %s tunnel up (%s) local %d -> %s:%d", req.DeviceID, time.Since(start).Round(time.Millisecond), req.LocalPort, req.Host, req.RemotePort)

	res := DeviceAttachResult{DeviceID: req.DeviceID, Serial: req.Serial, LocalPort: req.LocalPort}
	if req.Platform == "android" {
		if err := announceEmulator(req.LocalPort); err != nil {
			log.Printf("[device] %s registering with adb failed: %v", req.DeviceID, err)
			return DeviceAttachResult{}, err
		}
		serial, err := waitAdbDevice(req.LocalPort, settle)
		if err != nil {
			log.Printf("[device] %s adb did not see it: %v", req.DeviceID, err)
			return DeviceAttachResult{}, err
		}
		log.Printf("[device] %s adb sees %s (total %s)", req.DeviceID, serial, time.Since(start).Round(time.Millisecond))
		res.Serial = serial
		att.req.Serial = serial
		// A scrcpy failure must not fail the attach: without a screen adb still does full automation.
		if screen, err := startScrcpy(serial); err == nil {
			att.screen = screen
			res.Screen = true
		}
	}
	return res, nil
}

// DeviceState is a device as the box sees it, for sandbox_device list: control's ready only means the device host is
// up, while adb in the box may already be offline (tunnel down, emulator stuck).
type DeviceState struct {
	DeviceID string `json:"deviceId"`
	Platform string `json:"platform"`
	Serial   string `json:"serial"`
	// ADB is the state adb devices lists in the box (device, offline, ...), missing when not listed; empty for iOS, which has no adb.
	ADB string `json:"adb,omitempty"`
	// Tunnel reports whether the Android SSH tunnel is up (always true for iOS, which has no tunnel).
	Tunnel bool `json:"tunnel"`
	// Reconnecting: boxd is reconnecting (it noticed a drop, or reconnect/restart asked).
	Reconnecting bool `json:"reconnecting,omitempty"`
	// AutoReconnects counts boxd's own reconnects after adb dropped; LastReconnectAt is the latest, LastReconnectError why it is not back yet.
	AutoReconnects     int        `json:"autoReconnects,omitempty"`
	LastReconnectAt    *time.Time `json:"lastReconnectAt,omitempty"`
	LastReconnectError string     `json:"lastReconnectError,omitempty"`
}

// DeviceStates returns the in-box state of every attached device. adb is asked once, without holding devices.mu.
func (b *Box) DeviceStates() []DeviceState {
	b.devices.mu.Lock()
	out := []DeviceState{}
	for id, att := range b.devices.d {
		st := DeviceState{DeviceID: id, Platform: att.req.Platform, Serial: att.req.Serial, Tunnel: true,
			Reconnecting: att.reconnecting || att.restarting, AutoReconnects: att.autoReconnects, LastReconnectError: att.lastReconnectErr}
		if att.req.Platform == "android" {
			st.Tunnel = alive(att.tunnelDone)
		}
		if !att.lastReconnectAt.IsZero() {
			at := att.lastReconnectAt.UTC()
			st.LastReconnectAt = &at
		}
		out = append(out, st)
	}
	b.devices.mu.Unlock()
	var adb map[string]string
	for i, st := range out {
		if st.Platform != "android" {
			continue
		}
		if adb == nil {
			adb = adbStates()
		}
		out[i].ADB = adb[st.Serial]
		if out[i].ADB == "" {
			out[i].ADB = "missing"
		}
	}
	return out
}

func alive(done chan struct{}) bool {
	if done == nil {
		return false
	}
	select {
	case <-done:
		return false
	default:
		return true
	}
}

// adbStates reads adb devices: serial -> state. If adb itself does not answer, nothing is seen.
func adbStates() map[string]string {
	out, err := adbOutput(5*time.Second, "devices")
	if err != nil {
		return map[string]string{}
	}
	return parseAdbDevices(string(out))
}

func parseAdbDevices(out string) map[string]string {
	m := map[string]string{}
	for _, line := range splitLines(out) {
		f := strings.Fields(line)
		if len(f) == 2 && !strings.HasPrefix(line, "List of devices") {
			m[f[0]] = f[1]
		}
	}
	return m
}

// ReconnectDevice reconnects an attached device without touching the device itself (installed apps and sign-ins stay).
// Android: see reconnectAndroid. iOS has no tunnel: close psbx-ios's shared SSH master connection and the next psbx-ios
// reconnects. If the emulator itself crashed or hung this cannot bring it back (adb never reaches device): the device
// host restarts it in the same slot (deviced's restart.go), and deviceWatch reconnects once it is up.
func (b *Box) ReconnectDevice(deviceID string) (DeviceAttachResult, error) {
	b.devices.mu.Lock()
	att, ok := b.devices.d[deviceID]
	if !ok {
		b.devices.mu.Unlock()
		return DeviceAttachResult{}, fmt.Errorf("no attached device %s", deviceID)
	}
	if att.req.Platform == "ios" {
		stopSSHMaster(filepath.Join(deviceDir, deviceID+".sock"))
		b.devices.mu.Unlock()
		return DeviceAttachResult{DeviceID: deviceID, Serial: att.req.Serial}, nil
	}
	b.devices.mu.Unlock()
	return b.reconnectAndroid(deviceID, adbSettleMax)
}

// reconnectAndroid drops adb's entry for the device (an offline entry left in place makes adb server say it is
// already registered and not connect again), stops the old tunnel and scrcpy, and reconnects to the same port the way
// attach does, so the serial in the box does not change. The wait for adb (up to settle) runs without devices.mu: while
// the emulator restarts on the device host it can take over half a minute, and holding the lock would block
// sandbox_device list (DeviceStates) and screenshots looking for the phone (AttachedScreen). Meanwhile att is marked
// reconnecting so deviceWatch leaves it alone; if it was detached in the meantime, what was just opened is closed.
func (b *Box) reconnectAndroid(deviceID string, settle time.Duration) (DeviceAttachResult, error) {
	b.devices.mu.Lock()
	att, ok := b.devices.d[deviceID]
	if !ok {
		b.devices.mu.Unlock()
		return DeviceAttachResult{}, fmt.Errorf("no attached device %s", deviceID)
	}
	if att.reconnecting {
		b.devices.mu.Unlock()
		return DeviceAttachResult{}, fmt.Errorf("device %s is already being reconnected; check sandbox_device list in a moment", deviceID)
	}
	att.reconnecting = true
	screen, tunnel, done := att.screen, att.tunnel, att.tunnelDone
	att.screen, att.tunnel, att.tunnelDone = nil, nil, nil
	work := &attachedDevice{req: att.req, keyPath: att.keyPath}
	b.devices.mu.Unlock()

	if work.req.Serial != "" {
		_ = adbRun(adbCallMax, "-s", work.req.Serial, "reconnect")
	}
	stopCmd(screen)
	stopCmd(tunnel)
	// The new tunnel can only bind once the old ssh has exited and released the local port (ExitOnForwardFailure).
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
	log.Printf("[device] %s reconnecting (serial %s)", deviceID, work.req.Serial)
	res, err := reconnectWith(work, settle)

	b.devices.mu.Lock()
	defer b.devices.mu.Unlock()
	att.reconnecting = false
	if b.devices.d[deviceID] != att {
		stopCmd(work.screen)
		stopCmd(work.tunnel)
		return DeviceAttachResult{}, fmt.Errorf("device %s was detached while reconnecting", deviceID)
	}
	// Keep the device even if reconnecting failed (the tunnel may be open): control can still detach/release it, and deviceWatch retries.
	att.tunnel, att.tunnelDone, att.screen = work.tunnel, work.tunnelDone, work.screen
	att.req.Serial = work.req.Serial
	if err != nil {
		return DeviceAttachResult{}, fmt.Errorf("reconnect %s: %w", deviceID, err)
	}
	att.bad = 0
	return res, nil
}

func (b *Box) DetachDevice(deviceID string) error {
	b.devices.mu.Lock()
	defer b.devices.mu.Unlock()
	att, ok := b.devices.d[deviceID]
	if !ok {
		return fmt.Errorf("no attached device %s", deviceID)
	}
	stopCmd(att.screen)
	stopCmd(att.tunnel)
	stopSSHMaster(filepath.Join(deviceDir, deviceID+".sock"))
	os.Remove(att.keyPath)
	delete(b.devices.d, deviceID)
	// An iPhone's psbx-ios stays: if someone runs it while parked, control is asked to bring it back (device_park.go).
	if att.req.Platform == "ios" {
		b.parkIOSLocked(deviceID)
	}
	return nil
}

// DetachAllDevices stops all tunnels and scrcpy when the box is released.
func (b *Box) DetachAllDevices() {
	b.devices.mu.Lock()
	defer b.devices.mu.Unlock()
	for id, att := range b.devices.d {
		stopCmd(att.screen)
		stopCmd(att.tunnel)
		stopSSHMaster(filepath.Join(deviceDir, id+".sock"))
		os.Remove(att.keyPath)
		delete(b.devices.d, id)
	}
	for id := range b.devices.parked {
		b.dropParkedLocked(id)
	}
}

// stopSSHMaster closes psbx-ios's shared SSH master connection (ControlMaster) and deletes its socket. A live master is
// told to exit; a dead one (remote dropped, box frozen and thawed) leaves only the socket file, which is deleted.
func stopSSHMaster(sock string) {
	os.Remove(sock + ".lock") // lock psbx-ios queues on to open the master connection (iosShimScript)
	if _, err := os.Stat(sock); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, "ssh", "-o", "ControlPath="+sock, "-O", "exit", "psbx-device").Run()
	os.Remove(sock)
}

// AttachedDevices returns the ids of attached devices, for /health.
func (b *Box) AttachedDevices() []string {
	b.devices.mu.Lock()
	defer b.devices.mu.Unlock()
	out := []string{}
	for id := range b.devices.d {
		out = append(out, id)
	}
	return out
}

// AttachedScreen returns the attached phone (ok() is false if none).
// With a phone attached, the box's screen is the phone's: screenshots, card thumbnails, freeze covers and the takeover
// stream all ask here (see devicescreen.go). The platform comes along: iOS has no adb and its serial is the simulator's
// UUID, which adb knows nothing about.
func (b *Box) AttachedScreen() deviceScreen {
	b.devices.mu.Lock()
	defer b.devices.mu.Unlock()
	for _, att := range b.devices.d {
		if att.req.Serial != "" {
			return deviceScreen{platform: att.req.Platform, serial: att.req.Serial}
		}
	}
	return deviceScreen{}
}

func startScrcpy(serial string) (*exec.Cmd, error) {
	// SDL complains without XDG_RUNTIME_DIR; --no-audio because the box has no sound device, and audio on makes scrcpy exit.
	_ = os.MkdirAll("/run/user/0", 0o700)
	cmd := exec.Command("scrcpy", "--serial", serial, "--no-audio",
		"--window-title=Android", "--window-x=60", "--window-y=30", "--max-size=760")
	cmd.Env = append(os.Environ(), "DISPLAY="+displayNum, "XDG_RUNTIME_DIR=/run/user/0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go cmd.Wait()
	return cmd, nil
}

// attach holds devices.mu throughout; if any external command inside hangs, every later attach/detach on this box
// queues until control times out, leaving no trace. So every adb call has a limit.
const adbCallMax = 10 * time.Second

func adbRun(limit time.Duration, args ...string) error {
	_, err := adbOutput(limit, args...)
	return err
}

func adbOutput(limit time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	out, err := exec.CommandContext(ctx, "adb", args...).Output()
	if ctx.Err() != nil {
		return out, fmt.Errorf("adb %s did not answer within %s", strings.Join(args, " "), limit)
	}
	return out, err
}

// announceEmulator registers the remote emulator with the adb server in the box.
// A local emulator sends host:emulator:<adb port> to the adb server when it boots; ours runs on the device host, so that
// message never comes, and the adb server scans emulator ports only once at startup. Without this, the first attach on
// a box works (the adb server happens to start then) and every later one times out. Verified with platform-tools 37.0.1.
func announceEmulator(adbPort int) error {
	if err := adbRun(adbCallMax, "start-server"); err != nil {
		return fmt.Errorf("the adb server did not start: %w", err)
	}
	conn, err := net.DialTimeout("tcp", "127.0.0.1:5037", 3*time.Second)
	if err != nil {
		return fmt.Errorf("cannot reach the adb server: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	msg := "host:emulator:" + strconv.Itoa(adbPort)
	if _, err := fmt.Fprintf(conn, "%04x%s", len(msg), msg); err != nil {
		return fmt.Errorf("register with the adb server: %w", err)
	}
	return nil
}

// waitAdbDevice waits until adb sees the device out of offline and returns its serial.
// If it stays missing from the list, it re-registers every few seconds: on reconnect the old entry was just dropped,
// and the first registration may hit an adb server that still remembers it and treats it as already registered. The
// adb server ignores repeated registrations of a registered device.
func waitAdbDevice(localPort int, timeout time.Duration) (string, error) {
	want := "emulator-" + strconv.Itoa(localPort-1)
	deadline := time.Now().Add(timeout)
	announced := time.Now()
	var last string
	for time.Now().Before(deadline) {
		out, err := adbOutput(adbCallMax, "devices")
		if err == nil {
			seen := false
			for _, line := range splitLines(string(out)) {
				if len(line) > len(want) && line[:len(want)] == want {
					seen = true
					last = line
					if hasField(line, "device") {
						return want, nil
					}
				}
			}
			if !seen && time.Since(announced) > reannounceEvery {
				_ = announceEmulator(localPort)
				announced = time.Now()
			}
		}
		time.Sleep(adbPollInterval)
	}
	if last != "" {
		return "", fmt.Errorf("adb sees %s but it never reached the device state: %s", want, last)
	}
	return "", fmt.Errorf("adb did not see %s within %s", want, timeout)
}

func stopCmd(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	_ = cmd.Process.Kill()
}

// waitPort waits until the local port accepts connections, so the tunnel is known to be up before going on.
func waitPort(port int, timeout time.Duration) error {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			conn.Close()
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("%s did not open within %s", addr, timeout)
}

func splitLines(s string) []string {
	return strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
}

func hasField(line, want string) bool {
	for _, f := range strings.Fields(line) {
		if f == want {
			return true
		}
	}
	return false
}

// shimDir is where wrappers are installed; tests replace it.
var shimDir = "/usr/local/bin"

// iosShimHelp is what psbx-ios help prints. The first thing an agent given an iPhone usually does is ask what it can
// do, so this lists everything, including tap and type for trying things itself.
// Every verb runs in the lease's work/ on the Mac and leaves its output there: the first paragraph has to explain how
// paths map, or the agent uses box paths (/work/...) or the pre-sync subfolder as Mac paths.
const iosShimHelp = `psbx-ios <verb> [args]: runs on the Mac that holds this box's iPhone simulator.
Every verb runs there in the lease's work/ folder, a copy of the box's /work that sync fills: the box's
/work/app is work/app on the Mac (sync prints the full path), so give the other verbs paths relative to
/work (app/Hello.xcodeproj), not box paths. What you build stays on the Mac; pull copies it back.
  sync [path]             copy path (default all of /work) to the same place under the Mac's work/, printing
                          progress (run big ones with sandbox_exec background: true); it deletes what the box
                          no longer has there, except dd/ and DerivedData/ folders and build/, *.mp4, *.mov at
                          the top of path: those are kept on the Mac and not sent
  pull <path> [dest]      copy a file or folder from the Mac's work/ into the box (dest default /work/)
  xcodebuild <args>       build there (also: xcodebuild on PATH), e.g. -scheme Hello -derivedDataPath dd
                          -destination "platform=iOS Simulator,id={udid}" CODE_SIGN_IDENTITY=- CODE_SIGN_STYLE=Manual
                          (ad hoc signing: unsigned, the launch screen stays black); the app is then at
                          dd/Build/Products/Debug-iphonesimulator/Hello.app
  xcodegen <dir> [args]   XcodeGen in work/<dir>: makes the .xcodeproj from its project.yml (default: generate)
  simctl <args>           xcrun simctl; {udid} is replaced by this simulator's id (also: simctl on PATH)
  xcrun <args>            other Xcode tools (swiftc, ...)
  flutter <dir> <args>    Flutter on the Mac in work/<dir> (sync it first), e.g. flutter app build ios --simulator,
                          then install app/build/ios/iphonesimulator/Runner.app
  pod <dir> <args>        CocoaPods on the Mac in work/<dir>, e.g. pod myapp/ios install (React Native, Expo,
                          Capacitor 6 and older); Node is on the Mac's PATH for Podfiles and Xcode build phases
  install <path.app>      install a built app: its path on the Mac, e.g. dd/Build/Products/Debug-iphonesimulator/Hello.app
  launch <bundleId>       start it; terminate <bundleId> stops it
  boot / shutdown         the simulator itself
  screenshot [file]       PNG of the screen into file in the box, or on stdout (sandbox_shot shows it too)
  record <seconds> <file> record the screen for 1-120 seconds into an mp4 in the box, at the simulator's own
                          frame rate (for launch transitions; screenshot takes about 0.7 s a picture)
  tap <x> <y>             tap at x,y in points (size prints the screen in pixels and the scale); it first waits
                          up to 2 s for the screen to stop moving, so a transition or a dialog sliding in is not hit
  swipe <x1> <y1> <x2> <y2> [seconds]
  type                    types the text on stdin, Chinese and emoji included: printf 'hello 你好' | psbx-ios type
  unicode                 the same through the Unicode helper only (type uses it by itself for non-ASCII text)
  key <hidcode>           40 Enter, 42 Backspace, 43 Tab, 41 Escape
  button home|lock|side-button
  --wait [ms]             after tap, swipe, type, unicode, key or button: return once the screen has not changed
                          for ms (default 500), so the next screenshot shows the result, e.g. psbx-ios tap 200 400 --wait
  settle [ms]             only wait until the screen has not changed for ms (default 500)
  size                    screen width and height in pixels, and the scale (points = pixels / scale); on the
                          iPhone Duo always the outer screen: use displays for the screen that is lit now
  displays                each screen's size in points, which one is lit, and the iPhone Duo's hinge angle
  hinge [pose]            iPhone Duo: closed (outer screen), tabletop (90 degrees), open (inner screen), or an
                          angle 0-180; without a pose it prints the angle. tap, swipe and screenshot follow the
                          lit screen, in its points (the open inner screen is landscape, 951x669)
  ls / pwd                look at the copy on the Mac
The person sees this simulator as the box's screen and can tap and type on it too.
When your app runs, sandbox_review hands it to them: they open this screen and try it.
`

// iosShimScript is psbx-ios in the box; installIOSShims replaces the @...@ placeholders with this lease's connection
// and file locations.
//
// sync puts the box's /work/x at work/x on the Mac (not work/<last component>): paths on the Mac match those under
// /work in the box, so xcodebuild and install take paths relative to /work. rsync uses only -a, --delete and --exclude,
// the basic options every Mac rsync (openrsync, old rsync) understands; intermediate folders are created from an empty
// skeleton first instead of relying on -R or --mkpath.
// --delete removes what the box does not have, so things built on the Mac that the box never has (derived data,
// recordings) are excluded: excluded paths are neither sent nor deleted. dd/ (the -derivedDataPath help suggests) and
// DerivedData/ are excluded at any depth; build/ and recordings only at the top of the synced path, since many
// packages in node_modules ship source in build/ and apps may bundle videos, and those must be sent.
// The Unicode helper lives outside work/ (in the lease's home directory), out of sync's reach.
//
// The verb is sent as is (the other side dispatches on it), and every other argument is single-quoted and joined into
// one line: SSH delivers a single string, and joining with "$*" would split -destination "platform=iOS Simulator,id=..."
// at the space into two arguments, and xcodebuild would not find the device.
const iosShimScript = `#!/bin/sh
# Generated by boxd: runs commands on the Mac that holds this iOS simulator.
case "$1" in ''|help|-h|--help) cat <<'EOF'
@HELP@EOF
  exit 0 ;;
esac
# The iPhone simulator was parked while unused (boxd left @PARKED@): leave a want marker, wait for boxd to have control
# bring it back and install a new psbx-ios, then rerun the original command. boxd's own calls (screen sampling, covers,
# live view) set PSBX_INTERNAL=1: they do not wake it and exit with 75.
if [ -e "@PARKED@" ]; then
  [ -n "${PSBX_INTERNAL:-}" ] && exit 75
  touch "@WANT@"
  echo 'psbx-ios: the iPhone simulator was shut down while nothing used it; booting it again (about 30 seconds)...' >&2
  last=; i=0
  while [ -e "@PARKED@" ]; do
    st=$(cat "@WAKESTATUS@" 2>/dev/null)
    case "$st" in gone:*) echo "psbx-ios: ${st#gone: }" >&2; exit 1 ;; esac
    if [ -n "$st" ] && [ "$st" != "$last" ]; then echo "psbx-ios: $st" >&2; last=$st; fi
    i=$((i + 1))
    [ "$i" -le 3000 ] || { echo 'psbx-ios: the iPhone simulator did not come back within 10 minutes; run the command again, or see sandbox_device list' >&2; exit 1; }
    sleep 0.2
  done
  exec "@SELF@" "$@"
fi
# Shared SSH master connection (ControlMaster). When several psbx-ios connect for the first time at once (the box's
# screen stream, screenshot sampling, takeover input, your commands) they race to become the master; the losers print
# "ControlSocket ... already exists, disabling multiplexing" and each open their own connection.
# So queue first (flock) to make sure the master exists: only the one holding the lock opens it (-N -f, exits after
# ControlPersist seconds idle; without the lock fd, or the lock would be held as long as it lives), and the lock is
# released only once its socket actually appears: the socket may not exist yet when -f returns (with eight running at
# once, without waiting the rest all miss it and open their own). After that every ssh just attaches to it; if it
# cannot be opened, each connects on its own.
if ! ssh -o ControlPath="@SOCK@" -O check psbx-device >/dev/null 2>&1 && command -v flock >/dev/null 2>&1; then
  ( flock -w 30 9 || exit 0
    ssh -o ControlPath="@SOCK@" -O check psbx-device >/dev/null 2>&1 && exit 0
    @SSHOPTS@ -N -f @TARGET@ >/dev/null 2>&1 8>&- 9>&- || exit 0
    i=0
    while [ "$i" -lt 50 ]; do
      ssh -o ControlPath="@SOCK@" -O check psbx-device >/dev/null 2>&1 && exit 0
      sleep 0.1; i=$((i + 1))
    done
  ) 9>"@SOCK@.lock"
fi
# This iPhone is in use: record the time and hold a shared lock until the command ends (boxd sees it running and does
# not count it as idle). The master connection is opened before this, without that lock.
# If the file cannot be opened (marker folder missing), skip it: a failed exec redirect would end the whole sh, so try
# in a subshell first.
if [ -z "${PSBX_INTERNAL:-}" ]; then
  touch "@USED@" 2>/dev/null
  if command -v flock >/dev/null 2>&1 && (: >>"@INUSE@") 2>/dev/null; then exec 8>>"@INUSE@"; flock -s 8; fi
fi
# Full path of this work/ on the Mac (under the lease user's home directory); asked once, then cached.
mac_work() {
  if [ ! -s "@WORKFILE@" ]; then
    w=$(@SSH@ pwd) || return 1
    case "$w" in /Users/*/work) ;; *) echo 'psbx-ios: unexpected iOS lease path' >&2; return 1 ;; esac
    printf '%s' "$w" > "@WORKFILE@"
  fi
  cat "@WORKFILE@"
}
# Text a US keyboard cannot type, such as CJK and emoji (read from stdin): the helper injects Unicode directly in the simulator.
type_unicode() {
  b64=$(base64 -w 0) || return 1
  [ -n "$b64" ] || return 2
  w=$(mac_work) || return 1
  helper="${w%/work}/.psbx-iosunicode"
  if [ ! -s "@MARKER@" ]; then
    rsync -az -e "@SSHOPTS@" "@HELPER@" "@TARGET@:$helper" || return 1
    printf '%s' "$helper" > "@MARKER@"
  fi
  @SSH@ "simctl 'spawn' '{udid}' '$helper' '$b64'"
}
case "$1" in
  sync)
    shift
    [ $# -le 1 ] || { echo 'usage: psbx-ios sync [path in the box, default /work]' >&2; exit 2; }
    src=${1:-/work}
    [ -e "$src" ] || { echo "psbx-ios sync: $src does not exist in the box" >&2; exit 2; }
    abs=$(realpath -s -- "$src") || exit 1
    case "$abs" in
      /work) rel= ;;
      /work/*) rel=${abs#/work/} ;;
      *) rel=$(basename -- "$abs") ;;
    esac
    if [ -d "$abs" ]; then from="$abs/"; to="${rel:-.}"; else from=$abs; to=$(dirname -- "${rel:-.}"); fi
    if [ "$to" != . ]; then
      skel=$(mktemp -d) || exit 1
      mkdir -p "$skel/$to" && rsync -r -e "@SSHOPTS@" "$skel/" "@TARGET@:."
      rc=$?; rm -rf "$skel"
      [ "$rc" = 0 ] || exit "$rc"
    fi
    st=$(mktemp) || exit 1
    { rsync -az --delete --info=progress2 --exclude=dd/ --exclude=/build/ --exclude=DerivedData/ \
        --exclude='/*.mp4' --exclude='/*.mov' -e "@SSHOPTS@" "$from" "@TARGET@:$to/"
      echo $? > "$st"; } | tr '\r' '\n' |
      awk '$2 ~ /%$/ { p = $2 + 0; if (p >= n) { print "psbx-ios sync: " $1 " bytes " $2 " " $3; fflush(); while (n <= p) n += 10 } next } NF { print; fflush() }'
    rc=$(cat "$st"); rm -f "$st"
    rm -f "@MARKER@"
    [ "$rc" = 0 ] || exit "$rc"
    if w=$(mac_work); then
      if [ -n "$rel" ]; then
        ex=$rel; [ -d "$abs" ] && ex="$rel/..."
        echo "psbx-ios sync: $abs is $w/$rel on the Mac. Every psbx-ios verb runs in $w: give paths relative to it, e.g. $ex"
      else
        echo "psbx-ios sync: /work is $w on the Mac. Every psbx-ios verb runs there: give paths relative to it."
      fi
    fi
    exit 0 ;;
  pull)
    shift
    { [ $# -ge 1 ] && [ $# -le 2 ]; } || { echo 'usage: psbx-ios pull <path in the Mac work/> [box path, default /work/]' >&2; exit 2; }
    p=$1; case "$p" in /work/*) p=${p#/work/} ;; esac
    dest=${2:-/work/}
    rsync -az -e "@SSHOPTS@" "@TARGET@:$p" "$dest" || exit 1
    echo "psbx-ios pull: $p from the Mac -> $dest"
    exit 0 ;;
  unicode|type)
    v=$1; shift
    # --wait [ms]: after typing, wait for the screen to settle before returning (settle on the Mac). Text comes from stdin; no other arguments are accepted.
    wait=
    case "${1:-}" in
      '') ;;
      --wait) wait=${2:-500}; [ $# -le 2 ] || wait=x ;;
      --wait=*) wait=${1#--wait=}; [ $# -eq 1 ] || wait=x ;;
      *) wait=x ;;
    esac
    case "$wait" in *[!0-9]*) echo "psbx-ios $v: give the text on stdin, e.g. printf 'hello' | psbx-ios $v [--wait [ms]]" >&2; exit 2 ;; esac
    t=$(mktemp) || exit 1
    cat > "$t"
    # Text a US keyboard cannot type (any non-ASCII, the same rule as a person typing on the screen, see unicodeInput) goes through the Unicode helper.
    if [ "$v" = unicode ] || [ -n "$(LC_ALL=C tr -d '\000-\177' < "$t" | head -c 1)" ]; then
      type_unicode < "$t"
    else
      @SSH@ type < "$t"
    fi
    rc=$?; rm -f "$t"
    [ "$rc" = 0 ] && [ -n "$wait" ] && { @SSH@ "settle '$wait'"; rc=$?; }
    exit $rc ;;
  record)
    [ $# -eq 3 ] || { echo 'usage: psbx-ios record <seconds 1-120> <file.mp4 in the box>' >&2; exit 2; }
    @SSH@ "record '$2'" > "$3" || exit 1
    [ -s "$3" ] || { echo "psbx-ios record: the Mac sent no video" >&2; exit 1; }
    echo "psbx-ios record: $3"
    exit 0 ;;
  screenshot)
    if [ $# -ge 2 ]; then
      @SSH@ screenshot > "$2" || exit 1
      [ -s "$2" ] || { echo "psbx-ios screenshot: the Mac sent no picture" >&2; exit 1; }
      exit 0
    fi ;;
esac
verb=$1; [ $# -gt 0 ] && shift
args=
for a in "$@"; do
  esc=$(printf '%s' "$a" | sed "s/'/'\\\\''/g")
  args="$args '$esc'"
done
exec @SSH@ "$verb$args"
`

// installIOSShims installs three wrappers: psbx-ios runs commands on the Mac, and xcodebuild and simctl forward to it,
// so build scripts in the box work unchanged.
func installIOSShims(req DeviceAttachRequest, keyPath string) error {
	// rsync's -e may only say how to open the connection; the host is left for rsync to attach to the source. Putting
	// user@host into -e too makes rsync send the host name twice, and the other side closes the connection.
	// Connection reuse (ControlMaster): otherwise every psbx-ios is a new SSH connection with a 3–4 second handshake,
	// while a screenshot takes under a second, so continuous capture would spend its time connecting. With one shared
	// master each call takes about 0.7 seconds.
	sock := filepath.Join(deviceDir, req.DeviceID+".sock")
	sshOpts := fmt.Sprintf("ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o BatchMode=yes"+
		" -o ControlMaster=auto -o ControlPath=%s -o ControlPersist=120 -i %s", sock, keyPath)
	target := fmt.Sprintf("%s@%s", req.SSHUser, req.Host)
	helper := filepath.Join(shimDir, ".psbx-iosunicode")
	marker := filepath.Join(deviceDir, req.DeviceID+".unicode-synced")
	workFile := filepath.Join(deviceDir, req.DeviceID+".work")
	// The helper is an arm64 iOS Simulator executable. It lives only in the
	// current device lease's home directory on the Mac, not in its system path.
	if err := os.WriteFile(helper, iosUnicodeHelper, 0o755); err != nil {
		return fmt.Errorf("install iOS Unicode helper: %w", err)
	}
	_ = os.Remove(marker)
	_ = os.Remove(workFile)

	main := strings.NewReplacer(
		"@HELP@", iosShimHelp,
		"@SSH@", sshOpts+" "+target,
		"@SSHOPTS@", sshOpts,
		"@TARGET@", target,
		"@HELPER@", helper,
		"@MARKER@", marker,
		"@WORKFILE@", workFile,
		"@SOCK@", sock,
		"@PARKED@", parkedPath(req.DeviceID),
		"@WANT@", wantPath(req.DeviceID),
		"@WAKESTATUS@", wakePath(req.DeviceID),
		"@USED@", usedPath(req.DeviceID),
		"@INUSE@", inUsePath(req.DeviceID),
		"@SELF@", filepath.Join(shimDir, "psbx-ios"),
	).Replace(iosShimScript)

	shims := map[string]string{
		"psbx-ios":   main,
		"xcodebuild": "#!/bin/sh\nexec psbx-ios xcodebuild \"$@\"\n",
		"simctl":     "#!/bin/sh\nexec psbx-ios simctl \"$@\"\n",
	}
	for name, body := range shims {
		if err := writeShim(filepath.Join(shimDir, name), body); err != nil {
			return fmt.Errorf("install %s: %w", name, err)
		}
	}
	return nil
}

// writeShim writes to a temp file next to path and renames it: a psbx-ios waiting while parked is still reading the
// old file (sh reads as it runs), and rewriting in place would switch content under it midway.
func writeShim(path, body string) error {
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(body), 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// removeIOSShims removes psbx-ios and its two wrappers (the box no longer has an iPhone).
func removeIOSShims() {
	for _, name := range []string{"psbx-ios", "xcodebuild", "simctl"} {
		_ = os.Remove(filepath.Join(shimDir, name))
	}
}
