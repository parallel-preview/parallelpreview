package box

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png" // screenshots are PNG, saved as JPEG
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// capture.go — every step leaves a record of the screen automatically, so what the agent did can be seen
// step by step.
//
// While a foreground command from the agent runs, if the box's screen shows something and it changes, the
// step is recorded and a screenshot is taken at the end. When the person checks what the agent says it
// tested, every step has the screen to compare against, without relying on the agent to capture it.
//
// Only steps where the screen actually changes are kept: running npm test with a browser open leaves the
// screen still, and attaching the same picture to every step would bury the steps where something happened.
// Changes are detected with screenwatch.go's 64x40 grayscale samples (same threshold: a blinking cursor
// doesn't count).
//
// exec doesn't wait for the capture to finish: it returns as soon as the command ends, with capture.id in
// the response; finishing the recording and the final screenshot happen in the background. Control signs
// upload URLs and calls POST /capture/upload, which waits for that work and uploads the files.
// Captures nobody collects (an older control, or control restarting at that moment) are removed after captureKeep.

const (
	// captureTick is how often a step checks whether the screen changed. With a phone attached every frame comes from the Mac over SSH, so it is slower.
	captureTick      = time.Second
	captureTickPhone = 2 * time.Second
	// captureTail keeps recording briefly after the command ends before the final screenshot. A page takes
	// one or two hundred milliseconds to paint after a click, so a shot taken right at the end often still
	// shows the screen before the click.
	captureTail = 600 * time.Millisecond
	// captureMaxVideo is the longest a step is recorded; the command keeps running, only recording stops (the final screenshot is still taken).
	captureMaxVideo = 10 * time.Minute
	// captureKeep is how long an uncollected capture is kept before it is removed.
	captureKeep = time.Hour
	// captureWait is how long a collect request from control waits for background work (stopping a recording takes up to 8 seconds, an iOS screenshot a second or two).
	captureWait = 45 * time.Second
	// captureSettle is how long the next step waits at most for the previous step's final screenshot (see settleLast).
	captureSettle = 3 * time.Second
	// captureJPEGQuality: the final screenshot is stored as JPEG. A full iPhone PNG is almost 3 MB, a JPEG a few hundred KB, with no visible difference.
	captureJPEGQuality = 85
)

// CapturedFile is one file left by a step.
type CapturedFile struct {
	Bytes       int64 `json:"bytes"`
	DurationSec int   `json:"durationSec,omitempty"`
}

// StepCaptureRef goes in the exec response when the screen showed something during the step, for control
// to collect (what it gets may be empty if the screen never changed).
type StepCaptureRef struct {
	ID string `json:"id"`
}

// videoRecording is a video being recorded; Recorder is one.
type videoRecording interface {
	Stop() (string, int, error)
}

// captureDeps are the external actions a step capture needs; tests replace them with fakes.
type captureDeps struct {
	// inUse reports whether the screen shows anything now (same as Health's screenInUse).
	inUse func() bool
	// sample grabs a 64x40 grayscale frame (screenwatch.go's grabScreenSample).
	sample func() ([]byte, error)
	// record starts recording to path; nil, nil means no recording now (the agent is recording itself, or there is no display).
	record func(path string) (videoRecording, error)
	// shot captures the whole screen (PNG or JPEG).
	shot func() ([]byte, error)
	// videoFrame extracts the frame at time at from a recorded video (PNG or JPEG).
	videoFrame func(path string, at time.Duration) ([]byte, error)
	// slow means grabbing a frame goes over the network (a phone is attached). The baseline is then grabbed in the background so the command isn't delayed.
	slow     bool
	tick     time.Duration
	tail     time.Duration
	maxVideo time.Duration
}

type stepCapture struct {
	id, dir string
	d       captureDeps
	created time.Time
	stop    chan struct{}
	done    chan struct{} // closed when background work is finished
	// cut: the next step is starting, so skip the tail and take the final screenshot now. final: the final screenshot is taken (or known not to be needed).
	cut     chan struct{}
	cutOnce sync.Once
	final   chan struct{}
	// everInUse is whether the screen showed anything at any point in the step. It is read when the command ends (while background work still runs), hence atomic.
	everInUse atomic.Bool

	// The fields below are written only by the background run and read by others only after done is closed.
	baseKnown bool
	base      []byte // nil with baseKnown: the screen was empty at the start
	changed   bool
	rec       videoRecording
	recStart  time.Time
	video     *CapturedFile
	shot      *CapturedFile
}

func (c *stepCapture) videoPath() string { return filepath.Join(c.dir, c.id+".mp4") }
func (c *stepCapture) shotPath() string  { return filepath.Join(c.dir, c.id+".jpg") }

// beginStepCapture is called before the command starts: it records the screen first (so even an instant
// step such as a click can be compared), then keeps watching in the background.
func beginStepCapture(id, dir string, d captureDeps) *stepCapture {
	c := &stepCapture{id: id, dir: dir, d: d, created: time.Now(),
		stop: make(chan struct{}), done: make(chan struct{}), cut: make(chan struct{}), final: make(chan struct{})}
	if !d.slow {
		c.observeBase()
	}
	go c.run()
	return c
}

// finish is called when the command ends and doesn't wait for background work. It returns nil if the screen never showed anything (nothing to collect).
func (c *stepCapture) finish() *StepCaptureRef {
	close(c.stop)
	if !c.everInUse.Load() {
		return nil
	}
	return &StepCaptureRef{ID: c.id}
}

func (c *stepCapture) observeBase() {
	if !c.d.inUse() {
		c.baseKnown = true // empty screen at the start: anything appearing later counts as a change
		return
	}
	c.everInUse.Store(true)
	if frame, err := c.d.sample(); err == nil && len(frame) == screenSampleW*screenSampleH {
		c.base, c.baseKnown = frame, true
	}
}

// differs samples the screen and reports whether it changed since the start. A failed grab counts as no
// change: a capture error must not look like a screen change. If no baseline was grabbed at the start, this
// frame becomes the baseline.
func (c *stepCapture) differs() bool {
	if !c.d.inUse() {
		return false
	}
	c.everInUse.Store(true)
	frame, err := c.d.sample()
	if err != nil || len(frame) != screenSampleW*screenSampleH {
		return false
	}
	if !c.baseKnown {
		c.base, c.baseKnown = frame, true
		return false
	}
	return c.base == nil || screenFramesDiffer(c.base, frame)
}

func (c *stepCapture) run() {
	defer close(c.done)
	if c.d.slow {
		c.observeBase()
	}
	t := time.NewTicker(c.d.tick)
	defer t.Stop()
watch:
	for {
		select {
		case <-c.stop:
			break watch
		case <-t.C:
		}
		switch {
		case c.rec != nil:
			if time.Since(c.recStart) >= c.d.maxVideo {
				c.stopVideo()
			}
		case c.changed:
			// Already known to have changed but not recording (the agent is recording itself, or the limit was reached): no need to keep looking
		case c.differs():
			c.changed = true
			c.startVideo()
		}
	}
	select {
	case <-time.After(c.d.tail):
	case <-c.cut:
	}
	// Take the final screenshot before stopping the recording: the next step waits for it (settleLast), while
	// stopping the recording can take its time.
	// A step that ended before any check ran: compare with the start once at the end
	if !c.changed {
		c.changed = c.differs()
	}
	// If no window is left on screen at the end (the agent's script opened a browser, checked, and closed it),
	// a screenshot would be plain black. Take the last non-empty frame before the window closed from this
	// step's recording instead.
	var emptyAt time.Duration
	if c.changed {
		if c.rec != nil && c.d.videoFrame != nil && !c.d.inUse() {
			emptyAt = time.Since(c.recStart)
		} else {
			c.takeShot()
		}
	}
	close(c.final)
	if c.rec != nil {
		c.stopVideo()
	}
	if emptyAt > 0 && c.video != nil {
		c.shotFromVideo(emptyAt)
	}
}

// settle is called before the next step starts: if this step's command has ended and only the finishing
// work remains, it skips the tail, takes the final screenshot now, and waits for it (up to max). Otherwise,
// when an agent issues commands back to back, the tail would capture the next step's screen, and a "run
// tests (screen idle)" step would show the next step opening the address bar. If the command is still
// running (commands issued in parallel), it doesn't wait.
func (c *stepCapture) settle(max time.Duration) {
	select {
	case <-c.stop:
	default:
		return
	}
	c.cutOnce.Do(func() { close(c.cut) })
	select {
	case <-c.final:
	case <-time.After(max):
	}
}

func (c *stepCapture) startVideo() {
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		log.Printf("[boxd] step capture %s: %v", c.id, err)
		return
	}
	rec, err := c.d.record(c.videoPath())
	if err != nil {
		log.Printf("[boxd] step capture %s: start recording: %v", c.id, err)
		return
	}
	if rec != nil {
		c.rec, c.recStart = rec, time.Now()
	}
}

func (c *stepCapture) stopVideo() {
	path, dur, err := c.rec.Stop()
	c.rec = nil
	if err != nil {
		log.Printf("[boxd] step capture %s: stop recording: %v", c.id, err)
		return
	}
	if st, err := os.Stat(path); err == nil && st.Size() > 0 {
		c.video = &CapturedFile{Bytes: st.Size(), DurationSec: max(dur, 1)}
	}
}

func (c *stepCapture) takeShot() {
	img, err := c.d.shot()
	if err == nil {
		img, err = toJPEG(img)
	}
	if err == nil {
		if err = os.MkdirAll(c.dir, 0o755); err == nil {
			err = os.WriteFile(c.shotPath(), img, 0o644)
		}
	}
	if err != nil {
		log.Printf("[boxd] step capture %s: screenshot: %v", c.id, err)
		return
	}
	c.shot = &CapturedFile{Bytes: int64(len(img))}
}

// shotFromVideo searches back from emptyAt (when the screen went empty, measured from the recording start)
// for the last non-empty frame and uses it as the step's final screenshot. The recording lags the screen
// slightly and the window may have closed seconds earlier, so it tries frames from nearest to farthest. If
// none is found, no screenshot is attached (the recording is still kept).
func (c *stepCapture) shotFromVideo(emptyAt time.Duration) {
	for _, back := range []time.Duration{700, 1200, 2000, 3000, 4500, 6500, 9000, 12000, 16000, 21000, 28000, 36000, 46000, 60000} {
		at := max(emptyAt-back*time.Millisecond, 0)
		// If the recording is a bit shorter than computed, late timestamps yield no frame: keep trying earlier ones.
		if frame, err := c.d.videoFrame(c.videoPath(), at); err == nil {
			if blank, err := blankScreen(frame); err == nil && !blank {
				if img, err := toJPEG(frame); err == nil && os.WriteFile(c.shotPath(), img, 0o644) == nil {
					c.shot = &CapturedFile{Bytes: int64(len(img))}
					return
				}
			}
		}
		if at == 0 {
			log.Printf("[boxd] step capture %s: no frame with something on screen before %s", c.id, emptyAt.Round(time.Millisecond))
			return
		}
	}
}

// blankScreen: a virtual display with no windows is plain black (the Xvfb background). If almost all sampled points are dark, the screen counts as empty.
func blankScreen(img []byte) (bool, error) {
	m, _, err := image.Decode(bytes.NewReader(img))
	if err != nil {
		return false, fmt.Errorf("decode frame: %w", err)
	}
	b := m.Bounds()
	total, dark := 0, 0
	for y := b.Min.Y; y < b.Max.Y; y += max(1, b.Dy()/48) {
		for x := b.Min.X; x < b.Max.X; x += max(1, b.Dx()/32) {
			r, g, bl, _ := m.At(x, y).RGBA()
			total++
			if max(r, g, bl)>>8 < 32 {
				dark++
			}
		}
	}
	return total > 0 && dark*100 >= total*99, nil
}

// toJPEG converts a screenshot to JPEG; a JPEG is returned unchanged.
func toJPEG(img []byte) ([]byte, error) {
	if bytes.HasPrefix(img, []byte{0xff, 0xd8, 0xff}) {
		return img, nil
	}
	m, _, err := image.Decode(bytes.NewReader(img))
	if err != nil {
		return nil, fmt.Errorf("decode screenshot: %w", err)
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, m, &jpeg.Options{Quality: captureJPEGQuality}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (c *stepCapture) removeFiles() {
	removeFile(c.videoPath())
	removeFile(c.shotPath())
}

// captureSet holds every step capture not yet collected by control.
type captureSet struct {
	mu sync.Mutex
	m  map[string]*stepCapture
	// last is the most recently started step; before the next step starts it must finish its final screenshot (settle).
	last *stepCapture
}

// settleLast has the most recent step finish its final screenshot (called before the next step starts).
func (s *captureSet) settleLast(max time.Duration) {
	s.mu.Lock()
	prev := s.last
	s.mu.Unlock()
	if prev != nil {
		prev.settle(max)
	}
}

// begin records a newly started step, which also becomes the most recent one.
func (s *captureSet) begin(c *stepCapture) {
	s.add(c)
	s.mu.Lock()
	s.last = c
	s.mu.Unlock()
}

func (s *captureSet) add(c *stepCapture) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]*stepCapture{}
	}
	s.m[c.id] = c
}

func (s *captureSet) take(id string) *stepCapture {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.m[id]
	delete(s.m, id)
	return c
}

// sweep removes captures left uncollected too long: tracked ones (only once background work is done) and old files in the directory (left from before a boxd restart).
func (s *captureSet) sweep(dir string, now time.Time) {
	s.mu.Lock()
	for id, c := range s.m {
		if now.Sub(c.created) < captureKeep {
			continue
		}
		select {
		case <-c.done:
			c.removeFiles()
			delete(s.m, id)
		default:
		}
	}
	s.mu.Unlock()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) >= captureKeep {
			removeFile(filepath.Join(dir, e.Name()))
		}
	}
}

func (b *Box) stepsDir() string { return filepath.Join(b.cfg.WorkDir, ".sbx", "steps") }

// startStepCapture starts capturing the screen for a foreground command.
func (b *Box) startStepCapture() *stepCapture {
	b.captures.sweep(b.stepsDir(), time.Now())
	dev := b.AttachedScreen()
	d := captureDeps{
		inUse:  func() bool { return screenInUse(b.AttachedScreen(), b.cfg.Display) },
		sample: func() ([]byte, error) { return grabScreenSample(b.AttachedScreen()) },
		record: b.recordStep,
		shot: func() ([]byte, error) {
			if dev := b.AttachedScreen(); dev.ok() {
				return deviceShot(dev)
			}
			return ScreenshotScreen()
		},
		videoFrame: func(path string, at time.Duration) ([]byte, error) { return videoFrame(path, at, 0) },
		slow:       dev.ok(),
		tick:       captureTick,
		tail:       captureTail,
		maxVideo:   captureMaxVideo,
	}
	if dev.ok() {
		d.tick = captureTickPhone
	}
	b.captures.settleLast(captureSettle)
	c := beginStepCapture(newID(), b.stepsDir(), d)
	b.captures.begin(c)
	return c
}

// recordStep records this step. While the agent is recording with sandbox_shot itself, no second recording starts: the agent's recording is delivered whole.
func (b *Box) recordStep(path string) (videoRecording, error) {
	if b.recorder.Status().Active {
		return nil, nil
	}
	r := &Recorder{}
	if dev := b.AttachedScreen(); dev.ok() && dev.platform == platformIOS {
		if err := r.StartIOSStep(path); err != nil {
			return nil, err
		}
		return r, nil
	}
	if !b.displayReady() {
		return nil, nil
	}
	if err := r.StartStep(path); err != nil {
		return nil, err
	}
	return r, nil
}

var captureIDRe = regexp.MustCompile(`^[0-9a-f]{12}$`)

type captureUploadRequest struct {
	ID       string `json:"id"`
	VideoURL string `json:"videoUrl"`
	ShotURL  string `json:"shotUrl"`
}

// handleCaptureUpload waits for the step to finish, PUTs the recording and final screenshot to the presigned
// URLs from control, and deletes the local files. It returns {video?: {bytes, durationSec}, shot?: {bytes}};
// both are absent if the screen never changed. It ignores the box state: if a person takes over right after
// the command ends, the step's capture must still be delivered.
func (b *Box) handleCaptureUpload(w http.ResponseWriter, r *http.Request) {
	var req captureUploadRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if !captureIDRe.MatchString(req.ID) {
		writeErr(w, http.StatusBadRequest, errors.New("id must be the capture id from the exec response"))
		return
	}
	c := b.captures.take(req.ID)
	if c == nil {
		writeErr(w, http.StatusNotFound, errors.New("no such capture (already uploaded or expired)"))
		return
	}
	select {
	case <-c.done:
	case <-time.After(captureWait):
		b.captures.add(c)
		writeErr(w, http.StatusGatewayTimeout, errors.New("the step's recording is still being finished; try again"))
		return
	case <-r.Context().Done():
		b.captures.add(c)
		return
	}
	defer c.removeFiles()
	out := map[string]any{}
	var errs []string
	if c.video != nil && req.VideoURL != "" {
		if n, err := PutPresignedFile(r.Context(), req.VideoURL, "video/mp4", c.videoPath()); err != nil {
			errs = append(errs, "video: "+err.Error())
		} else {
			out["video"] = CapturedFile{Bytes: n, DurationSec: c.video.DurationSec}
		}
	}
	if c.shot != nil && req.ShotURL != "" {
		if n, err := PutPresignedFile(r.Context(), req.ShotURL, "image/jpeg", c.shotPath()); err != nil {
			errs = append(errs, "screenshot: "+err.Error())
		} else {
			out["shot"] = CapturedFile{Bytes: n}
		}
	}
	if len(errs) > 0 {
		out["error"] = strings.Join(errs, "; ")
	}
	writeJSON(w, http.StatusOK, out)
}
