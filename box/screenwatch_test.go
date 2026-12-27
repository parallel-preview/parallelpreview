package box

import (
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func flatFrame(v byte) []byte {
	f := make([]byte, screenSampleW*screenSampleH)
	for i := range f {
		f[i] = v
	}
	return f
}

// with returns a copy of f with d added to the brightness of cells.
func with(f []byte, d int, cells ...int) []byte {
	out := append([]byte(nil), f...)
	for _, i := range cells {
		out[i] = byte(int(out[i]) + d)
	}
	return out
}

func TestScreenFramesDiffer(t *testing.T) {
	base := flatFrame(100)
	cases := []struct {
		name string
		a, b []byte
		want bool
	}{
		{"identical", base, flatFrame(100), false},
		{"one cell changes a lot (cursor blink)", base, with(base, 120, 500), false},
		{"two cells change a lot", base, with(base, -90, 500, 564), false},
		{"three cells just over the threshold", base, with(base, screenDiffLevel+1, 0, 1000, 2559), true},
		{"three cells getting darker counts", base, with(base, -40, 7, 8, 9), true},
		{"whole frame off by exactly the threshold does not count (noise)", base, flatFrame(100 + screenDiffLevel), false},
		{"whole page changes", base, flatFrame(230), true},
		{"different size", base, make([]byte, 32*20), true},
		{"one side empty", nil, base, true},
	}
	for _, c := range cases {
		if got := screenFramesDiffer(c.a, c.b); got != c.want {
			t.Errorf("%s: want %v, got %v", c.name, c.want, got)
		}
	}
}

func grabOK(f []byte) func() ([]byte, error) {
	return func() ([]byte, error) { return f, nil }
}

// Seconds count from the last visible change; the first sample counts as one, the value grows while still and resets on change.
func TestScreenStillSecCountsFromLastChange(t *testing.T) {
	env := newTestBox(t)
	b := env.box
	still := flatFrame(100)
	if got := b.screen.stillSec(b.now()); got != nil {
		t.Fatalf("no seconds before any sample: %d", *got)
	}
	mustSample := func(inUse bool, grab func() ([]byte, error)) {
		t.Helper()
		if err := b.sampleScreen(inUse, grab); err != nil {
			t.Fatalf("sampleScreen: %v", err)
		}
	}
	want := func(sec int) {
		t.Helper()
		got := b.screen.stillSec(b.now())
		if got == nil || *got != sec {
			t.Fatalf("screenStillSec: want %d, got %v", sec, got)
		}
	}

	mustSample(true, grabOK(still))
	want(0) // the moment measuring starts is the "last change"
	for range 3 {
		env.advance(screenWatchInterval)
		mustSample(true, grabOK(still))
	}
	env.advance(5 * time.Second)
	want(35)

	moved := with(still, 60, 10, 11, 12, 13, 14)
	mustSample(true, grabOK(moved))
	want(0)
	env.advance(screenWatchInterval)
	want(10)

	// A cursor blink (one cell) is not a change.
	mustSample(true, grabOK(with(moved, 80, 700)))
	env.advance(screenWatchInterval)
	want(20)

	// Slow typing: only two more cells every 10 seconds, never reaching the threshold against the frame 10 seconds ago;
	// against the frame last counted as a change, it reaches four cells on the second round and counts.
	typed1 := with(moved, 60, 1000, 1001)
	mustSample(true, grabOK(typed1))
	env.advance(screenWatchInterval)
	want(30)
	mustSample(true, grabOK(with(typed1, 60, 1002, 1003)))
	want(0)
	env.advance(2 * screenWatchInterval)
	want(20)

	// Failed grab or wrong size: keep the state; it must not count as a change.
	if err := b.sampleScreen(true, func() ([]byte, error) { return nil, errors.New("ssh hiccup") }); err == nil {
		t.Fatal("a failed grab must return an error")
	}
	if err := b.sampleScreen(true, grabOK(make([]byte, 100))); err == nil {
		t.Fatal("a wrong size must return an error")
	}
	env.advance(screenWatchInterval)
	want(30)

	// Screen not in use: reset, and do not grab.
	mustSample(false, func() ([]byte, error) { t.Fatal("must not grab when not in use"); return nil, nil })
	if got := b.screen.stillSec(b.now()); got != nil {
		t.Fatalf("no seconds when the screen is not in use: %d", *got)
	}
	// A new window starts fresh instead of comparing with a frame from long ago.
	env.advance(time.Hour)
	mustSample(true, grabOK(still))
	want(0)
}

// Sampling is the platform watching and must not keep the box from freezing: it does not touch lastActive (idleSec keeps counting) and is not counted as a running command.
func TestScreenSamplingDoesNotKeepTheBoxAwake(t *testing.T) {
	env := newTestBox(t)
	b := env.box
	before := b.Health()
	env.advance(7 * time.Minute)
	for range 5 {
		if err := b.sampleScreen(true, grabOK(with(flatFrame(10), 100, 1, 2, 3, 4))); err != nil {
			t.Fatal(err)
		}
	}
	h := b.Health()
	if h.IdleSec != before.IdleSec+7*60 {
		t.Fatalf("sampling must not reset idle time: before=%d after=%d", before.IdleSec, h.IdleSec)
	}
	if h.Procs != before.Procs {
		t.Fatalf("sampling must not count as a running command: before=%+v after=%+v", before.Procs, h.Procs)
	}
}

// With no screen (screenInUse false) no seconds are reported, even if sampling still holds a frame: sampling runs every 10 seconds and lags right after the screen closes.
func TestHealthOmitsScreenStillSecWithoutScreen(t *testing.T) {
	env := newTestBox(t)
	b := env.box
	if err := b.sampleScreen(true, grabOK(flatFrame(1))); err != nil {
		t.Fatal(err)
	}
	h := b.Health() // the test box has no virtual display and no phone
	if h.ScreenInUse || h.ScreenStillSec != nil {
		t.Fatalf("no screen must mean no screenStillSec: inUse=%v still=%v", h.ScreenInUse, h.ScreenStillSec)
	}
	raw, _ := json.Marshal(h)
	if strings.Contains(string(raw), "screenStillSec") {
		t.Fatalf("the field must not be in the JSON: %s", raw)
	}
	n := 42
	raw, _ = json.Marshal(Health{ScreenInUse: true, ScreenStillSec: &n})
	if !strings.Contains(string(raw), `"screenStillSec":42`) {
		t.Fatalf("the field name must match control's: %s", raw)
	}
}

func TestShrinkGrayAveragesEachCell(t *testing.T) {
	img := image.NewGray(image.Rect(0, 0, defaultScreenW, defaultScreenH))
	for i := range img.Pix {
		img.Pix[i] = 100
	}
	// Cell (3,2) (20×20 pixels) is painted white entirely, the cell next to it only half.
	for y := 40; y < 60; y++ {
		for x := 60; x < 80; x++ {
			img.SetGray(x, y, color.Gray{Y: 255})
		}
		for x := 80; x < 90; x++ {
			img.SetGray(x, y, color.Gray{Y: 200})
		}
	}
	out := shrinkGray(img, img.Bounds(), screenSampleW, screenSampleH)
	if len(out) != screenSampleW*screenSampleH {
		t.Fatalf("size %d", len(out))
	}
	if got := out[2*screenSampleW+3]; got != 255 {
		t.Errorf("a fully white cell must be 255, got %d", got)
	}
	if got := out[2*screenSampleW+4]; got != 150 {
		t.Errorf("half 200, half 100 must average to 150, got %d", got)
	}
	if got := out[0]; got != 100 {
		t.Errorf("an untouched cell must be 100, got %d", got)
	}
}

// JPEG (iOS) decodes to YCbCr and takes the fast path reading Y; the result must match the generic path.
func TestShrinkGrayYCbCrMatchesGeneric(t *testing.T) {
	r := image.Rect(0, 0, 390, 844)
	ycc := image.NewYCbCr(r, image.YCbCrSubsampleRatio420)
	gray := image.NewGray(r)
	for y := 0; y < r.Dy(); y++ {
		for x := 0; x < r.Dx(); x++ {
			v := byte((x*7 + y*3) % 251)
			ycc.Y[ycc.YOffset(x, y)] = v
			gray.SetGray(x, y, color.Gray{Y: v})
		}
	}
	for i := range ycc.Cb {
		ycc.Cb[i], ycc.Cr[i] = 128, 128
	}
	a := shrinkGray(ycc, r, screenSampleW, screenSampleH)
	b := shrinkGray(gray, r, screenSampleW, screenSampleH)
	if string(a) != string(b) {
		t.Fatal("the YCbCr fast path differs from the generic path")
	}
}

// The phone status bar (clock ticks every minute) does not count as a change; only content below it does.
func TestPhoneStatusBarIsIgnored(t *testing.T) {
	r := image.Rect(0, 0, 1179, 2556)
	shot := func(clock, content byte) *image.Gray {
		img := image.NewGray(r)
		for y := 0; y < r.Dy(); y++ {
			v := content
			if y < 150 { // status bar (about 5.9%)
				v = clock
			}
			for x := 0; x < r.Dx(); x++ {
				img.Pix[img.PixOffset(x, y)] = v
			}
		}
		return img
	}
	sample := func(img *image.Gray) []byte {
		return shrinkGray(img, phoneContent(img.Bounds()), screenSampleW, screenSampleH)
	}
	if screenFramesDiffer(sample(shot(0, 240)), sample(shot(255, 240))) {
		t.Error("only the status bar changing (clock ticked) must not count as a change")
	}
	if !screenFramesDiffer(sample(shot(0, 240)), sample(shot(0, 30))) {
		t.Error("a new page below the status bar must count")
	}
}

func TestScreenSampleArgs(t *testing.T) {
	whole := strings.Join(screenSampleArgs(WindowGeometry{W: defaultScreenW, H: defaultScreenH}), " ")
	for _, want := range []string{"-f x11grab", "-draw_mouse 0", "-video_size 1280x800", "-i :99+0,0",
		"scale=64:40:flags=area", "-pix_fmt gray", "-f rawvideo -"} {
		if !strings.Contains(whole, want) {
			t.Errorf("whole-screen sample is missing %q: %s", want, whole)
		}
	}
	// The part of the scrcpy window off screen must be cropped; x11grab fails entirely when grabbing off screen.
	part := strings.Join(screenSampleArgs(WindowGeometry{X: 1200, Y: 700, W: 338, H: 760}), " ")
	if !strings.Contains(part, "-video_size 80x100") || !strings.Contains(part, "-i :99+1200,700") {
		t.Errorf("a region past the screen edge must be cropped to the screen: %s", part)
	}
}

// ---- Runs on the real virtual display (in a box) ----
//
//	SBX_SCREEN_IT=1 go test -count=1 -v -run TestScreenWatchOnRealDisplay ./box/
//
// Opens a still window, then a clock ticking every second, switches to slow typing, then closes everything, sampling at
// the real 10-second interval and reading screenStillSec from /health. It kills every xmessage and chromium on :99 on
// this machine, so run it in a dedicated box.
func TestScreenWatchOnRealDisplay(t *testing.T) {
	if os.Getenv("SBX_SCREEN_IT") != "1" {
		t.Skip("runs only in a box with :99: SBX_SCREEN_IT=1")
	}
	if !DisplayReady() {
		t.Fatal("no :99")
	}
	env := newTestBox(t)
	b := env.box
	b.cfg.Display = true
	b.deps.Now = time.Now
	api := newAPI(t, env)
	health := func() (bool, *int) {
		h := api.json(http.MethodGet, "/health", testBootToken, nil, http.StatusOK)
		inUse, _ := h["screenInUse"].(bool)
		v, ok := h["screenStillSec"].(float64)
		if !ok {
			return inUse, nil
		}
		n := int(v)
		return inUse, &n
	}
	show := func(p *int) string {
		if p == nil {
			return "(absent)"
		}
		return time.Duration(*p * int(time.Second)).String()
	}
	start := func(name string, args ...string) *exec.Cmd {
		c := exec.Command(name, args...)
		c.Env = append(os.Environ(), "DISPLAY="+displayNum)
		c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := c.Start(); err != nil {
			t.Fatalf("start %s: %v", name, err)
		}
		t.Cleanup(func() { _ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL); _ = c.Wait() })
		return c
	}
	stop := func(c *exec.Cmd) { _ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL); _ = c.Wait() }

	// Cost of a single sample.
	t0 := time.Now()
	if _, err := grabScreenSample(deviceScreen{}); err != nil {
		t.Fatalf("grab one: %v", err)
	}
	t.Logf("one 64x40 grayscale grab took %s", time.Since(t0).Round(time.Millisecond))

	ctx := t.Context()
	go b.screenWatchLoop(ctx)

	inUse, still := health()
	t.Logf("no window: screenInUse=%v screenStillSec=%s", inUse, show(still))
	if inUse || still != nil {
		t.Fatalf("no seconds when there is no window")
	}

	// 1. A still window: the seconds keep growing.
	msg := start("xmessage", "-geometry", "700x300+100+100", "a window that never changes")
	var readings []int
	deadline := time.Now().Add(50 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(5 * time.Second)
		inUse, still = health()
		t.Logf("still window: screenInUse=%v screenStillSec=%s", inUse, show(still))
		if still != nil {
			readings = append(readings, *still)
		}
	}
	if len(readings) < 5 {
		t.Fatalf("too few readings for the still window: %v", readings)
	}
	for i := 1; i < len(readings); i++ {
		if readings[i] < readings[i-1] {
			t.Fatalf("seconds must not go backward on a still screen: %v", readings)
		}
	}
	if last := readings[len(readings)-1]; last < 30 {
		t.Fatalf("still for 40+ seconds, seconds should reach 30 or more: %v", readings)
	}

	// 2. A big clock ticking every second: the seconds stay near 0 (at most one sampling interval plus grab time).
	page := `data:text/html,<title>clock</title><body style="margin:0;background:%23fff;font:160px monospace">` +
		`<div id=t></div><script>setInterval(()=>t.textContent=new Date().toISOString().slice(11,19),200)</script>`
	clock := start("chromium", "--no-sandbox", "--disable-gpu", "--no-first-run", "--user-data-dir="+t.TempDir(),
		"--window-position=0,0", "--window-size=1280,800", "--app="+page)
	time.Sleep(15 * time.Second) // wait for chromium to start and the first sample to see it
	var moving []int
	deadline = time.Now().Add(40 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(5 * time.Second)
		inUse, still = health()
		t.Logf("clock ticking: screenInUse=%v screenStillSec=%s", inUse, show(still))
		if still == nil {
			t.Fatal("seconds must be present while there is a screen")
		}
		moving = append(moving, *still)
	}
	for _, s := range moving {
		if s > int(screenWatchInterval/time.Second)+3 {
			t.Fatalf("the screen changes every second, seconds must not exceed one sampling interval: %v", moving)
		}
	}

	// 3. Slow typing (a 16px input, two characters every 5 seconds): against the previous frame only about two cells change
	// every 10 seconds; only against the frame last counted as a change does it reach the threshold. Seconds must not
	// exceed two sampling intervals.
	stop(clock)
	form := `data:text/html,<title>form</title><body style="margin:0;padding:40px;background:%23fff">` +
		`<input autofocus style="font:16px sans-serif;width:1000px">`
	typing := start("chromium", "--no-sandbox", "--disable-gpu", "--no-first-run", "--user-data-dir="+t.TempDir(),
		"--window-position=0,0", "--window-size=1280,800", "--app="+form)
	time.Sleep(12 * time.Second)
	_ = xdotoolCmd("mousemove", "640", "400").Run()
	var typed []int
	deadline = time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(5 * time.Second)
		if err := xdotoolCmd("type", "ab").Run(); err != nil {
			t.Fatalf("xdotool type: %v", err)
		}
		inUse, still = health()
		t.Logf("slow typing: screenInUse=%v screenStillSec=%s", inUse, show(still))
		if still == nil {
			t.Fatal("seconds must be present while there is a screen")
		}
		typed = append(typed, *still)
	}
	// Look from the first time typing counted as a change (before that the page just opened and little was typed).
	interval := int(screenWatchInterval / time.Second)
	first := slices.IndexFunc(typed, func(s int) bool { return s < interval })
	if first < 0 {
		t.Fatalf("typing continuously but never counted as a change: %v", typed)
	}
	for _, s := range typed[first:] {
		if s > 2*interval+3 {
			t.Fatalf("typing continuously, seconds must not exceed two sampling intervals: %v", typed)
		}
	}

	// 4. Close everything: the field disappears.
	stop(typing)
	stop(msg)
	time.Sleep(2 * time.Second)
	inUse, still = health()
	t.Logf("all closed: screenInUse=%v screenStillSec=%s", inUse, show(still))
	if inUse || still != nil {
		t.Fatalf("no window must mean no seconds: inUse=%v still=%s", inUse, show(still))
	}
	time.Sleep(screenWatchInterval + 2*time.Second)
	if got := b.screen.stillSec(b.now()); got != nil {
		t.Fatalf("the next sample must clear the state, still holding %d seconds", *got)
	}
}
