package twin

import (
	"fmt"
	"strings"
)

// persona.go — what the review twin gets for one version: how the person reviews (learned in learn.go), what they said
// while this was being made, what they said about earlier versions, and what the AI says about this version. Its first
// job is checking the version against the person's own words.

const (
	// TwinModel goes through a version step by step and reads the material the persona is learned from.
	TwinModel = "claude-haiku-5-5"
	// TwinAction names the review twin's model calls.
	TwinAction = "parallelpreview_review_twin"
	// LineChars is how much of what the person said on this line of work the twin reads (the newest).
	LineChars = 24000
	// RoundsMax is how many reports on earlier versions it reads.
	RoundsMax = 8
	// repliedToMax is how much of the AI message the person replied to goes with each thing they said.
	repliedToMax = 1500
)

// LineItem is one thing the person typed to their AI, with the AI message it replied to.
type LineItem struct {
	Text      string `json:"text"`
	RepliedTo string `json:"repliedTo,omitempty"`
}

// Brief is everything the review twin knows about one version.
type Brief struct {
	// Rules are how this person reviews; Usual and Most are how many things they point at in one go (PointsPerReport).
	Rules       []Rule
	Usual, Most int
	// Goal is what the product is for, as the AI was told when it started.
	Goal string
	// Line is what the person said while it was being made, oldest first (TrimLine).
	Line []LineItem
	// Rounds are what the person said about earlier versions, oldest first.
	Rounds []Round
	// Removed are the points the twin picked on earlier versions that the person threw out, the newest first.
	Removed []string
	// What is what the AI says about this version when handing it over.
	What string
}

// Round is what the person said about one earlier version: their words, and each thing they pointed at in its pictures
// with what they want (Note: "saw → want").
type Round struct {
	Text  string
	Meant []string
}

// RemovedMax is how many thrown-out points a brief carries.
const RemovedMax = 40

const twinWho = `You are the person who asked for this product. Your AI just handed over a version and you review it the way you always do, described below. Judge by that and by what you asked for, not by general best practice.

%s`

const twinBriefHead = `First compare this version with what the person asked for in their own words below: anything built that they never asked for, and anything they asked for that is missing or not done, comes before smaller details. When the person replied "ok", "do it", "go with these three" and the like to a message from the AI, only what their words point to counts as their decision: examples or details in that AI message they did not mention are the AI's, not theirs.`

// partHeads introduce each part of the persona to the model.
var partHeads = map[string]string{
	PartTry:   "How you go through a version:",
	PartCatch: "What you send back, and what you want done about it:",
	PartLike:  "How you want things to look and work:",
	PartPass:  "When you pass a version, when you send all of it back, and what you let go:",
}

// habits writes the persona out for the model, part by part.
func habits(b Brief) string {
	if len(b.Rules) == 0 {
		return "(nothing learned about this person yet: go by what they asked for)"
	}
	var out strings.Builder
	part := ""
	for _, r := range b.Rules {
		if r.Part != part {
			part = r.Part
			out.WriteString(partHeads[part] + "\n")
		}
		fmt.Fprintf(&out, "- %s\n", r.Text)
	}
	if b.Usual > 0 {
		fmt.Fprintf(&out, "In one go you usually point at %d or so, seldom more than %d.\n", b.Usual, b.Most)
	}
	return out.String()
}

// TwinPrompt turns a Brief into the twin's Who and Brief for a Test with Owner set.
func TwinPrompt(b Brief) (who, brief string) {
	var out strings.Builder
	out.WriteString(twinBriefHead)
	fmt.Fprintf(&out, "\n\nWhat this product is for (as the AI was told when it started):\n%s\n", b.Goal)
	if len(b.Line) > 0 {
		out.WriteString("\nWhat the person said while this was being made, oldest first (each with the AI message it replied to):\n")
		for _, c := range b.Line {
			if c.RepliedTo != "" {
				fmt.Fprintf(&out, "[the person replied to this AI message] %s\n", Clip(c.RepliedTo, repliedToMax))
			}
			fmt.Fprintf(&out, "[the person] %s\n\n", c.Text)
		}
	}
	if len(b.Rounds) > 0 {
		out.WriteString("\nWhat the person said about earlier versions, oldest first (under each, the things they pointed at in their pictures → what they want):\n")
		for _, r := range b.Rounds {
			fmt.Fprintf(&out, "- %s\n", Clip(r.Text, 2000))
			for _, meant := range r.Meant {
				fmt.Fprintf(&out, "  - %s\n", meant)
			}
		}
	}
	if len(b.Removed) > 0 {
		out.WriteString("\nPoints you raised on earlier versions that they threw out instead of sending. They do not mind these: never raise them again:\n")
		for _, t := range b.Removed {
			fmt.Fprintf(&out, "- %s\n", t)
		}
	}
	fmt.Fprintf(&out, "\nWhat the AI says about this version when handing it over:\n%s\n", b.What)
	return fmt.Sprintf(twinWho, habits(b)), out.String()
}

// TrimLine keeps the newest LineChars characters of what the person said (given newest first) and returns it
// oldest first. The newest one is always kept.
func TrimLine(newestFirst []LineItem) []LineItem {
	var out []LineItem
	total := 0
	for _, it := range newestFirst {
		total += len([]rune(it.Text)) + min(len([]rune(it.RepliedTo)), repliedToMax)
		if total > LineChars && len(out) > 0 {
			break
		}
		out = append(out, it)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}
