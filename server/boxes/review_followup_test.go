package boxes

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

// While the AI is still working after a person sent feedback, more feedback sent midway is accepted and bound to the same round (back to the original conversation), and the list carries feedbackReviewId so the app keeps the input box;
// once the AI hands over the next one, or the person ends the round by pressing "Passed", feedback for the old round is no longer accepted.
func TestFollowUpFeedbackAfterReportAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := WithAgentID(context.Background(), "followup-holder")
	tenant, key := seedTenant(t, h.pool, "rv-followup", PlanPro, 8812)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
	if err != nil {
		t.Fatal(err)
	}
	listed := func() map[string]any {
		t.Helper()
		code, body := h.call(h.rest, "GET", "/v1/boxes", key, nil, nil)
		if code != 200 {
			t.Fatalf("list: %d %s", code, body)
		}
		var out struct {
			Boxes []map[string]any `json:"boxes"`
		}
		_ = json.Unmarshal([]byte(body), &out)
		for _, x := range out.Boxes {
			if x["id"] == b.ID {
				return x
			}
		}
		t.Fatalf("%s not in list: %s", b.ID, body)
		return nil
	}
	send := func(id, reviewID string) int {
		t.Helper()
		return postReport(t, h, key, b.ID, HumanReport{ID: id, ReviewID: reviewID, Text: "回饋 " + id}, nil).Code
	}
	reviewOf := func(reportID string) string {
		t.Helper()
		msgs, err := h.store.ListBoxMessages(ctx, b.ID, 50)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range msgs {
			if m.Report != nil && m.Report.ID == reportID {
				return m.Report.ReviewID
			}
		}
		t.Fatalf("no report %s", reportID)
		return ""
	}

	first, err := h.svc.RequestReview(ctx, b, "第一版", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	if got := listed()["feedbackReviewId"]; got != nil {
		t.Fatalf("while still waiting for review, no follow-up round is carried: %v", got)
	}
	if code := send("report-first", first.ID); code != http.StatusOK {
		t.Fatalf("first feedback: %d", code)
	}
	if got, err := h.svc.GetReview(ctx, b, first.ID); err != nil || got.Status != ReviewDone {
		t.Fatalf("sending feedback ends this round: %+v %v", got, err)
	}
	box := listed()
	if box["review"] != nil || box["feedbackReviewId"] != first.ID {
		t.Fatalf("feedback sent and the AI has not handed over the next one: the list must carry this round so the person can keep sending: %v", box)
	}
	if code := send("report-more", first.ID); code != http.StatusOK {
		t.Fatalf("feedback added midway must be accepted: %d", code)
	}
	if code := send("report-more", first.ID); code != http.StatusOK {
		t.Fatalf("resending the same follow-up feedback must not create a duplicate: %d", code)
	}
	if code := send("report-unbound", ""); code != http.StatusOK {
		t.Fatalf("follow-up feedback without reviewId from an old app: %d", code)
	}
	if reviewOf("report-more") != first.ID || reviewOf("report-unbound") != first.ID {
		t.Fatal("all follow-up feedback must be bound to the same round to reach the original conversation")
	}
	if msgs, _ := h.store.ListBoxMessages(ctx, b.ID, 50); len(msgs) != 3 {
		t.Fatalf("one message per report, three in total: %d", len(msgs))
	}

	second, err := h.svc.RequestReview(ctx, b, "第二版", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	box = listed()
	if box["feedbackReviewId"] != nil {
		t.Fatalf("once the AI hands over the next one, that one is shown and the old round is no longer carried: %v", box)
	}
	if code := send("report-stale", first.ID); code != http.StatusConflict {
		t.Fatalf("after a new one, the old round is not accepted: %d", code)
	}
	if _, err := h.svc.FinishReview(ctx, b, second.ID, nil); err != nil {
		t.Fatal(err)
	}
	if got := listed()["feedbackReviewId"]; got != nil {
		t.Fatalf("a round ended by Passed without feedback is not a follow-up: %v", got)
	}
	if code := send("report-after-done", second.ID); code != http.StatusConflict {
		t.Fatalf("a passed round does not accept feedback: %d", code)
	}
	if code := send("report-after-done-old", first.ID); code != http.StatusConflict {
		t.Fatalf("after Passed, the earlier round is not accepted either: %d", code)
	}
}
