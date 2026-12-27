package boxes

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/parallel-preview/parallelpreview/server/ai"
	"github.com/parallel-preview/parallelpreview/twin"
)

// The AI group of Send out to test: different people for the box's goal, on alternating models, each using the version handed over; with marks going straight to the AI, they are sent into the box.
// Every hand-over runs it by itself: each tests the new version once more, and marks already sent last round are not sent again (they are left for the sender to pick).
func TestAITestersTestEachVersionAgainstPostgres(t *testing.T) {
	h, b, backend, owner := twinFixture(t)
	ctx := context.Background()
	if err := h.store.SetTwinOff(ctx, b.TenantID, true); err != nil {
		t.Fatal(err)
	}
	webReview(t, h, b, "預約頁")
	turns := map[string]int{}
	backend.answerFor = func(req ai.Request) string {
		switch {
		case req.Action != twin.TesterAction:
			return "{}"
		case strings.Contains(req.SystemPrompt, "plan a usability test"):
			return `{"people":[{"title":"上班族小美","who":"每天通勤用手機","goal":"約週六早上的剪髮"},{"title":"退休的陳伯","who":"字要大才看得清楚","goal":"幫太太約按摩"}]}`
		case strings.Contains(req.SystemPrompt, "compare usability findings"):
			return `{"repeated":[1]}`
		case strings.Contains(req.SystemPrompt, "tidy up the problems"):
			t.Errorf("one finding needs no merging")
		}
		turns[req.Model]++
		if strings.Contains(req.Prompt, "this is the first screen") {
			return `{"title":"點預約","note":"找預約","action":{"action":"click","mark":1},"findings":[{"text":"預約按鈕太小，手指點不準"}]}`
		}
		return `{"title":"約好了","note":"完成","done":true}`
	}
	code, _ := putPublish(t, h, b, owner, `{"humans":0,"rewardKind":"none","rewardAmount":0,"ais":2,"aiAuto":true,"reportMode":"direct"}`)
	if code != http.StatusOK {
		t.Fatalf("publish: %d", code)
	}
	roundDone := func(round, want int) bool {
		v := getPublishView(t, h, b, owner)
		done := 0
		for _, tv := range v.Testers {
			if tv.Kind == TesterAI && tv.Status == TesterReady && tv.Round == round {
				done++
			}
		}
		return done == want && len(v.Testers) == want
	}
	waitFor(t, "both AI testers to finish round 1", func() bool { return roundDone(1, 2) })
	view := getPublishView(t, h, b, owner)
	names := map[string]bool{}
	for _, tv := range view.Testers {
		names[tv.Name] = true
		if len(tv.Steps) != 2 || tv.Steps[0].ImageURL == "" || tv.Steps[0].Title != "點預約" || len(tv.Findings) != 1 || !tv.HasRaw {
			t.Fatalf("AI tester view = %+v", tv)
		}
	}
	if !names["上班族小美"] || !names["退休的陳伯"] {
		t.Fatalf("names = %v", names)
	}
	if turns[twin.TesterModels[0]] == 0 || turns[twin.TesterModels[1]] == 0 {
		t.Fatalf("testers should use different models: %v", turns)
	}
	countSent := func() int {
		var n int
		if err := h.pool.QueryRow(`SELECT count(*) FROM box_messages WHERE box_id=$1 AND sender='human' AND report_id LIKE 'tester-%' AND report::text LIKE '%預約按鈕太小%'`, b.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := countSent(); n != 2 {
		t.Fatalf("direct mode sent %d reports, want one per AI tester", n)
	}

	// one more in the settings: only the new one tests, those who tested this version do not test again
	if code, _ := putPublish(t, h, b, owner, `{"humans":0,"rewardKind":"none","rewardAmount":0,"ais":3,"aiAuto":true,"reportMode":"direct"}`); code != http.StatusOK {
		t.Fatalf("add an AI tester: %d", code)
	}
	waitFor(t, "the third AI tester", func() bool {
		ready := 0
		for _, tv := range getPublishView(t, h, b, owner).Testers {
			if tv.Status == TesterReady && tv.Round == 1 {
				ready++
			}
		}
		return ready == 3
	})
	if n := countSent(); n != 3 {
		t.Fatalf("after adding one tester %d reports were sent, want 3", n)
	}

	// a new version: another round by itself; a mark that is still there is not sent again
	rev := webReview(t, h, b, "預約按鈕改大了")
	h.svc.afterReview(ctx, b, rev)
	waitFor(t, "every AI tester to finish round 2", func() bool { return roundDone(2, 3) })
	if n := countSent(); n != 3 {
		t.Fatalf("a repeated finding was sent again: %d reports", n)
	}
	for _, tv := range getPublishView(t, h, b, owner).Testers {
		if tv.ReviewID != rev.ID || len(tv.Findings) != 1 {
			t.Fatalf("round 2 view = %+v", tv)
		}
	}
}
