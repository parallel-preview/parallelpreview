package boxes

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/lang"
)

func TestReviewPassedLabelsCoverEveryLanguage(t *testing.T) {
	for _, l := range lang.Supported {
		if reviewPassedLabels[l] == "" {
			t.Errorf("%s has no Done with this label", l)
		}
	}
	if reviewPassedLabel("") != reviewPassedLabels[lang.En] || reviewPassedLabel("zh-TW") != "驗完了" {
		t.Fatalf("label language: %q %q", reviewPassedLabel(""), reviewPassedLabel("zh-TW"))
	}
}

// Pressing "Passed" goes back to the handing-over conversation just like sending feedback: the bound consumer receives it, reading the hand-over back returns that report, and the app records the round as passed.
func TestReviewPassedReachesTheConversationAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "review-passed", PlanPro, 9411)
	if _, err := h.pool.Exec(`UPDATE tenants SET language='zh-Hant' WHERE id=$1`, tenant.TenantID); err != nil {
		t.Fatal(err)
	}
	ctx := WithAgentID(context.Background(), "passed-agent")
	b, r := feedbackRound(t, h, tenant, "passed-agent")
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, feedbackBind("passed-thread", b, r)); err != nil {
		t.Fatal(err)
	}
	done := func(token string, reviewID string) int {
		raw, _ := json.Marshal(map[string]string{"reviewId": reviewID})
		code, _ := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/review/done", token, raw, nil)
		return code
	}
	if code := done(key, r.ID); code != http.StatusOK {
		t.Fatalf("passed: HTTP %d", code)
	}
	events := requireFeedbackClaim(t, h, key, "passed-agent", "passed-thread")
	if len(events) != 1 || events[0].ReportID != "passed-"+r.ID || events[0].ReviewID != r.ID || events[0].BoxID != b.ID {
		t.Fatalf("the pass must reach the conversation that handed the version over: %+v", events)
	}
	if got, id, err := h.svc.WaitReview(ctx, b, r.ID, 30*time.Millisecond, nil); err != nil || got.Status != ReviewDone || id != "passed-"+r.ID {
		t.Fatalf("resuming the review must return the pass: %+v %q %v", got, id, err)
	}
	msgs, err := h.store.ListBoxMessages(ctx, b.ID, 0)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("one pass message: %+v %v", msgs, err)
	}
	m := msgs[0]
	if m.Sender != "human" || !strings.HasPrefix(m.Text, "Review passed:") || strings.Contains(m.Text, "Sent by") ||
		m.Report == nil || !m.Report.Passed || m.Report.Text != "驗完了" || m.Report.ReviewID != r.ID || m.Report.From == nil || m.Report.From.Kind != SenderAccount {
		t.Fatalf("pass message: %+v %+v", m, m.Report)
	}
	if passed, err := h.store.PassedReviews(ctx, tenant.TenantID, []string{r.ID}); err != nil || !passed[r.ID] {
		t.Fatalf("a pass is still a pass, not feedback: %v %v", passed, err)
	}
	if follow, err := h.store.FollowUpReviewsByBox(ctx, tenant.TenantID, []string{b.ID}); err != nil || follow[b.ID] != "" {
		t.Fatalf("a passed round takes no follow-up feedback: %v %v", follow, err)
	}
	if code := done(key, r.ID); code != http.StatusNotFound {
		t.Fatalf("a finished review cannot be passed twice: HTTP %d", code)
	}

	// Someone with the hand-over link presses Passed: it still goes back to the conversation, marked as a guest
	second, err := h.svc.RequestReview(ctx, b, "第二版", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, feedbackBind("passed-thread", b, second)); err != nil {
		t.Fatal(err)
	}
	if code := done(h.svc.ReviewAccessToken(b, second), ""); code != http.StatusOK {
		t.Fatalf("guest passed: HTTP %d", code)
	}
	guest := requireFeedbackClaim(t, h, key, "passed-agent", "passed-thread")
	if len(guest) != 1 || guest[0].ReportID != "passed-"+second.ID {
		t.Fatalf("a guest's pass must reach the conversation too: %+v", guest)
	}
	var text string
	if err := h.pool.QueryRow(`SELECT text FROM box_messages WHERE report_id=$1`, "passed-"+second.ID).Scan(&text); err != nil || !strings.Contains(text, "Sent by a guest") {
		t.Fatalf("the AI must know a guest passed it: %q %v", text, err)
	}

	// A submitted report cannot claim to be a pass
	third, err := h.svc.RequestReview(ctx, b, "第三版", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	claimed := HumanReport{ID: "claims-pass", ReviewID: third.ID, Text: "請改顏色", Passed: true, Notes: []json.RawMessage{}, Recordings: []json.RawMessage{}}
	if out := postReport(t, h, key, b.ID, claimed, nil); out.Code != http.StatusOK {
		t.Fatalf("report: %d %s", out.Code, out.Body.String())
	}
	if passed, err := h.store.PassedReviews(ctx, tenant.TenantID, []string{third.ID}); err != nil || passed[third.ID] {
		t.Fatalf("feedback that says passed is still feedback: %v %v", passed, err)
	}
}
