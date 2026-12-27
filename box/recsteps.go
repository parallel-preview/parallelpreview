package box

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
)

// recsteps.go — the agent's own test before handing over: sandbox_shot starts a recording, and after each step of the
// test the agent runs psbx-mark in the box with one line, "what was done → what happened"; boxd records that moment's
// position in the video. When recording stops, each step gets the frame at its position as a screenshot, sent to
// control with the note and position: in the app the person sees the whole recording with a timeline of one row per
// step, and tapping a step jumps the video there.
//
// Positions follow the video, not wall time: a tab recording counts the frames written to ffmpeg (position in
// tabrecord.go). Screen and iPhone recordings take ffmpeg a moment to start (the iPhone screen streams over SSH and
// takes a second or two), so the time elapsed since start exceeds the video's length; on stop the real video length
// is measured and the startup gap subtracted (alignSteps).

const (
	// maxRecSteps is the most steps per recording. Each step's screenshot is sent to control in full, and too many do
	// not fit in one handoff; longer flows are recorded in several parts.
	maxRecSteps = 60
	// recStepNoteMax is the most characters in a step's note (what a person reads in one row of the app).
	recStepNoteMax = 300
	// stepFrameMaxSide caps the long side of each step's screenshot. A tab recording of a phone at 3x is 1080x1920;
	// scaled to within 1280, text stays readable and the file is half the size.
	stepFrameMaxSide = 1280
	// stepFrameWorkers is how many frames are extracted in parallel when recording stops.
	stepFrameWorkers = 4
)

// errNotRecording: psbx-mark needs a recording in progress.
var errNotRecording = errors.New("nothing is being recorded: start the recording with sandbox_shot record start, then mark each step of your test with psbx-mark")

// recStep is one step marked while recording: when it was marked, its position in the video, and its note.
type recStep struct {
	MarkedAt time.Time
	Pos      time.Duration
	Note     string
}

// RecordedStep is one step handed to control when recording stops: position and note, plus that frame's screenshot
// when the recording is uploaded (JPEG, base64 in JSON).
type RecordedStep struct {
	AtMs     int64     `json:"atMs"`
	MarkedAt time.Time `json:"markedAt"`
	Note     string    `json:"note"`
	Image    []byte    `json:"image,omitempty"`
	Width    int       `json:"width,omitempty"`
	Height   int       `json:"height,omitempty"`
}

// SetNote records what this recording tests (the note of sandbox_shot record start); it does nothing when not recording.
func (r *Recorder) SetNote(note string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cmd != nil {
		r.note = cleanStepNote(note)
	}
}

// Mark records this moment as a step and returns the step and its number. It errors when not recording or when the
// step limit is reached.
func (r *Recorder) Mark(note string, now time.Time) (recStep, int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cmd == nil {
		return recStep{}, 0, errNotRecording
	}
	if len(r.steps) >= maxRecSteps {
		return recStep{}, 0, fmt.Errorf("this recording already has %d steps: stop it with sandbox_shot record stop and record the rest of the test in another one", maxRecSteps)
	}
	pos := now.Sub(r.startedAt)
	if r.position != nil {
		pos = r.position()
	}
	step := recStep{MarkedAt: now, Pos: max(pos, 0), Note: note}
	r.steps = append(r.steps, step)
	return step, len(r.steps), nil
}

// alignSteps aligns positions measured as time elapsed since start to the video's time: when the video is shorter than
// the elapsed time, the difference is ffmpeg's startup before it recorded anything, and it is subtracted from every
// step. If the video length is unknown, positions stay as they are.
func alignSteps(steps []recStep, elapsed time.Duration, videoSec float64) {
	if videoSec <= 0 {
		return
	}
	lag := elapsed - time.Duration(videoSec*float64(time.Second))
	if lag <= 0 {
		return
	}
	for i := range steps {
		steps[i].Pos = max(steps[i].Pos-lag, 0)
	}
}

// cleanStepNote folds a note into one line (newlines and tabs become spaces, control characters are removed), at most
// recStepNoteMax characters.
func cleanStepNote(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > recStepNoteMax {
		s = string(r[:recStepNoteMax]) + "…"
	}
	return s
}

// recordedSteps converts the marked steps into what control receives; with withFrames it extracts each step's frame from
// the recording as its screenshot (call it while the recording file still exists).
func recordedSteps(rec stoppedRecording, withFrames bool) []RecordedStep {
	out := make([]RecordedStep, len(rec.Steps))
	for i, st := range rec.Steps {
		out[i] = RecordedStep{AtMs: st.Pos.Milliseconds(), MarkedAt: st.MarkedAt.UTC(), Note: st.Note}
	}
	if !withFrames || len(out) == 0 {
		return out
	}
	end := time.Duration(rec.VideoSec * float64(time.Second))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(stepFrameWorkers, len(out)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				img, err := frameNear(rec.Path, rec.Steps[i].Pos, end)
				if err != nil {
					log.Printf("[boxd] record step %d at %s: %v", i+1, rec.Steps[i].Pos.Round(time.Millisecond), err)
					continue
				}
				out[i].Image = img
				if cfg, _, err := image.DecodeConfig(bytes.NewReader(img)); err == nil {
					out[i].Width, out[i].Height = cfg.Width, cfg.Height
				}
			}
		}()
	}
	for i := range out {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return out
}

// frameNear extracts the frame at at. The last step can be slightly later than the video's last frame (marked just
// before stopping); if no frame is there, it steps back a little at a time. end is the video length (0 if unknown),
// and at is first clamped within it.
func frameNear(path string, at, end time.Duration) ([]byte, error) {
	if end > 0 && at > end-50*time.Millisecond {
		at = max(end-50*time.Millisecond, 0)
	}
	err := errors.New("no frame in the recording")
	for _, back := range []time.Duration{0, 300 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second} {
		t := max(at-back, 0)
		img, ferr := videoFrame(path, t, stepFrameMaxSide)
		if ferr == nil && len(img) > 0 {
			return img, nil
		}
		if ferr != nil {
			err = ferr
		}
		if t == 0 {
			break
		}
	}
	return nil, err
}

// videoFrame extracts the frame at at as JPEG; when maxSide is above 0 the long side is scaled down to it (never up).
// It returns nothing when at is past the end of the video.
func videoFrame(path string, at time.Duration, maxSide int) ([]byte, error) {
	args := []string{"-loglevel", "error", "-ss", fmt.Sprintf("%.3f", at.Seconds()), "-i", path, "-frames:v", "1"}
	if maxSide > 0 {
		args = append(args, "-vf", fmt.Sprintf("scale=w=min(%[1]d\\,iw):h=min(%[1]d\\,ih):force_original_aspect_ratio=decrease", maxSide))
	}
	return runCapture("ffmpeg", 10*time.Second, append(args, "-f", "image2", "-c:v", "mjpeg", "-q:v", "3", "-")...)
}

// handleRecordStep serves psbx-mark in the box: the body is the step's note (plain text), marked at the current moment
// of the recording in progress. It accepts only requests from inside the box (loopback) and needs no token (like
// /admin/reload): test scripts and agent commands run in the box have no box token.
func (b *Box) handleRecordStep(w http.ResponseWriter, r *http.Request) {
	if !fromLoopback(r) {
		writeErr(w, http.StatusForbidden, errors.New("steps are marked from inside the box: psbx-mark '<what you did → what happened>'"))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 8<<10))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	note := cleanStepNote(string(raw))
	if note == "" {
		writeErr(w, http.StatusBadRequest, errors.New("say what this step did and what happened, e.g. psbx-mark 'Tapped Buy → a confirmation dialog opened, paying with the gift voucher'"))
		return
	}
	step, n, err := b.recorder.Mark(note, b.now())
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"step": n, "atMs": step.Pos.Milliseconds(), "at": clockText(step.Pos)})
}

// clockText formats a time in the video as 0:12 or 1:05:09 (psbx-mark shows it to the agent).
func clockText(d time.Duration) string {
	s := int(d / time.Second)
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}
