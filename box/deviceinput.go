package box

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// deviceinput.go — when the screen comes from a phone, input has to go to the phone too.
//
// In a box with an attached device, the person sees the phone itself (something like 1080x2424); if input still went through xdotool,
// coordinates would be mapped onto the box desktop (1280x800) — a tap in the middle of the phone lands on empty desktop and does nothing.
// Here normalized coordinates are converted to the device's real pixels and sent with adb's input.
// The iOS simulator runs on a Mac: coordinates are converted to points and handed through psbx-ios to AXe on the Mac for injection (see deviced's leaseScript).

var (
	deviceSizeMu sync.Mutex
	deviceSizes  = map[string]struct{ w, h int }{}
	wmSizeRe     = regexp.MustCompile(`(\d+)x(\d+)`)
)

// deviceSize asks the device for its real resolution (remembered once measured, never asked again).
func deviceSize(serial string) (int, int, bool) {
	deviceSizeMu.Lock()
	if s, ok := deviceSizes[serial]; ok {
		deviceSizeMu.Unlock()
		return s.w, s.h, true
	}
	deviceSizeMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "adb", "-s", serial, "shell", "wm", "size").Output()
	if err != nil {
		return 0, 0, false
	}
	// with an override wm size prints two lines, and the last one is the one in effect.
	m := wmSizeRe.FindAllStringSubmatch(string(out), -1)
	if len(m) == 0 {
		return 0, 0, false
	}
	last := m[len(m)-1]
	w, _ := strconv.Atoi(last[1])
	h, _ := strconv.Atoi(last[2])
	if w <= 0 || h <= 0 {
		return 0, 0, false
	}
	deviceSizeMu.Lock()
	deviceSizes[serial] = struct{ w, h int }{w, h}
	deviceSizeMu.Unlock()
	return w, h, true
}

// DeviceInputCommand turns one input event into an adb shell input command; nil when the event means nothing on a phone.
// w, h are the device's real pixels.
func DeviceInputCommand(m inputMsg, w, h int) []string {
	x := int(m.NX * float64(w))
	y := int(m.NY * float64(h))
	switch m.Kind {
	case "move":
		// a phone has no hover: send only while a finger is down (see devicePress); moving while pressed is a drag.
		return []string{"input", "motionevent", "MOVE", strconv.Itoa(x), strconv.Itoa(y)}
	case "down":
		return []string{"input", "motionevent", "DOWN", strconv.Itoa(x), strconv.Itoa(y)}
	case "up":
		return []string{"input", "motionevent", "UP", strconv.Itoa(x), strconv.Itoa(y)}
	case "click":
		return []string{"input", "tap", strconv.Itoa(x), strconv.Itoa(y)}
	case "wheel":
		// scrolling is a swipe the other way: content scrolling down = finger swiping up. dy is a fraction of the screen height, multiplied by the phone's height.
		dist := int(absf(m.DY) * float64(h))
		if dist < 40 {
			dist = 40
		}
		if dist > h/2 {
			dist = h / 2
		}
		to := y - dist
		if m.DY < 0 {
			to = y + dist
		}
		to = clampInt(to, 0, h-1)
		return []string{"input", "swipe", strconv.Itoa(x), strconv.Itoa(y), strconv.Itoa(x), strconv.Itoa(to), "120"}
	case "key":
		if code, ok := androidKeys[m.Key]; ok {
			return []string{"input", "keyevent", code}
		}
		if len([]rune(m.Key)) == 1 {
			return []string{"input", "text", androidText(m.Key)}
		}
		return nil
	case "text":
		if m.Text == "" {
			return nil
		}
		return []string{"input", "text", androidText(m.Text)}
	}
	return nil
}

// androidKeys maps the key names the app sends to Android keyevents.
var androidKeys = map[string]string{
	"Enter": "KEYCODE_ENTER", "Escape": "KEYCODE_BACK", "Backspace": "KEYCODE_DEL",
	"Tab": "KEYCODE_TAB", "ArrowUp": "KEYCODE_DPAD_UP", "ArrowDown": "KEYCODE_DPAD_DOWN",
	"ArrowLeft": "KEYCODE_DPAD_LEFT", "ArrowRight": "KEYCODE_DPAD_RIGHT",
	"Home": "KEYCODE_HOME", "Delete": "KEYCODE_FORWARD_DEL",
}

// androidText — the argument for input text: spaces must be written as %s, and exec takes care of the rest of the shell escaping.
func androidText(s string) string {
	return strings.ReplaceAll(s, " ", "%s")
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// iosSize asks how many points the simulator's screen has (pixels divided by scale; AXe coordinates are in points). Remembered once measured.
func iosSize(serial string) (float64, float64, bool) {
	deviceSizeMu.Lock()
	if s, ok := iosSizes[serial]; ok {
		deviceSizeMu.Unlock()
		return s.w, s.h, true
	}
	deviceSizeMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := psbxIOSInternal(ctx, "size").Output()
	if err != nil {
		return 0, 0, false
	}
	w, h, ok := parseIOSSize(string(out))
	if !ok {
		return 0, 0, false
	}
	deviceSizeMu.Lock()
	iosSizes[serial] = struct{ w, h float64 }{w, h}
	deviceSizeMu.Unlock()
	return w, h, true
}

var iosSizes = map[string]struct{ w, h float64 }{}

// parseIOSSize reads "pixel-width pixel-height scale" printed by psbx-ios size and returns points.
func parseIOSSize(out string) (float64, float64, bool) {
	f := strings.Fields(out)
	if len(f) != 3 {
		return 0, 0, false
	}
	pw, e1 := strconv.ParseFloat(f[0], 64)
	ph, e2 := strconv.ParseFloat(f[1], 64)
	scale, e3 := strconv.ParseFloat(f[2], 64)
	if e1 != nil || e2 != nil || e3 != nil || pw <= 0 || ph <= 0 || scale <= 0 {
		return 0, 0, false
	}
	return pw / scale, ph / scale, true
}

// IOSInputCommand turns one input event into psbx-ios arguments and the text to send on stdin; nil when the event means nothing on the simulator.
// w, h are the simulator screen's points.
func IOSInputCommand(m inputMsg, w, h float64) ([]string, string) {
	x := strconv.Itoa(int(m.NX * w))
	y := int(m.NY * h)
	switch m.Kind {
	case "click":
		return []string{"tap", x, strconv.Itoa(y)}, ""
	case "down", "move", "up":
		// press, move while pressed, release (long press, drag); move is only sent while pressed, see devicePress.
		return []string{m.Kind, x, strconv.Itoa(y)}, ""
	case "wheel":
		// as on Android: content scrolling down = finger swiping up.
		dist := int(absf(m.DY) * h)
		dist = clampInt(dist, 30, int(h/2))
		to := y - dist
		if m.DY < 0 {
			to = y + dist
		}
		to = clampInt(to, 1, int(h)-1)
		return []string{"swipe", x, strconv.Itoa(y), x, strconv.Itoa(to), "0.2"}, ""
	case "key":
		if m.Key == "Home" {
			return []string{"button", "home"}, ""
		}
		if code, ok := iosKeys[m.Key]; ok {
			return []string{"key", code}, ""
		}
		if len([]rune(m.Key)) == 1 {
			if unicodeInput(m) != "" {
				return []string{"unicode"}, m.Key
			}
			return []string{"type"}, m.Key
		}
		return nil, ""
	case "text":
		if m.Text == "" {
			return nil, ""
		}
		if unicodeInput(m) != "" {
			return []string{"unicode"}, m.Text
		}
		return []string{"type"}, m.Text
	}
	return nil, ""
}

// iosKeys maps the key names the app sends to HID key codes (what AXe key takes).
var iosKeys = map[string]string{
	"Enter": "40", "Escape": "41", "Backspace": "42", "Tab": "43",
	"Delete": "76", "ArrowRight": "79", "ArrowLeft": "80", "ArrowDown": "81", "ArrowUp": "82",
}

// devicePressMinHold is the minimum time a press is held on the phone before it is released. The takeover screen sends down only after the person has held for a while,
// so if they let go right after, the phone would see only a brief touch and treat it as a tap; held this long, Android (400 ms) and iPhone both recognize a long press.
const devicePressMinHold = 800 * time.Millisecond

// devicePress tracks whether a finger is down on the phone (the person long-pressing or dragging on the takeover screen).
// Guarded by the lock for sending that phone's input (androidInputMu, iosInputMu).
type devicePress struct {
	held bool
	at   time.Time
}

// allow is called before sending: a move without a press is mouse hover, which phones do not have, so it returns false and nothing is sent;
// on release before devicePressMinHold has passed, it waits until it has.
func (p *devicePress) allow(m inputMsg, sleep func(time.Duration)) bool {
	switch m.Kind {
	case "move":
		return p.held
	case "up":
		if p.held {
			if d := devicePressMinHold - time.Since(p.at); d > 0 {
				sleep(d)
			}
		}
	}
	return true
}

// done is called after sending: only a successfully sent down counts as pressed; up counts as released whether or not it succeeded, so later moves are not stuck being treated as drags.
func (p *devicePress) done(m inputMsg, ok bool) {
	switch m.Kind {
	case "down":
		p.held, p.at = ok, time.Now()
	case "up":
		p.held = false
	}
}

var androidPress, iosPress devicePress

// iosInputMu delivers input to the simulator one event at a time in order: each is an SSH round trip, and concurrent sends would scramble typed text.
var iosInputMu sync.Mutex

func sendIOSInput(serial string, m inputMsg) {
	w, h, ok := iosSize(serial)
	if !ok {
		fmt.Printf("[device] ios input: screen size unknown for %s\n", serial)
		return
	}
	args, stdin := IOSInputCommand(m, w, h)
	if args == nil {
		return
	}
	iosInputMu.Lock()
	defer iosInputMu.Unlock()
	if !iosPress.allow(m, time.Sleep) {
		return
	}
	switch m.Kind {
	case "click", "wheel", "down", "move", "up":
		err := liveIOSInput.send(serial, args)
		if err != nil {
			fmt.Printf("[device] iOS live input: %v\n", err)
		}
		iosPress.done(m, err == nil)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := psbxIOSInternal(ctx, args...)
	cmd.Stdin = strings.NewReader(stdin)
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Printf("[device] ios input %v: %v %s\n", args, err, strings.TrimSpace(string(out)))
	}
}

// sendDeviceInput sends one input event to the attached phone; false when there is no device or the event means nothing on a phone.
func (b *Box) sendDeviceInput(m inputMsg) bool {
	dev := b.AttachedScreen()
	if !dev.ok() {
		return false
	}
	if dev.platform == platformIOS {
		sendIOSInput(dev.serial, m)
		return true
	}
	serial := dev.serial
	androidInputMu.Lock()
	defer androidInputMu.Unlock()
	if text := unicodeInput(m); text != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := typeAndroidUnicode(ctx, serial, text, runAndroid); err != nil {
			fmt.Printf("[device] Android unicode input: %v\n", err)
		}
		return true
	}
	w, h, ok := deviceSize(serial)
	if !ok {
		return false
	}
	args := DeviceInputCommand(m, w, h)
	if args == nil || !androidPress.allow(m, time.Sleep) {
		// input with no event on a phone (a move without a press, an unknown key): treat it as handled rather than falling back to clicking the desktop.
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	full := append([]string{"-s", serial, "shell"}, args...)
	err := exec.CommandContext(ctx, "adb", full...).Run()
	if err != nil {
		fmt.Printf("[device] input %v: %v\n", args, err)
	}
	androidPress.done(m, err == nil)
	return true
}
