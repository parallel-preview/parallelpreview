package twin

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/ai"
)

func TestParseChange(t *testing.T) {
	rules := []Rule{{ID: "a"}, {ID: "b"}, {ID: "c"}}
	notes := []Note{{ID: "n1"}, {ID: "n2"}, {ID: "n3"}}
	got, err := parseChange(`sure: {"lines":[{"line":"L1","part":"catch","text":"","remarks":[1,2,9]},{"line":"L2","part":"catch","text":"a dropped line","remarks":[3]},
		{"line":"L9","part":"catch","text":"no such line","remarks":[3]},{"line":"","part":"work","text":"no such part","remarks":[3]},{"line":"","part":"like","text":"new","remarks":[2,3]}],
		"drop":[{"line":"L2","into":"L3"},{"line":"L3","into":""}]}`, rules, notes)
	if err != nil {
		t.Fatal(err)
	}
	want := &Change{Drop: map[string]string{"b": "", "c": ""},
		Lines: []LineChange{{Rule: "a", Part: "catch", Notes: []string{"n1", "n2"}}, {Part: "like", Text: "new", Notes: []string{"n3"}}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("change = %+v", got)
	}
	if _, err := parseChange("no", rules, notes); err == nil {
		t.Error("parsed an answer without JSON")
	}
}

// Lines are reworded, merged and dropped, remarks move with them, and above RulesMax the line with the fewest goes.
func TestProfileApply(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	p := &Profile{Rules: []Rule{{ID: "a", Part: PartCatch, Text: "old"}, {ID: "b", Part: PartCatch, Text: "twin of a"}, {ID: "c", Part: PartCatch, Text: "no longer"}},
		Notes: map[string][]Note{"m": {{ID: "n1", Rule: "b", Placed: true, Quote: "one", SaidAt: at}, {ID: "n2", Rule: "c", Placed: true, Quote: "two", SaidAt: at}, {ID: "n3", Quote: "three", SaidAt: at.Add(time.Hour)}, {ID: "n4", Quote: "four", SaidAt: at}}}}
	p.apply(&Change{Drop: map[string]string{"b": "a", "c": ""}, Lines: []LineChange{{Rule: "a", Text: "Cuts wide gaps", Notes: []string{"n3"}}, {Part: PartTry, Text: "Goes back", Notes: []string{"n4"}}}})
	if len(p.Rules) != 2 || p.Rules[0].Part != PartTry || p.Rules[1].Text != "Cuts wide gaps" || p.Rules[1].Remarks != 2 || p.Rules[1].Sources[0].Quote != "three" || p.Rules[1].Sources[0].At != "2026-01-02T04:04:05Z" {
		t.Fatalf("rules = %+v", p.Rules)
	}
	if p.Notes["m"][1].Rule != Gone || len(Loose(p.notes())) != 0 {
		t.Errorf("notes = %+v", p.Notes)
	}
	change := &Change{}
	for i := range RulesMax {
		id := fmt.Sprintf("x%02d", i)
		p.Notes[id] = []Note{{ID: id, Saw: id, SaidAt: at}, {ID: id + "b", Saw: id, SaidAt: at}}
		change.Lines = append(change.Lines, LineChange{Part: PartCatch, Text: id, Notes: []string{id, id + "b"}})
	}
	p.apply(change)
	if len(p.Rules) != RulesMax || slices.ContainsFunc(p.Rules, func(r Rule) bool { return r.Text == "Goes back" }) {
		t.Fatalf("%d rules: %+v", len(p.Rules), p.Rules)
	}
	if loose := Loose(p.notes()); len(loose) != 3 || loose[0].Placed != true {
		t.Errorf("loose = %+v", loose)
	}
}

// A report with pictures is read alone with them; when they cannot be read, its words are.
func TestReadWithPictures(t *testing.T) {
	var prompts []ai.Request
	var mu sync.Mutex
	f := answerer(func(req ai.Request) string {
		mu.Lock()
		defer mu.Unlock()
		prompts = append(prompts, req)
		if len(req.Images) > 0 && strings.Contains(req.Prompt, "broken") {
			return "cannot see"
		}
		return `{"notes":[{"item":"M1","part":"catch","did":"","saw":"pause button","want":"out","quote":"this one out"}]}`
	})
	open := func(script string) func(context.Context) (string, []Picture, error) {
		return func(context.Context) (string, []Picture, error) {
			return script, []Picture{{Label: "the picture that point was drawn on", Image: "https://x/1.png"}}, nil
		}
	}
	got := map[string][]Note{}
	err := Read(context.Background(), f, "", "ja", []Material{{ID: "a", Kind: KindReport, Text: "this one out", Open: open("- this one out (drawn on IMG 1)")},
		{ID: "b", Kind: KindReport, Text: "this one out", Open: open("broken")}}, func(items []Material, notes map[string][]Note) error {
		mu.Lock()
		defer mu.Unlock()
		for _, m := range items {
			got[m.ID] = notes[m.ID]
		}
		return nil
	})
	if err != nil || len(got["a"]) != 1 || len(got["b"]) != 1 || len(prompts) != 3 {
		t.Fatalf("read = %+v, %v, %d calls", got, err, len(prompts))
	}
	for _, req := range prompts {
		if len(req.Images) == 1 && !strings.Contains(req.Prompt, "IMG 1: the picture that point was drawn on") || len(req.Images) == 0 && strings.Contains(req.Prompt, "broken") || !strings.Contains(req.SystemPrompt, `"want" in Japanese`) {
			t.Errorf("request = %+v", req)
		}
	}
}

// What the person said is read once, in halves when an answer is cut, reports before typed messages; a remark whose words
// nobody said is dropped, and the profile changes only when there is something new.
func TestProfileLearn(t *testing.T) {
	var mu sync.Mutex
	var kinds []string
	profiles := 0
	f := answerer(func(req ai.Request) string {
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(req.SystemPrompt, "You keep the list of how one person reviews") {
			profiles++
			if !strings.Contains(req.Prompt, "Lines the person deleted:\n- never this") || strings.Contains(req.Prompt, "made up") {
				t.Errorf("profile prompt = %s", req.Prompt)
			}
			return `{"lines":[{"line":"","part":"catch","text":"Takes out what is not needed","remarks":[1]}],"drop":[]}`
		}
		if strings.Contains(req.Prompt, "\nM2 ") {
			return `{"notes":[{"item":"M1","part":"catch","saw":"ban`
		}
		if strings.Contains(req.Prompt, "[a report on a version]") {
			kinds = append(kinds, KindReport)
		} else {
			kinds = append(kinds, KindReply)
		}
		return `{"notes":[{"item":"M1","part":"catch","did":"","saw":"banner","want":"out","quote":"Drop, the banner"},{"item":"M1","part":"catch","did":"","saw":"x","want":"y","quote":"made up"}]}`
	})
	now := time.Now()
	material := []Material{
		{ID: "a", Kind: KindReply, Text: "drop the banner", SaidAt: now},
		{ID: "b", Kind: KindReport, Text: "please drop the banner here", RepliedTo: "the shop page", SaidAt: now.Add(-time.Hour)},
		{ID: "c", Kind: KindReport, Text: "drop the banner, too", SaidAt: now.Add(-2 * time.Hour)},
	}
	p := &Profile{Deleted: []string{"never this"}}
	n, err := p.Learn(context.Background(), f, "", "en", material)
	if err != nil || n != 3 || profiles != 1 {
		t.Fatalf("learn = %d, %v, %d profiles", n, err, profiles)
	}
	if strings.Join(kinds, " ") != "report report reply" {
		t.Errorf("read in order %v", kinds)
	}
	if len(p.Rules) != 1 || p.Rules[0].Remarks != 1 || len(p.Notes["a"]) != 1 || !p.Notes["a"][0].Placed || p.Rules[0].Sources[0].Quote != "Drop, the banner" {
		t.Errorf("profile = %+v", p)
	}
	if n, _ := p.Learn(context.Background(), f, "", "en", material); n != 0 || profiles != 1 {
		t.Errorf("read the same material twice")
	}
}

type answerer func(ai.Request) string

func (a answerer) Prompt(_ context.Context, _ string, req ai.Request) (*ai.Result, error) {
	return &ai.Result{Content: a(req), Model: req.Model}, nil
}

func TestSaidIn(t *testing.T) {
	for _, c := range []struct {
		text, quote string
		want        bool
	}{
		{"這個 gap 太大了，gap 大成這樣子", "這個gap，太大了", true},
		{"Take it OUT, please", "take it out", true},
		{"take this out", "keep this", false},
		{"take this out", "...", false},
	} {
		if got := saidIn(c.text, c.quote); got != c.want {
			t.Errorf("saidIn(%q, %q) = %v", c.text, c.quote, got)
		}
	}
}

func TestPointsPerReport(t *testing.T) {
	if usual, most := PointsPerReport([]int{3, 1, 1, 2}); usual != 0 || most != 0 {
		t.Errorf("too few reports: %d, %d", usual, most)
	}
	if usual, most := PointsPerReport([]int{9, 1, 1, 2, 1, 3, 1, 5, 1, 2}); usual != 1 || most != 5 {
		t.Errorf("points = %d, %d", usual, most)
	}
}

func TestTrimLineKeepsNewestOldestFirst(t *testing.T) {
	big := strings.Repeat("y", LineChars)
	got := TrimLine([]LineItem{{Text: "newest"}, {Text: "middle"}, {Text: big}, {Text: "oldest"}})
	if len(got) != 2 || got[0].Text != "middle" || got[1].Text != "newest" {
		t.Errorf("TrimLine = %+v", got)
	}
	who, brief := TwinPrompt(Brief{Goal: "booking", Line: got, What: "v2", Rounds: []Round{{Text: "this one out", Meant: []string{"pause button → out"}}}, Removed: []string{"no help text"}})
	if !strings.Contains(brief, "- this one out\n  - pause button → out\n") || !strings.Contains(brief, "never raise them again:\n- no help text\n") {
		t.Errorf("brief = %s", brief)
	}
	if !strings.Contains(who, "nothing learned about this person yet") || !strings.Contains(brief, "[the person] middle") || !strings.HasSuffix(brief, "v2\n") {
		t.Errorf("TwinPrompt = %q / %q", who, brief)
	}
	who, _ = TwinPrompt(Brief{Rules: []Rule{{Part: PartCatch, Text: "Cuts wide gaps"}, {Part: PartCatch, Text: "Merges twins"}, {Part: PartPass, Text: "Passes"}}, Usual: 1, Most: 5})
	if strings.Count(who, partHeads[PartCatch]) != 1 || !strings.Contains(who, partHeads[PartPass]+"\n- Passes") || !strings.Contains(who, "point at 1 or so, seldom more than 5") {
		t.Errorf("who = %s", who)
	}
}

func TestPeopleAndFresh(t *testing.T) {
	f := &fakeAI{answer: func(req ai.Request) string {
		if strings.Contains(req.SystemPrompt, "plan a usability test") {
			return `{"people":[{"title":"A","who":"a","goal":"g"},{"title":"B","who":"b","goal":"g"},{"title":"C","who":"c","goal":"g"}]}`
		}
		return `{"repeated":[2]}`
	}}
	people, err := People(context.Background(), f, "", "en", "goal", "what", 1, 2)
	if err != nil || len(people) != 2 || people[0].Model != TesterModels[1] || people[1].Model != TesterModels[0] {
		t.Fatalf("people = %+v, %v", people, err)
	}
	fresh, err := Fresh(context.Background(), f, "", []string{"old"}, []string{"x", "y", "z"})
	if err != nil || len(fresh) != 2 || fresh[0] != 0 || fresh[1] != 2 {
		t.Errorf("fresh = %v, %v", fresh, err)
	}
}

func TestBrowserLang(t *testing.T) {
	if BrowserLang("") != "zh-TW" || BrowserLang("en") != "en" {
		t.Error("BrowserLang")
	}
}
