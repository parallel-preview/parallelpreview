package box

import (
	"strings"
	"testing"
	"time"
)

// With a phone attached, the box's screen must come from that phone, not the empty virtual desktop.
func TestDeviceScreenShotCommandPerPlatform(t *testing.T) {
	android := deviceScreen{platform: platformAndroid, serial: "emulator-5554"}
	if got := strings.Join(android.shotCmd().Args, " "); !strings.Contains(got, "adb -s emulator-5554 exec-out screencap -p") {
		t.Fatalf("Android should screenshot with adb: %q", got)
	}
	ios := deviceScreen{platform: platformIOS, serial: "C2CD9999-2CC7-439F-A520-ACEC09CA5E99"}
	got := strings.Join(ios.shotCmd().Args, " ")
	if !strings.Contains(got, "psbx-ios screenshot") {
		t.Fatalf("iOS should go through psbx-ios (the simulator is on a Mac): %q", got)
	}
	if strings.Contains(got, "adb") {
		t.Fatalf("iOS must not use adb; the serial is the simulator's UUID: %q", got)
	}
}

// iOS has no H.264 that can be sent as-is (simctl recording only writes files); asking for h264 falls back to MJPEG and says so.
func TestDeviceScreenStreamCodecPerPlatform(t *testing.T) {
	android := deviceScreen{platform: platformAndroid, serial: "emulator-5554"}
	cmd, codec := android.streamCmd("h264", 10, 1)
	if codec != "h264" || !strings.Contains(strings.Join(cmd.Args, " "), "screenrecord") {
		t.Fatalf("Android should send the device's H.264 as-is: codec=%q cmd=%q", codec, cmd.Args)
	}
	ios := deviceScreen{platform: platformIOS, serial: "UDID"}
	cmd, codec = ios.streamCmd("h264", 10, 1)
	if codec != "mjpeg" {
		t.Fatalf("iOS should fall back to mjpeg and not claim h264 (the client could not decode it): %q", codec)
	}
	line := strings.Join(cmd.Args, " ")
	if !strings.Contains(line, "psbx-ios") || !strings.Contains(line, "mjpeg") {
		t.Fatalf("the iOS stream should be continuous screenshots converted to mjpeg: %q", line)
	}
}

// Continuous capture uses JPEG: an iOS PNG is 2.9 MB, and its transfer time back to the box caps the whole stream.
func TestDeviceScreenStreamShotIsCheap(t *testing.T) {
	ios := deviceScreen{platform: platformIOS, serial: "UDID"}
	if got := strings.Join(ios.streamShotCmd().Args, " "); !strings.Contains(got, "screenshotjpeg") {
		t.Fatalf("iOS continuous capture should ask the Mac for JPEG: %q", got)
	}
	if got := strings.Join(ios.shotCmd().Args, " "); !strings.Contains(got, "screenshot") || strings.Contains(got, "jpeg") {
		t.Fatalf("a single screenshot should still return PNG (the shot endpoint declares image/png): %q", got)
	}
	android := deviceScreen{platform: platformAndroid, serial: "emulator-5554"}
	if strings.Join(android.streamShotCmd().Args, " ") != strings.Join(android.shotCmd().Args, " ") {
		t.Fatal("Android uses local adb and needs no separate variant")
	}
}

func TestDeviceScreenOnlyWhenUsable(t *testing.T) {
	if (deviceScreen{}).ok() {
		t.Fatal("no device attached should not report one")
	}
	if (deviceScreen{platform: platformIOS}).ok() {
		t.Fatal("no serial does not count")
	}
	if (deviceScreen{platform: "windows-phone", serial: "x"}).ok() {
		t.Fatal("an unknown platform does not count")
	}
}

// Without ?source=, an attached phone is captured; the "everything else is the virtual display" default must not swallow it.
func TestPickScreencastSource(t *testing.T) {
	cases := []struct {
		raw       string
		hasDevice bool
		want      string
	}{
		{"", true, "device"},
		{"", false, "screen"},
		{"screen", true, "screen"},
		{"device", false, "device"},
		{"nonsense", true, "screen"},
	}
	for _, c := range cases {
		if got := pickScreencastSource(c.raw, c.hasDevice); got != c.want {
			t.Fatalf("source=%q hasDevice=%v: got %q want %q", c.raw, c.hasDevice, got, c.want)
		}
	}
}

// With a phone attached there is a screen (the phone's), without asking X.
func TestScreenInUseWithPhoneAttached(t *testing.T) {
	if !screenInUse(deviceScreen{platform: platformAndroid, serial: "emulator-5554"}, false) {
		t.Error("with a phone attached the box's screen is the phone's and should count as in use")
	}
}

// A box with no virtual display and no phone (backend-only build) must not count as having a screen:
// an all-black thumbnail in the list would be misleading.
func TestScreenInUseWithoutDisplay(t *testing.T) {
	if screenInUse(deviceScreen{}, false) {
		t.Error("no virtual display and no phone should not count as having a screen")
	}
}

// What is on screen is read from the X tree rather than from the window manager's _NET_ACTIVE_WINDOW (which xdotool
// getactivewindow needs), and the real main window must be picked out: a browser keeps several 1x1 and 10x10
// helper windows open at the same time.
func TestParseWindowGeometry(t *testing.T) {
	g, err := parseWindowGeometry("WINDOW=2097155\nX=10\nY=10\nWIDTH=1279\nHEIGHT=799\nSCREEN=0\n")
	if err != nil || g.X != 10 || g.Y != 10 || g.W != 1279 || g.H != 799 {
		t.Fatalf("parse geometry: %+v %v", g, err)
	}
	if _, err := parseWindowGeometry("WINDOW=1\nX=0\nY=0\nWIDTH=0\nHEIGHT=0\n"); err == nil {
		t.Error("a window with no size should return an error")
	}
}

// dy is a fraction of the screen height; on a 1080x2424 phone it is multiplied by 2424.
func TestDeviceWheelUsesScreenFraction(t *testing.T) {
	down := strings.Join(DeviceInputCommand(inputMsg{Kind: "wheel", NX: 0.5, NY: 0.5, DY: 0.1}, 1080, 2424), " ")
	if down != "input swipe 540 1212 540 970 120" {
		t.Errorf("down one tenth of a screen: %q", down)
	}
	up := strings.Join(DeviceInputCommand(inputMsg{Kind: "wheel", NX: 0.5, NY: 0.5, DY: -0.025}, 1080, 2424), " ")
	if up != "input swipe 540 1212 540 1272 120" {
		t.Errorf("up one fortieth of a screen: %q", up)
	}
}

// A person long-pressing or dragging on Android in the takeover view: press, move while pressed and release are each one motionevent.
func TestDevicePressUsesMotionEvents(t *testing.T) {
	cases := []struct {
		m    inputMsg
		want string
	}{
		{inputMsg{Kind: "down", NX: 0.5, NY: 0.5}, "input motionevent DOWN 540 1212"},
		{inputMsg{Kind: "move", NX: 0.25, NY: 0.5}, "input motionevent MOVE 270 1212"},
		{inputMsg{Kind: "up", NX: 0.25, NY: 0.5}, "input motionevent UP 270 1212"},
	}
	for _, c := range cases {
		if got := strings.Join(DeviceInputCommand(c.m, 1080, 2424), " "); got != c.want {
			t.Errorf("%+v: got %q want %q", c.m, got, c.want)
		}
	}
}

// Phones have no cursor: a move while not pressed is not sent; a release before devicePressMinHold has passed waits until it has, so the phone recognizes a long press.
func TestDevicePressGatesHoverAndHoldsLongEnough(t *testing.T) {
	var p devicePress
	var slept time.Duration
	sleep := func(d time.Duration) { slept += d }
	if p.allow(inputMsg{Kind: "move"}, sleep) {
		t.Fatal("a move while not pressed is a hover and is not sent to the phone")
	}
	if !p.allow(inputMsg{Kind: "click"}, sleep) || !p.allow(inputMsg{Kind: "down"}, sleep) {
		t.Fatal("click and press should be sent")
	}
	p.done(inputMsg{Kind: "down"}, true)
	if !p.allow(inputMsg{Kind: "move"}, sleep) {
		t.Fatal("a move while pressed is a drag and should be sent")
	}
	if !p.allow(inputMsg{Kind: "up"}, sleep) || slept < devicePressMinHold-100*time.Millisecond || slept > devicePressMinHold {
		t.Fatalf("releasing right after pressing should first wait out the minimum hold: slept %v", slept)
	}
	p.done(inputMsg{Kind: "up"}, false)
	if p.allow(inputMsg{Kind: "move"}, sleep) {
		t.Fatal("after release (even a failed one) a move is a hover again")
	}

	slept = 0
	p.done(inputMsg{Kind: "down"}, true)
	p.at = time.Now().Add(-2 * time.Second)
	p.allow(inputMsg{Kind: "up"}, sleep)
	if slept != 0 {
		t.Fatalf("a press already past the minimum should not wait: %v", slept)
	}

	p = devicePress{}
	p.done(inputMsg{Kind: "down"}, false)
	if p.allow(inputMsg{Kind: "move"}, sleep) {
		t.Fatal("a press that failed to send does not count as pressed")
	}
}
