package twin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/parallel-preview/parallelpreview/server/ai"
	"github.com/parallel-preview/parallelpreview/server/lang"
)

// verdict.go — what the person would send back. The review twin goes through a version step by step on a small model;
// when it is through, JudgeModel looks at every screen it went through at once and writes the points the person would
// give their AI. An empty list passes the version.

const verdictSystem = `%s

You have just gone through this version. You get what you asked for, what the AI says about this version, and the screens you went through, in order, with what you did on each. Now tell your AI what to change.

- Say what you would really send back after looking at these screens: first what differs from what you asked for or does not work, then what you always catch.
- Every point names the thing and where it is, and the change you want: take it out, merge the two, make it one line, move it next to ..., line it up with ..., go back to the place it came from. One or two short sentences, in %s, the plain way you talk to your AI.
- You know this product and why you asked for it. A newcomer's doubts are not yours: never write that something is unexplained, that you are not sure what it does, or that a hint, a label or a confirmation is missing. If something is not worth its place, say to take it out.
- Look at the picture again before you write a point: only what is really there. Leave out what the pictures cannot show, a screen that was still loading, how the AI should work, test or report, and what you would let pass.
- Few points, the ones that matter to you, most important first. Nothing worth sending back means an empty list: that is how you pass a version.

Answer with JSON only: {"findings":[{"step":N,"text":"..."}]} with the number of the screen where it shows.`

const verdictSchema = `{"type":"object","properties":{"findings":{"type":"array","items":{"type":"object","properties":{"step":{"type":"integer"},"text":{"type":"string"}},"required":["step","text"],"additionalProperties":false}}},"required":["findings"],"additionalProperties":false}`

func (e *Engine) verdict(ctx context.Context, t Test, steps []Step, noted []Finding) ([]Finding, error) {
	var b strings.Builder
	b.WriteString(t.Brief)
	b.WriteString("\n\nThe screens you went through (IMG n is screen n):\n")
	images := make([]string, 0, len(steps))
	for _, st := range steps {
		fmt.Fprintf(&b, "%d. %s: %s\n", st.N, st.Title, st.Text)
		img, err := e.Shots.Kept(ctx, st.ImageKey)
		if err != nil {
			return nil, err
		}
		images = append(images, img)
	}
	if len(noted) > 0 {
		b.WriteString("\nWhat you noted on the way:\n")
		for _, f := range noted {
			fmt.Fprintf(&b, "- (screen %d) %s\n", f.Step, f.Text)
		}
	}
	req := ai.Request{SystemPrompt: fmt.Sprintf(verdictSystem, t.Who, lang.Name(t.Lang)), Prompt: b.String(),
		Action: t.Action, Model: JudgeModel, Temperature: 0.2, MaxTokens: 4000, Images: images, Schema: json.RawMessage(verdictSchema)}
	for try := 1; ; try++ {
		res, err := e.AI.Prompt(ctx, t.Member, req)
		if err != nil {
			return nil, err
		}
		var out struct {
			Findings []struct {
				Step int    `json:"step"`
				Text string `json:"text"`
			} `json:"findings"`
		}
		if err := jsonObject(res.Content, &out); err != nil {
			if try < 3 {
				continue
			}
			return nil, fmt.Errorf("what to send back: %w: %.200s", err, res.Content)
		}
		findings := []Finding{}
		for _, f := range out.Findings {
			if text := strings.TrimSpace(f.Text); text != "" && f.Step >= 1 && f.Step <= len(steps) {
				findings = append(findings, Finding{Step: f.Step, Text: text, ImageKey: steps[f.Step-1].ImageKey})
			}
		}
		return findings, nil
	}
}
