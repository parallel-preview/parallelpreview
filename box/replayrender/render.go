// Package replayrender plays an rrweb replay for real on a virtual display: either rendered to mp4 (with the audio
// mixed in), or jumping to given points in time and capturing one JPEG at each.
//
// Browsers and phone apps cannot capture the pixels of another site or of their own screen, so the recorder captures
// only audio and records the page structure with rrweb. Here a separate virtual display (Xvfb) is started, Chromium
// plays the replay at the window size of the recording, and ffmpeg records or captures it. Images and fonts load from
// the URLs in the replay, so callers must call this while those URLs still load (for example boxd renders while the
// box is still up and its scene URLs are alive).
//
// Used by: boxd, to render review toolbar replays to video (including the blur, overlays and skip-inactive of
// control's public API); the video service, to capture frames for the AI (Frames) and to render feedback recordings
// to mp4 (Render).
//
// Time alignment: second 0 of the video is the replay's first event. Recording starts first, and the player page may
// start playing only once frames are coming in; the stretch from the first frame to the start of playback is cut in
// the final re-encode.
package replayrender

import (
	"bufio"
	"compress/gzip"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed assets/player.html assets/rrweb-replay.min.js assets/rrweb-replay.min.css
var assets embed.FS

const fps = 15

// Input is a replay to play.
type Input struct {
	Events []byte // rrweb events (the decompressed JSON array)
	Audio  string // audio file path; empty if none
	// AudioOffset is how much later the audio started than the replay's first event (negative if the audio started earlier).
	AudioOffset time.Duration
	// WorkDir holds Chromium's profile and the recorded video and frames; the caller cleans it up.
	WorkDir string
	// MaxDuration is the longest playback when rendering video; 0 means the replay's length plus 2 minutes. Unused by Frames.
	MaxDuration time.Duration
	// Options is passed to the player page (/options.json); the zero value plays the replay as it is.
	Options Options
}

// Options are the player page's options.
type Options struct {
	// SkipInactive is rrweb Replayer's skip-inactive: stretches with no activity for over 10 seconds are fast-forwarded,
	// making the video shorter.
	SkipInactive bool `json:"skipInactive,omitempty"`
	// BlurSelectors injects "<selector> { filter: blur(8px) !important; }" into the replay's iframe. One invalid CSS
	// selector fails the whole render: better no video than one that leaves unblurred what should be blurred.
	BlurSelectors []string `json:"blurSelectors,omitempty"`
	// Overlays is text laid over the video.
	Overlays []Overlay `json:"overlays,omitempty"`
}

// Overlay shows Text at the bottom of the screen between replay times FromMs and ToMs, with the replay's first event
// at 0 ms. The player page follows the Replayer's current time, so while skip-inactive fast-forwards, overlays follow
// replay time, not video seconds.
type Overlay struct {
	FromMs int64  `json:"fromMs"`
	ToMs   int64  `json:"toMs"`
	Text   string `json:"text"`
}

// playerOptions is the content of /options.json: Options plus the points for Frames (milliseconds on the replay
// timeline, with the first event at 0).
type playerOptions struct {
	Options
	Frames []int64 `json:"frames,omitempty"`
}

// Meta is the largest window during the recording and its first and last times (epoch milliseconds).
type Meta struct {
	Width, Height int
	First, Last   int64
}

// ReadMeta finds the largest window during the recording (rrweb Meta event type 4, and later resizes: type 3 source
// 4) and the first and last times. The virtual display is sized to the largest, and stretches where the window was
// smaller play centered, so nothing is cut off.
func ReadMeta(events []byte) (Meta, error) {
	var list []struct {
		Type      int   `json:"type"`
		Timestamp int64 `json:"timestamp"`
		Data      struct {
			Source int `json:"source"`
			Width  int `json:"width"`
			Height int `json:"height"`
		} `json:"data"`
	}
	if err := json.Unmarshal(events, &list); err != nil {
		return Meta{}, fmt.Errorf("replay is not an rrweb event list: %w", err)
	}
	m := Meta{}
	for _, e := range list {
		if m.First == 0 || (e.Timestamp > 0 && e.Timestamp < m.First) {
			m.First = e.Timestamp
		}
		if e.Timestamp > m.Last {
			m.Last = e.Timestamp
		}
		if (e.Type == 4 || (e.Type == 3 && e.Data.Source == 4)) && e.Data.Width > 0 && e.Data.Height > 0 {
			m.Width, m.Height = max(m.Width, e.Data.Width), max(m.Height, e.Data.Height)
		}
	}
	if m.Width == 0 || m.First == 0 {
		return Meta{}, errors.New("replay has no page size (meta event) or no timestamps")
	}
	return m, nil
}

// Gunzip reads a gzipped replay and errors if it decompresses to more than limit bytes.
func Gunzip(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("replay is not gzip: %w", err)
	}
	defer zr.Close()
	data, err := io.ReadAll(io.LimitReader(zr, limit+1))
	if err != nil {
		return nil, fmt.Errorf("unzip replay: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("replay is too large once unzipped (over %d bytes)", limit)
	}
	return data, nil
}

// canvas sizes the virtual display: phone widths are doubled to stay legible; the width is capped at 2560, and ffmpeg
// needs even sides.
func canvas(width, height int) (w, h, scale int) {
	scale = 1
	if width <= 600 {
		scale = 2
	}
	for width*scale > 2560 && scale > 1 {
		scale--
	}
	w, h = width*scale, height*scale
	if w > 2560 {
		h = h * 2560 / w
		w = 2560
	}
	return w + w%2, h + h%2, scale
}

// audioArgs aligns the audio to the replay timeline: audio that started late is shifted later, audio that started
// early has its head cut.
func audioArgs(audio string, offset time.Duration) []string {
	if audio == "" {
		return nil
	}
	if offset >= 0 {
		return []string{"-itsoffset", seconds(offset), "-i", audio}
	}
	return []string{"-ss", seconds(-offset), "-i", audio}
}

func seconds(d time.Duration) string {
	return strconv.FormatFloat(d.Seconds(), 'f', 3, 64)
}

// finalArgs is the final re-encode: it cuts the part before playback started, mixes in the audio, and makes the file
// playable on the web while downloading.
func finalArgs(raw, audio string, offset, trim time.Duration, out string) []string {
	args := []string{"-y", "-ss", seconds(trim), "-i", raw}
	args = append(args, audioArgs(audio, offset)...)
	args = append(args, "-map", "0:v:0")
	if audio != "" {
		args = append(args, "-map", "1:a:0?", "-c:a", "aac", "-b:a", "96k")
	}
	return append(args, "-vf", "scale=trunc(iw/2)*2:trunc(ih/2)*2", "-c:v", "libx264", "-preset", "veryfast", "-crf", "26",
		"-pix_fmt", "yuv420p", "-movflags", "+faststart", out)
}

// Several replays may render at once on the same machine: X displays are reserved in process first, so two renders
// cannot pick the same number before Xvfb creates its lock file.
var (
	displayMu   sync.Mutex
	displayUsed = map[int]bool{}
)

// Where X keeps its lock files and sockets (tests use a temporary directory).
var xTmpDir = "/tmp"

func displayLockPath(n int) string {
	return filepath.Join(xTmpDir, fmt.Sprintf(".X%d-lock", n))
}

func displaySocketPath(n int) string {
	return filepath.Join(xTmpDir, ".X11-unix", fmt.Sprintf("X%d", n))
}

// reserveDisplay finds an unused X display (:90 to :98; :99 is the box's own screen and is left alone). Call
// releaseDisplay when done.
func reserveDisplay() (int, error) {
	displayMu.Lock()
	defer displayMu.Unlock()
	for n := 90; n < 99; n++ {
		if displayUsed[n] || !clearStaleDisplay(n) {
			continue
		}
		displayUsed[n] = true
		return n, nil
	}
	return 0, errors.New("no free X display for replay rendering")
}

// clearStaleDisplay removes the leftover lock file and socket when no X server is alive on this number, and returns
// true (usable). A lock file whose process is gone means an Xvfb was killed with SIGKILL before it could clean up
// (the same rule X uses for stale locks). Without removing them, the number would count as taken forever, rendering
// would stop once all nine are used, and a stale socket would let the next render start Chromium before Xvfb is up.
func clearStaleDisplay(n int) bool {
	raw, err := os.ReadFile(displayLockPath(n))
	if err == nil {
		pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
		if convErr != nil || pid <= 0 {
			return false
		}
		if alive := syscall.Kill(pid, 0); alive == nil || errors.Is(alive, syscall.EPERM) {
			return false
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	_ = os.Remove(displayLockPath(n))
	_ = os.Remove(displaySocketPath(n))
	return true
}

// stopXvfb stops a render's Xvfb: SIGTERM first so it removes its own lock file and socket, SIGKILL if it has not
// exited after two seconds, then removes whatever is left.
func stopXvfb(cmd *exec.Cmd, display int) {
	_ = cmd.Process.Signal(syscall.SIGTERM)
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		<-exited
	}
	clearStaleDisplay(display)
}

func releaseDisplay(n int) {
	displayMu.Lock()
	delete(displayUsed, n)
	displayMu.Unlock()
}

type server struct {
	mu      sync.Mutex
	events  []byte
	options []byte
	goNow   bool
	ready   chan struct{}
	done    chan struct{}
	fail    chan string
	once    sync.Map
	// frame is called by the player page in Frames once it has stopped on frame i (POST /frame?i=&x=&y=&w=&h=); area is
	// the replay's region on the virtual display (device pixels). The player moves on to the next frame only after nil.
	frame func(i int, area image.Rectangle) error
}

func newServer(events []byte, options playerOptions) *server {
	raw, _ := json.Marshal(options)
	return &server{events: events, options: raw, ready: make(chan struct{}), done: make(chan struct{}), fail: make(chan string, 1)}
}

func (s *server) closeOnce(key string, ch chan struct{}) {
	if _, loaded := s.once.LoadOrStore(key, true); !loaded {
		close(ch)
	}
}

func (s *server) handler() http.Handler {
	files, _ := fs.Sub(assets, "assets")
	mux := http.NewServeMux()
	mux.HandleFunc("/events.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(s.events)
	})
	mux.HandleFunc("/options.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(s.options)
	})
	mux.HandleFunc("/ready", func(w http.ResponseWriter, r *http.Request) { s.closeOnce("ready", s.ready) })
	mux.HandleFunc("/done", func(w http.ResponseWriter, r *http.Request) { s.closeOnce("done", s.done) })
	mux.HandleFunc("/fail", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
		select {
		case s.fail <- string(body):
		default:
		}
	})
	mux.HandleFunc("/frame", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		i, err := strconv.Atoi(q.Get("i"))
		if err != nil || s.frame == nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var box [4]int
		for k, key := range []string{"x", "y", "w", "h"} {
			if box[k], err = strconv.Atoi(q.Get(key)); err != nil {
				http.Error(w, "frame area "+key+" missing", http.StatusBadRequest)
				return
			}
		}
		if err := s.frame(i, image.Rect(box[0], box[1], box[0]+box[2], box[1]+box[3])); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/go", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		ok := s.goNow
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusTooEarly)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.Handle("/", http.FileServer(http.FS(files)))
	return mux
}

func (s *server) start() {
	s.mu.Lock()
	s.goNow = true
	s.mu.Unlock()
}

// RenderTimeout is the longest a replay may take from start of playback to finished encoding: playback takes at most
// maxDuration, followed by a full re-encode (veryfast, roughly a third of the playback time on a small box).
func RenderTimeout(maxDuration time.Duration) time.Duration {
	return maxDuration + maxDuration/2 + 2*time.Minute
}

// player is an open virtual display plus a Chromium player page (first frame drawn, waiting to start). Close it when done.
type player struct {
	srv     *server
	display string
	w, h    int
	closers []func()
}

func (p *player) close() {
	for i := len(p.closers) - 1; i >= 0; i-- {
		p.closers[i]()
	}
}

// openPlayer opens the virtual display (sized to the largest window during the recording, phones doubled) and the
// Chromium player page, and waits for the page to draw the first frame.
func openPlayer(ctx context.Context, in Input, meta Meta, options playerOptions, frame func(i int, area image.Rectangle) error) (*player, error) {
	for _, bin := range []string{"Xvfb", "chromium", "ffmpeg"} {
		if _, err := exec.LookPath(bin); err != nil {
			return nil, fmt.Errorf("replay rendering needs %s: %w", bin, err)
		}
	}
	w, h, scale := canvas(meta.Width, meta.Height)
	p := &player{w: w, h: h}
	display, err := reserveDisplay()
	if err != nil {
		return nil, err
	}
	p.closers = append(p.closers, func() { releaseDisplay(display) })
	p.display = fmt.Sprintf(":%d", display)

	xvfb := exec.CommandContext(ctx, "Xvfb", p.display, "-screen", "0", fmt.Sprintf("%dx%dx24", w, h), "-nolisten", "tcp")
	// On timeout or cancel, SIGTERM first too (so Xvfb removes its own lock file), and SIGKILL only after two seconds.
	xvfb.Cancel = func() error { return xvfb.Process.Signal(syscall.SIGTERM) }
	xvfb.WaitDelay = 2 * time.Second
	if err := xvfb.Start(); err != nil {
		p.close()
		return nil, fmt.Errorf("start Xvfb: %w", err)
	}
	p.closers = append(p.closers, func() { stopXvfb(xvfb, display) })
	if err := waitFor(ctx, 10*time.Second, func() bool {
		_, err := os.Stat(displaySocketPath(display))
		return err == nil
	}); err != nil {
		p.close()
		return nil, fmt.Errorf("Xvfb %s did not come up: %w", p.display, err)
	}

	p.srv = newServer(in.Events, options)
	p.srv.frame = frame
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		p.close()
		return nil, err
	}
	httpSrv := &http.Server{Handler: p.srv.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = httpSrv.Serve(ln) }()
	p.closers = append(p.closers, func() { _ = httpSrv.Close() })

	profile := filepath.Join(in.WorkDir, fmt.Sprintf("chromium-profile-%d", display))
	browser := exec.CommandContext(ctx, "chromium", "--no-sandbox", "--kiosk", "--no-first-run", "--disable-dev-shm-usage",
		"--window-position=0,0", fmt.Sprintf("--window-size=%d,%d", meta.Width, meta.Height), fmt.Sprintf("--force-device-scale-factor=%d", scale),
		"--user-data-dir="+profile, "--hide-scrollbars", "--mute-audio", "--password-store=basic", "--disable-features=Translate,MediaRouter",
		"--disable-background-timer-throttling", "--disable-renderer-backgrounding",
		fmt.Sprintf("http://%s/player.html", ln.Addr().String()))
	browser.Env = append(os.Environ(), "DISPLAY="+p.display)
	if err := browser.Start(); err != nil {
		p.close()
		return nil, fmt.Errorf("start chromium: %w", err)
	}
	p.closers = append(p.closers, func() { _ = browser.Process.Kill(); _ = browser.Wait() })

	select {
	case <-p.srv.ready:
		return p, nil
	case msg := <-p.srv.fail:
		p.close()
		return nil, fmt.Errorf("replay player failed: %s", msg)
	case <-time.After(60 * time.Second):
		p.close()
		return nil, errors.New("replay player did not load in 60s")
	case <-ctx.Done():
		p.close()
		return nil, ctx.Err()
	}
}

// FrameTimeout is the longest Frames may take for n frames: opening the browser and loading the replay, plus waiting
// for each frame to finish loading.
func FrameTimeout(n int) time.Duration {
	return 90*time.Second + time.Duration(n)*10*time.Second
}

// frameCrop is the ffmpeg crop for one frame: only the replay's region (the window at that moment), clipped to the
// virtual display (w×h), at least 2×2.
func frameCrop(area image.Rectangle, w, h int) string {
	area = area.Intersect(image.Rect(0, 0, w, h))
	if area.Dx() < 2 || area.Dy() < 2 {
		area = image.Rect(0, 0, w, h)
	}
	return fmt.Sprintf("crop=%d:%d:%d:%d", area.Dx(), area.Dy(), area.Min.X, area.Min.Y)
}

// Frames captures one JPEG at each of these points on the replay timeline (milliseconds, first event at 0) without
// playing the whole replay: the player page jumps straight to that moment and pauses (rrweb applies every change up
// to it at once), moves animations paused on their first frame to their last, restores scroll positions from the
// scroll anchors, and waits for images and fonts before capturing. Each capture covers only the replay's region, so
// the frame size is the window at that moment and laser-pointer positions in 0–1 line up with the frame. onFrame is
// called for each captured frame (i is the index into at; the jpeg is in in.WorkDir); a frame that cannot be
// captured is an error.
func Frames(ctx context.Context, in Input, at []int64, onFrame func(i int, jpeg string) error) error {
	meta, err := ReadMeta(in.Events)
	if err != nil {
		return err
	}
	if len(at) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, FrameTimeout(len(at)))
	defer cancel()
	var disp string
	var w, h int
	grab := func(i int, area image.Rectangle) error {
		if i < 0 || i >= len(at) {
			return fmt.Errorf("frame %d out of range", i)
		}
		out := filepath.Join(in.WorkDir, fmt.Sprintf("frame-%03d.jpg", i))
		cmd := exec.CommandContext(ctx, "ffmpeg", "-y", "-loglevel", "error", "-f", "x11grab", "-draw_mouse", "0",
			"-video_size", fmt.Sprintf("%dx%d", w, h), "-i", disp, "-vf", frameCrop(area, w, h), "-frames:v", "1", "-q:v", "3", out)
		if output, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("grab frame: %w: %s", err, strings.TrimSpace(string(output)))
		}
		return onFrame(i, out)
	}
	p, err := openPlayer(ctx, in, meta, playerOptions{Options: in.Options, Frames: at}, grab)
	if err != nil {
		return err
	}
	defer p.close()
	disp, w, h = p.display, p.w, p.h
	p.srv.start()
	select {
	case <-p.srv.done:
		return nil
	case msg := <-p.srv.fail:
		return fmt.Errorf("replay player failed: %s", msg)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Render plays a replay at its original speed into an mp4 (with the audio mixed in) and returns the output path in in.WorkDir.
func Render(ctx context.Context, in Input) (string, error) {
	meta, err := ReadMeta(in.Events)
	if err != nil {
		return "", err
	}
	if in.MaxDuration <= 0 {
		in.MaxDuration = time.Duration(meta.Last-meta.First)*time.Millisecond + 2*time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, RenderTimeout(in.MaxDuration))
	defer cancel()
	p, err := openPlayer(ctx, in, meta, playerOptions{Options: in.Options}, nil)
	if err != nil {
		return "", err
	}
	defer p.close()
	srv, disp, w, h := p.srv, p.display, p.w, p.h

	raw := filepath.Join(in.WorkDir, "raw.mp4")
	rec := exec.CommandContext(ctx, "ffmpeg", "-y", "-loglevel", "error", "-progress", "pipe:1", "-stats_period", "0.1",
		"-f", "x11grab", "-draw_mouse", "0", "-framerate", strconv.Itoa(fps), "-video_size", fmt.Sprintf("%dx%d", w, h), "-i", disp,
		"-c:v", "libx264", "-preset", "ultrafast", "-crf", "20", "-pix_fmt", "yuv420p", raw)
	stdin, err := rec.StdinPipe()
	if err != nil {
		return "", err
	}
	progress, err := rec.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := rec.Start(); err != nil {
		return "", fmt.Errorf("start ffmpeg: %w", err)
	}
	firstFrame := make(chan time.Time, 1)
	go func() {
		scanner := bufio.NewScanner(progress)
		sent := false
		for scanner.Scan() {
			line := scanner.Text()
			if !sent && strings.HasPrefix(line, "frame=") {
				if n, _ := strconv.Atoi(strings.TrimPrefix(line, "frame=")); n >= 1 {
					firstFrame <- time.Now().Add(-time.Duration(n) * time.Second / fps)
					sent = true
				}
			}
		}
	}()
	var recStarted time.Time
	select {
	case recStarted = <-firstFrame:
	case <-time.After(15 * time.Second):
		_ = rec.Process.Kill()
		return "", errors.New("ffmpeg captured no frame in 15s")
	}
	playAt := time.Now()
	srv.start()

	select {
	case <-srv.done:
	case msg := <-srv.fail:
		_ = rec.Process.Kill()
		return "", fmt.Errorf("replay player failed: %s", msg)
	case <-time.After(in.MaxDuration):
		// Playback did not finish (for example, a long gap between event times): stop recording here and hand it over anyway.
	case <-ctx.Done():
		_ = rec.Process.Kill()
		return "", ctx.Err()
	}
	time.Sleep(700 * time.Millisecond)
	_, _ = io.WriteString(stdin, "q")
	_ = stdin.Close()
	if err := rec.Wait(); err != nil {
		return "", fmt.Errorf("ffmpeg capture: %w", err)
	}

	out := filepath.Join(in.WorkDir, "replay.mp4")
	trim := playAt.Sub(recStarted)
	if trim < 0 {
		trim = 0
	}
	final := exec.CommandContext(ctx, "ffmpeg", append([]string{"-loglevel", "error"}, finalArgs(raw, in.Audio, in.AudioOffset, trim, out)...)...)
	if output, err := final.CombinedOutput(); err != nil {
		return "", fmt.Errorf("ffmpeg encode: %w: %s", err, strings.TrimSpace(string(output)))
	}
	_ = os.Remove(raw)
	return out, nil
}

func waitFor(ctx context.Context, limit time.Duration, ok func() bool) error {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if ok() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return errors.New("timed out")
}
