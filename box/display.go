package box

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// display.go: the box's screen. In the image, xvfb.service runs the :99 virtual screen; this takes screenshots and
// recordings with ffmpeg x11grab, and screenshots any URL with headless chromium. Tenants open their own browser or
// Electron on DISPLAY=:99.

// displayNum is the virtual screen. Its size is not fixed: when a person takes over it changes to their device's size (screensize.go).
// It is a variable only for tests on real machines: a shared box's :99 has other people's windows, so screenshot tests start their own Xvfb.
var displayNum = ":99"

// DisplayReady reports whether Xvfb's socket exists.
func DisplayReady() bool {
	_, err := os.Stat("/tmp/.X11-unix/X99")
	return err == nil
}

func ScreenshotScreen() ([]byte, error) {
	return runCapture("ffmpeg", 5*time.Second,
		"-loglevel", "error", "-f", "x11grab", "-video_size", screenSizeArg(), "-i", displayNum,
		"-frames:v", "1", "-f", "image2", "-c:v", "png", "-")
}

// URLShotRequest is one request to shoot a URL. A Width or Height of 0 uses that side of the virtual screen (when only one
// side is given, the other follows the screen); FullPage shoots the whole page; DeviceScaleFactor and Mobile emulate a
// phone; WaitFor is a condition to wait for before shooting (waitConditionJS in fullpage.go).
type URLShotRequest struct {
	URL               string
	Width             int
	Height            int
	FullPage          bool
	DeviceScaleFactor float64
	Mobile            bool
	WaitFor           string
}

// ScreenshotURL opens a URL in headless chromium and takes a PNG.
//
// The size can be set and often needs to be: product pages usually center their content in a narrow card, so shooting
// at 1280 wide and scaling down to a thumbnail leaves only a small blurry patch in the middle; this is also how to see a
// mobile layout. This chromium closes after the shot, so its setDeviceMetricsOverride cannot linger and keep later tests stuck at phone size.
func ScreenshotURL(tmpDir string, req URLShotRequest) (URLShot, error) {
	shots, err := ScreenshotURLs(tmpDir, []URLShotRequest{req})
	if err != nil {
		return URLShot{}, err
	}
	return shots[0], nil
}

// ScreenshotURLs shoots several URLs at once. Those shot the same way (size, full page, phone emulation) are grouped to
// share one chromium process: restarting the browser for each shot takes five minutes for six shots, while one launch
// leaves only the startup cost once.
func ScreenshotURLs(tmpDir string, reqs []URLShotRequest) ([]URLShot, error) {
	if len(reqs) == 0 {
		return nil, fmt.Errorf("no url to capture")
	}
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return nil, err
	}
	out := make([]URLShot, len(reqs))
	type batch struct {
		o   urlShotOpts
		idx []int
	}
	var batches []*batch
	for i, r := range reqs {
		if !strings.HasPrefix(r.URL, "http://") && !strings.HasPrefix(r.URL, "https://") {
			return nil, fmt.Errorf("url must be http(s)://, got %q", r.URL)
		}
		o := urlShotOpts{m: urlViewport(r), fullPage: r.FullPage, waitFor: r.WaitFor}
		var found *batch
		for _, b := range batches {
			if b.o == o {
				found = b
				break
			}
		}
		if found == nil {
			found = &batch{o: o}
			batches = append(batches, found)
		}
		found.idx = append(found.idx, i)
	}
	for _, b := range batches {
		urls := make([]string, len(b.idx))
		for k, i := range b.idx {
			urls[k] = reqs[i].URL
		}
		shots, err := screenshotURLs(tmpDir, urls, b.o)
		if err != nil {
			return nil, err
		}
		for k, i := range b.idx {
			out[i] = shots[k]
		}
	}
	return out, nil
}

// urlViewport is the viewport for shooting a URL: a missing side is filled from that side of the virtual screen.
// Each side is filled on its own, so a width given alone (height is unused with fullPage anyway) is kept: on a portrait
// box a 1280-wide desktop shot stays 1280 wide instead of becoming 500 wide.
func urlViewport(r URLShotRequest) viewportMetrics {
	w, h := r.Width, r.Height
	if w <= 0 || h <= 0 {
		sw, sh := screenDims()
		if w <= 0 {
			w = sw
		}
		if h <= 0 {
			h = sh
		}
	}
	dpr := r.DeviceScaleFactor
	if dpr <= 0 {
		dpr = 1
	}
	return viewportMetrics{Width: w, Height: h, DPR: dpr, Mobile: r.Mobile}
}

func runCapture(bin string, timeout time.Duration, args ...string) ([]byte, error) {
	cmd := exec.Command(bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Env = append(os.Environ(), "DISPLAY="+displayNum)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%s: %w", bin, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return nil, fmt.Errorf("%s: %v: %s", bin, err, tailString(stderr.String(), 400))
		}
	case <-time.After(timeout):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return nil, fmt.Errorf("%s timed out after %s", bin, timeout)
	}
	return stdout.Bytes(), nil
}

func tailString(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

// Recorder manages one recording: a long-lived ffmpeg writes mp4 and is stopped with SIGINT so it finishes writing moov.
type Recorder struct {
	mu        sync.Mutex
	cmd       *exec.Cmd
	path      string
	startedAt time.Time
	// finish runs before stopping: when recording a tab, it stops sending frames and closes ffmpeg's input (tabrecord.go). nil means stop with a signal.
	finish func()
	// position is where in the video the recording is now. For a tab recording it is converted from the frames written to
	// ffmpeg, which is already video time; nil means elapsed time since recording started, with the part ffmpeg missed while
	// starting subtracted at stop (recsteps.go).
	position func() time.Duration
	// note and steps are what this recording tests during the agent's self-test, and each step marked with psbx-mark while recording (recsteps.go).
	note  string
	steps []recStep
}

// errAlreadyRecording: only one recording at a time (screen, tab and iPhone share this recorder).
var errAlreadyRecording = errors.New("already recording")

type RecordingStatus struct {
	Active    bool       `json:"active"`
	StartedAt *time.Time `json:"startedAt,omitempty"`
	File      string     `json:"file,omitempty"`
}

func (r *Recorder) Start(outPath string) error {
	return r.start(outPath, exec.Command("ffmpeg", "-loglevel", "error", "-y",
		"-f", "x11grab", "-framerate", "12", "-video_size", screenSizeArg(), "-i", displayNum,
		"-pix_fmt", "yuv420p", "-movflags", "+faststart", outPath))
}

// StartStep records one step (capture.go). Unlike the recording the agent asks for above, every step is recorded and a
// step can take minutes, so it is 8 fps and compressed harder; enough to see what was clicked and what the page became.
// psbx-rec in the command is the marker activity.go uses to recognize that the platform itself is recording (x11grab is
// recognized anyway; the iOS pipeline relies on the marker).
func (r *Recorder) StartStep(outPath string) error {
	return r.start(outPath, exec.Command("ffmpeg", "-loglevel", "error", "-y",
		"-f", "x11grab", "-framerate", "8", "-video_size", screenSizeArg(), "-i", displayNum,
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "30", "-pix_fmt", "yuv420p",
		"-metadata", "comment="+stepRecMark, "-movflags", "+faststart", outPath))
}

// StartIOSStep is the iPhone version of StartStep (6 fps).
func (r *Recorder) StartIOSStep(outPath string) error {
	return r.start(outPath, exec.Command("bash", "-c", iosStepRecordCmd(outPath)))
}

const stepRecMark = "psbx-rec"

func iosStepRecordCmd(outPath string) string {
	return iosRecordStream(6) + " | ffmpeg -loglevel error -y -use_wallclock_as_timestamps 1 -f mjpeg -i -" +
		" -vf 'scale=trunc(iw/2)*2:trunc(ih/2)*2' -fps_mode cfr -r 6 -c:v libx264 -preset veryfast -crf 30 -pix_fmt yuv420p" +
		" -metadata comment=" + stepRecMark + " -movflags +faststart " + shellQuoteArg(outPath)
}

// StartIOS records the attached iPhone simulator: it runs on a Mac and the box's desktop stays empty throughout, so recording :99 would only capture black.
// It takes the JPEGs streamed by AXe, timestamped by arrival (in practice six to ten a second, not a fixed frame rate), and pads the output to a constant 10 fps.
func (r *Recorder) StartIOS(outPath string) error {
	return r.start(outPath, exec.Command("bash", "-c", iosRecordCmd(outPath)))
}

func iosRecordCmd(outPath string) string {
	return iosRecordStream(10) + " | ffmpeg -loglevel error -y -use_wallclock_as_timestamps 1 -f mjpeg -i -" +
		" -vf 'scale=trunc(iw/2)*2:trunc(ih/2)*2' -fps_mode cfr -r 10 -pix_fmt yuv420p -movflags +faststart " + shellQuoteArg(outPath)
}

func (r *Recorder) start(outPath string, cmd *exec.Cmd) error {
	return r.startWith(outPath, cmd, nil, nil)
}

// startWith is like start, plus what to do before stopping (see finish) and how to measure the video position (see position).
func (r *Recorder) startWith(outPath string, cmd *exec.Cmd, finish func(), position func() time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cmd != nil {
		return fmt.Errorf("%w (%s); stop it first", errAlreadyRecording, r.path)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start recorder: %w", err)
	}
	r.cmd, r.path, r.startedAt, r.finish, r.position = cmd, outPath, time.Now(), finish, position
	r.note, r.steps = "", nil
	return nil
}

// stoppedRecording is a finished recording: the file, its length in seconds, and the self-test note and marked steps (recsteps.go).
type stoppedRecording struct {
	Path        string
	DurationSec int
	Note        string
	Steps       []recStep
	// VideoSec is the video length measured by ffprobe, only measured when steps were marked (0 if it could not be measured).
	VideoSec float64
}

// Stop finishes up and returns the mp4 path and length in seconds.
func (r *Recorder) Stop() (string, int, error) {
	rec, err := r.StopRecording()
	return rec.Path, rec.DurationSec, err
}

// StopRecording finishes up and returns the whole recording, with each step's position aligned to video time.
func (r *Recorder) StopRecording() (stoppedRecording, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cmd == nil {
		return stoppedRecording{}, fmt.Errorf("not recording")
	}
	elapsed := time.Since(r.startedAt)
	rec := stoppedRecording{Path: r.path, DurationSec: int(elapsed.Seconds()), Note: r.note, Steps: r.steps}
	wallClock := r.position == nil
	pgid := r.cmd.Process.Pid
	wait := 8 * time.Second
	if r.finish != nil {
		// Tab recording: stop sending frames and close ffmpeg's input; it encodes what it has, writes moov and exits by itself, with no signal needed.
		r.finish()
		wait = 20 * time.Second
	} else {
		// SIGINT to the whole group: the iOS pipeline is psbx-ios | ffmpeg, and if only the outer bash gets it, ffmpeg does not finish and the mp4 has no moov.
		_ = syscall.Kill(-pgid, syscall.SIGINT)
	}
	done := make(chan struct{})
	go func() { _ = r.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(wait):
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-done
	}
	r.cmd, r.path, r.finish, r.position, r.note, r.steps = nil, "", nil, nil, "", nil
	if len(rec.Steps) > 0 {
		rec.VideoSec = videoSeconds(rec.Path)
		if wallClock {
			alignSteps(rec.Steps, elapsed, rec.VideoSec)
		}
	}
	return rec, nil
}

func (r *Recorder) Status() RecordingStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cmd == nil {
		return RecordingStatus{}
	}
	t := r.startedAt
	return RecordingStatus{Active: true, StartedAt: &t, File: r.path}
}

// WindowGeometry is the position and size (pixels) of a window on the virtual screen.
type WindowGeometry struct {
	X, Y, W, H int
}

// ActiveWindow asks X where the window on screen is, returning an error if there is none.
//
// It cannot use xdotool getactivewindow: that needs _NET_ACTIVE_WINDOW set by a window manager, and on a bare Xvfb
// screen without one it always fails ("no front window found", whatever is open on screen). Instead it asks for the
// visible windows in the X tree and takes the largest, so a browser's main window wins over its 1x1 and 10x10 helper windows.
func ActiveWindow() (WindowGeometry, error) {
	g, _, err := frontWindow(false)
	return g, err
}

// frontWindow picks the largest window like ActiveWindow and also returns every visible window on screen (largest first).
// Only named asks for each window's title and process (two more xdotool calls): the health check only wants to know whether any window exists.
func frontWindow(named bool) (WindowGeometry, []WindowInfo, error) {
	ids, err := visibleWindowIDs()
	if err != nil || len(ids) == 0 {
		return WindowGeometry{}, nil, fmt.Errorf("no window on the display: %w", err)
	}
	wins := describeWindows(ids, named)
	if len(wins) == 0 || wins[0].Width <= 0 || wins[0].Height <= 0 {
		return WindowGeometry{}, nil, fmt.Errorf("found %d windows but none with a usable size", len(ids))
	}
	best := wins[0]
	return WindowGeometry{X: best.X, Y: best.Y, W: best.Width, H: best.Height}, wins, nil
}

// maxListedWindows is the most windows target=window returns.
const maxListedWindows = 20

// WindowInfo is one visible window on screen: its xdotool window id, title, position and size on screen, and the process
// that opened it. A window stays as long as its program runs: check this list at wrap-up for leftovers and close them
// with sandbox_procs stop (for ones started in the background) or xdotool windowkill <id>.
type WindowInfo struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	X      int    `json:"x"`
	Y      int    `json:"y"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	// PID is the process the window reports (_NET_WM_PID); programs that do not report it have none.
	PID int `json:"pid,omitempty"`
}

// describeWindows asks each window's position (and with named, its title and process), largest first, at most maxListedWindows. Windows whose position cannot be read are skipped.
func describeWindows(ids []string, named bool) []WindowInfo {
	var wins []WindowInfo
	for _, id := range ids {
		out, err := xdotoolCmd("getwindowgeometry", "--shell", id).Output()
		if err != nil {
			continue
		}
		g, err := parseWindowGeometry(string(out))
		if err != nil {
			continue
		}
		wi := WindowInfo{ID: id, X: g.X, Y: g.Y, Width: g.W, Height: g.H}
		if !named {
			wins = append(wins, wi)
			continue
		}
		if name, err := xdotoolCmd("getwindowname", id).Output(); err == nil {
			wi.Name = strings.TrimSpace(string(name))
		}
		if pid, err := xdotoolCmd("getwindowpid", id).Output(); err == nil {
			wi.PID, _ = strconv.Atoi(strings.TrimSpace(string(pid)))
		}
		wins = append(wins, wi)
	}
	sort.SliceStable(wins, func(i, j int) bool { return wins[i].Width*wins[i].Height > wins[j].Width*wins[j].Height })
	if len(wins) > maxListedWindows {
		wins = wins[:maxListedWindows]
	}
	return wins
}

// visibleWindowIDs returns the ids of visible, named windows on screen. --name '.' means "a name of at least one
// character": unnamed ones are the browser's own hidden windows, not something on screen.
func visibleWindowIDs() ([]string, error) {
	out, err := xdotoolCmd("search", "--onlyvisible", "--name", ".").Output()
	if err != nil {
		// When nothing is found xdotool exits non-zero; that is not an error but "no windows".
		return nil, nil
	}
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			ids = append(ids, line)
		}
	}
	return ids, nil
}

// parseWindowGeometry reads the output of xdotool getwindowgeometry --shell.
func parseWindowGeometry(out string) (WindowGeometry, error) {
	g := WindowGeometry{X: -1, Y: -1}
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			continue
		}
		switch k {
		case "X":
			g.X = n
		case "Y":
			g.Y = n
		case "WIDTH":
			g.W = n
		case "HEIGHT":
			g.H = n
		}
	}
	if g.W <= 0 || g.H <= 0 || g.X < 0 || g.Y < 0 {
		return WindowGeometry{}, fmt.Errorf("could not read the window geometry: %q", out)
	}
	return g, nil
}

// WindowShot is one target=window shot: Geometry is where the captured area sits on screen (image coordinates plus X, Y
// are screen coordinates). When the window extends past the screen only the on-screen part is captured; Full is the window's actual position and size.
type WindowShot struct {
	PNG      []byte
	At       time.Time
	Geometry WindowGeometry
	Full     WindowGeometry
	Stable   *StableResult
	// Windows is every visible window on screen, with the one shot first.
	Windows []WindowInfo
}

// ScreenshotWindow captures only the top window's area, without the desktop or anything outside it such as the native menu bar.
// It also returns the position: coordinates in the window plus X, Y are screen coordinates, ready to click.
// With stableMs > 0 it waits until the area has not changed for that long before shooting (stable.go).
func ScreenshotWindow(stableMs int) (WindowShot, error) {
	g, wins, err := frontWindow(true)
	if err != nil {
		return WindowShot{}, err
	}
	vis, err := clipToScreen(g)
	if err != nil {
		return WindowShot{}, err
	}
	png, at, st, err := grabArea(vis, stableMs)
	return WindowShot{PNG: png, At: at, Geometry: vis, Full: g, Stable: st, Windows: wins}, err
}

// clipToScreen clips an area to the screen: x11grab fails outright when asked to capture outside it.
// On a 390-wide portrait screen, a Chromium window is at least 500 wide, and a 1280x800 one opened from the desktop example extends far past it.
func clipToScreen(g WindowGeometry) (WindowGeometry, error) {
	sw, sh := screenDims()
	x0, y0 := max(g.X, 0), max(g.Y, 0)
	x1, y1 := min(g.X+g.W, sw), min(g.Y+g.H, sh)
	if x1 <= x0 || y1 <= y0 {
		return WindowGeometry{}, fmt.Errorf("the front window (%dx%d at %d,%d) is outside the %dx%d screen", g.W, g.H, g.X, g.Y, sw, sh)
	}
	return WindowGeometry{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}, nil
}

// grabArea shoots an area of the virtual screen; with stableMs > 0 it waits for it to be still (stable.go). Returns the image and when it was taken.
func grabArea(g WindowGeometry, stableMs int) ([]byte, time.Time, *StableResult, error) {
	if stableMs > 0 {
		png, at, st, err := captureStable(g, stableMs)
		return png, at, &st, err
	}
	png, err := runCapture("ffmpeg", 5*time.Second,
		"-loglevel", "error", "-f", "x11grab",
		"-video_size", fmt.Sprintf("%dx%d", g.W, g.H),
		"-i", fmt.Sprintf("%s+%d,%d", displayNum, g.X, g.Y),
		"-frames:v", "1", "-f", "image2", "-c:v", "png", "-")
	return png, time.Now(), nil, err
}
