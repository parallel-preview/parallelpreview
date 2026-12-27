package box

import (
	"bytes"
	"encoding/json"
	"image"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// startFakeRecording makes the recorder look busy: an idle process stands in for ffmpeg (stopped with SIGINT to its group on stop).
func startFakeRecording(t *testing.T, r *Recorder, position func() time.Duration) {
	t.Helper()
	if err := r.startWith(filepath.Join(t.TempDir(), "rec.mp4"), exec.Command("sleep", "30"), nil, position); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if r.Status().Active {
			_, _, _ = r.Stop()
		}
	})
}

// Marking steps: not possible without a recording; while recording each step keeps its position and note, both are
// returned on stop and the recorder is cleared; the number of steps is capped.
func TestRecorderMarksSteps(t *testing.T) {
	r := &Recorder{}
	if _, _, err := r.Mark("點「購買」", time.Now()); err != errNotRecording {
		t.Fatalf("not recording must return errNotRecording: %v", err)
	}
	var pos time.Duration
	startFakeRecording(t, r, func() time.Duration { return pos })
	r.SetNote("  結帳：用商品兌換券付款\n")
	pos = 1500 * time.Millisecond
	if st, n, err := r.Mark("打開購物車", time.Now()); err != nil || n != 1 || st.Pos != pos {
		t.Fatalf("step 1: %+v %d %v", st, n, err)
	}
	pos = 9 * time.Second
	if _, n, err := r.Mark("點「購買」→ 跳出確認框", time.Now()); err != nil || n != 2 {
		t.Fatalf("step 2: %d %v", n, err)
	}
	rec, err := r.StopRecording()
	if err != nil {
		t.Fatal(err)
	}
	if rec.Note != "結帳：用商品兌換券付款" || len(rec.Steps) != 2 || rec.Steps[1].Pos != 9*time.Second || rec.Steps[1].Note != "點「購買」→ 跳出確認框" {
		t.Fatalf("stopping must return the note and every step: %+v", rec)
	}
	if _, _, err := r.Mark("停了之後", time.Now()); err != errNotRecording {
		t.Fatalf("no marking after stop: %v", err)
	}

	startFakeRecording(t, r, func() time.Duration { return 0 })
	for i := range maxRecSteps {
		if _, _, err := r.Mark("一步", time.Now()); err != nil {
			t.Fatalf("step %d: %v", i+1, err)
		}
	}
	if _, _, err := r.Mark("太多", time.Now()); err == nil || !strings.Contains(err.Error(), "another one") {
		t.Fatalf("past the limit it must say to record in parts: %v", err)
	}
	if rec, _ := r.StopRecording(); rec.Note != "" || len(rec.Steps) != maxRecSteps {
		t.Fatalf("a new recording does not carry the previous note: %q %d", rec.Note, len(rec.Steps))
	}
}

// Positions measured as elapsed time: when the video is shorter, the difference is ffmpeg's startup and is subtracted
// from every step; if the video length is unknown nothing changes.
func TestAlignStepsSubtractsRecorderStartup(t *testing.T) {
	steps := []recStep{{Pos: 400 * time.Millisecond}, {Pos: 5 * time.Second}}
	alignSteps(steps, 10*time.Second, 9.2)
	if steps[0].Pos != 0 || steps[1].Pos != 4200*time.Millisecond {
		t.Fatalf("subtract the 0.8 s startup: %v %v", steps[0].Pos, steps[1].Pos)
	}
	steps = []recStep{{Pos: 5 * time.Second}}
	alignSteps(steps, 10*time.Second, 0)
	alignSteps(steps, 10*time.Second, 10.5)
	if steps[0].Pos != 5*time.Second {
		t.Fatalf("unchanged when the length is unknown or the video is longer: %v", steps[0].Pos)
	}
}

func TestCleanStepNote(t *testing.T) {
	if got := cleanStepNote("  點「購買」\n→ 跳出\t確認框\x07 "); got != "點「購買」 → 跳出 確認框" {
		t.Fatalf("fold into one line: %q", got)
	}
	long := strings.Repeat("字", recStepNoteMax+20)
	if got := []rune(cleanStepNote(long)); len(got) != recStepNoteMax+1 || got[len(got)-1] != '…' {
		t.Fatalf("truncate past the limit: %d", len(got))
	}
}

// The endpoint psbx-mark calls: accepts only requests from inside the box; says clearly when the note is empty or
// nothing is recording; once marked, returns the step number and the time in the video.
func TestHandleRecordStep(t *testing.T) {
	b := &Box{recorder: &Recorder{}, deps: Deps{Now: time.Now}}
	post := func(remote, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/shot/record/step", strings.NewReader(body))
		req.RemoteAddr = remote
		w := httptest.NewRecorder()
		b.handleRecordStep(w, req)
		return w
	}
	if w := post("10.0.3.7:41000", "點「購買」"); w.Code != http.StatusForbidden {
		t.Fatalf("requests from outside the box must be refused: %d %s", w.Code, w.Body)
	}
	if w := post("127.0.0.1:41000", "點「購買」"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "sandbox_shot record start") {
		t.Fatalf("not recording must say to start a recording first: %d %s", w.Code, w.Body)
	}
	startFakeRecording(t, b.recorder, func() time.Duration { return 72 * time.Second })
	if w := post("127.0.0.1:41000", " \n "); w.Code != http.StatusBadRequest {
		t.Fatalf("an empty note must be refused: %d %s", w.Code, w.Body)
	}
	w := post("[::1]:41001", "點「購買」→ 跳出確認框")
	var got struct {
		Step int    `json:"step"`
		AtMs int64  `json:"atMs"`
		At   string `json:"at"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK || got.Step != 1 || got.AtMs != 72000 || got.At != "1:12" {
		t.Fatalf("a marked step returns its number and time: %d %s", w.Code, w.Body)
	}
}

// On stop each step gets its frame from the recording: the long side is scaled within the cap, and a step marked just
// before stopping (later than the video's last frame) still gets one.
func TestRecordedStepsTakeFramesFromTheVideo(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("needs ffmpeg")
	}
	path := filepath.Join(t.TempDir(), "rec.mp4")
	if out, err := exec.Command("ffmpeg", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc=size=1080x1920:rate=10:duration=3",
		"-pix_fmt", "yuv420p", path).CombinedOutput(); err != nil {
		t.Fatalf("make a test video: %v %s", err, out)
	}
	rec := stoppedRecording{Path: path, VideoSec: videoSeconds(path), Steps: []recStep{
		{Pos: 500 * time.Millisecond, Note: "第一步", MarkedAt: time.Now()},
		{Pos: 3400 * time.Millisecond, Note: "停錄前一刻", MarkedAt: time.Now()},
	}}
	if rec.VideoSec < 2.5 {
		t.Fatalf("wrong length from ffprobe: %v", rec.VideoSec)
	}
	steps := recordedSteps(rec, true)
	for i, st := range steps {
		if len(st.Image) == 0 || !bytes.HasPrefix(st.Image, []byte{0xff, 0xd8, 0xff}) {
			t.Fatalf("step %d has no JPEG", i+1)
		}
		cfg, _, err := image.DecodeConfig(bytes.NewReader(st.Image))
		if err != nil || cfg.Width != 720 || cfg.Height != 1280 || st.Width != 720 || st.Height != 1280 {
			t.Fatalf("step %d must be scaled to a long side of 1280: %+v %v (%dx%d)", i+1, cfg, err, st.Width, st.Height)
		}
	}
	if steps[1].AtMs != 3400 || steps[1].Note != "停錄前一刻" {
		t.Fatalf("position and note as marked: %+v", steps[1])
	}
	if plain := recordedSteps(rec, false); plain[0].Image != nil || plain[0].AtMs != 500 {
		t.Fatalf("no frames unless asked for: %+v", plain[0])
	}
}
