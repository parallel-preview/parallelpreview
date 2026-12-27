package box

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Real screenshot tests: run them in a box with chromium, Xvfb, ffmpeg and xdotool.
//
//	SBX_SHOT_E2E=1 go test ./box/ -run TestShotE2E -v -count=1
//
// They start their own Xvfb (:147, overridable with SBX_SHOT_E2E_DISPLAY): :99 on a shared box has other people's
// windows, which would skew the shots and disturb those people.

// Both pages carry a meta viewport: under mobile emulation a page without one is laid out 980 wide, as phone browsers do.
const shotE2EPage = `<!doctype html><meta charset=utf-8><meta name=viewport content="width=device-width"><title>shot e2e</title>
<style>body{margin:0}#b{display:block;width:100vw;height:100vh;border:0;background:rgb(0,0,255)}#b:hover{background:rgb(255,0,0)}</style>
<button id=b>hover me</button>
<script>
setTimeout(() => { const d = document.createElement('div'); d.id = 'late'; d.textContent = 'late'; document.body.appendChild(d); window.lateReady = true }, 1500)
</script>`

// A page that reports its own errors: console.error, an uncaught exception, an unresolvable domain, a 404 resource.
const shotE2EErrorsPage = `<!doctype html><meta charset=utf-8><title>errors</title><body>errors
<img src="http://psbx-shot-e2e.invalid/logo.png"><img src="/missing.png">
<script>console.log('fine'); console.error('boot failed:', 42); setTimeout(() => { throw new TypeError('late boom') }, 0)</script>`

// A page that keeps changing color: used to check that a tab recording really shows motion.
const shotE2EAnimPage = `<!doctype html><meta charset=utf-8><meta name=viewport content="width=device-width"><title>anim</title>
<body style="margin:0;height:100vh;background:rgb(255,0,0)"><script>let i = 0; setInterval(() => { document.body.style.background = ++i % 2 ? "rgb(0,0,255)" : "rgb(255,0,0)" }, 400)</script>`

const shotE2ELongPage = `<!doctype html><meta charset=utf-8><meta name=viewport content="width=device-width"><body style="margin:0"><div style="height:3000px;background:linear-gradient(red,blue)"></div>`

func shotE2E(t *testing.T) (*httptest.Server, func()) {
	t.Helper()
	if os.Getenv("SBX_SHOT_E2E") == "" {
		t.Skip("set SBX_SHOT_E2E=1 on a box to run")
	}
	// When several people run these tests on the same box at once, each uses their own SBX_SHOT_E2E_DISPLAY (default :147).
	disp := os.Getenv("SBX_SHOT_E2E_DISPLAY")
	if disp == "" {
		disp = ":147"
	}
	xvfb := exec.Command("Xvfb", disp, "-screen", "0", "1280x800x24", "-nolisten", "tcp")
	xvfb.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := xvfb.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		if _, err := os.Stat("/tmp/.X11-unix/X" + strings.TrimPrefix(disp, ":")); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	old := displayNum
	displayNum = disp
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/anim" {
			fmt.Fprint(w, shotE2EAnimPage)
			return
		}
		if r.URL.Path == "/long" {
			fmt.Fprint(w, shotE2ELongPage)
			return
		}
		if r.URL.Path == "/errors" {
			fmt.Fprint(w, shotE2EErrorsPage)
			return
		}
		if r.URL.Path == "/missing.png" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, shotE2EPage)
	}))
	return srv, func() {
		srv.Close()
		displayNum = old
		_ = syscall.Kill(-xvfb.Process.Pid, syscall.SIGKILL)
		_ = xvfb.Wait()
	}
}

func pngSize(t *testing.T, b []byte) (int, int, image.Image) {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return img.Bounds().Dx(), img.Bounds().Dy(), img
}

func isColor(c color.Color, r0, g0, b0 uint32) bool {
	r, g, b, _ := c.RGBA()
	near := func(a, want uint32) bool { return a>>8+20 >= want && a>>8 <= want+20 }
	return near(r, r0) && near(g, g0) && near(b, b0)
}

// target=url: 390 wide means 390 wide (not the headless window minimum of 500); with only width, height follows the
// screen; waitFor waits for an element that appears late.
func TestShotE2EURL(t *testing.T) {
	srv, done := shotE2E(t)
	defer done()
	tmp := t.TempDir()

	shot, err := ScreenshotURL(tmp, URLShotRequest{URL: srv.URL, Width: 390, Height: 844})
	if err != nil {
		t.Fatal(err)
	}
	if w, h, _ := pngSize(t, shot.PNG); w != 390 || h != 844 || shot.Info.Viewport == nil || shot.Info.Viewport.Width != 390 || shot.Info.Viewport.Height != 844 {
		t.Fatalf("390x844 shot is %dx%d, viewport %+v", w, h, shot.Info.Viewport)
	}
	if shot.Info.CapturedAt == "" {
		t.Fatal("capturedAt is missing")
	}

	_, sh := screenDims()
	shot, err = ScreenshotURL(tmp, URLShotRequest{URL: srv.URL, Width: 1280})
	if err != nil {
		t.Fatal(err)
	}
	if w, h, _ := pngSize(t, shot.PNG); w != 1280 || h != sh {
		t.Fatalf("width-only shot is %dx%d, want 1280x%d", w, h, sh)
	}

	shot, err = ScreenshotURL(tmp, URLShotRequest{URL: srv.URL + "/long", Width: 390, FullPage: true, DeviceScaleFactor: 2, Mobile: true})
	if err != nil {
		t.Fatal(err)
	}
	if w, h, _ := pngSize(t, shot.PNG); w != 780 || h < 5000 {
		t.Fatalf("full page at 2x is %dx%d, want 780 wide and the whole 3000px page", w, h)
	}

	start := time.Now()
	shot, err = ScreenshotURL(tmp, URLShotRequest{URL: srv.URL, Width: 390, Height: 844, WaitFor: "#late"})
	if err != nil {
		t.Fatal(err)
	}
	if wf := shot.Info.WaitFor; wf == nil || !wf.Met || wf.WaitedMs < 500 {
		t.Fatalf("waitFor #late: %+v", wf)
	}
	shot, err = ScreenshotURL(tmp, URLShotRequest{URL: srv.URL, WaitFor: "js:window.lateReady === true"})
	if err != nil || !shot.Info.WaitFor.Met {
		t.Fatalf("waitFor js: %+v %v", shot.Info.WaitFor, err)
	}
	if _, err := ScreenshotURL(tmp, URLShotRequest{URL: srv.URL, WaitFor: "div[["}); err == nil || !strings.Contains(err.Error(), "SyntaxError") {
		t.Fatalf("an invalid selector fails at once: %v", err)
	}
	t.Logf("url shots took %s", time.Since(start))

	shots, err := ScreenshotURLs(tmp, []URLShotRequest{{URL: srv.URL, Width: 390}, {URL: srv.URL + "/long", Width: 390}, {URL: "http://127.0.0.1:1/", Width: 390}})
	if err != nil {
		t.Fatal(err)
	}
	if len(shots) != 3 || shots[2].Info.LoadError == "" {
		t.Fatalf("a batch shares one browser and reports the page that did not load: %+v", shots[2].Info)
	}
}

// target=tab: after a phone viewport is applied, the next shot without a width is still a phone (boxd keeps the
// connection open); reset returns to the window size; a shot does not move the mouse, so hover stays. A freshly
// started chromium needs no sleep first: target=tab waits for the debug port.
func TestShotE2ETab(t *testing.T) {
	srv, done := shotE2E(t)
	defer done()
	port, err := freeDebugPort()
	if err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(t.TempDir(), "profile")
	browser := exec.Command("chromium", "--no-sandbox", "--no-first-run", "--disable-gpu", "--user-data-dir="+profile,
		"--window-position=0,0", "--window-size=500,800", fmt.Sprintf("--remote-debugging-port=%d", port), srv.URL)
	browser.Env = append(os.Environ(), "DISPLAY="+displayNum)
	browser.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := browser.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(-browser.Process.Pid, syscall.SIGKILL); _ = browser.Wait() }()

	k := &tabKeeper{}
	defer func() {
		if k.held != nil {
			k.held.c.close()
		}
	}()
	shot, err := k.shot(TabShotRequest{Port: port, Width: 390, Height: 700, DeviceScaleFactor: 2, Mobile: true, WaitFor: "#b"})
	if err != nil {
		t.Fatal(err)
	}
	vp := shot.Info.Viewport
	if w, h, _ := pngSize(t, shot.PNG); w != 780 || h != 1400 || vp == nil || vp.Width != 390 || vp.DevicePixelRatio != 2 || !shot.Info.Tab.Emulated {
		t.Fatalf("phone viewport: png %dx%d viewport %+v tab %+v", w, h, vp, shot.Info.Tab)
	}

	shot, err = k.shot(TabShotRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if vp := shot.Info.Viewport; vp == nil || vp.Width != 390 || !shot.Info.Tab.Emulated {
		t.Fatalf("the phone viewport must still hold on the next call: %+v %+v", vp, shot.Info.Tab)
	}

	// Move the mouse over the button: the shot must show the red hover (no scrolling, no mouse movement). Mobile
	// emulation treats the mouse as a finger with no hover, so switch to a narrow desktop viewport first.
	if _, err := k.shot(TabShotRequest{Width: 390, Height: 700}); err != nil {
		t.Fatal(err)
	}
	cmdEnv := exec.Command("xdotool", "mousemove", "150", "400")
	cmdEnv.Env = append(os.Environ(), "DISPLAY="+displayNum)
	if out, err := cmdEnv.CombinedOutput(); err != nil {
		t.Fatalf("xdotool: %v %s", err, out)
	}
	time.Sleep(300 * time.Millisecond)
	shot, err = k.shot(TabShotRequest{})
	if err != nil {
		t.Fatal(err)
	}
	_, _, img := pngSize(t, shot.PNG)
	if c := img.At(100, 100); !isColor(c, 255, 0, 0) {
		t.Fatalf("the button under the pointer must be captured in its :hover color (red), got %v", c)
	}

	shot, err = k.shot(TabShotRequest{Reset: true})
	if err != nil {
		t.Fatal(err)
	}
	if vp := shot.Info.Viewport; vp == nil || vp.Width < 500 || shot.Info.Tab.Emulated || !shot.Info.Tab.Reset {
		t.Fatalf("reset goes back to the window's own size: %+v %+v", vp, shot.Info.Tab)
	}
}

// stableMs: no shot while the screen is moving, only once it stops; if it never stops, wait up to the limit and say
// it did not settle.
func TestShotE2EStable(t *testing.T) {
	_, done := shotE2E(t)
	defer done()
	sw, sh := screenDims()
	full := WindowGeometry{W: sw, H: sh}

	png, at, st, err := captureStable(full, 300)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Settled || st.StillMs < 300 || at.IsZero() {
		t.Fatalf("an idle screen settles at once: %+v", st)
	}
	if w, h, _ := pngSize(t, png); w != sw || h != sh {
		t.Fatalf("stable shot is %dx%d", w, h)
	}

	// Change the desktop background with xsetroot every 100ms for 1.5 seconds: the shot must wait until it stops.
	stop := make(chan struct{})
	go func() {
		colors := []string{"red", "green", "blue"}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			c := exec.Command("xsetroot", "-solid", colors[i%3])
			c.Env = append(os.Environ(), "DISPLAY="+displayNum)
			_ = c.Run()
			time.Sleep(100 * time.Millisecond)
		}
	}()
	time.AfterFunc(1500*time.Millisecond, func() { close(stop) })
	start := time.Now()
	_, _, st, err = captureStable(full, 500)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Settled || time.Since(start) < 1500*time.Millisecond {
		t.Fatalf("must wait for the changes to stop: %+v after %s", st, time.Since(start))
	}
	t.Logf("settled: %+v after %s", st, time.Since(start))

	// A window larger than the screen: only the part on screen is captured.
	vis, err := clipToScreen(WindowGeometry{X: 0, Y: 0, W: sw + 110, H: sh})
	if err != nil {
		t.Fatal(err)
	}
	png, _, _, err = grabArea(vis, 0)
	if err != nil {
		t.Fatal(err)
	}
	if w, _, _ := pngSize(t, png); w != sw {
		t.Fatalf("clipped window shot is %d wide, want %d", w, sw)
	}
}

// boxd's /shot: the image is returned directly as PNG, and the metadata (capture time, viewport) is in X-Sbx-Shot
// (base64 JSON).
func TestShotE2EHandlerCarriesShotInfo(t *testing.T) {
	srv, done := shotE2E(t)
	defer done()
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest([]ServiceSpec{{Name: "api", Port: freePort(t)}}, ""), http.StatusOK)
	body, _ := json.Marshal(map[string]any{"target": "url", "url": srv.URL, "width": 390, "height": 844})
	req, _ := http.NewRequest(http.MethodPost, api.url+"/shot", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testBoxToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("HTTP %d %s: %.200s", resp.StatusCode, resp.Header.Get("Content-Type"), raw)
	}
	meta, err := base64.StdEncoding.DecodeString(resp.Header.Get("X-Sbx-Shot"))
	if err != nil {
		t.Fatal(err)
	}
	var info ShotInfo
	if err := json.Unmarshal(meta, &info); err != nil || info.CapturedAt == "" || info.Viewport == nil || info.Viewport.Width != 390 {
		t.Fatalf("X-Sbx-Shot: %s %v", meta, err)
	}
	if w, _, _ := pngSize(t, raw); w != 390 {
		t.Fatalf("png is %d wide", w)
	}
	// A copy stays in the box; path is relative to /work so sandbox_pull can fetch it.
	if kept, err := os.ReadFile(filepath.Join(env.box.cfg.WorkDir, info.Path)); err != nil || !bytes.Equal(kept, raw) || !strings.HasPrefix(info.Path, ".sbx/shots/url-") {
		t.Fatalf("the copy at %q: %v", info.Path, err)
	}
}

// Shots carry the errors the page reported itself: target=url collects them from the start of the load; target=tab on
// a tab opened long ago still gets the errors from its load (replayed when the Runtime and Log domains are enabled).
func TestShotE2EPageErrors(t *testing.T) {
	srv, done := shotE2E(t)
	defer done()
	check := func(what string, pe *PageErrors) {
		t.Helper()
		if pe == nil {
			t.Fatalf("%s: no pageErrors", what)
		}
		all := strings.Join(pe.Console, "\n") + "\n" + strings.Join(pe.FailedRequests, "\n")
		for _, want := range []string{"boot failed: 42", "Uncaught TypeError: late boom", "psbx-shot-e2e.invalid/logo.png net::ERR_NAME_NOT_RESOLVED", "/missing.png the server responded with a status of 404"} {
			if !strings.Contains(all, want) {
				t.Errorf("%s: missing %q in\n%s", what, want, all)
			}
		}
		if strings.Contains(all, "fine") {
			t.Errorf("%s: console.log is not an error: %s", what, all)
		}
	}

	shot, err := ScreenshotURL(t.TempDir(), URLShotRequest{URL: srv.URL + "/errors", Width: 390, Height: 600})
	if err != nil {
		t.Fatal(err)
	}
	check("url", shot.Info.PageErrors)
	shot, err = ScreenshotURL(t.TempDir(), URLShotRequest{URL: srv.URL + "/long", Width: 390, Height: 600})
	if err != nil {
		t.Fatal(err)
	}
	if shot.Info.PageErrors != nil {
		t.Fatalf("a clean page has no pageErrors: %+v", shot.Info.PageErrors)
	}

	port, err := freeDebugPort()
	if err != nil {
		t.Fatal(err)
	}
	browser := exec.Command("chromium", "--no-sandbox", "--no-first-run", "--disable-gpu", "--user-data-dir="+filepath.Join(t.TempDir(), "profile"),
		"--window-position=0,0", "--window-size=500,800", fmt.Sprintf("--remote-debugging-port=%d", port), srv.URL+"/errors")
	browser.Env = append(os.Environ(), "DISPLAY="+displayNum)
	browser.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := browser.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(-browser.Process.Pid, syscall.SIGKILL); _ = browser.Wait() }()
	k := &tabKeeper{}
	defer func() {
		if k.held != nil {
			k.held.c.close()
		}
	}()
	// Let the page finish loading and reporting errors before boxd connects: the errors must come from the replay.
	if _, err := k.shot(TabShotRequest{Port: port, WaitFor: "js:document.readyState === 'complete'"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	shot, err = k.shot(TabShotRequest{Port: port})
	if err != nil {
		t.Fatal(err)
	}
	check("tab", shot.Info.PageErrors)
}

// target=window lists every visible window on the screen (id, title, position, process), the captured one first:
// used when wrapping up to check for leftover windows and which to close.
func TestShotE2EWindowList(t *testing.T) {
	_, done := shotE2E(t)
	defer done()
	// When the previous test's Xvfb was killed with SIGKILL its socket file remains and the new Xvfb may not be
	// listening yet: wait until it accepts connections.
	xdo := func(args ...string) ([]byte, error) {
		c := exec.Command("xdotool", args...)
		c.Env = append(os.Environ(), "DISPLAY="+displayNum)
		return c.CombinedOutput()
	}
	waitFor := func(what string, args ...string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; {
			out, err := xdo(args...)
			if err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %v %s", what, err, out)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	waitFor("the display never came up", "getmouselocation")
	xterm := exec.Command("xterm", "-T", "psbx window list", "-geometry", "80x24+10+20")
	xterm.Env = append(os.Environ(), "DISPLAY="+displayNum)
	xterm.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := xterm.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(-xterm.Process.Pid, syscall.SIGKILL); _ = xterm.Wait() }()
	waitFor("xterm never showed", "search", "--onlyvisible", "--name", "psbx window list")
	ws, err := ScreenshotWindow(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(ws.Windows) == 0 {
		t.Fatal("no windows listed")
	}
	w := ws.Windows[0]
	if w.Name != "psbx window list" || w.ID == "" || w.X != ws.Full.X || w.Width != ws.Full.W || w.PID != xterm.Process.Pid {
		t.Fatalf("the captured window comes first, with its name and process: %+v (full %+v, xterm pid %d)", w, ws.Full, xterm.Process.Pid)
	}
}

// record target=tab: records only that page; the video is the viewport times deviceScaleFactor (360x640 at 3x =
// 1080x1920), lasts as long as the real elapsed time, and really shows motion. The viewport cannot change while
// recording, and stays applied after recording.
func TestShotE2ERecordTab(t *testing.T) {
	srv, done := shotE2E(t)
	defer done()
	port, err := freeDebugPort()
	if err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(t.TempDir(), "profile")
	browser := exec.Command("chromium", "--no-sandbox", "--no-first-run", "--disable-gpu", "--user-data-dir="+profile,
		"--window-position=0,0", "--window-size=500,800", fmt.Sprintf("--remote-debugging-port=%d", port), srv.URL+"/anim")
	browser.Env = append(os.Environ(), "DISPLAY="+displayNum)
	browser.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := browser.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(-browser.Process.Pid, syscall.SIGKILL); _ = browser.Wait() }()

	k := &tabKeeper{}
	defer func() {
		if k.held != nil {
			k.held.c.close()
		}
	}()
	r := &Recorder{}
	out := filepath.Join(t.TempDir(), "tab.mp4")
	rec, err := startTabRecording(k, r, out, TabShotRequest{Port: port, Width: 360, Height: 640, DeviceScaleFactor: 3, Mobile: true})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Width != 1080 || rec.Height != 1920 {
		t.Fatalf("video size %dx%d, want 1080x1920", rec.Width, rec.Height)
	}
	if _, err := k.shot(TabShotRequest{Width: 400, Height: 700}); err == nil || !strings.Contains(err.Error(), "being recorded") {
		t.Fatalf("changing the viewport while recording must be refused, got %v", err)
	}
	if _, err := startTabRecording(k, r, out+".2", TabShotRequest{}); err == nil {
		t.Fatal("a second recording must be refused while one is running")
	}
	start := time.Now()
	time.Sleep(3 * time.Second)
	elapsed := time.Since(start).Seconds() // measured up to stop: frames ffmpeg encodes after stopping are not recording time
	if _, _, err := r.Stop(); err != nil {
		t.Fatal(err)
	}

	probe, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width,height:format=duration", "-of", "json", out).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	var meta struct {
		Streams []struct{ Width, Height int } `json:"streams"`
		Format  struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(probe, &meta); err != nil || len(meta.Streams) != 1 {
		t.Fatalf("ffprobe output %s: %v", probe, err)
	}
	var dur float64
	fmt.Sscanf(meta.Format.Duration, "%g", &dur)
	if s := meta.Streams[0]; s.Width != 1080 || s.Height != 1920 {
		t.Fatalf("mp4 is %dx%d, want 1080x1920", s.Width, s.Height)
	}
	if dur < elapsed-0.8 || dur > elapsed+0.3 {
		t.Fatalf("mp4 lasts %.2fs, the recording ran %.2fs", dur, elapsed)
	}
	// The color changes every 400ms: sample a few frames; both red and blue must appear, and each whole frame must be
	// the page (no blank corners).
	colors := map[string]bool{}
	for _, at := range []string{"0.5", "0.9", "1.3", "1.7", "2.1"} {
		frame, err := exec.Command("ffmpeg", "-v", "error", "-ss", at, "-i", out, "-frames:v", "1", "-f", "image2pipe", "-vcodec", "png", "-").Output()
		if err != nil {
			t.Fatalf("frame at %s: %v", at, err)
		}
		_, _, img := pngSize(t, frame)
		for _, pt := range [][2]int{{540, 960}, {2, 2}, {1077, 1917}} {
			c := img.At(pt[0], pt[1])
			switch {
			case isColor(c, 255, 0, 0):
				colors["red"] = true
			case isColor(c, 0, 0, 255):
				colors["blue"] = true
			default:
				t.Fatalf("frame at %ss, pixel %v is %v: the whole frame must be the page", at, pt, c)
			}
		}
	}
	if !colors["red"] || !colors["blue"] {
		t.Fatalf("the page changes colour every 400ms, the video only shows %v", colors)
	}
	if k.recording != nil {
		t.Fatal("stopping must release the tab")
	}
	shot, err := k.shot(TabShotRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if vp := shot.Info.Viewport; vp == nil || vp.Width != 360 || !shot.Info.Tab.Emulated {
		t.Fatalf("the phone viewport must still hold after the recording: %+v %+v", vp, shot.Info.Tab)
	}
}
