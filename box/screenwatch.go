package box

import (
	"bytes"
	"context"
	"fmt"
	"image"
	_ "image/jpeg" // iOS samples are JPEG (psbx-ios screenshotjpeg)
	_ "image/png"  // Android without a scrcpy window: PNG from adb screencap
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

// screenwatch.go — "has the screen changed recently".
//
// screenInUse only says whether something is on screen: a browser left open and untouched all afternoon still counts.
// The app's "AI testing" status needs the AI to still be acting and the screen to actually change, so every 10 seconds
// this grabs a tiny grayscale frame, compares it with earlier ones and records when the last visible change happened.
// Health reports the seconds since then (screenStillSec), and control uses it to tell whether the screen changed in the
// last two minutes.
//
// This sampling is the platform watching, so it must not keep the box from freezing: it does not go through ProcManager
// (procs is not busy), does not touch lastActive (idleSec keeps counting), and its capture command must be recognized by
// platformCapture in activity.go (it is not listed as "what is running now").

const (
	screenWatchInterval = 10 * time.Second
	// 64×40 grayscale = 2560 bytes: on the 1280×800 virtual display each cell averages exactly 20×20 pixels.
	// Small enough that a grab is 2.5 KB and a comparison is ~2,500 subtractions; fine enough that a page change, a dialog
	// or a typed line covers several cells.
	screenSampleW = 64
	screenSampleH = 40
	// screenDiffLevel: a cell's average brightness must differ by more than this (0–255) to count as changed.
	// It filters noise of one or two levels from scaling and anti-aliasing; a character or a button changing color moves a
	// cell by tens.
	screenDiffLevel = 12
	// screenDiffCells: at least this many cells must change for the screen to count as changing. A text cursor is a line
	// 1–2 pixels wide, so a blink touches one or two cells; typing, page changes and button clicks touch at least three.
	screenDiffCells = 3
	// screenGrabMax caps one grab. iOS captures over SSH on the Mac, usually about a second; if it hangs, skip this round rather than run into the next.
	screenGrabMax = 8 * time.Second
	// phoneStatusBarPct: the top percentage of a phone screen that is not compared. The status bar clock ticks every
	// minute and battery and signal change on their own, which is not the AI acting; without cropping it, a box with a
	// phone attached would always have "changed in the last minute".
	// The iOS status bar is 54–59pt of 852–956pt (about 6–7%), Android's 24–32dp of 900+dp (about 3%); 7% covers both.
	phoneStatusBarPct = 7
)

// screenFramesDiffer reports whether two shrunken grayscale frames visibly differ: at least screenDiffCells cells differ
// in brightness by more than screenDiffLevel. Different sizes mean the source changed entirely (no cell-by-cell
// comparison is possible), which counts as changed.
func screenFramesDiffer(a, b []byte) bool {
	if len(a) != len(b) {
		return true
	}
	changed := 0
	for i := range a {
		d := int(a[i]) - int(b[i])
		if d > screenDiffLevel || d < -screenDiffLevel {
			changed++
			if changed >= screenDiffCells {
				return true
			}
		}
	}
	return false
}

// screenWatch holds the comparison reference and the time of the last visible change. It has its own lock: sampling
// runs external programs and must not be tied to b.mu (Health, holding b.mu, only reads the time here and never waits
// on an external program).
type screenWatch struct {
	mu sync.Mutex
	// ref is the frame last counted as a change, not the one from 10 seconds ago: typing accumulates slowly. Typing 5
	// characters into a 16px input touches only 2 cells, so comparing with the previous frame each time, a screen with
	// constant typing would never reach 3 cells; against the reference it reaches 4 cells in the next 10 seconds and
	// counts. A blinking cursor still differs from the reference by only one or two cells and does not count.
	ref        []byte
	lastChange time.Time // zero = not measured yet
}

// observe takes a new sample. The first one (measurement just started) also counts as a change, so seconds are available right away instead of waiting for the next sample.
func (w *screenWatch) observe(frame []byte, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ref == nil || screenFramesDiffer(w.ref, frame) {
		w.ref = frame
		w.lastChange = now
	}
}

// reset clears the state when the screen is not in use: the next measurement starts fresh instead of comparing with a frame from long ago.
func (w *screenWatch) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ref = nil
	w.lastChange = time.Time{}
}

// stillSec returns the seconds from the last change to now, or nil if nothing was measured yet.
func (w *screenWatch) stillSec(now time.Time) *int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lastChange.IsZero() {
		return nil
	}
	s := max(int(now.Sub(w.lastChange).Seconds()), 0)
	return &s
}

// sampleScreen measures once: if the screen is not in use it resets; if the grab fails or has the wrong size it keeps
// the current state. A failed grab must not count as a change, or a still box would look like the AI is acting
// whenever SSH hiccups.
func (b *Box) sampleScreen(inUse bool, grab func() ([]byte, error)) error {
	if !inUse {
		b.screen.reset()
		return nil
	}
	frame, err := grab()
	if err != nil {
		return err
	}
	if len(frame) != screenSampleW*screenSampleH {
		return fmt.Errorf("screen sample is %d bytes, want %d", len(frame), screenSampleW*screenSampleH)
	}
	b.screen.observe(frame, b.now())
	return nil
}

// screenWatchLoop measures every screenWatchInterval until ctx ends.
// "In use" is the same check as Health's screenInUse: a box not in use costs one extra xdotool query and no grab.
func (b *Box) screenWatchLoop(ctx context.Context) {
	t := time.NewTicker(screenWatchInterval)
	defer t.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		dev := b.AttachedScreen()
		err := b.sampleScreen(screenInUse(dev, b.cfg.Display), func() ([]byte, error) { return grabScreenSample(dev) })
		// Log failures only when they start and when they recover: an error every 10 seconds would flood the log.
		if err != nil && !failing {
			log.Printf("[boxd] screen watch: %v", err)
		} else if err == nil && failing {
			log.Printf("[boxd] screen watch: capturing again")
		}
		failing = err != nil
	}
}

// grabScreenSample grabs a 64×40 grayscale frame. Without a phone it is the whole virtual display. With a phone it is
// the phone: for Android with a scrcpy window on X, only that window (local x11grab, no network); for iOS, or when scrcpy
// is not up, it asks the phone for a screenshot.
func grabScreenSample(d deviceScreen) ([]byte, error) {
	if !d.ok() {
		sw, sh := screenDims()
		return runCapture("ffmpeg", screenGrabMax, screenSampleArgs(WindowGeometry{W: sw, H: sh})...)
	}
	if d.platform == platformAndroid {
		if g, err := scrcpyWindow(); err == nil {
			top := g.H * phoneStatusBarPct / 100
			return runCapture("ffmpeg", screenGrabMax, screenSampleArgs(WindowGeometry{X: g.X, Y: g.Y + top, W: g.W, H: g.H - top})...)
		}
	}
	return grabDeviceSample(d)
}

// screenSampleArgs samples a region of the virtual display: one frame, no mouse pointer (where the pointer rests must
// not count as a change), scaled with area averaging to 64×40 grayscale, written as 2560 bytes of rawvideo to stdout with
// no image format. Parts of the region outside the screen are cropped (x11grab fails when grabbing off screen). The
// x11grab in the command is also how activity.go recognizes the platform's own capture.
func screenSampleArgs(g WindowGeometry) []string {
	x0, y0 := max(g.X, 0), max(g.Y, 0)
	sw, sh := screenDims()
	x1, y1 := min(g.X+g.W, sw), min(g.Y+g.H, sh)
	w, h := max(x1-x0, 1), max(y1-y0, 1)
	return []string{"-loglevel", "error", "-f", "x11grab", "-draw_mouse", "0",
		"-video_size", strconv.Itoa(w) + "x" + strconv.Itoa(h),
		"-i", displayNum + "+" + strconv.Itoa(x0) + "," + strconv.Itoa(y0), "-frames:v", "1",
		"-vf", "scale=" + strconv.Itoa(screenSampleW) + ":" + strconv.Itoa(screenSampleH) + ":flags=area",
		"-pix_fmt", "gray", "-f", "rawvideo", "-"}
}

// scrcpyWindow returns the geometry of the window scrcpy mirrors onto the virtual display (startScrcpy titles it Android).
func scrcpyWindow() (WindowGeometry, error) {
	out, err := xdotoolCmd("search", "--onlyvisible", "--name", "^Android$").Output()
	id, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if err != nil || id == "" {
		return WindowGeometry{}, fmt.Errorf("no scrcpy window on the display")
	}
	geo, err := xdotoolCmd("getwindowgeometry", "--shell", id).Output()
	if err != nil {
		return WindowGeometry{}, err
	}
	return parseWindowGeometry(string(geo))
}

// deviceSampleCmd asks the phone for a sample screenshot using the same command as the live stream (on iOS the Mac
// returns a ~200 KB JPEG instead of a 2.9 MB PNG); on Android it is a local adb screencap.
func (d deviceScreen) deviceSampleCmd() []string {
	return d.streamShotCmd().Args
}

// grabDeviceSample asks the phone for a screenshot, then decodes it in boxd, crops the status bar and shrinks it to
// 64×40 grayscale: no extra ffmpeg, only one adb or ssh process moving bytes.
func grabDeviceSample(d deviceScreen) ([]byte, error) {
	argv := d.deviceSampleCmd()
	out, err := runCapture(argv[0], screenGrabMax, argv[1:]...)
	if err != nil {
		return nil, err
	}
	img, _, err := image.Decode(bytes.NewReader(out))
	if err != nil {
		return nil, fmt.Errorf("decode the %s screenshot: %w", d.platform, err)
	}
	return shrinkGray(img, phoneContent(img.Bounds()), screenSampleW, screenSampleH), nil
}

// phoneContent is the part of a phone screenshot below the status bar.
func phoneContent(r image.Rectangle) image.Rectangle {
	r.Min.Y += r.Dy() * phoneStatusBarPct / 100
	return r
}

// shrinkGray shrinks region r of img to w×h grayscale, each cell the average brightness of its block (the same as
// ffmpeg's scale flags=area), so samples from both sources compare against the same thresholds.
func shrinkGray(img image.Image, r image.Rectangle, w, h int) []byte {
	r = r.Intersect(img.Bounds())
	luma := lumaOf(img)
	out := make([]byte, w*h)
	for cy := 0; cy < h; cy++ {
		y0, y1 := r.Min.Y+cy*r.Dy()/h, r.Min.Y+(cy+1)*r.Dy()/h
		for cx := 0; cx < w; cx++ {
			x0, x1 := r.Min.X+cx*r.Dx()/w, r.Min.X+(cx+1)*r.Dx()/w
			var sum, n uint64
			for y := y0; y < y1; y++ {
				for x := x0; x < x1; x++ {
					sum += uint64(luma(x, y))
					n++
				}
			}
			if n > 0 {
				out[cy*w+cx] = byte(sum / n)
			}
		}
	}
	return out
}

// lumaOf returns a function reading a point's brightness (0–255). Decoded JPEGs are YCbCr, whose Y is the brightness,
// read directly; other formats use color.GrayModel's coefficients (a phone screenshot has 2–3 million pixels, so the
// fast path is worth it for iOS's JPEG every 10 seconds).
func lumaOf(img image.Image) func(x, y int) uint32 {
	if m, ok := img.(*image.YCbCr); ok {
		return func(x, y int) uint32 { return uint32(m.Y[m.YOffset(x, y)]) }
	}
	return func(x, y int) uint32 {
		r, g, b, _ := img.At(x, y).RGBA()
		return (19595*r + 38470*g + 7471*b + 1<<15) >> 24
	}
}
