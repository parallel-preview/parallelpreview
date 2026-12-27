package boxes

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"strings"
	"time"
)

// selftest.go is the agent's self-test before handover: sandbox_shot records a run, and after each step the test runs psbx-mark in the box to write "what was done → result";
// on stop, boxd takes each step's frame from the recording (boxd's recsteps.go). Here those frames are stored as screenshots of the same recording event, each with its position in the video, note and size
// (StepMedia's AtMs, Note, Width, Height), and the stop result attaches each one for the agent to see. After looking, the agent uses record describe to add the text the person reads (DescribeTest):
// each step's title, one to three paragraphs, what to look at in the screenshot (green boxes), and how the run was recorded. On the box page in the app, the AI section lists these one step per row:
// screenshot with green boxes on the left, step number, title and text on the right; tapping a screenshot enlarges the whole set.
// A recording still running at handover is finished first (finishTestRecording); the handover result tells the agent whether this version was self-tested (RoundTestRecordings).

// FeatureRecordSteps: boxd has psbx-mark and returns each step on stop. Older images lack it, so recordings are video only.
const FeatureRecordSteps = "record-steps"

// RecordingStep is one step returned to the agent on stop: time in the video, note, screenshot URL (one hour) and size. Steps without a screenshot have no url and are not shown in the app;
// steps with one are numbered Step in order (record describe refers to a step by it), and the screenshot itself is attached to the result for the agent (Recording.Pictures).
type RecordingStep struct {
	Step   int    `json:"step,omitempty"`
	At     string `json:"at"`
	AtMs   int64  `json:"atMs"`
	Note   string `json:"note"`
	URL    string `json:"url,omitempty"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
}

// recordStartNext tells the agent, in the record start result, what to do next.
func recordStartNext(b *Box) string {
	if !slices.Contains(b.BoxdFeatures, FeatureRecordSteps) {
		return "Recording. This box's image predates psbx-mark, so this recording reaches the person without steps; a new box has it. End it with record stop."
	}
	return "Recording. Go through the flow the way the person will; after each step run psbx-mark '<what you did → what happened>' in the box (in the sandbox_exec command that does the step, or from your test script), written in the person's language. Then call sandbox_shot record stop: it returns each step's picture for you to look at, and record describe then writes what the person reads beside each picture in their app."
}

// describeNext tells the agent, in the stop result, how to add the text the person reads.
const describeNext = "Look at each step's picture (attached after this JSON, each after its label; past the first 20, open its url), then call sandbox_shot record describe for this recording: " +
	"setup says how you tested (the account, the data, the screen size and which version); each step you describe gets a title (what you did), " +
	"text (one to three short paragraphs: what happened, what to look at) and looks (boxes in that picture's pixels around what the person should look at, drawn green). " +
	"The person's app shows the steps one row each: the picture with its green boxes on the left, the step number, title and text on the right; tapping a picture opens them all as one set. Write in the person's language."

// stepPicturesShown: how many screenshots the stop result attaches for the agent (roughly a thousand-plus tokens each); the rest are reachable by url.
const stepPicturesShown = 20

// StepPicture is one step screenshot (JPEG) attached for the agent on stop; Step matches RecordingStep's Step.
type StepPicture struct {
	Step  int
	Label string
	JPEG  []byte
}

// keepTestSteps stores each step screenshot boxd hands over on stop, returning the media appended after the recording, the steps for the agent and the screenshots attached for it.
// name is the recording's file name (without extension); the screenshots are stored beside it.
func (s *Service) keepTestSteps(ctx context.Context, b *Box, name string, steps []RecordedStep) ([]StepMedia, []RecordingStep, []StepPicture) {
	var media []StepMedia
	var pictures []StepPicture
	out := make([]RecordingStep, 0, len(steps))
	for i, st := range steps {
		at := max(st.AtMs, 0)
		step := RecordingStep{At: clockText(at), AtMs: at, Note: trimSummary(st.Note)}
		if len(st.Image) > 0 {
			key := ArtifactKey(b.TenantID, b.ID, "recordings", fmt.Sprintf("%s-step%02d.jpg", name, i+1))
			if err := s.artifacts.Put(ctx, key, "image/jpeg", st.Image); err != nil {
				log.Printf("[selftest] box %s: store screenshot of step %d: %v", b.ID, i+1, err)
			} else {
				media = append(media, StepMedia{Kind: MediaImage, Key: key, Bytes: int64(len(st.Image)), AtMs: &at, Note: step.Note, Width: st.Width, Height: st.Height})
				step.Step, step.Width, step.Height = len(media), st.Width, st.Height
				if url, _, err := s.handOverURL(ctx, key, presignGetTTL); err == nil {
					step.URL = url
				}
				if len(pictures) < stepPicturesShown {
					pictures = append(pictures, StepPicture{Step: step.Step, JPEG: st.Image,
						Label: fmt.Sprintf("Step %d at %s (%dx%d px): %s", step.Step, step.At, st.Width, st.Height, step.Note)})
				}
			}
		}
		out = append(out, step)
	}
	return media, out, pictures
}

// TestDescription is sandbox_shot record describe: after looking at each step's screenshot, the agent adds the text and green boxes the person reads in the app, written onto this box's latest recording.
// Note is what this run tests (the title; empty leaves it); Setup is how it was recorded (account, data, screen size, which version); Steps refer to steps by the numbers stop returned, and steps left out stay as they are.
type TestDescription struct {
	Note  string
	Setup string
	Steps []StepDescription
}

// StepDescription is one step: Title is what was done, Text one to three paragraphs (what happened, where to look), Looks the areas to look at in the screenshot (in that screenshot's pixels).
type StepDescription struct {
	Step  int
	Title string
	Text  []string
	Looks []LookRect
}

// LookRect is one box from the agent: top-left corner and size, in pixels of that step's screenshot.
type LookRect struct {
	X, Y, Width, Height float64
}

// Look is a stored green box, as fractions of the screenshot's width and height: x, y the top-left corner, w, h the size (the app scales it onto a screenshot of any size).
type Look struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

// DescribedTest is what record describe returns to the agent: the title and setup as written, and how each step looks now.
type DescribedTest struct {
	Note  string          `json:"note"`
	Setup string          `json:"setup,omitempty"`
	Steps []DescribedStep `json:"steps"`
	Next  string          `json:"next"`
}

// DescribedStep is what the person reads for one step in the app now: title, paragraphs, and how many green boxes.
type DescribedStep struct {
	Step  int      `json:"step"`
	Title string   `json:"title"`
	Text  []string `json:"text,omitempty"`
	Looks int      `json:"looks,omitempty"`
}

const (
	stepTitleMax   = 120 // a step's title (the bold line the person reads in the app)
	stepTextMax    = 3   // most paragraphs per step
	stepParaMax    = 300 // most characters per paragraph
	stepLooksMax   = 4   // most green boxes per step
	testSetupMax   = 300 // how it was recorded
	describedNext  = "The person's app now shows this recording this way: the title and setup on top, then one row per step with its picture and green boxes on the left and the step number, title and text on the right. Describe again to change it; sandbox_review hands the version over with it."
	noRecordingErr = "there is no recording to describe in this box: record the test first (sandbox_shot record start, psbx-mark after each step, record stop), look at the pictures record stop returns, then describe it"
)

// DescribeTest writes the agent's text and green boxes into this box's latest recording (the AI section in the app draws from it).
func (s *Service) DescribeTest(ctx context.Context, b *Box, d TestDescription) (DescribedTest, error) {
	note, setup := oneLine(d.Note, eventSummaryMax), oneLine(d.Setup, testSetupMax)
	if note == "" && setup == "" && len(d.Steps) == 0 {
		return DescribedTest{}, userErr(400, "describe needs at least one of note, setup or steps")
	}
	ev, err := s.store.latestRecording(ctx, b.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return DescribedTest{}, userErr(409, noRecordingErr)
	}
	if err != nil {
		return DescribedTest{}, err
	}
	media := slices.Clone(ev.stored)
	var steps []int // steps[n-1] is the position in media of step n's screenshot
	for i, m := range media {
		if m.Kind == MediaImage && m.AtMs != nil {
			steps = append(steps, i)
		}
	}
	if len(steps) == 0 && len(d.Steps) > 0 {
		return DescribedTest{}, userErr(409, "the latest recording has no step pictures: mark each step with psbx-mark while it records")
	}
	seen := map[int]bool{}
	for _, sd := range d.Steps {
		if sd.Step < 1 || sd.Step > len(steps) {
			return DescribedTest{}, userErr(400, "step %d: the latest recording has steps 1 to %d (the step numbers record stop returned)", sd.Step, len(steps))
		}
		if seen[sd.Step] {
			return DescribedTest{}, userErr(400, "step %d is described twice", sd.Step)
		}
		seen[sd.Step] = true
		m := &media[steps[sd.Step-1]]
		title := oneLine(sd.Title, stepTitleMax)
		if title == "" {
			return DescribedTest{}, userErr(400, "step %d needs a title: what you did, in a few words", sd.Step)
		}
		var text []string
		for _, p := range sd.Text {
			if p = oneLine(p, stepParaMax); p != "" {
				text = append(text, p)
			}
		}
		if len(text) > stepTextMax {
			return DescribedTest{}, userErr(400, "step %d has %d paragraphs of text; keep it to %d short ones", sd.Step, len(text), stepTextMax)
		}
		looks, err := lookFractions(sd.Looks, m.Width, m.Height)
		if err != nil {
			return DescribedTest{}, userErr(400, "step %d: %v", sd.Step, err)
		}
		m.Note, m.Detail, m.Looks = title, text, looks
	}
	if err := s.store.setRecordingText(ctx, ev.id, note, setup, media); err != nil {
		return DescribedTest{}, err
	}
	out := DescribedTest{Note: cmp.Or(note, ev.Note), Setup: cmp.Or(setup, ev.Setup), Next: describedNext}
	for n, i := range steps {
		m := media[i]
		out.Steps = append(out.Steps, DescribedStep{Step: n + 1, Title: m.Note, Text: m.Detail, Looks: len(m.Looks)})
	}
	return out, nil
}

// lookFractions converts pixel boxes to fractions of the screenshot's size; parts outside the screenshot are clipped, and a box entirely outside is an error.
func lookFractions(rects []LookRect, width, height int) ([]Look, error) {
	if len(rects) == 0 {
		return nil, nil
	}
	if len(rects) > stepLooksMax {
		return nil, fmt.Errorf("%d looks; box at most %d things per step", len(rects), stepLooksMax)
	}
	if width <= 0 || height <= 0 {
		return nil, errors.New("this recording's pictures have no recorded size, so nothing can be boxed in them: record the test again")
	}
	w, h := float64(width), float64(height)
	out := make([]Look, 0, len(rects))
	for _, r := range rects {
		x0, y0 := max(r.X, 0), max(r.Y, 0)
		x1, y1 := min(r.X+r.Width, w), min(r.Y+r.Height, h)
		if r.Width <= 0 || r.Height <= 0 || x1 <= x0 || y1 <= y0 {
			return nil, fmt.Errorf("look {x:%g, y:%g, width:%g, height:%g} is not inside the %dx%d picture", r.X, r.Y, r.Width, r.Height, width, height)
		}
		out = append(out, Look{X: round4(x0 / w), Y: round4(y0 / h), W: round4((x1 - x0) / w), H: round4((y1 - y0) / h)})
	}
	return out, nil
}

func round4(v float64) float64 { return math.Round(v*10000) / 10000 }

// oneLine folds s into one line (newlines become spaces, surrounding space trimmed), at most n characters.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		s = string(r[:n]) + "…"
	}
	return s
}

// latestRecording is this box's latest self-test recorded by the agent (with id and stored media); sql.ErrNoRows if none.
func (s *Store) latestRecording(ctx context.Context, boxID string) (BoxEvent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, at, kind, summary, coalesce(target, ''), note, actor, detail, ms, ok, media,
			exit_code, coalesce(signal, ''), timed_out, coalesce(error, ''), setup FROM box_events
		WHERE box_id = $1 AND kind = $2 AND detail = $3 AND actor <> $4 AND hidden_at IS NULL AND media IS NOT NULL
		ORDER BY at DESC, id DESC LIMIT 1`, boxID, EventShot, DetailRecord, ActorHuman)
	if err != nil {
		return BoxEvent{}, err
	}
	defer rows.Close()
	evs, err := scanEventsWithMedia(rows)
	if err != nil {
		return BoxEvent{}, err
	}
	if len(evs) == 0 {
		return BoxEvent{}, sql.ErrNoRows
	}
	return evs[0], nil
}

// setRecordingText writes back a recording's media (each step's text and green boxes); non-empty note and setup also replace the title and setup.
func (s *Store) setRecordingText(ctx context.Context, id int64, note, setup string, media []StepMedia) error {
	raw, err := json.Marshal(media)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE box_events SET media = $2,
			note = CASE WHEN $3::text = '' THEN note ELSE $3::text END,
			setup = CASE WHEN $4::text = '' THEN setup ELSE $4::text END
		WHERE id = $1`, id, raw, note, setup)
	return err
}

// clockText is a time in the video, written like 0:12 or 1:05:09.
func clockText(ms int64) string {
	sec := ms / 1000
	if sec >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", sec/3600, sec/60%60, sec%60)
	}
	return fmt.Sprintf("%d:%02d", sec/60, sec%60)
}

// finishTestRecording finishes a self-test recording still running at handover (stored like sandbox_shot record stop) so this version's timeline has it;
// otherwise nobody opens it after handover and the reaper only stops it without uploading. If the box cannot be reached or it fails, it only logs and does not block the handover.
func (s *Service) finishTestRecording(ctx context.Context, b *Box) {
	hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	h, err := s.boxd.Health(hctx, b, b.BoxToken)
	cancel()
	if err != nil || !h.Recording.Active {
		return
	}
	if _, err := s.Record(ctx, b, "stop", RecordOptions{}); err != nil {
		log.Printf("[selftest] box %s: finish self-test recording before handover: %v", b.ID, err)
		return
	}
	log.Printf("[selftest] box %s: recording still running at handover, kept as this version's self-test", b.ID)
}

// TestRecordings is the self-tests the agent recorded between one handover and the previous one: how many, how many steps marked, total seconds.
type TestRecordings struct {
	Recordings  int `json:"recordings"`
	Steps       int `json:"steps"`
	DurationSec int `json:"durationSec"`
}

// RoundTestRecordings counts the self-tests recorded between handover r and the previous one (returned to the agent by sandbox_review).
func (s *Service) RoundTestRecordings(ctx context.Context, b *Box, r *Review) (TestRecordings, error) {
	return s.store.testRecordings(ctx, b.ID, r.CreatedAt)
}

func (s *Store) testRecordings(ctx context.Context, boxID string, before time.Time) (TestRecordings, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT media FROM box_events
		WHERE box_id = $1 AND kind = $2 AND detail = $3 AND hidden_at IS NULL AND media IS NOT NULL AND at <= $4
			AND at > coalesce((SELECT max(created_at) FROM reviews WHERE box_id = $1 AND created_at < $4), '-infinity')`,
		boxID, EventShot, DetailRecord, before)
	if err != nil {
		return TestRecordings{}, err
	}
	defer rows.Close()
	var out TestRecordings
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return out, err
		}
		var media []StepMedia
		if err := json.Unmarshal(raw, &media); err != nil {
			return out, err
		}
		out.Recordings++
		for _, m := range media {
			switch {
			case m.Kind == MediaVideo:
				out.DurationSec += m.DurationSec
			case m.AtMs != nil:
				out.Steps++
			}
		}
	}
	return out, rows.Err()
}
