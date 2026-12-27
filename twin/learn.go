package twin

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/parallel-preview/parallelpreview/server/ai"
	"github.com/parallel-preview/parallelpreview/server/lang"
)

// learn.go — where the review twin's persona comes from: what the person said about the versions they were given.
//
// Material is of two kinds:
//   - report: a review report the person sent on a version or a draft, with what the AI said when handing it over.
//     Points the twin itself picked and the person sent along are not the person's words;
//   - reply: something the person typed to their AI, with the AI message it replied to. Orders and how an AI should
//     work are no review and give nothing.
//
// Two steps: Read picks the remarks out of each piece of material (what they saw, what they wanted instead, their own
// words; a remark whose words are not in what the person said is dropped). A report that still has its pictures is read
// with them, so that "this one" in their words becomes the thing they drew on or pointed at. Then Place puts the new
// remarks behind the lines of the profile (how they go through a version, what they send back, how they like things,
// when they pass) and changes the lines where the remarks ask for it: a new line, another wording, two merged, one
// dropped. So the profile grows with every report. Points the twin picked and the person threw out count too: they are
// things this person does not mind. A line the person deleted is never written back. Storage is the caller's: the
// server keeps it in its database, `parallelpreview twin` in a file on your computer (Profile).

const (
	// LearnAction names the model calls that learn the persona.
	LearnAction = "parallelpreview_review_twin_learn"
	// JudgeModel keeps the profile, and says what the person would send back about a version (verdict.go). Reading
	// material and using a version step by step is TwinModel's.
	JudgeModel = "claude-sonnet-5-6"
	// NotesMax is how many new remarks are placed at a time: reports first, the newest first in each kind. Once reports
	// give this many, what was typed is not read.
	NotesMax = 1200
	// LooseMax is how many older remarks no line covers yet are looked at again with the new ones.
	LooseMax = 200
	RulesMax = 40
	// SourcesMax is how many of the person's words a line shows, the newest.
	SourcesMax = 5
	// PicturesMax is how many pictures of a report are read: a request with more than 20 only takes small ones.
	PicturesMax = 20

	readAtOnce = 8
	handedMax  = 600
)

// The kinds of material.
const (
	KindReport = "report"
	KindReply  = "reply"
	// KindRemoved are the points the twin picked on a version that the person did not send: nothing to read, each is a
	// remark of part PartRemoved.
	KindRemoved = "removed"
)

// PartRemoved is the part of a remark that is a point the person threw out; the point is in Saw.
const PartRemoved = "removed"

// Kinds is the material to read, in the order it is read.
var Kinds = []string{KindReport, KindReply}

// readChars is how much material one call reads: nearly every sentence of a report is a remark, most typed messages
// are none.
var readChars = map[string]int{KindReport: 4000, KindReply: 12000}

// The parts of a profile, in the order a person reviews.
const (
	PartTry   = "try"   // how they go through a version
	PartCatch = "catch" // what they send back, and what they want done about it
	PartLike  = "like"  // how they want things to look and work
	PartPass  = "pass"  // when they pass a version, when they send all of it back, and what they let go
)

// Parts is the order of the parts in a profile.
var Parts = []string{PartTry, PartCatch, PartLike, PartPass}

// Rule is one line of the persona, with the newest of the person's words behind it.
type Rule struct {
	ID      string   `json:"id"`
	Part    string   `json:"part"`
	Text    string   `json:"text"`
	Sources []Source `json:"sources"`
	// Remarks is how many remarks stand behind the line.
	Remarks int `json:"-"`
}

// Source is where a rule came from: the kind of material, where it was, the person's words and when.
type Source struct {
	Kind  string `json:"kind"`
	Where string `json:"where,omitempty"`
	Quote string `json:"quote"`
	At    string `json:"at,omitempty"`
}

// Material is one piece of material to learn from.
type Material struct {
	ID           string    `json:"id"`
	Kind         string    `json:"kind"`
	Text         string    `json:"text"`
	RepliedTo    string    `json:"repliedTo,omitempty"`
	Conversation string    `json:"conversation,omitempty"`
	Source       string    `json:"source,omitempty"`
	SaidAt       time.Time `json:"saidAt"`
	// Open, when set, gives this report with its pictures: the person's words with the points and moments the pictures
	// belong to, and the pictures. Without pictures Text is read.
	Open func(ctx context.Context) (script string, pictures []Picture, err error) `json:"-"`
}

// Picture is one picture of a report: a URL or data URL, and what it shows.
type Picture struct{ Label, Image string }

// Where is how a rule's source names this material.
func (m Material) Where() string { return cmp.Or(m.Source, m.Conversation, m.Kind) }

// Note is one remark picked out of a piece of material: what the person had just done, what was there, what they
// wanted instead, and their own words. Part is catch, like or verdict, or PartRemoved.
type Note struct {
	ID     string    `json:"id,omitempty"`
	Part   string    `json:"part"`
	Did    string    `json:"did,omitempty"`
	Saw    string    `json:"saw"`
	Want   string    `json:"want,omitempty"`
	Quote  string    `json:"quote"`
	Kind   string    `json:"kind"`
	Where  string    `json:"where"`
	SaidAt time.Time `json:"saidAt"`
	// Placed tells that Place has seen this remark, Rule the line it stands behind: "" while no line covers it,
	// Gone when its line no longer holds.
	Placed bool   `json:"placed,omitempty"`
	Rule   string `json:"rule,omitempty"`
}

// Gone is Note.Rule once the line it stood behind was dropped.
const Gone = "-"

const readSystem = `One person has AIs build products for them. Each time an AI hands over a version or a draft of a screen, the person opens it, uses it and says what is wrong with it, or passes it. You collect what shows how this person reviews, so that a stand-in can review the next version the way they would.

You get things the person said, each with what they were answering. Pick out only remarks about the screens of a product they had in front of them: how an app, a site or a tool looks, reads, moves and behaves when used. Leave out everything else, also when it is a firm rule of theirs:
- how an AI should work, plan, ask, report, test, write code or go live
- orders to build something, choices between options, "do it", "go with this draft"
- what an email, a document, an article, a post, a report, a plan, a price or a table of figures says
- data, money, servers, accounts, customers, and questions about how something works
- talk with other people that the microphone caught
The test: a stand-in who only opens and uses the next version, and knows nothing else, could say the same kind of thing about it. Reports on a version are mostly such remarks. Of the messages typed to an AI, most give nothing: when unsure, leave it out.

For each remark you keep:
- "item": the number of the message it is in
- "part": "catch" for something they want changed, "like" for something they praise or a way they want screens to look or work in general, "verdict" for why they pass a version or send all of it back
- "did": what they had just done with the version when it came up, a few words (went back, reloaded, pressed and held, typed, opened it on a phone, compared it with what they said last time), only when their words show it, else ""
- "saw": what was there, a few words
- "want": what they want instead, a few words, in the direction they gave: take it out, merge it, move it, line it up, use the one that already exists, make it work; for a verdict, why
- "quote": the person's own words, copied letter for letter from their message, at most 40 characters; never the AI's words

A report can come with its pictures (IMG n): the picture a point was drawn on, and the moments of a recording where they pointed with the laser pointer or clicked. The drawn or red line is what they meant; what they said around that time is about it. Look at what is really there and write "saw" so that someone without the picture knows which thing it is and where: "this", "here" and "that one" in their words become the thing in the picture. The pictures only help to understand their words: never make a remark they did not say.

Write "did", "saw" and "want" in %s, whatever language the pictures are in. One remark per thing they point at. Answer with JSON only: {"notes":[{"item":"M1","part":"catch","did":"","saw":"...","want":"...","quote":"..."}]}`

const readSchema = `{"type":"object","properties":{"notes":{"type":"array","items":{"type":"object","properties":{"item":{"type":"string"},"part":{"type":"string","enum":["catch","like","verdict"]},"did":{"type":"string"},"saw":{"type":"string"},"want":{"type":"string"},"quote":{"type":"string"}},"required":["item","part","did","saw","want","quote"],"additionalProperties":false}}},"required":["notes"],"additionalProperties":false}`

// Read picks the remarks out of material of one kind, several batches at a time (a report with its pictures is one of
// its own), and hands each batch to save with the remarks of each piece (by Material.ID), written in language. It
// returns the first error; batches already saved stay saved, so the next Read goes on from there.
func Read(ctx context.Context, client ai.Client, member, language string, items []Material, save func(read []Material, notes map[string][]Note) error) error {
	batches := batchesOf(items)
	slots := make(chan struct{}, readAtOnce)
	errs := make(chan error, len(batches))
	for _, batch := range batches {
		slots <- struct{}{}
		go func() {
			defer func() { <-slots }()
			notes, err := readBatch(ctx, client, member, language, batch)
			if err == nil {
				err = save(batch, notes)
			}
			errs <- err
		}()
	}
	var failed error
	for range batches {
		failed = cmp.Or(failed, <-errs)
	}
	return failed
}

func batchesOf(items []Material) [][]Material {
	var out, alone [][]Material
	size := 0
	for _, m := range items {
		if m.Open != nil {
			alone = append(alone, []Material{m})
			continue
		}
		n := len([]rune(m.Text)) + min(len([]rune(m.RepliedTo)), handedMax)
		if len(out) == 0 || size+n > readChars[m.Kind] {
			out = append(out, nil)
			size = 0
		}
		out[len(out)-1] = append(out[len(out)-1], m)
		size += n
	}
	return append(alone, out...)
}

// readBatch asks for the remarks in one batch. When the model refuses the batch or its answer is cut, it asks again
// for each half; a report whose pictures cannot be read is read without them, and a single piece that still cannot be
// read gives nothing.
func readBatch(ctx context.Context, client ai.Client, member, language string, items []Material) (map[string][]Note, error) {
	var b strings.Builder
	var pictures []Picture
	script := ""
	if items[0].Open != nil {
		var err error
		if script, pictures, err = items[0].Open(ctx); err != nil {
			return nil, err
		}
	}
	if len(pictures) == 0 {
		script = ""
	}
	for i, m := range items {
		what, handed := "typed to the AI", "the AI had said"
		if m.Kind == KindReport {
			what, handed = "a report on a version", "the AI handed over"
		}
		fmt.Fprintf(&b, "\nM%d [%s]\n", i+1, what)
		if m.RepliedTo != "" {
			fmt.Fprintf(&b, "(%s) %s\n", handed, strings.ReplaceAll(Clip(m.RepliedTo, handedMax), "\n", " "))
		}
		fmt.Fprintf(&b, "(the person) %s\n", cmp.Or(script, m.Text))
	}
	images := make([]string, 0, len(pictures))
	for i, p := range pictures {
		if i == 0 {
			b.WriteString("\nThe pictures in it:\n")
		}
		fmt.Fprintf(&b, "IMG %d: %s\n", i+1, p.Label)
		images = append(images, p.Image)
	}
	res, err := client.Prompt(ctx, member, ai.Request{SystemPrompt: fmt.Sprintf(readSystem, lang.Name(language)), Prompt: b.String(), Action: LearnAction,
		Model: TwinModel, Temperature: 0.2, MaxTokens: 8000, Images: images, Schema: json.RawMessage(readSchema)})
	// the model refuses this batch: 400; pictures it cannot fetch or take can be a 5xx
	var refused interface{ HTTPStatus() int }
	if err != nil && !(errors.As(err, &refused) && (refused.HTTPStatus() == http.StatusBadRequest || (len(images) > 0 && refused.HTTPStatus() >= 500))) {
		return nil, err
	}
	var out struct {
		Notes []struct {
			Item string `json:"item"`
			Note
		} `json:"notes"`
	}
	if err == nil {
		err = jsonObject(res.Content, &out)
	}
	if err != nil && len(images) > 0 {
		log.Printf("[twin] %s could not be read with its pictures, reading its words: %v", items[0].ID, err)
		words := items[0]
		words.Open = nil
		return readBatch(ctx, client, member, language, []Material{words})
	}
	notes := map[string][]Note{}
	if err != nil && len(items) == 1 {
		log.Printf("[twin] no remarks could be read from %s: %v", items[0].ID, err)
		return notes, nil
	}
	if err != nil {
		for _, half := range [][]Material{items[:len(items)/2], items[len(items)/2:]} {
			read, err := readBatch(ctx, client, member, language, half)
			if err != nil {
				return nil, err
			}
			for id, list := range read {
				notes[id] = list
			}
		}
		return notes, nil
	}
	for _, n := range out.Notes {
		var at int
		if _, err := fmt.Sscanf(n.Item, "M%d", &at); err != nil || at < 1 || at > len(items) {
			continue
		}
		m := items[at-1]
		note := Note{Part: n.Part, Did: Clip(strings.TrimSpace(n.Did), 200), Saw: Clip(strings.TrimSpace(n.Saw), 300), Want: Clip(strings.TrimSpace(n.Want), 300),
			Quote: Clip(strings.TrimSpace(n.Quote), 300), Kind: m.Kind, Where: m.Where(), SaidAt: m.SaidAt}
		if (note.Part == "catch" || note.Part == "like" || note.Part == "verdict") && note.Saw != "" && saidIn(m.Text, note.Quote) {
			notes[m.ID] = append(notes[m.ID], note)
		}
	}
	return notes, nil
}

// saidIn tells whether these words are really in what the person said: letters and digits only, spaces and marks aside.
func saidIn(text, quote string) bool {
	letters := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return unicode.ToLower(r)
			}
			return -1
		}, s)
	}
	q := letters(quote)
	return q != "" && strings.Contains(letters(text), q)
}

const profileSystem = `You keep the list of how one person reviews the versions their AIs build, for a stand-in who will open the next version, use it and judge it exactly as they would. You get the list as it is now, with how many remarks stand behind each line (empty the first time), and remarks from their real reviews that stand behind no line yet, oldest first: what they had done, what they saw, what they wanted instead, and their own words.

Find the habits: what they do again and again, whatever the product. Each habit is one line in %s that the stand-in can act on: what to look at, and what this person wants done about it. Lines come in four parts:
1. "try": how they go through a version, in the order they do it: what they check first, what they do with it that nobody told them to, what they hold it against
2. "catch": what they send back, and which way they want it changed
3. "like": how they want things to look and work
4. "pass": what makes them pass a version, what makes them send all of it back, and what they let go

For every remark: put it behind the line whose habit it shows; when no line covers it and several remarks show the same habit, write a new line for them; leave out a remark that fits nowhere, it comes back next time. A new line needs several remarks; use single ones only while there are few remarks in all. Say a line concretely, naming the kinds of things it covers, instead of a general principle; keep habits that lead to different changes apart. Reword a line when new remarks widen it, narrow it or give it an exception. Where they changed their mind the later remarks hold: reword the line or drop it. Leave out what is only true for one product or one feature, and anything about how an AI should work, report or go live. At most %d lines in all, each at most 80 characters: when the list is full, merge lines that lead to the same change before adding one.

A remark marked "thrown out" is a point the stand-in raised that the person deleted instead of sending it: they do not mind that thing. Let it narrow or drop the line it came from, or, when several show the same, write a "pass" line saying what they let go. Never write back a line the person deleted, in any wording.

Answer with JSON only, and only with what changes: {"lines":[{"line":"L3","part":"catch","text":"...","remarks":[12,40,41]}],"drop":[{"line":"L7","into":"L3"}]}
- "line": the number of the line that gains remarks or changes, or "" for a new one
- "text": the wording from now on, or "" when it stays as it is
- "remarks": the numbers of all the remarks that go behind it
- "drop": lines to take off the list; "into" is the line it was merged into, or "" when it no longer holds`

const profileSchema = `{"type":"object","properties":{"lines":{"type":"array","items":{"type":"object","properties":{"line":{"type":"string"},"part":{"type":"string","enum":["try","catch","like","pass"]},"text":{"type":"string"},"remarks":{"type":"array","items":{"type":"integer"}}},"required":["line","part","text","remarks"],"additionalProperties":false}},"drop":{"type":"array","items":{"type":"object","properties":{"line":{"type":"string"},"into":{"type":"string"}},"required":["line","into"],"additionalProperties":false}}},"required":["lines","drop"],"additionalProperties":false}`

// Change is what new remarks do to a profile.
type Change struct {
	// Lines are the lines that gain remarks or change, and the new ones.
	Lines []LineChange
	// Drop are the lines to take off, by id, each with the id of the line it was merged into, or "" when it no longer
	// holds.
	Drop map[string]string
}

// LineChange is one line that changes. Rule is its id, "" for a new line; Part and Text are "" when they stay as they
// are; Notes are the ids of the remarks that go behind it.
type LineChange struct {
	Rule, Part, Text string
	Notes            []string
}

// Place puts remarks (Loose, oldest first) behind the lines of the profile and says what changes. rules are the lines
// as they are now, in order and with how many remarks stand behind each; deleted are the lines the person took out.
func Place(ctx context.Context, client ai.Client, member, language string, rules []Rule, deleted []string, notes []Note) (*Change, error) {
	var b strings.Builder
	if len(rules) > 0 {
		b.WriteString("The list now:\n")
		for i, r := range rules {
			fmt.Fprintf(&b, "L%d [%s, %d] %s\n", i+1, r.Part, r.Remarks, r.Text)
		}
	}
	if len(deleted) > 0 {
		b.WriteString("\nLines the person deleted:\n")
		for _, d := range deleted {
			fmt.Fprintf(&b, "- %s\n", d)
		}
	}
	b.WriteString("\nRemarks:\n")
	for i, n := range notes {
		day := n.SaidAt.Format("2006-01-02")
		if n.Part == PartRemoved {
			fmt.Fprintf(&b, "%d. [%s, thrown out] %s\n", i+1, day, n.Saw)
			continue
		}
		fmt.Fprintf(&b, "%d. [%s, %s] ", i+1, day, n.Part)
		if n.Did != "" {
			fmt.Fprintf(&b, "(%s) ", n.Did)
		}
		fmt.Fprintf(&b, "%s → %s \"%s\"\n", n.Saw, n.Want, n.Quote)
	}
	req := ai.Request{SystemPrompt: fmt.Sprintf(profileSystem, lang.Name(language), RulesMax), Prompt: b.String(),
		Action: LearnAction, Model: JudgeModel, Temperature: 0.2, MaxTokens: 24000, Schema: json.RawMessage(profileSchema)}
	for try := 1; ; try++ {
		res, err := client.Prompt(ctx, member, req)
		if err != nil {
			return nil, err
		}
		change, err := parseChange(res.Content, rules, notes)
		if err == nil || try == 3 {
			return change, err
		}
	}
}

// parseChange reads the answer to Place: L numbers become the lines given, remark numbers the remarks. A new line
// needs a part, a text and a remark; a remark goes behind one line.
func parseChange(content string, rules []Rule, notes []Note) (*Change, error) {
	var out struct {
		Lines []struct {
			Line    string `json:"line"`
			Part    string `json:"part"`
			Text    string `json:"text"`
			Remarks []int  `json:"remarks"`
		} `json:"lines"`
		Drop []struct {
			Line string `json:"line"`
			Into string `json:"into"`
		} `json:"drop"`
	}
	if err := jsonObject(content, &out); err != nil {
		return nil, fmt.Errorf("the profile: %w: %.200s", err, content)
	}
	ruleOf := func(line string) string {
		var at int
		if _, err := fmt.Sscanf(line, "L%d", &at); err != nil || at < 1 || at > len(rules) {
			return ""
		}
		return rules[at-1].ID
	}
	change := &Change{Drop: map[string]string{}}
	for _, d := range out.Drop {
		if id := ruleOf(d.Line); id != "" {
			change.Drop[id] = ruleOf(d.Into)
		}
	}
	for id, into := range change.Drop {
		if _, gone := change.Drop[into]; gone {
			change.Drop[id] = ""
		}
	}
	placed := map[int]bool{}
	for _, l := range out.Lines {
		c := LineChange{Rule: ruleOf(l.Line), Text: strings.TrimSpace(l.Text)}
		if slices.Contains(Parts, l.Part) {
			c.Part = l.Part
		}
		if _, gone := change.Drop[c.Rule]; gone || (c.Rule == "" && (l.Line != "" || c.Part == "" || c.Text == "")) {
			continue
		}
		for _, at := range l.Remarks {
			if at >= 1 && at <= len(notes) && !placed[at] {
				placed[at] = true
				c.Notes = append(c.Notes, notes[at-1].ID)
			}
		}
		if c.Rule != "" || len(c.Notes) > 0 {
			change.Lines = append(change.Lines, c)
		}
	}
	return change, nil
}

// NewRuleID is an id for a new line.
func NewRuleID() string { return newID("rule_") }

func newID(prefix string) string {
	var b [10]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// PointsPerReport is how many things the person usually points at in one report, and at most in nine reports out of
// ten, from the number in each report. 0, 0 when there are too few reports to tell.
func PointsPerReport(counts []int) (usual, most int) {
	if len(counts) < 5 {
		return 0, 0
	}
	sorted := slices.Sorted(slices.Values(counts))
	return sorted[(len(sorted)-1)/2], sorted[(len(sorted)*9+9)/10-1]
}

// Profile is a persona kept in memory (on your computer, `parallelpreview twin` stores it as JSON).
type Profile struct {
	Rules   []Rule   `json:"rules"`
	Deleted []string `json:"deleted,omitempty"`
	// Notes are the remarks read so far, by the id of the material they are in; material without any has an empty list.
	Notes map[string][]Note `json:"notes,omitempty"`
}

// Learn reads the material it has not read yet, places the new remarks, and returns how many pieces it read.
func (p *Profile) Learn(ctx context.Context, client ai.Client, member, language string, material []Material) (int, error) {
	if p.Notes == nil {
		p.Notes = map[string][]Note{}
	}
	read := 0
	var mu sync.Mutex
	for _, kind := range Kinds {
		if kind == KindReply && len(p.notes()) >= NotesMax {
			break
		}
		var todo []Material
		for _, m := range material {
			if _, done := p.Notes[m.ID]; !done && m.Kind == kind && strings.TrimSpace(m.Text) != "" {
				todo = append(todo, m)
			}
		}
		slices.SortStableFunc(todo, func(a, b Material) int { return b.SaidAt.Compare(a.SaidAt) })
		if err := Read(ctx, client, member, language, todo, func(items []Material, notes map[string][]Note) error {
			mu.Lock()
			defer mu.Unlock()
			for _, m := range items {
				for i := range notes[m.ID] {
					notes[m.ID][i].ID = newID("note_")
				}
				p.Notes[m.ID] = notes[m.ID]
			}
			read += len(items)
			return nil
		}); err != nil {
			return read, err
		}
	}
	p.order()
	loose := Loose(p.notes())
	if !slices.ContainsFunc(loose, func(n Note) bool { return !n.Placed }) {
		return read, nil
	}
	change, err := Place(ctx, client, member, language, p.Rules, p.Deleted, loose)
	if err != nil {
		return read, err
	}
	p.apply(change)
	return read, nil
}

func (p *Profile) notes() []Note {
	var out []Note
	for _, id := range slices.Sorted(maps.Keys(p.Notes)) {
		out = append(out, p.Notes[id]...)
	}
	return out
}

// apply changes the lines, moves the remarks behind them, and orders the lines again. Above RulesMax the lines with the
// fewest remarks go; theirs wait for the same thing to come up again.
func (p *Profile) apply(change *Change) {
	behind := map[string]string{} // remark id → line id
	for _, c := range change.Lines {
		id := c.Rule
		if id == "" {
			id = NewRuleID()
			p.Rules = append(p.Rules, Rule{ID: id, Part: c.Part, Text: c.Text})
		} else if at := slices.IndexFunc(p.Rules, func(r Rule) bool { return r.ID == id }); at >= 0 {
			p.Rules[at].Part, p.Rules[at].Text = cmp.Or(c.Part, p.Rules[at].Part), cmp.Or(c.Text, p.Rules[at].Text)
		}
		for _, n := range c.Notes {
			behind[n] = id
		}
	}
	p.Rules = slices.DeleteFunc(p.Rules, func(r Rule) bool { _, gone := change.Drop[r.ID]; return gone })
	p.eachNote(func(n *Note) {
		n.Placed = true
		if into, dropped := change.Drop[n.Rule]; dropped && n.Rule != "" {
			n.Rule = cmp.Or(into, Gone)
		}
		n.Rule = cmp.Or(behind[n.ID], n.Rule)
	})
	p.order()
	if len(p.Rules) > RulesMax {
		fewest := slices.Clone(p.Rules)
		slices.SortStableFunc(fewest, func(a, b Rule) int { return a.Remarks - b.Remarks })
		cut := map[string]bool{}
		for _, r := range fewest[:len(fewest)-RulesMax] {
			cut[r.ID] = true
		}
		p.Rules = slices.DeleteFunc(p.Rules, func(r Rule) bool { return cut[r.ID] })
		p.eachNote(func(n *Note) {
			if cut[n.Rule] {
				n.Rule = ""
			}
		})
	}
}

func (p *Profile) eachNote(do func(*Note)) {
	for _, notes := range p.Notes {
		for i := range notes {
			do(&notes[i])
		}
	}
}

// order counts the remarks behind each line, takes the newest of them as its sources, and puts the lines in order: the
// parts as a person reviews, in "try" as written, in the others the most remarks first.
func (p *Profile) order() {
	notes := p.notes()
	slices.SortStableFunc(notes, func(a, b Note) int { return b.SaidAt.Compare(a.SaidAt) })
	for i := range p.Rules {
		r := &p.Rules[i]
		r.Remarks, r.Sources = 0, []Source{}
		for _, n := range notes {
			if n.Rule != r.ID {
				continue
			}
			r.Remarks++
			if len(r.Sources) < SourcesMax {
				r.Sources = append(r.Sources, Source{Kind: n.Kind, Where: n.Where, Quote: n.Quote, At: n.SaidAt.UTC().Format(time.RFC3339)})
			}
		}
	}
	slices.SortStableFunc(p.Rules, func(a, b Rule) int {
		if a.Part != b.Part {
			return slices.Index(Parts, a.Part) - slices.Index(Parts, b.Part)
		}
		if a.Part == PartTry {
			return 0
		}
		return b.Remarks - a.Remarks
	})
}

// PointsPerReport is PointsPerReport for the reports in this profile.
func (p *Profile) PointsPerReport() (usual, most int) {
	var counts []int
	for _, notes := range p.Notes {
		if len(notes) > 0 && notes[0].Kind == KindReport {
			counts = append(counts, len(notes))
		}
	}
	return PointsPerReport(counts)
}

// Loose picks the remarks to place, oldest first: the new ones (at most NotesMax, reports first, the newest first in
// each kind) and the newest LooseMax of the older ones no line covers yet.
func Loose(notes []Note) []Note {
	var fresh, waiting []Note
	for _, n := range notes {
		if !n.Placed {
			fresh = append(fresh, n)
		} else if n.Rule == "" {
			waiting = append(waiting, n)
		}
	}
	newest := func(a, b Note) int { return b.SaidAt.Compare(a.SaidAt) }
	slices.SortStableFunc(fresh, func(a, b Note) int {
		return cmp.Or(slices.Index(Kinds, a.Kind)-slices.Index(Kinds, b.Kind), newest(a, b))
	})
	slices.SortStableFunc(waiting, newest)
	out := append(fresh[:min(len(fresh), NotesMax)], waiting[:min(len(waiting), LooseMax)]...)
	slices.SortStableFunc(out, func(a, b Note) int { return a.SaidAt.Compare(b.SaidAt) })
	return out
}
