package twin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/parallel-preview/parallelpreview/server/ai"
	"github.com/parallel-preview/parallelpreview/twin/screen"
)

type fakeAI struct {
	answer func(req ai.Request) string
	calls  []ai.Request
}

func (f *fakeAI) Prompt(_ context.Context, _ string, req ai.Request) (*ai.Result, error) {
	f.calls = append(f.calls, req)
	return &ai.Result{Content: f.answer(req), Model: req.Model}, nil
}

type fakeScreen struct {
	opened, closed bool
	steps          []screen.Step
	fail           map[int]error // step number (1-based) → error for that Act
}

func (f *fakeScreen) shot() *screen.Shot {
	return &screen.Shot{PNG: []byte("png"), Marked: []byte("marked"), Width: 390, Height: 844, Title: "Shop", URL: "https://example.test/",
		Marks: []screen.Mark{{N: 1, Role: "button", Text: "Book"}}}
}

func (f *fakeScreen) Open(_ context.Context, req screen.OpenRequest) (*screen.Shot, error) {
	f.opened = true
	return f.shot(), nil
}

func (f *fakeScreen) Act(_ context.Context, _ string, step screen.Step) (*screen.Shot, error) {
	f.steps = append(f.steps, step)
	if err := f.fail[len(f.steps)]; err != nil {
		return nil, err
	}
	return f.shot(), nil
}

func (f *fakeScreen) Close(context.Context, string) error { f.closed = true; return nil }

type memShots struct{ kept []string }

func (m *memShots) Keep(_ context.Context, name string, _ []byte) (string, error) {
	m.kept = append(m.kept, name)
	return "k/" + name, nil
}

func (m *memShots) ForModel(_ context.Context, name string, png []byte) (string, func(), error) {
	return DataURL(png), func() {}, nil
}

func (m *memShots) Kept(_ context.Context, key string) (string, error) { return "data:" + key, nil }

func TestRunStepsFindingsAndMerge(t *testing.T) {
	turn := 0
	f := &fakeAI{answer: func(req ai.Request) string {
		if strings.Contains(req.SystemPrompt, "tidy up the problems") {
			return `{"findings":[{"text":"The book button is hard to hit","from":[2,1]}]}`
		}
		turn++
		switch turn {
		case 1:
			if len(req.Images) != 1 || !strings.HasPrefix(req.Images[0], "data:image/png;base64,") {
				t.Errorf("images = %v", req.Images)
			}
			return `{"title":"Tap book","note":"looking for booking","action":{"action":"click","mark":9},"findings":[{"text":"button too small"}]}`
		case 2:
			if !strings.Contains(req.Prompt, "could not be done: mark 9 is not on the last screenshot") {
				t.Errorf("turn 2 prompt misses the bad step: %s", req.Prompt)
			}
			return `{"title":"Tap book","note":"again","action":{"action":"click","mark":1},"findings":["hard to tap"]}`
		case 3:
			// the model is told which field was wrong: without that it repeats the same shape until it runs out of tries
			if !strings.Contains(req.Prompt, "could not be used") || !strings.Contains(req.Prompt, "cannot unmarshal string") || !strings.Contains(req.Prompt, "findings") {
				t.Errorf("retry prompt = %s", req.Prompt)
			}
			return `{"title":"Tap book","note":"again","action":{"action":"click","mark":1},"findings":[{"text":"hard to tap"}]}`
		case 4:
			if !strings.Contains(req.Prompt, "could not be done: page changed") {
				t.Errorf("turn 4 prompt misses the browser error: %s", req.Prompt)
			}
			return `{"title":"Tap book","note":"again","action":{"click":"1"},"findings":[],"done":false}`
		case 5:
			// an answer that names no action is not the end of the test
			if !strings.Contains(req.Prompt, "neither an action nor done") {
				t.Errorf("turn 5 prompt = %s", req.Prompt)
			}
			return `{"title":"Done","note":"booked","done":true}`
		}
		t.Fatalf("too many turns")
		return ""
	}}
	sc := &fakeScreen{fail: map[int]error{
		1: fmt.Errorf("%w: mark 9 is not on the last screenshot", screen.ErrBadStep),
		2: fmt.Errorf("%w: page changed", screen.ErrBrowser),
	}}
	shots := &memShots{}
	e := &Engine{AI: f, Screen: sc, Shots: shots}
	var seen int
	steps, findings, err := e.Run(context.Background(), Test{ScreenID: "twin-r1", URL: "https://example.test/", Lang: "en", Model: TwinModel, Action: TwinAction,
		Who: "who", Brief: "brief", Shots: "twin/r1", OnStep: func(s []Step, _ []Finding) { seen = len(s) }})
	if err != nil {
		t.Fatal(err)
	}
	if !sc.opened || !sc.closed {
		t.Errorf("screen opened %v closed %v", sc.opened, sc.closed)
	}
	if len(steps) != 3 || seen != 3 || steps[0].ImageKey != "k/twin/r1-01.png" {
		t.Fatalf("steps = %+v", steps)
	}
	// the browser error's step is followed by a plain screenshot
	if len(sc.steps) != 3 || sc.steps[2].Action != "screenshot" {
		t.Errorf("screen steps = %+v", sc.steps)
	}
	if len(findings) != 1 || findings[0].Step != 1 || findings[0].ImageKey != "k/twin/r1-01.png" {
		t.Errorf("findings = %+v", findings)
	}
	for _, call := range f.calls {
		if !json.Valid(call.Schema) {
			t.Errorf("schema = %s", call.Schema)
		}
	}
	if !strings.Contains(f.calls[0].SystemPrompt, "Write everything in English") {
		t.Errorf("system prompt language: %s", f.calls[0].SystemPrompt)
	}
}

// The review twin says what the person would send back after looking at every screen again; a stranger's notes are merged.
func TestRunOwnerVerdict(t *testing.T) {
	asked := 0
	f := &fakeAI{answer: func(req ai.Request) string {
		if strings.Contains(req.SystemPrompt, "tell your AI what to change") {
			if asked++; asked == 1 {
				return "cut off {"
			}
			if req.Model != JudgeModel || len(req.Images) != 2 || req.Images[0] != "data:k/twin/r1-01.png" || !strings.Contains(req.Prompt, "- (screen 1) button too small") || !strings.Contains(req.SystemPrompt, "who") {
				t.Errorf("verdict request = %+v", req)
			}
			return `{"findings":[{"step":2,"text":" Take the banner out "},{"step":7,"text":"no such screen"},{"step":1,"text":""}]}`
		}
		if !strings.Contains(req.SystemPrompt, "a newcomer's doubts") || strings.Contains(req.SystemPrompt, "left them unsure") {
			t.Errorf("system prompt = %s", req.SystemPrompt)
		}
		if strings.Contains(req.Prompt, "this is the first screen") {
			return `{"title":"Tap book","note":"booking","action":{"action":"click","mark":1},"findings":[{"text":"button too small"}]}`
		}
		return `{"title":"Done","note":"booked","done":true}`
	}}
	_, findings, err := (&Engine{AI: f, Screen: &fakeScreen{}, Shots: &memShots{}}).Run(context.Background(),
		Test{ScreenID: "twin-r1", URL: "https://example.test/", Lang: "en", Model: TwinModel, Action: TwinAction, Who: "who", Brief: "brief", Owner: true, Shots: "twin/r1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Text != "Take the banner out" || findings[0].ImageKey != "k/twin/r1-02.png" {
		t.Errorf("findings = %+v", findings)
	}
}

func TestRunStopsOnScreenFailure(t *testing.T) {
	f := &fakeAI{answer: func(ai.Request) string {
		return `{"title":"t","note":"n","action":{"action":"click","mark":1}}`
	}}
	boom := errors.New("box gone")
	sc := &fakeScreen{fail: map[int]error{1: boom}}
	_, _, err := (&Engine{AI: f, Screen: sc, Shots: &memShots{}}).Run(context.Background(), Test{ScreenID: "x", URL: "https://e.test"})
	if !errors.Is(err, boom) || !sc.closed {
		t.Fatalf("err = %v closed = %v", err, sc.closed)
	}
}

func TestScreenID(t *testing.T) {
	if got := ScreenID("ai", "tst_AB.c"); got != "ai-tst-ab-c" {
		t.Errorf("ScreenID = %q", got)
	}
	if got := ScreenID("twin", strings.Repeat("a", 100)); len([]rune(got)) != 64 { // 63 and the …
		t.Errorf("ScreenID length = %d", len([]rune(got)))
	}
}
