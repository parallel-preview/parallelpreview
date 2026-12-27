// Package twin is the review twin and the AI testers: an AI that uses a version the way a given person would, one
// screen at a time, and writes down what that person would want changed.
//
// The engine knows two things only: a model (server/ai.Client) and a screen it can see and tap (Screen: open, do a
// step, close, the same fields as a box's /screens). Who the tester is comes in as text: the review twin's
// persona is learned from what the person wrote to their AI before (learn.go); an AI tester's persona is one of
// several people made up from what the product is for (testers.go).
//
// Each step the model gets only the screen right now (tappable things framed and numbered) and one line for every
// step before; it does not re-read earlier screenshots. Every step's picture, title and note is how it tested; the
// problems it sees along the way are kept with the step where it saw them. When it is through, a stranger's notes are
// tidied up (merge) and the review twin says what the person would send back (verdict.go).
package twin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/parallel-preview/parallelpreview/server/ai"
	"github.com/parallel-preview/parallelpreview/server/lang"
	"github.com/parallel-preview/parallelpreview/twin/screen"
)

const (
	// MaxSteps and Timeout bound one AI using one version: it stops there even when it never says it is done.
	MaxSteps = 25
	Timeout  = 20 * time.Minute
	// MergeModel tidies up one tester's findings.
	MergeModel = "claude-haiku-5-5"
)

// Screen is a screen the tester can see and tap. Inside a box it is boxd's /screens; on your own computer it is a
// screen.Manager driving your local Chrome. Act errors wrap screen.ErrBadStep (the step cannot be done; the screen did
// not change) or screen.ErrBrowser (the browser failed during the step; shoot again).
type Screen interface {
	Open(ctx context.Context, req screen.OpenRequest) (*screen.Shot, error)
	Act(ctx context.Context, id string, step screen.Step) (*screen.Shot, error)
	Close(ctx context.Context, id string) error
}

// Shots keeps the pictures of a test.
type Shots interface {
	// Keep stores the clean picture of one step and returns the key the step refers to.
	Keep(ctx context.Context, name string, png []byte) (key string, err error)
	// ForModel makes the numbered picture of one step readable by the model (a URL or a data: URL). done is called
	// once the model has answered for that step.
	ForModel(ctx context.Context, name string, png []byte) (url string, done func(), err error)
	// Kept makes a picture Keep stored readable by the model.
	Kept(ctx context.Context, key string) (url string, err error)
}

// Step is one step an AI took: what it did and why, and the screen just before.
type Step struct {
	N        int       `json:"n"`
	Title    string    `json:"title"`
	Text     string    `json:"text"`
	ImageKey string    `json:"imageKey,omitempty"`
	Width    int       `json:"width,omitempty"`
	Height   int       `json:"height,omitempty"`
	At       time.Time `json:"at"`
}

// Finding is one problem the AI saw: one sentence and the step where it saw it (its picture is that step's).
type Finding struct {
	Step     int    `json:"step"`
	Text     string `json:"text"`
	ImageKey string `json:"imageKey,omitempty"`
}

// Test is one AI using one version.
type Test struct {
	// Member is who the model calls are for (ai.Client's member: the hosted service bills them).
	Member string
	// ScreenID names the tester's screen (1-63 lowercase letters, digits or -; see ScreenID).
	ScreenID string
	URL      string
	Desktop  bool
	// Lang is the account's language (zh-Hant, en, ja, ko, vi): what the tester writes in and its browser's language.
	Lang   string
	Model  string
	Action string
	// Who is who the tester is and what it is after (the persona); Brief is what it knows about this version.
	Who, Brief string
	// Owner: the tester is the person who asked for this product (the review twin): it knows the product, looks for what
	// that person would send back, and says it the way they would. Otherwise it is a stranger opening it for the first
	// time (an AI tester), and everything that gets in its way counts.
	Owner bool
	// Shots names each step's pictures Shots+"-NN.png".
	Shots string
	// OnStep is called after every step, so a page can show how far it got.
	OnStep func(steps []Step, findings []Finding)
}

// Engine runs tests.
type Engine struct {
	AI     ai.Client
	Screen Screen
	Shots  Shots
}

const testSystem = `You are trying out a product on a %s, as the person described below. You only see the screen and use it with your fingers: you cannot read its code, logs or data, and you cannot ask anyone.

%s

Each turn you get the screen right now. Things you can tap are framed and numbered for you (the number sits in the frame's top-left corner): the frames and numbers are not part of the product. Choose ONE next action:
- {"action":"click","mark":N}: tap thing N; {"action":"click","x":X,"y":Y} taps a point of the screenshot (pixels) that has no number
- {"action":"long_press","mark":N}
- {"action":"type","mark":N,"text":"..."}: tap field N and type the text
- {"action":"key","key":"Enter"} (Enter, Backspace, Tab, Escape)
- {"action":"scroll","direction":"down","amount":3} (up, down, left, right)
- {"action":"back"}: the browser's back
- {"action":"wait","seconds":2}: wait for something that is loading

Use it the way this person would to get what they came for; when something gets in the way, react as they would. %s
Write everything in %s.
Answer with JSON only:
{"title":"what you do now, a few words","note":"one or two sentences: what you see and why you do this","action":{...},"findings":[{"text":"..."}],"done":false}
"findings" are new problems you see on THIS screen, each %s; leave out ones already noted. %s You have at most %d steps.`

// What each kind of tester looks for, how it writes a problem down, and when it is through (testSystem).
const (
	strangerNotice  = `Notice everything that is confusing, broken, slow, missing, in the way, or not what this person wants.`
	strangerFinding = `one plain sentence from this person's point of view (what they tried, what happened, why it is a problem), concrete enough to act on, without proposing how to build it`
	strangerDone    = `When this person has done what they came for, they look around at what else is there and check that it really worked, as people do with something new. When they have seen enough, or cannot go further, answer "done":true with no action, and add to "findings" what slowed them down, made them hesitate or left them unsure anywhere along the way and is not noted yet.`

	ownerNotice  = `Go through it the way described above, in that order, and notice what this person would send back: what differs from what they asked for, what does not work, and what they always catch. They know this product and why they asked for it, so a newcomer's doubts (something unexplained, not sure what a button does, a missing hint) are not problems.`
	ownerFinding = `one plain sentence: which thing, where it is, and what is wrong with it`
	ownerDone    = `When this person has gone through it the way they do, or cannot go further, answer "done":true with no action.`
)

// answerSchema is testSystem's answer: each action has its own fields and no others.
const answerSchema = `{"type":"object","properties":{
"title":{"type":"string"},
"note":{"type":"string"},
"action":{"anyOf":[
{"type":"object","properties":{"action":{"type":"string","enum":["click","long_press"]},"mark":{"type":"integer"}},"required":["action","mark"],"additionalProperties":false},
{"type":"object","properties":{"action":{"type":"string","enum":["click"]},"x":{"type":"number"},"y":{"type":"number"}},"required":["action","x","y"],"additionalProperties":false},
{"type":"object","properties":{"action":{"type":"string","enum":["type"]},"mark":{"type":"integer"},"text":{"type":"string"}},"required":["action","mark","text"],"additionalProperties":false},
{"type":"object","properties":{"action":{"type":"string","enum":["key"]},"key":{"type":"string","enum":["Enter","Backspace","Tab","Escape"]}},"required":["action","key"],"additionalProperties":false},
{"type":"object","properties":{"action":{"type":"string","enum":["scroll"]},"direction":{"type":"string","enum":["up","down","left","right"]},"amount":{"type":"integer"}},"required":["action","direction","amount"],"additionalProperties":false},
{"type":"object","properties":{"action":{"type":"string","enum":["back"]}},"required":["action"],"additionalProperties":false},
{"type":"object","properties":{"action":{"type":"string","enum":["wait"]},"seconds":{"type":"number"}},"required":["action","seconds"],"additionalProperties":false},
{"type":"null"}]},
"findings":{"type":"array","items":{"type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false}},
"done":{"type":"boolean"}},
"required":["title","note","action","findings","done"],"additionalProperties":false}`

type answer struct {
	Title    string      `json:"title"`
	Note     string      `json:"note"`
	Action   screen.Step `json:"action"`
	Findings []struct {
		Text string `json:"text"`
	} `json:"findings"`
	Done bool `json:"done"`
}

// Run lets one AI use the version at t.URL and returns every step and the problems it saw.
func (e *Engine) Run(ctx context.Context, t Test) ([]Step, []Finding, error) {
	if e.AI == nil {
		return nil, nil, errors.New("no model is configured for the review twin")
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	shot, err := e.Screen.Open(ctx, screen.OpenRequest{ID: t.ScreenID, URL: t.URL, Desktop: t.Desktop, Lang: BrowserLang(t.Lang)})
	if err != nil {
		return nil, nil, fmt.Errorf("open the tester screen: %w", err)
	}
	defer func() {
		if err := e.Screen.Close(context.WithoutCancel(ctx), t.ScreenID); err != nil {
			log.Printf("[twin] close tester screen %s: %v", t.ScreenID, err)
		}
	}()
	device := "phone"
	if t.Desktop {
		device = "computer"
	}
	notice, finding, through := strangerNotice, strangerFinding, strangerDone
	if t.Owner {
		notice, finding, through = ownerNotice, ownerFinding, ownerDone
	}
	system := fmt.Sprintf(testSystem, device, t.Who, notice, lang.Name(t.Lang), finding, through, MaxSteps)
	var steps []Step
	var findings []Finding
	lastErr := ""
	for n := 1; n <= MaxSteps; n++ {
		key, err := e.Shots.Keep(ctx, fmt.Sprintf("%s-%02d.png", t.Shots, n), shot.PNG)
		if err != nil {
			return steps, findings, err
		}
		img, done, err := e.Shots.ForModel(ctx, fmt.Sprintf("%s-%02d-marks.png", t.Shots, n), shot.Marked)
		if err != nil {
			return steps, findings, err
		}
		ans, err := e.turn(ctx, t, system, steps, findings, shot, lastErr, img)
		done()
		if err != nil {
			return steps, findings, err
		}
		steps = append(steps, Step{N: n, Title: strings.TrimSpace(ans.Title), Text: strings.TrimSpace(ans.Note), ImageKey: key, Width: shot.Width, Height: shot.Height, At: time.Now().UTC()})
		for _, f := range ans.Findings {
			if text := strings.TrimSpace(f.Text); text != "" {
				findings = append(findings, Finding{Step: n, Text: text, ImageKey: key})
			}
		}
		if t.OnStep != nil {
			t.OnStep(steps, findings)
		}
		if ans.Done {
			break
		}
		next, err := e.Screen.Act(ctx, t.ScreenID, ans.Action)
		if errors.Is(err, screen.ErrBadStep) {
			// a mark not on the screen, a point outside it: ask again on the same screen, saying what was wrong
			lastErr = strings.TrimPrefix(err.Error(), screen.ErrBadStep.Error()+": ")
			continue
		}
		if errors.Is(err, screen.ErrBrowser) {
			// the browser failed during the step (often a page change): shoot the screen as it is now and go on
			msg := strings.TrimPrefix(err.Error(), screen.ErrBrowser.Error()+": ")
			if next, err = e.Screen.Act(ctx, t.ScreenID, screen.Step{Action: "screenshot"}); err != nil {
				return steps, findings, err
			}
			lastErr = msg
			shot = next
			continue
		}
		if err != nil {
			return steps, findings, err
		}
		lastErr = ""
		shot = next
	}
	if t.Owner {
		findings, err = e.verdict(ctx, t, steps, findings)
	} else {
		findings, err = e.merge(ctx, t, findings)
	}
	return steps, findings, err
}

func (e *Engine) turn(ctx context.Context, t Test, system string, steps []Step, findings []Finding, shot *screen.Shot, lastErr, img string) (*answer, error) {
	var b strings.Builder
	b.WriteString(t.Brief)
	b.WriteString("\n\nSteps so far:\n")
	if len(steps) == 0 {
		b.WriteString("(none: this is the first screen)\n")
	}
	for _, st := range steps {
		fmt.Fprintf(&b, "%d. %s: %s\n", st.N, st.Title, st.Text)
	}
	if len(findings) > 0 {
		b.WriteString("\nProblems you already noted:\n")
		for _, f := range findings {
			fmt.Fprintf(&b, "- %s\n", f.Text)
		}
	}
	if lastErr != "" {
		fmt.Fprintf(&b, "\nYour last action could not be done: %s. The screen did not change.\n", lastErr)
	}
	fmt.Fprintf(&b, "\nNow (step %d of at most %d): %q %s\n", len(steps)+1, MaxSteps, shot.Title, shot.URL)
	if shot.LoadError != "" {
		fmt.Fprintf(&b, "The page failed to load: %s\n", shot.LoadError)
	}
	b.WriteString("Numbered things on the screen:\n")
	for _, m := range shot.Marks {
		fmt.Fprintf(&b, "%d %s %q\n", m.N, m.Role, m.Text)
	}
	fmt.Fprintf(&b, "\nIMG 1 is the screen now (%dx%d pixels, with the numbers).", shot.Width, shot.Height)
	req := ai.Request{SystemPrompt: system, Prompt: b.String(), Action: t.Action, Model: t.Model, Temperature: 0.3, MaxTokens: 900, Images: []string{img}, Schema: json.RawMessage(answerSchema)}
	var lastParse error
	for try := 0; try < 3; try++ {
		res, err := e.AI.Prompt(ctx, t.Member, req)
		if err != nil {
			return nil, err
		}
		ans, err := parseAnswer(res.Content)
		if err == nil {
			return ans, nil
		}
		lastParse = err
		req.Prompt = fmt.Sprintf("%s\n\nYour last answer could not be used (%v). Answer with one valid JSON object only, in the format given.", b.String(), err)
	}
	return nil, lastParse
}

func parseAnswer(content string) (*answer, error) {
	var ans answer
	if err := jsonObject(content, &ans); err != nil {
		return nil, fmt.Errorf("the tester's JSON: %w: %.200s", err, content)
	}
	if !ans.Done && ans.Action.Action == "" {
		return nil, fmt.Errorf("the tester's JSON: neither an action nor done: %.200s", content)
	}
	return &ans, nil
}

// jsonObject reads the first { to the last } of a model's answer into v. The error says what is wrong with it.
func jsonObject(content string, v any) error {
	start, end := strings.Index(content, "{"), strings.LastIndex(content, "}")
	if start < 0 || end <= start {
		return errors.New("no JSON object")
	}
	return json.Unmarshal([]byte(content[start:end+1]), v)
}

const mergeSystem = `You tidy up the problems one tester noted while using a product, step by step. Several notes often describe the same problem from different screens.
Merge notes that describe the same problem into one, written as one plain sentence in %s from the tester's point of view, concrete enough to act on, without proposing how to build it. Keep problems that are really different apart. Put the most important first.
Answer with JSON only: {"findings":[{"text":"...","from":[numbers of the notes it merges]}]}`

const mergeSchema = `{"type":"object","properties":{"findings":{"type":"array","items":{"type":"object","properties":{"text":{"type":"string"},"from":{"type":"array","items":{"type":"integer"}}},"required":["text","from"],"additionalProperties":false}}},"required":["findings"],"additionalProperties":false}`

// merge joins notes about the same problem into one (its picture is the earliest step's), most important first.
func (e *Engine) merge(ctx context.Context, t Test, findings []Finding) ([]Finding, error) {
	if len(findings) < 2 {
		return findings, nil
	}
	var b strings.Builder
	for i, f := range findings {
		fmt.Fprintf(&b, "%d. (step %d) %s\n", i+1, f.Step, f.Text)
	}
	res, err := e.AI.Prompt(ctx, t.Member, ai.Request{SystemPrompt: fmt.Sprintf(mergeSystem, lang.Name(t.Lang)), Prompt: b.String(),
		Action: t.Action, Model: MergeModel, Temperature: 0, MaxTokens: 3000, Schema: json.RawMessage(mergeSchema)})
	if err != nil {
		return nil, err
	}
	var out struct {
		Findings []struct {
			Text string `json:"text"`
			From []int  `json:"from"`
		} `json:"findings"`
	}
	if jsonObject(res.Content, &out) != nil || len(out.Findings) == 0 {
		return findings, nil // cannot merge: keep them as they are (more notes, never fewer)
	}
	merged := make([]Finding, 0, len(out.Findings))
	for _, f := range out.Findings {
		text := strings.TrimSpace(f.Text)
		first := 0
		for _, n := range f.From {
			if n >= 1 && n <= len(findings) && (first == 0 || findings[n-1].Step < findings[first-1].Step) {
				first = n
			}
		}
		if text == "" || first == 0 {
			continue
		}
		merged = append(merged, Finding{Step: findings[first-1].Step, Text: text, ImageKey: findings[first-1].ImageKey})
	}
	if len(merged) == 0 {
		return findings, nil
	}
	return merged, nil
}

// ScreenID is a tester screen id from a prefix and any id: lowercase letters, digits and -, at most 63.
func ScreenID(prefix, id string) string {
	id = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		}
		return '-'
	}, id)
	return Clip(prefix+"-"+id, 63)
}

// Clip cuts s to n characters, adding … when it cut.
func Clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// DataURL is a PNG as a data: URL, for models reached without a place to put pictures.
func DataURL(png []byte) string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
}

// StepsJSON is the steps as stored: [] when there are none.
func StepsJSON(steps []Step) json.RawMessage {
	if len(steps) == 0 {
		return json.RawMessage(`[]`)
	}
	raw, _ := json.Marshal(steps)
	return raw
}
