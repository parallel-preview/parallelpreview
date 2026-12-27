package box

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"math"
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

// screen.go — takeover: the /_sbx/screen?t=<takeover token> page shows the box screen live (MJPEG, shown
// directly in an <img>) and sends mouse and keyboard input up (POST -> xdotool).
// The token is single use; once exchanged for a session id, that id is passed as ?s=. Control's relay
// connects to screencast and input directly with the boxToken.
// While someone is connected to screencast the box's public state is takeover (it only tells others someone
// is on the screen; nothing is frozen), and the agent's actions continue as usual.
// Read-only viewing (?watch=1) only counts as watchers: it doesn't change state or update lastActive, so the
// app's box list can watch many boxes at once. List thumbnails also pass ?scale=N (1-8, shrink the screen N
// times) and ?fps=F (0.2-10) to save bandwidth.

func (b *Box) mountTakeover(mux *http.ServeMux) {
	mux.HandleFunc("GET /_sbx/screen", b.handleScreenPage)
	mux.HandleFunc("GET /_sbx/screencast", b.handleScreencast)
	mux.HandleFunc("POST /_sbx/input", b.handleInput)
	mux.HandleFunc("POST /_sbx/return", b.handleReturn)
}

func (b *Box) sessionStore() *sessionStore {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sessions
}

// screenAuthed accepts two identities: a takeover session in ?s=, or control's boxToken.
func (b *Box) screenAuthed(r *http.Request) bool {
	if b.isBox(r) {
		return true
	}
	s := b.sessionStore()
	return s != nil && s.Valid(r.URL.Query().Get("s"), b.now())
}

func (b *Box) incWatcher() {
	b.mu.Lock()
	b.watchers++
	b.mu.Unlock()
}

func (b *Box) decWatcher() {
	b.mu.Lock()
	if b.watchers > 0 {
		b.watchers--
	}
	b.mu.Unlock()
}

// Watchers is the number of read-only viewers; counted separately from viewers (takeover) and doesn't affect the box state.
func (b *Box) Watchers() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.watchers
}

func (b *Box) incViewer() {
	b.mu.Lock()
	b.viewers++
	first := b.viewers == 1
	if first {
		b.takeoverSince = b.now()
	}
	b.lastActive = b.now()
	b.mu.Unlock()
	if first {
		// A new takeover: a partial wheel notch left from the previous one must not carry over, or the first scroll is short by a notch (measured at -14 to -120px).
		b.wheel.reset()
	}
	b.poke()
}

func (b *Box) decViewer() {
	b.mu.Lock()
	b.viewers--
	alone := b.viewers == 0
	b.lastActive = b.now()
	b.mu.Unlock()
	b.poke()
	if alone {
		b.restoreScreenWhenAlone()
	}
}

var screenTmpl = template.Must(template.New("screen").Parse(screenPage))

func (b *Box) handleScreenPage(w http.ResponseWriter, r *http.Request) {
	s := b.sessionStore()
	if s == nil {
		http.Error(w, "box not claimed", http.StatusConflict)
		return
	}
	sid, exp, err := s.Redeem(r.URL.Query().Get("t"), b.now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	b.mu.Lock()
	scene := ""
	if b.claim != nil {
		scene = b.claim.SceneHost
	}
	b.mu.Unlock()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = screenTmpl.Execute(w, map[string]any{"BoxID": b.boot.BoxID, "Session": sid, "Exp": exp.UTC().Format(time.RFC3339), "Scene": scene})
}

func (b *Box) handleReturn(w http.ResponseWriter, r *http.Request) {
	s := b.sessionStore()
	if s == nil || !s.Valid(r.URL.Query().Get("s"), b.now()) {
		http.Error(w, ErrTakeoverSession.Error(), http.StatusUnauthorized)
		return
	}
	s.End(r.URL.Query().Get("s"))
	w.WriteHeader(http.StatusNoContent)
}

// handleScreencast streams MJPEG: ffmpeg x11grab -> image2pipe mjpeg, split into JPEGs and wrapped in
// multipart/x-mixed-replace. Reading ffmpeg happens in another goroutine and this one only selects: a client
// disconnect or an invalid session (handed back, takeover ended by control, expired) ends it immediately and
// the viewer count drops to zero, so exec is never held up by a stream nobody is watching.
func (b *Box) handleScreencast(w http.ResponseWriter, r *http.Request) {
	if !b.screenAuthed(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !b.displayReady() && r.URL.Query().Get("source") != "device" && !b.AttachedScreen().ok() {
		http.Error(w, "display :99 not available", http.StatusServiceUnavailable)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no flush", http.StatusInternalServerError)
		return
	}
	watch := r.URL.Query().Get("watch") == "1"
	fps := screencastFPS(r.URL.Query().Get("fps"))
	scale := screencastScale(r.URL.Query().Get("scale"))
	codec := screencastCodec(r.URL.Query().Get("codec"))
	source := ""
	// With a phone attached, send the phone's screen (unless the caller asks for the box desktop): the desktop
	// either doesn't show it or only has the scrcpy mirror. The device decides which codec is possible:
	// Android sends hardware-encoded H.264 directly, iOS can only send screenshots in a row as MJPEG.
	dev := b.AttachedScreen()
	source = pickScreencastSource(r.URL.Query().Get("source"), dev.ok())
	ctx := r.Context()
	var cmd *exec.Cmd
	// resized closes when the box screen changes size (a person taking over resizes it to their device), and
	// capture must restart at the new size. A phone screen doesn't change, so nil never fires. It must be taken
	// before building the ffmpeg arguments so a change in between isn't missed.
	var resized <-chan struct{}
	switch {
	case source == "device":
		if !dev.ok() {
			http.Error(w, "no device attached", http.StatusConflict)
			return
		}
		cmd, codec = dev.streamCmd(codec, fps, scale)
	default:
		resized = displayChanged()
		cmd = desktopCaptureCmd(codec, fps, scale)
	}
	cur, err := startCapture(ctx, cmd, codec, source)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer func() { cur.stop() }()
	if source == "device" && dev.platform == platformIOS && fps >= 5 {
		if err := prepareIOSInput(dev.serial); err != nil {
			http.Error(w, "prepare iPhone input: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		go keepIOSInputWarm(ctx, dev.serial)
	}
	if watch {
		b.incWatcher()
		defer b.decWatcher()
	} else {
		b.incViewer()
		defer b.decViewer()
	}

	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=sbxframe")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	// These headers are authoritative for what is sent: control passes them on so the client knows how to decode.
	w.Header().Set("X-Sbx-Source", source)
	w.Header().Set("X-Sbx-Codec", codec)
	w.WriteHeader(http.StatusOK)
	// Send the headers now instead of waiting for the first frame: with a still phone screen the first frame
	// can take a long time. Until control has the headers it can't tell the person "connected", nor notice when
	// they close the page, so the stream would hang, the viewer count would never drop to zero, and the box
	// would keep thinking someone is on the screen and never freeze.
	flusher.Flush()

	// restart restarts capture at the new screen size on the same connection: the new H.264 segment starts with a keyframe (with a new SPS), and the client resizes accordingly.
	restart := func() bool {
		resized = displayChanged()
		cur.stop()
		next, err := startCapture(ctx, desktopCaptureCmd(codec, fps, scale), codec, source)
		if err != nil {
			log.Printf("[boxd] screencast restart after resize: %v", err)
			return false
		}
		cur = next
		return true
	}
	// ime=1: the person taking over needs to know whether the focused element in the box accepts text (to pop
	// up the keyboard on a phone; see ime.go). A JSON part is sent between frames; a control that doesn't pass
	// this parameter never receives parts it doesn't recognize.
	var imeChanged <-chan struct{}
	sendIME := func() bool {
		editable, next := imeSnapshot()
		imeChanged = next
		return writePart(w, flusher, "application/json", []byte(fmt.Sprintf(`{"type":"ime","editable":%t}`, editable))) == nil
	}
	if r.URL.Query().Get("ime") == "1" && source != "device" && !watch {
		if !sendIME() {
			return
		}
	}
	sid := r.URL.Query().Get("s")
	viaSession := !b.isBox(r) && !watch
	check := time.NewTicker(250 * time.Millisecond)
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-imeChanged:
			if !sendIME() {
				return
			}
		case <-check.C:
			if viaSession {
				s := b.sessionStore()
				if s == nil || !s.Valid(sid, b.now()) {
					return
				}
			}
		case <-resized:
			if !restart() {
				return
			}
		case one, ok := <-cur.frames:
			// H.264 frames depend on each other, and dropping any one breaks decoding after it; only independent JPEGs can drop old frames.
			if ok && codec != "h264" {
				one, ok = newestFrame(one, cur.frames)
			}
			if !ok {
				// Right after the screen shrinks, the old-size x11grab reads outside the screen and exits: that means resize, not end of stream.
				if resized == nil {
					return
				}
				select {
				case <-resized:
					if !restart() {
						return
					}
					continue
				case <-time.After(time.Second):
					return
				case <-ctx.Done():
					return
				}
			}
			if writePart(w, flusher, partType(codec), one) != nil {
				return
			}
		}
	}
}

// writePart sends one multipart part and flushes immediately. Every part carries Content-Length: control reads by it instead of waiting for the next boundary.
func writePart(w io.Writer, flusher http.Flusher, contentType string, body []byte) error {
	if _, err := fmt.Fprintf(w, "--sbxframe\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n", contentType, len(body)); err != nil {
		return err
	}
	if _, err := w.Write(body); err != nil {
		return err
	}
	if _, err := w.Write([]byte("\r\n")); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

// desktopCaptureCmd is the ffmpeg that captures the box's virtual display at its current size.
func desktopCaptureCmd(codec string, fps float64, scale int) *exec.Cmd {
	if codec == "h264" {
		return exec.Command("ffmpeg", h264Args(fps, scale)...)
	}
	return exec.Command("ffmpeg", screencastArgs(fps, scale)...)
}

// capture is one capture run: the process, plus the goroutine splitting its output into frames.
type capture struct {
	cmd    *exec.Cmd
	frames chan []byte
	cancel context.CancelFunc
}

func startCapture(ctx context.Context, cmd *exec.Cmd, codec, source string) (*capture, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	cctx, cancel := context.WithCancel(ctx)
	c := &capture{cmd: cmd, frames: make(chan []byte, 4), cancel: cancel}
	switch {
	case codec == "h264" && source == "device":
		go splitDeviceAccessUnits(cctx, stdout, c.frames, deviceFrameIdle)
	case codec == "h264":
		go splitAccessUnits(cctx, stdout, c.frames)
	default:
		go readJPEGFrames(cctx, stdout, c.frames)
	}
	return c, nil
}

// stop kills the whole process group (device commands run adb and ffmpeg under bash) and ends the frame-splitting goroutine.
func (c *capture) stop() {
	c.cancel()
	if c.cmd.Process != nil {
		_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
	}
	_ = c.cmd.Wait()
}

// newestFrame drops queued older frames and keeps only the newest.
// On a slow link (takeover sends full 1280x800 JPEGs, several hundred KB per second), sending in order would
// show a screen several seconds old; only the newest frame matters. It returns false if the channel is closed.
func newestFrame(current []byte, frames <-chan []byte) ([]byte, bool) {
	for {
		select {
		case newer, ok := <-frames:
			if !ok {
				return current, false
			}
			current = newer
		default:
			return current, true
		}
	}
}

// readJPEGFrames splits ffmpeg's stdout into JPEGs (FFD8 to FFD9), sends them to a channel, and closes the channel at EOF.
// h264Args — low-latency x264 settings:
//
//	zerolatency and no B-frames (bf 0): the encoder doesn't wait for future frames; each frame goes out as made.
//	A keyframe every 2 seconds (g = fps*2): a new viewer waits at most 2 seconds for a decodable picture.
//	preset veryfast rather than ultrafast: measured on a box with the same UI-like screen (mostly still, one
//	moving area), 6 seconds were 11 KB with ultrafast, 4 KB with veryfast and 408 KB as MJPEG; even in the
//	worst case where every pixel changes every frame, ultrafast is larger than MJPEG (2425 vs 2287 KB) while
//	veryfast is 1444 KB.
//	crf 26 with a 3M cap: bounds the worst case so one box can't flood the relay.
//	repeat-headers: resend SPS/PPS before every keyframe so viewers joining midway can decode.
//	aud: insert an AUD NAL before every access unit so frames can be split without parsing NAL types.
func h264Args(fps float64, scale int) []string {
	every := int(math.Ceil(grabMinFPS / fps))
	args := []string{"-loglevel", "error", "-f", "x11grab",
		"-framerate", strconv.FormatFloat(fps*float64(every), 'f', -1, 64), "-video_size", screenSizeArg(), "-i", displayNum}
	var filters []string
	if every > 1 {
		filters = append(filters, fmt.Sprintf(`select='not(mod(n\,%d))'`, every))
	}
	if scale > 1 {
		// H.264 width and height must be even; -2 lets ffmpeg round them.
		filters = append(filters, fmt.Sprintf("scale=iw/%d:-2", scale))
	}
	if len(filters) > 0 {
		args = append(args, "-vf", strings.Join(filters, ","))
	}
	gop := int(math.Round(fps * 2))
	if gop < 1 {
		gop = 1
	}
	return append(args,
		"-threads", "1", "-fps_mode", "passthrough",
		"-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency",
		"-pix_fmt", "yuv420p", "-bf", "0", "-g", strconv.Itoa(gop),
		"-crf", "26", "-maxrate", "3M", "-bufsize", "1M",
		"-x264-params", "repeat-headers=1:aud=1",
		"-f", "h264", "-")
}

// partType is the type of a multipart part: a JPEG, or an H.264 access unit.
func partType(codec string) string {
	if codec == "h264" {
		return "video/h264"
	}
	return "image/jpeg"
}

// aud is the leading bytes of an access unit delimiter: a start code plus NAL type 9.
var audStart = []byte{0, 0, 0, 1, 9}

// splitAccessUnits splits an Annex-B byte stream into access units (one frame each).
// It splits on the AUDs ffmpeg inserts, without parsing NAL types; anything before the first AUD is dropped.
func splitAccessUnits(ctx context.Context, stdout io.Reader, frames chan<- []byte) {
	defer close(frames)
	reader := bufio.NewReaderSize(stdout, 1<<20)
	var acc []byte
	buf := make([]byte, 64<<10)
	started := false
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			acc = append(acc, buf[:n]...)
			for {
				// Find the next AUD: the current unit starts at acc[0] and ends just before the next AUD.
				next := bytes.Index(acc[min(len(acc), 1):], audStart)
				if next < 0 {
					break
				}
				next++
				one := acc[:next]
				acc = acc[next:]
				if !started {
					// Not yet aligned to the first AUD: drop the leading garbage.
					if !bytes.HasPrefix(one, audStart) {
						started = bytes.HasPrefix(acc, audStart)
						continue
					}
					started = true
				}
				out := make([]byte, len(one))
				copy(out, one)
				select {
				case frames <- out:
				case <-ctx.Done():
					return
				}
			}
		}
		if err != nil {
			// End of stream: no AUD follows the last access unit, so send it here.
			if started && len(acc) > 0 {
				out := make([]byte, len(acc))
				copy(out, acc)
				select {
				case frames <- out:
				case <-ctx.Done():
				}
			}
			return
		}
	}
}

func readJPEGFrames(ctx context.Context, stdout io.Reader, frames chan<- []byte) {
	defer close(frames)
	reader := bufio.NewReaderSize(stdout, 1<<20)
	var frame []byte
	buf := make([]byte, 32<<10)
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			frame = append(frame, buf[:n]...)
			for {
				end := indexJPEGEnd(frame)
				if end < 0 {
					break
				}
				one := frame[:end]
				frame = frame[end:]
				start := indexJPEGStart(one)
				if start < 0 {
					continue
				}
				out := make([]byte, end-start)
				copy(out, one[start:])
				select {
				case frames <- out:
				case <-ctx.Done():
					return
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func indexJPEGStart(b []byte) int {
	for i := 0; i+1 < len(b); i++ {
		if b[i] == 0xFF && b[i+1] == 0xD8 {
			return i
		}
	}
	return -1
}

// indexJPEGEnd returns the offset just past the end of a JPEG (the byte after FFD9), or -1 if not found.
func indexJPEGEnd(b []byte) int {
	for i := 2; i+1 < len(b); i++ {
		if b[i] == 0xFF && b[i+1] == 0xD9 {
			return i + 2
		}
	}
	return -1
}

type inputMsg struct {
	Kind      string   `json:"kind"`
	NX        float64  `json:"nx"`
	NY        float64  `json:"ny"`
	Button    int      `json:"button"`
	DY        float64  `json:"dy"`
	Key       string   `json:"key"`
	Text      string   `json:"text"`
	Modifiers []string `json:"modifiers"`
	// W and H are for kind "screen": the size of the taking-over person's own screen (CSS pixels), which the box screen is resized to.
	W int `json:"w"`
	H int `json:"h"`
}

// modifierPrefix turns KeyboardEvent modifiers into an xdotool prefix (ctrl+shift+).
func modifierPrefix(mods []string) string {
	names := map[string]string{"Control": "ctrl", "Alt": "alt", "Shift": "shift", "Meta": "super"}
	out := ""
	for _, m := range mods {
		if n := names[m]; n != "" {
			out += n + "+"
		}
	}
	return out
}

var keysymMap = map[string]string{
	"Enter": "Return", "Backspace": "BackSpace", "Tab": "Tab", "Escape": "Escape",
	"ArrowUp": "Up", "ArrowDown": "Down", "ArrowLeft": "Left", "ArrowRight": "Right",
	"Delete": "Delete", "Home": "Home", "End": "End", "PageUp": "Prior", "PageDown": "Next",
	" ": "space",
}

// InputCommand turns one input message into xdotool arguments; unknown messages return nil, the wheel goes
// through WheelCommand and typing (text) through textTyper.
// Clicks always pass --delay 0: by default xdotool waits 100ms per click (measured on a box: click 1 takes
// 101ms and click --repeat 10 takes 1003ms; with --delay 0 they take 1 and 3ms). During takeover every input
// is one xdotool run, and that 100ms backs messages up: scrolling stalls, then jumps all at once when the
// queue drains.
func InputCommand(m inputMsg) []string {
	sw, sh := screenDims()
	x := int(m.NX * float64(sw))
	y := int(m.NY * float64(sh))
	switch m.Kind {
	case "move":
		return []string{"mousemove", strconv.Itoa(x), strconv.Itoa(y)}
	case "click":
		return []string{"mousemove", strconv.Itoa(x), strconv.Itoa(y), "click", "--delay", "0", inputButton(m)}
	case "down", "up":
		// Press and release are sent separately: moves in between are a drag, and holding still is a long press.
		action := "mousedown"
		if m.Kind == "up" {
			action = "mouseup"
		}
		return []string{"mousemove", strconv.Itoa(x), strconv.Itoa(y), action, inputButton(m)}
	case "key":
		ks := keysymMap[m.Key]
		if mods := modifierPrefix(m.Modifiers); mods != "" {
			if ks == "" && len([]rune(m.Key)) == 1 {
				ks = m.Key
			}
			if ks == "" {
				return nil
			}
			return []string{"key", mods + ks}
		}
		if ks != "" {
			return []string{"key", ks}
		}
		if len(m.Key) == 1 {
			return []string{"type", "--", m.Key}
		}
		return nil
	}
	return nil
}

// wheelNotchPx is how many pixels one wheel notch scrolls in the box's Chromium (measured).
const wheelNotchPx = 120

// maxWheelNotches is the most notches one message scrolls.
const maxWheelNotches = 10

// wheelCarry accumulates wheel movement in desktop pixels (positive is down) into whole notches; the remainder carries to the next message.
type wheelCarry struct {
	mu  sync.Mutex
	rem float64
}

// add adds a movement in desktop pixels and returns the notches to scroll now (positive is down).
func (c *wheelCarry) add(dy float64) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	limit := float64(maxWheelNotches * wheelNotchPx)
	total := math.Max(-limit, math.Min(limit, c.rem+dy))
	n := math.Trunc(total / wheelNotchPx)
	c.rem = total - n*wheelNotchPx
	return int(n)
}

// reset drops the partial-notch remainder.
func (c *wheelCarry) reset() {
	c.mu.Lock()
	c.rem = 0
	c.mu.Unlock()
}

// inputButton is the xdotool button number (1 left, 2 middle, 3 right); missing or unknown means left.
func inputButton(m inputMsg) string {
	if m.Button < 1 || m.Button > 3 {
		return "1"
	}
	return strconv.Itoa(m.Button)
}

// WheelCommand turns wheel notches into xdotool arguments (positive is down); 0 notches returns nil.
func WheelCommand(m inputMsg, notches int) []string {
	if notches == 0 {
		return nil
	}
	btn := "5"
	if notches < 0 {
		btn = "4"
		notches = -notches
	}
	sw, sh := screenDims()
	x := int(m.NX * float64(sw))
	y := int(m.NY * float64(sh))
	return []string{"mousemove", strconv.Itoa(x), strconv.Itoa(y), "click", "--repeat", strconv.Itoa(notches), "--delay", "0", btn}
}

func (b *Box) handleInput(w http.ResponseWriter, r *http.Request) {
	if !b.screenAuthed(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var m inputMsg
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		http.Error(w, "bad input", http.StatusBadRequest)
		return
	}
	b.touch()
	if m.Kind == "screen" {
		b.handleScreenSize(w, m)
		return
	}
	// When the screen comes from a phone, input goes to the phone too: coordinates are relative to the screen
	// the person sees, and clicking the box desktop with them would land on empty space outside the phone window.
	if b.sendDeviceInput(m) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// Typing can't be done with one xdotool run: characters not on the keymap must first be mapped to a spare keycode (typetext.go), or CJK characters get dropped.
	if m.Kind == "text" {
		b.typer.Type(m.Text)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var args []string
	if m.Kind == "wheel" {
		_, sh := screenDims()
		args = WheelCommand(m, b.wheel.add(m.DY*float64(sh)))
	} else {
		args = InputCommand(m)
	}
	if args != nil {
		xdotool(args...)
	}
	w.WriteHeader(http.StatusNoContent)
}

func absf(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

// xdotoolCmd builds an xdotool command with DISPLAY set. boxd is started by systemd with no DISPLAY in its
// environment, and without it xdotool can't reach X, with an error that looks like "no window on screen",
// hiding the real cause. The locale is also pinned to UTF-8: xdotool type splits characters by locale, and
// under the C locale non-ASCII text fails with "Invalid multi-byte sequence" and nothing after it is typed.
func xdotoolCmd(args ...string) *exec.Cmd {
	return xCmd("xdotool", args...)
}

func xdotool(args ...string) {
	if err := xdotoolCmd(args...).Run(); err != nil {
		log.Printf("[boxd] xdotool %v: %v", args, err)
	}
}

const screenPage = `<!doctype html><html lang="zh-Hant"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>接手 {{.BoxID}}</title>
<style>
 html,body{margin:0;height:100%;background:#111;overflow:hidden;font:13px system-ui,sans-serif;color:#ddd}
 #bar{position:fixed;top:0;left:0;right:0;height:36px;display:flex;align-items:center;gap:12px;padding:0 12px;background:#1c1c1e;z-index:10}
 #bar b{color:#fff}
 #dot{width:8px;height:8px;border-radius:50%;background:#4ade80;display:inline-block}
 #dot.off{background:#888}
 #ret{margin-left:auto;background:#2563eb;color:#fff;border:0;border-radius:6px;padding:6px 12px;font:inherit;cursor:pointer}
 #ret:disabled{background:#444;cursor:default}
 #stage{position:absolute;top:36px;left:0;right:0;bottom:0;display:flex;align-items:center;justify-content:center}
 #screen{max-width:100%;max-height:100%;object-fit:contain;cursor:crosshair;background:#000}
 #ime{position:fixed;opacity:0;pointer-events:none;left:-9999px}
</style></head><body>
<div id="bar"><span id="dot"></span><b>接手 {{.BoxID}}</b><span id="hint">點畫面操作，直接打字。你連著的時候 agent 的命令會暫停。</span><button id="ret">交還給 agent</button></div>
<div id="stage"><img id="screen" src="" alt="loading"></div>
<textarea id="ime" autocapitalize="off" autocorrect="off" spellcheck="false"></textarea>
<script>
(function(){
  var s = {{.Session}};
  var img = document.getElementById('screen');
  var ime = document.getElementById('ime');
  var ret = document.getElementById('ret');
  var dot = document.getElementById('dot');
  var hint = document.getElementById('hint');
  var ended = false;
  img.src = '/_sbx/screencast?s=' + encodeURIComponent(s);
  function pt(e){
    var r = img.getBoundingClientRect();
    var scale = Math.min(r.width/img.naturalWidth, r.height/img.naturalHeight) || 1;
    var dw = img.naturalWidth*scale, dh = img.naturalHeight*scale;
    var ox = r.left + (r.width-dw)/2, oy = r.top + (r.height-dh)/2;
    var nx = (e.clientX-ox)/dw, ny = (e.clientY-oy)/dh;
    return {nx:nx, ny:ny, dh:dh, inside: nx>=0&&ny>=0&&nx<=1&&ny<=1};
  }
  function send(o){ if(ended) return; fetch('/_sbx/input?s='+encodeURIComponent(s), {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify(o)}); }
  var lastMove = 0;
  img.addEventListener('mousemove', function(e){ var now=Date.now(); if(now-lastMove<60)return; lastMove=now; var p=pt(e); if(p.inside) send({kind:'move',nx:p.nx,ny:p.ny}); });
  img.addEventListener('mousedown', function(e){ e.preventDefault(); var p=pt(e); if(p.inside){ ime.focus(); send({kind:'click',nx:p.nx,ny:p.ny,button:e.button===2?3:e.button===1?2:1}); } });
  img.addEventListener('contextmenu', function(e){ e.preventDefault(); });
  img.addEventListener('wheel', function(e){ e.preventDefault(); var p=pt(e); if(!p.inside) return; var dy=e.deltaMode===2?e.deltaY:e.deltaY*(e.deltaMode===1?16:1)/p.dh; send({kind:'wheel',nx:p.nx,ny:p.ny,dy:dy}); }, {passive:false});
  window.addEventListener('keydown', function(e){
    if(ended) return;
    if(e.metaKey||e.ctrlKey||e.altKey) return;
    if(e.key.length===1){ e.preventDefault(); send({kind:'text',text:e.key}); }
    else { e.preventDefault(); send({kind:'key',key:e.key}); }
  });
  function finish(){
    ended = true; ret.disabled = true; dot.className = 'off';
    hint.textContent = '已交還，agent 的命令恢復執行。這一頁可以關掉。';
    img.src = '';
  }
  ret.addEventListener('click', function(){ fetch('/_sbx/return?s='+encodeURIComponent(s), {method:'POST'}).then(finish, finish); });
  window.addEventListener('pagehide', function(){ if(!ended && navigator.sendBeacon) navigator.sendBeacon('/_sbx/return?s='+encodeURIComponent(s)); });
})();
</script></body></html>`

// screencastFPS clamps ?fps= to 0.2-10; missing or invalid means the default 5.
func screencastFPS(raw string) float64 {
	if raw == "" {
		return 5
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v < 0.2 || v > 10 {
		return 5
	}
	return v
}

// grabMinFPS is the minimum rate x11grab captures at.
const grabMinFPS = 10

// deviceH264Cmd takes the H.264 an attached Android device emits as-is, with no decoding or re-encoding.
// The desktop path is: hardware-encoded H.264 on the device -> scrcpy decodes -> drawn into an Xvfb window
// -> x11grab captures the whole screen -> re-encoded. That films something that is already video, adding a
// decode, an encode and a frame of latency for nothing.
//
// screenrecord stops by itself after at most 180 seconds per segment, so it runs in a loop; every segment
// starts with SPS/PPS and a keyframe, so they join cleanly. Frames are split directly by
// splitDeviceAccessUnits without ffmpeg in between: an ffmpeg stage inserting AUDs buffers several seconds
// of frames before emitting anything, and screenrecord sends nothing while the phone screen is still, so the
// person taking over would be stuck on the connecting screen forever.
func deviceH264Cmd(serial string, scale int) string {
	w, h, ok := deviceSize(serial)
	size := ""
	bitrate := 8000000
	if ok {
		// The phone's native resolution is too high for the emulator's encoder: measured on a Pixel 9
		// (1080x2424), full resolution gives only 10 fps (12.5 fps even at 12 Mbps), while half size gives
		// 26 fps with less traffic (63 vs 73 KB/s). Frame rate is bound by resolution, not bitrate. Shrink the
		// long edge to 1280 or less, then apply scale.
		if scale > 1 {
			w, h = w/scale, h/scale
		}
		for maxEdge(w, h) > deviceMaxEdge {
			w, h = w/2, h/2
		}
		w, h = even(w), even(h)
		size = fmt.Sprintf(" --size %dx%d", w, h)
		bitrate = clampInt(w*h*8000000/(1080*2400), 1500000, 12000000)
	}
	return "while adb -s " + shellQuote(serial) + " exec-out screenrecord --output-format=h264" +
		" --bit-rate " + strconv.Itoa(bitrate) + size + " -; do :; done"
}

// deviceMaxEdge caps the long edge of the phone screen sent out.
const deviceMaxEdge = 1280

func maxEdge(w, h int) int {
	if w > h {
		return w
	}
	return h
}

// even rounds a length down to even: H.264 width and height can't be odd.
func even(n int) int {
	if n < 2 {
		return 2
	}
	return n - n%2
}

// screencastSource reads ?source=: device is the attached phone, screen is the box's virtual display; if
// absent it returns "" and pickScreencastSource decides (the phone when one is attached).
func screencastSource(raw string) string {
	switch raw {
	case "device":
		return "device"
	case "":
		return ""
	default:
		return "screen"
	}
}

// pickScreencastSource decides what the stream captures: the caller's choice if given, otherwise the phone when one is attached.
func pickScreencastSource(raw string, hasDevice bool) string {
	if s := screencastSource(raw); s != "" {
		return s
	}
	if hasDevice {
		return "device"
	}
	return "screen"
}

// screencastCodec reads ?codec=: h264 or mjpeg (default).
// Every MJPEG frame is a full JPEG and uses full bandwidth even on a still screen; H.264 has P-frames and
// uses almost no bits when nothing moves.
func screencastCodec(raw string) string {
	if raw == "h264" {
		return "h264"
	}
	return "mjpeg"
}

// screencastArgs are the ffmpeg arguments: capture runs at an integer multiple of fps (at least grabMinFPS),
// select keeps one frame in N so the output has the requested fps; the encoder is single-threaded.
func screencastArgs(fps float64, scale int) []string {
	every := int(math.Ceil(grabMinFPS / fps))
	args := []string{"-loglevel", "error", "-f", "x11grab",
		"-framerate", strconv.FormatFloat(fps*float64(every), 'f', -1, 64), "-video_size", screenSizeArg(), "-i", displayNum}
	var filters []string
	if every > 1 {
		filters = append(filters, fmt.Sprintf(`select='not(mod(n\,%d))'`, every))
	}
	if scale > 1 {
		filters = append(filters, fmt.Sprintf("scale=iw/%d:-1", scale))
	}
	if len(filters) > 0 {
		args = append(args, "-vf", strings.Join(filters, ","))
	}
	return append(args, "-threads", "1", "-fps_mode", "passthrough", "-f", "image2pipe", "-c:v", "mjpeg", "-q:v", "8", "-")
}

// screencastWarmups are the boot warm-up commands: the same arguments as the live stream (one H.264, one
// MJPEG), stopping after one frame. They run under nice because the agent may already be running things at
// boot and the warm-up shouldn't compete. The commands contain x11grab, which activity.go recognizes as the
// platform's own capture.
func screencastWarmups() [][]string {
	var out [][]string
	for _, args := range [][]string{h264Args(grabMinFPS, 1), screencastArgs(grabMinFPS, 1)} {
		n := len(args) - 1 // the last one is the output (- for stdout)
		warm := append([]string{"-n", "19", "ffmpeg"}, args[:n]...)
		out = append(out, append(warm, "-frames:v", "1", args[n]))
	}
	return out
}

// warmScreencast loads the live-stream programs into memory once in the background after boot.
// A fresh EC2 box's disk is lazily loaded from a snapshot: the first ffmpeg run must pull it and the libx264
// libraries back from S3, measured at 18 seconds (0.05 seconds the second time). Without warming, the first
// person to open the takeover page waits that long on the connecting screen. Input uses xdotool, so it is
// run once too.
func (b *Box) warmScreencast(ctx context.Context) {
	if !b.cfg.Display {
		return
	}
	// Xvfb is a separate service from boxd and may come up later.
	for i := 0; !b.displayReady(); i++ {
		if i >= 120 {
			log.Printf("[boxd] screencast warm-up skipped: display %s not up", displayNum)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
	resetScreenOnStart()
	start := time.Now()
	for _, argv := range screencastWarmups() {
		if ctx.Err() != nil {
			return
		}
		if _, err := runCapture("nice", 2*time.Minute, argv...); err != nil {
			log.Printf("[boxd] screencast warm-up: %v", err)
		}
	}
	_ = xdotoolCmd("getmouselocation").Run()
	log.Printf("[boxd] screencast warmed in %s", time.Since(start).Round(10*time.Millisecond))
	start = time.Now()
	if err := warmChromium(); err != nil {
		log.Printf("[boxd] chromium warm-up: %v", err)
		return
	}
	log.Printf("[boxd] chromium warmed in %s", time.Since(start).Round(10*time.Millisecond))
}

// chromiumWarmTag is the profile name of the boot warm-up chromium: activity.go recognizes it as the platform's own, and tab.go skips it when looking for a debug port.
const chromiumWarmTag = "psbx-warm-chromium"

// warmChromium runs headless chromium once on a blank page and exits, loading it into memory.
// On a cold box the first chromium launch takes 12-30 seconds to show a window (the binary is over 200 MB
// and, like ffmpeg, lazily loaded from the snapshot), so an agent that starts it in the background and
// waits a fixed few seconds before a screenshot captures an empty screen. Once warmed, a headed launch takes
// only a few seconds.
func warmChromium() error {
	profile := filepath.Join(os.TempDir(), chromiumWarmTag+"-"+newID())
	defer os.RemoveAll(profile)
	_, err := runCapture("nice", 2*time.Minute, "-n", "19", "chromium", "--headless=new", "--no-sandbox", "--disable-gpu",
		"--disable-dev-shm-usage", "--no-first-run", "--user-data-dir="+profile, "--dump-dom", "about:blank")
	return err
}

// screencastScale clamps ?scale= to 1-8 (how many times to shrink the screen); invalid means 1 (full size).
func screencastScale(raw string) int {
	if raw == "" {
		return 1
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 8 {
		return 1
	}
	return n
}
