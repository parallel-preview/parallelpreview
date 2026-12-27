package box

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeScreen is the screen a step capture sees: whether it shows anything, what it looks like, and whether the agent is recording itself.
type fakeScreen struct {
	mu        sync.Mutex
	inUse     bool
	frame     []byte
	agentRec  bool
	started   int32
	sampleErr error
}

func (f *fakeScreen) set(inUse bool, frame []byte) {
	f.mu.Lock()
	f.inUse, f.frame = inUse, frame
	f.mu.Unlock()
}

type fakeRec struct{ path string }

func (r *fakeRec) Stop() (string, int, error) {
	return r.path, 0, os.WriteFile(r.path, []byte("mp4-bytes"), 0o644)
}

func testPNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 8, 6))
	for i := range img.Pix {
		img.Pix[i] = 0x80
	}
	img.Set(1, 1, color.RGBA{255, 0, 0, 255})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func (f *fakeScreen) deps(tick time.Duration) captureDeps {
	return captureDeps{
		inUse: func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.inUse },
		sample: func() ([]byte, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.frame, f.sampleErr
		},
		record: func(path string) (videoRecording, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.agentRec {
				return nil, nil
			}
			atomic.AddInt32(&f.started, 1)
			return &fakeRec{path: path}, nil
		},
		shot:     func() ([]byte, error) { return testPNG(), nil },
		tick:     tick,
		tail:     time.Millisecond,
		maxVideo: time.Hour,
	}
}

func waitCapture(t *testing.T, c *stepCapture) {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
		t.Fatal("capture did not finish")
	}
}

func TestStepCaptureNoScreen(t *testing.T) {
	f := &fakeScreen{}
	c := beginStepCapture("aaaaaaaaaaaa", t.TempDir(), f.deps(5*time.Millisecond))
	time.Sleep(20 * time.Millisecond)
	if ref := c.finish(); ref != nil {
		t.Fatalf("the screen never showed anything, so control should not be asked to collect: %+v", ref)
	}
	waitCapture(t, c)
	if c.video != nil || c.shot != nil {
		t.Fatalf("nothing on screen, so no files should be kept: video=%v shot=%v", c.video, c.shot)
	}
}

func TestStepCaptureWindowAppears(t *testing.T) {
	f := &fakeScreen{}
	dir := t.TempDir()
	c := beginStepCapture("bbbbbbbbbbbb", dir, f.deps(5*time.Millisecond))
	// The screen is empty at the start (e.g. this step is what opens the browser)
	f.set(true, flatFrame(200))
	time.Sleep(40 * time.Millisecond)
	ref := c.finish()
	if ref == nil || ref.ID != "bbbbbbbbbbbb" {
		t.Fatalf("something appeared on screen, so a capture id should be returned: %+v", ref)
	}
	waitCapture(t, c)
	if atomic.LoadInt32(&f.started) != 1 {
		t.Fatalf("want one recording, got %d", f.started)
	}
	if c.video == nil || c.video.Bytes == 0 || c.video.DurationSec < 1 {
		t.Fatalf("want a recording: %+v", c.video)
	}
	if c.shot == nil || c.shot.Bytes == 0 {
		t.Fatalf("want a final screenshot: %+v", c.shot)
	}
	img, err := os.ReadFile(c.shotPath())
	if err != nil || !bytes.HasPrefix(img, []byte{0xff, 0xd8, 0xff}) {
		t.Fatalf("the final screenshot should be stored as JPEG: err=%v", err)
	}
}

func TestStepCaptureStaticScreen(t *testing.T) {
	f := &fakeScreen{}
	f.set(true, flatFrame(100))
	c := beginStepCapture("cccccccccccc", t.TempDir(), f.deps(5*time.Millisecond))
	time.Sleep(30 * time.Millisecond)
	if ref := c.finish(); ref == nil {
		t.Fatal("something on screen should return an id (control finds out it is empty when collecting)")
	}
	waitCapture(t, c)
	if c.video != nil || c.shot != nil || atomic.LoadInt32(&f.started) != 0 {
		t.Fatalf("the screen never changed (npm test with a browser open), nothing should be kept: video=%v shot=%v", c.video, c.shot)
	}
}

func TestStepCaptureQuickChange(t *testing.T) {
	f := &fakeScreen{}
	f.set(true, flatFrame(100))
	// Ends before any check runs (a click): compare with the start at the end and take one screenshot only
	c := beginStepCapture("dddddddddddd", t.TempDir(), f.deps(time.Hour))
	f.set(true, flatFrame(220))
	if ref := c.finish(); ref == nil {
		t.Fatal("want an id")
	}
	waitCapture(t, c)
	if c.video != nil {
		t.Fatalf("too short for a recording: %+v", c.video)
	}
	if c.shot == nil {
		t.Fatal("a changed screen should be captured")
	}
}

func TestStepCaptureAgentRecording(t *testing.T) {
	f := &fakeScreen{agentRec: true}
	f.set(true, flatFrame(10))
	c := beginStepCapture("eeeeeeeeeeee", t.TempDir(), f.deps(5*time.Millisecond))
	f.set(true, flatFrame(240))
	time.Sleep(30 * time.Millisecond)
	c.finish()
	waitCapture(t, c)
	if c.video != nil {
		t.Fatalf("no second recording while the agent is recording: %+v", c.video)
	}
	if c.shot == nil {
		t.Fatal("the final screenshot should still be taken")
	}
}

func TestStepCaptureSampleErrorIsNotChange(t *testing.T) {
	f := &fakeScreen{}
	f.set(true, flatFrame(10))
	c := beginStepCapture("ffffffffffff", t.TempDir(), f.deps(5*time.Millisecond))
	f.mu.Lock()
	f.frame, f.sampleErr = nil, io.ErrUnexpectedEOF
	f.mu.Unlock()
	time.Sleep(30 * time.Millisecond)
	c.finish()
	waitCapture(t, c)
	if c.video != nil || c.shot != nil {
		t.Fatal("a failed grab must not count as a screen change")
	}
}

func TestStepCaptureNextStepCutsTail(t *testing.T) {
	// The agent issues commands back to back: the next step starts before the previous step's tail is over.
	// The previous step's final screenshot must be taken before the next step touches the screen, and the
	// next step doesn't wait out the full tail.
	f := &fakeScreen{}
	f.set(true, flatFrame(10))
	d := f.deps(5 * time.Millisecond)
	d.tail = time.Hour
	var shotOf atomic.Int32
	d.shot = func() ([]byte, error) {
		f.mu.Lock()
		shotOf.Store(int32(f.frame[0]))
		f.mu.Unlock()
		return testPNG(), nil
	}
	var set captureSet
	prev := beginStepCapture("aaaaaaaaaaaa", t.TempDir(), d)
	set.begin(prev)
	f.set(true, flatFrame(240))
	time.Sleep(30 * time.Millisecond)
	prev.finish()

	start := time.Now()
	set.settleLast(5 * time.Second)
	if time.Since(start) > time.Second {
		t.Fatalf("the next step waited %s", time.Since(start))
	}
	select {
	case <-prev.final:
	default:
		t.Fatal("the previous step's final screenshot should be taken before the next step starts")
	}
	f.set(true, flatFrame(100)) // the next step's command starts changing the screen
	waitCapture(t, prev)
	if prev.shot == nil || prev.video == nil {
		t.Fatalf("the previous step should still have its recording and final screenshot: video=%v shot=%v", prev.video, prev.shot)
	}
	if got := shotOf.Load(); got != 240 {
		t.Fatalf("the final screenshot shows %d, want 240 from when the previous step ended", got)
	}
}

func TestStepCaptureSettleSkipsRunningStep(t *testing.T) {
	// Two commands issued in parallel: the first is still running, and the second doesn't wait for it.
	f := &fakeScreen{}
	d := f.deps(5 * time.Millisecond)
	d.tail = time.Hour
	var set captureSet
	running := beginStepCapture("bbbbbbbbbbbb", t.TempDir(), d)
	set.begin(running)
	start := time.Now()
	set.settleLast(5 * time.Second)
	if time.Since(start) > time.Second {
		t.Fatalf("should not wait for a previous step whose command is still running: %s", time.Since(start))
	}
	running.finish()
	running.settle(5 * time.Second)
	waitCapture(t, running)
}

func TestCaptureUpload(t *testing.T) {
	env := newTestBox(t)
	b := env.box
	f := &fakeScreen{}
	c := beginStepCapture("0123456789ab", b.stepsDir(), f.deps(5*time.Millisecond))
	f.set(true, flatFrame(200))
	time.Sleep(30 * time.Millisecond)
	c.finish()
	b.captures.add(c)

	var mu sync.Mutex
	got := map[string]string{}
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got[r.URL.Path] = r.Header.Get("Content-Type") + " " + string(body[:min(len(body), 3)])
		mu.Unlock()
	}))
	defer s3.Close()

	upload := func(body string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		b.handleCaptureUpload(rr, httptest.NewRequest(http.MethodPost, "/capture/upload", strings.NewReader(body)))
		return rr
	}
	req, _ := json.Marshal(captureUploadRequest{ID: "0123456789ab", VideoURL: s3.URL + "/v", ShotURL: s3.URL + "/s"})
	rr := upload(string(req))
	if rr.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rr.Code, rr.Body)
	}
	var out struct {
		Video *CapturedFile `json:"video"`
		Shot  *CapturedFile `json:"shot"`
		Error string        `json:"error"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	if out.Video == nil || out.Video.Bytes != int64(len("mp4-bytes")) || out.Shot == nil || out.Error != "" {
		t.Fatalf("response: %s", rr.Body)
	}
	if !strings.HasPrefix(got["/v"], "video/mp4 mp4") || !strings.HasPrefix(got["/s"], "image/jpeg \xff\xd8\xff") {
		t.Fatalf("uploaded content: %q", got)
	}
	if _, err := os.Stat(c.videoPath()); !os.IsNotExist(err) {
		t.Fatal("local files should be deleted after upload")
	}
	if rr := upload(string(req)); rr.Code != http.StatusNotFound {
		t.Fatalf("a capture can be collected only once: %d", rr.Code)
	}
	if rr := upload(`{"id":"../../etc/pa"}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("the id should be validated: %d", rr.Code)
	}
}

func TestCaptureSweep(t *testing.T) {
	dir := t.TempDir()
	var set captureSet
	f := &fakeScreen{}
	f.set(true, flatFrame(10))
	c := beginStepCapture("aaaaaaaaaaaa", dir, f.deps(time.Hour))
	f.set(true, flatFrame(240))
	c.finish()
	waitCapture(t, c)
	set.add(c)
	stray := filepath.Join(dir, "999999999999.mp4")
	fresh := filepath.Join(dir, "888888888888.jpg")
	_ = os.WriteFile(stray, []byte("x"), 0o644)
	_ = os.WriteFile(fresh, []byte("x"), 0o644)
	old := time.Now().Add(-2 * captureKeep)
	_ = os.Chtimes(stray, old, old)

	set.sweep(dir, time.Now())
	if set.take("aaaaaaaaaaaa") == nil {
		t.Fatal("captures not yet expired should be kept")
	}
	set.add(c)
	c.created = old
	set.sweep(dir, time.Now())
	if set.take("aaaaaaaaaaaa") != nil {
		t.Fatal("expired uncollected captures should be removed")
	}
	if _, err := os.Stat(c.shotPath()); !os.IsNotExist(err) {
		t.Fatal("files should be deleted along with the capture")
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Fatal("old files in the directory (left from before a boxd restart) should be removed")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal("new files must not be removed")
	}
}

func TestExecCaptureFlag(t *testing.T) {
	// A box with no display: asking for capture returns no capture (and starts no background work)
	env := newTestBox(t)
	b := env.box
	rr := httptest.NewRecorder()
	b.mu.Lock()
	b.state = StateReady
	b.mu.Unlock()
	b.handleExec(rr, httptest.NewRequest(http.MethodPost, "/exec", strings.NewReader(`{"cmd":"true","capture":true}`)))
	if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), `"capture"`) {
		t.Fatalf("exec: %d %s", rr.Code, rr.Body)
	}
	for _, f := range Features {
		if f == "capture" {
			return
		}
	}
	t.Fatal("Features should include capture so control knows it can ask for it")
}

func TestStepRecordCmds(t *testing.T) {
	line := iosStepRecordCmd("/work/.sbx/steps/abc.mp4")
	if !platformCapture(line) || !strings.Contains(plainShell(line), "psbx-ios stream 6 ") || !strings.HasSuffix(line, "'/work/.sbx/steps/abc.mp4'") {
		t.Fatalf("iOS step recording: %s", line)
	}
}

func solidPNG(c color.RGBA) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 39, 84))
	for y := 0; y < 84; y++ {
		for x := 0; x < 39; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// The agent's script opens a browser, checks, and closes it: no window is left at the end, so the final screenshot
// must not be the black background; it is taken from the recording once the recording has stopped.
func TestStepCaptureWindowClosedBeforeEnd(t *testing.T) {
	f := &fakeScreen{}
	d := f.deps(5 * time.Millisecond)
	shots := int32(0)
	d.shot = func() ([]byte, error) { atomic.AddInt32(&shots, 1); return solidPNG(color.RGBA{0, 0, 0, 255}), nil }
	d.videoFrame = func(path string, at time.Duration) ([]byte, error) {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("frames should be extracted only after the recording stops: %v", err)
		}
		return solidPNG(color.RGBA{240, 240, 240, 255}), nil
	}
	c := beginStepCapture("cccccccccccc", t.TempDir(), d)
	f.set(true, flatFrame(200))
	time.Sleep(40 * time.Millisecond)
	f.set(false, nil) // the window closed
	c.finish()
	waitCapture(t, c)
	if atomic.LoadInt32(&shots) != 0 {
		t.Fatal("with no window on screen, the black background must not be captured")
	}
	if c.shot == nil || c.shot.Bytes == 0 {
		t.Fatalf("the final screenshot should come from the recording: %+v", c.shot)
	}
	img, _ := os.ReadFile(c.shotPath())
	if blank, err := blankScreen(img); err != nil || blank || !bytes.HasPrefix(img, []byte{0xff, 0xd8, 0xff}) {
		t.Fatalf("the final screenshot should be a non-blank JPEG: blank=%v err=%v", blank, err)
	}
}

// The last second or two of the recording is already the black background after closing: search back from nearest to farthest for the first non-empty frame.
func TestShotFromVideoWalksBack(t *testing.T) {
	var asked []time.Duration
	c := &stepCapture{id: "ffffffffffff", dir: t.TempDir(), d: captureDeps{videoFrame: func(_ string, at time.Duration) ([]byte, error) {
		asked = append(asked, at)
		if len(asked) < 3 {
			return solidPNG(color.RGBA{0, 0, 0, 255}), nil
		}
		return solidPNG(color.RGBA{240, 240, 240, 255}), nil
	}}}
	c.shotFromVideo(10 * time.Second)
	if c.shot == nil || len(asked) != 3 || asked[0] != 9300*time.Millisecond || asked[1] != 8800*time.Millisecond || asked[2] != 8*time.Second {
		t.Fatalf("shot=%+v asked=%v", c.shot, asked)
	}
}

// The recording is empty throughout: attach no screenshot (rather than a black one).
func TestStepCaptureWindowClosedNothingInVideo(t *testing.T) {
	f := &fakeScreen{}
	d := f.deps(5 * time.Millisecond)
	d.videoFrame = func(string, time.Duration) ([]byte, error) { return solidPNG(color.RGBA{0, 0, 0, 255}), nil }
	c := beginStepCapture("dddddddddddd", t.TempDir(), d)
	f.set(true, flatFrame(200))
	time.Sleep(40 * time.Millisecond)
	f.set(false, nil)
	c.finish()
	waitCapture(t, c)
	if c.video == nil || c.shot != nil {
		t.Fatalf("the recording should be kept and no black screenshot attached: video=%+v shot=%+v", c.video, c.shot)
	}
}
