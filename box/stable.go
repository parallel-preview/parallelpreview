package box

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

// stable.go — sandbox_shot stableMs: take the shot only after the screen has not changed for N milliseconds (target=screen, window).
//
// A shot taken right as a page switches, a dialog opens or a CSS transition runs often catches a mid-transition frame,
// and the agent cannot know how long to sleep. This runs ffmpeg to grab raw pixels of the region continuously (10 fps)
// and compares each frame to the previous one: up to stableNoisePx changed pixels counts as unchanged (a blinking text
// cursor is about 1×20 pixels and must not keep the screen "moving" forever); after stableMs without change the last
// frame is encoded as PNG. A screen that keeps changing (video, marquee) waits at most stableMaxWait, then the last frame
// is taken and marked as not settled.

const (
	stableMinMs   = 100 // one frame is 100ms; anything shorter is meaningless
	stableMaxMs   = 10000
	stableMaxWait = 20 * time.Second
	stableFPS     = 10
	stableNoisePx = 64
)

// StableResult is the outcome of waiting for stableMs.
type StableResult struct {
	// Settled: the screen had not changed for stableMs when the shot was taken; false means it was still moving at the limit and the last frame was taken.
	Settled  bool  `json:"settled"`
	StillMs  int64 `json:"stillMs"`
	WaitedMs int64 `json:"waitedMs"`
}

func clampStableMs(ms int) time.Duration {
	return time.Duration(min(max(ms, stableMinMs), stableMaxMs)) * time.Millisecond
}

// captureStable grabs region g of the virtual display continuously, waits until it is unchanged for stableMs, and returns that frame as PNG with the time it was grabbed.
func captureStable(g WindowGeometry, stableMs int) ([]byte, time.Time, StableResult, error) {
	need := clampStableMs(stableMs)
	cmd := exec.Command("ffmpeg", "-loglevel", "error", "-f", "x11grab", "-framerate", strconv.Itoa(stableFPS),
		"-video_size", fmt.Sprintf("%dx%d", g.W, g.H), "-i", fmt.Sprintf("%s+%d,%d", displayNum, g.X, g.Y),
		"-f", "rawvideo", "-pix_fmt", "bgr0", "-")
	cmd.Env = append(os.Environ(), "DISPLAY="+displayNum)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, time.Time{}, StableResult{}, err
	}
	if err := cmd.Start(); err != nil {
		return nil, time.Time{}, StableResult{}, fmt.Errorf("ffmpeg: %w", err)
	}
	// If ffmpeg hangs (the display is gone) the read blocks forever: at the deadline kill the whole process group, which ends the read.
	killer := time.AfterFunc(stableMaxWait+10*time.Second, func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	defer func() {
		killer.Stop()
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	}()

	size := g.W * g.H * 4
	last, cur := make([]byte, size), make([]byte, size)
	var start, lastChange, at time.Time
	var res StableResult
	for n := 0; ; n++ {
		if _, err := io.ReadFull(stdout, cur); err != nil {
			return nil, time.Time{}, res, fmt.Errorf("ffmpeg: %v: %s", err, tailString(stderr.String(), 400))
		}
		at = time.Now()
		if n == 0 {
			start, lastChange = at, at
		} else if changedPixels(last, cur, stableNoisePx) > stableNoisePx {
			lastChange = at
		}
		last, cur = cur, last
		res.StillMs = at.Sub(lastChange).Milliseconds()
		res.WaitedMs = at.Sub(start).Milliseconds()
		if at.Sub(lastChange) >= need {
			res.Settled = true
			break
		}
		if at.Sub(start) >= stableMaxWait {
			break
		}
	}
	png, err := encodeBGR0(last, g.W, g.H)
	return png, at, res, err
}

// changedPixels counts pixels that differ between two frames (bgr0, 4 bytes per pixel, the 4th ignored), stopping once it exceeds limit.
// x11grab is lossless: unchanged areas are byte-identical, so even fades that change slightly per frame are counted.
func changedPixels(a, b []byte, limit int) int {
	n := 0
	for i := 0; i+3 < len(a) && i+3 < len(b); i += 4 {
		if a[i] != b[i] || a[i+1] != b[i+1] || a[i+2] != b[i+2] {
			n++
			if n > limit {
				return n
			}
		}
	}
	return n
}

// encodeBGR0 encodes ffmpeg's raw bgr0 pixels as PNG.
func encodeBGR0(raw []byte, w, h int) ([]byte, error) {
	if len(raw) < w*h*4 {
		return nil, fmt.Errorf("frame is %d bytes, want %d", len(raw), w*h*4)
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < w*h; i++ {
		p := raw[i*4 : i*4+4]
		img.Pix[i*4], img.Pix[i*4+1], img.Pix[i*4+2], img.Pix[i*4+3] = p[2], p[1], p[0], 0xff
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// waitDeviceStill is stableMs when a phone is attached: the phone's screen is not on the virtual display, so it uses
// screenwatch sampling (64×40 grayscale compared to a baseline) to wait until it is still, then asks the phone for a screenshot as usual.
func waitDeviceStill(d deviceScreen, stableMs int) StableResult {
	need := clampStableMs(stableMs)
	start := time.Now()
	lastChange := start
	var ref []byte
	var res StableResult
	for {
		frame, err := grabScreenSample(d)
		now := time.Now()
		if err == nil && (ref == nil || screenFramesDiffer(ref, frame)) {
			ref, lastChange = frame, now
		}
		res.StillMs = now.Sub(lastChange).Milliseconds()
		res.WaitedMs = now.Sub(start).Milliseconds()
		if ref != nil && now.Sub(lastChange) >= need {
			res.Settled = true
			return res
		}
		if now.Sub(start) >= stableMaxWait {
			return res
		}
		time.Sleep(200 * time.Millisecond)
	}
}
