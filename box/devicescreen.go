package box

import (
	"fmt"
	"math"
	"os/exec"
	"strconv"
)

// devicescreen.go — when a phone is attached to the box, the box's "screen" is that phone's screen.
//
// Why decide it in one place: the box's own virtual display (:99) shows something only when the desktop has content.
// With Android, scrcpy mirrors the phone onto the desktop, so it is visible only while scrcpy runs; the iOS simulator
// runs on a Mac and the box desktop stays empty throughout. Screenshots, card thumbnails, frozen covers and the takeover
// stream must therefore not each grab :99 or guess the source on their own (a box with an iPhone would be black in all
// of them); the source is decided once here and all four paths share the answer.

const (
	platformAndroid = "android"
	platformIOS     = "ios"
)

// deviceScreen is the phone currently attached to this box.
type deviceScreen struct {
	platform string
	serial   string
}

func (d deviceScreen) ok() bool {
	return d.serial != "" && (d.platform == platformAndroid || d.platform == platformIOS)
}

// shotCmd captures one screenshot of the phone as PNG on stdout.
func (d deviceScreen) shotCmd() *exec.Cmd {
	if d.platform == platformIOS {
		// psbx-ios runs the command on the Mac that holds this simulator (see installIOSShims).
		return psbxIOSInternal(nil, "screenshot")
	}
	return exec.Command("adb", "-s", d.serial, "exec-out", "screencap", "-p")
}

// streamShotCmd is the screenshot used for continuous capture: on iOS the Mac returns JPEG directly, since one PNG is
// 2.9 MB and takes a second and a half to come back over SSH, while a JPEG is a little over 200 KB.
func (d deviceScreen) streamShotCmd() *exec.Cmd {
	if d.platform == platformIOS {
		return psbxIOSInternal(nil, "screenshotjpeg")
	}
	return d.shotCmd()
}

// streamCmd returns a command that emits frames and the codec it actually sends.
// Android has hardware-encoded H.264 that can be sent as-is; iOS has none (simctl recording only writes files), so it sends MJPEG.
func (d deviceScreen) streamCmd(codec string, fps float64, scale int) (*exec.Cmd, string) {
	if d.platform == platformAndroid && codec == "h264" {
		return exec.Command("bash", "-lc", deviceH264Cmd(d.serial, scale)), "h264"
	}
	if d.platform == platformIOS {
		return exec.Command("bash", "-lc", iosStream(fps, scale)+"; "+d.mjpegLoop(fps, scale)), "mjpeg"
	}
	return exec.Command("bash", "-lc", d.mjpegLoop(fps, scale)), "mjpeg"
}

// iosStream has AXe on the Mac stream the simulator's screen directly: back-to-back JPEGs, six to ten per second.
// Continuous screenshots take one to two seconds each, so a tap takes too long to show a response to be usable.
// If the stream ends (connection dropped, or the Mac runs an older version without stream), it falls back to continuous
// screenshots so the picture does not freeze on the last frame. Half resolution (603x1311 on iPhone 17 Pro) is already
// larger than the app displays; scale shrinks it further.
func iosStream(fps float64, scale int) string {
	return iosStreamArgs(fps, scale)
}

// iosRecordStream is the stream fed to recording: the extra 1 makes every frame the same size. When a two-screen
// iPhone Duo folds or unfolds, the Mac draws each frame at its own aspect ratio centered in one fixed canvas; ffmpeg
// takes the video size from the first frame and would stretch frames of other sizes to that ratio.
// Single-screen iPhones already have equal-sized frames, and the Mac ignores this argument for them.
func iosRecordStream(fps float64) string {
	return iosStreamArgs(fps, 1, "1")
}

func iosStreamArgs(fps float64, scale int, extra ...string) string {
	f := int(math.Round(fps))
	f = clampInt(f, 1, 15)
	s := 0.5
	if scale > 1 {
		s = math.Max(0.5/float64(scale), 0.1)
	}
	args := append([]string{"stream", strconv.Itoa(f), "60", strconv.FormatFloat(s, 'f', 2, 64)}, extra...)
	return shellJoinArgv(psbxIOSInternal(nil, args...)) + " 2>/dev/null"
}

// mjpegLoop turns each screenshot into one JPEG on stdout, then takes the next. The capture rate is set by the
// screenshot itself and fps only sets the minimum interval: an iOS screenshot goes over SSH to the Mac and takes about
// one to two seconds, so asking for more is pointless.
func (d deviceScreen) mjpegLoop(fps float64, scale int) string {
	interval := math.Max(1/math.Max(fps, 0.01), 0.5)
	vf := ""
	if scale > 1 {
		vf = fmt.Sprintf(" -vf scale=iw/%d:-1", scale)
	}
	shot := shellJoinArgv(d.streamShotCmd())
	return "while :; do " + shot + " 2>/dev/null" +
		" | ffmpeg -loglevel error -f image2pipe -i - -frames:v 1" + vf +
		" -f image2pipe -c:v mjpeg -q:v 8 - || true;" +
		" sleep " + strconv.FormatFloat(interval, 'f', 2, 64) + "; done"
}

// shellJoinArgv turns an exec.Cmd's argv into one safely quoted shell command line.
func shellJoinArgv(c *exec.Cmd) string {
	out := shellQuoteArg(c.Path)
	for _, a := range c.Args[1:] {
		out += " " + shellQuoteArg(a)
	}
	return out
}

func shellQuoteArg(s string) string {
	q := "'"
	for _, r := range s {
		if r == '\'' {
			q += `'\''`
			continue
		}
		q += string(r)
	}
	return q + "'"
}

// deviceShot captures one screenshot of the attached phone.
func deviceShot(d deviceScreen) ([]byte, error) {
	cmd := d.shotCmd()
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("capture the %s device screen: %w", d.platform, err)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("capturing the %s device screen returned no data", d.platform)
	}
	return out, nil
}

// screenInUse reports whether this box's screen has anything to look at right now: with a phone attached it is the
// phone's screen, otherwise it checks for windows on X. A box with no windows (running builds or tests) must not count
// as having a screen; an all-black thumbnail in the person's list would be misleading.
func screenInUse(d deviceScreen, hasDisplay bool) bool {
	if d.ok() {
		return true
	}
	if !hasDisplay || !DisplayReady() {
		return false
	}
	_, err := ActiveWindow()
	return err == nil
}
