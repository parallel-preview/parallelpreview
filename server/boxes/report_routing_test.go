package boxes

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func TestReportWithoutReviewIDRoutesToWaitingReviewAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "report-missing-review", PlanPro, 9461)
	b, review := feedbackRound(t, h, tenant, "original-review-agent")
	bind := feedbackBind("original-review-session", b, review)
	if err := h.svc.BindFeedbackConsumer(WithAgentID(context.Background(), "original-review-agent"), tenant.TenantID, bind); err != nil {
		t.Fatal(err)
	}
	report := HumanReport{ID: "missing-review-id", Text: "兩段錄影的回饋"}
	out := postReport(t, h, key, b.ID, report, nil)
	var receipt struct {
		ReviewID string `json:"reviewId"`
	}
	if out.Code != http.StatusOK || json.Unmarshal(out.Body.Bytes(), &receipt) != nil || receipt.ReviewID != review.ID {
		t.Fatalf("report did not confirm its resolved review: %d %s", out.Code, out.Body.String())
	}
	events := requireFeedbackClaim(t, h, key, "original-review-agent", bind.ConsumerID)
	if len(events) != 1 || events[0].ReviewID != review.ID || events[0].ReportID != report.ID {
		t.Fatalf("omitted review ID stranded the report: %+v", events)
	}
	stored, err := h.store.GetReview(context.Background(), tenant.TenantID, b.ID, review.ID)
	if err != nil || stored.Status != "done" {
		t.Fatalf("accepted report left its review waiting: %+v %v", stored, err)
	}
	// A retry after the round closes returns the same routing receipt.
	out = postReport(t, h, key, b.ID, report, nil)
	if out.Code != http.StatusOK || json.Unmarshal(out.Body.Bytes(), &receipt) != nil || receipt.ReviewID != review.ID {
		t.Fatalf("retry lost the original destination: %d %s", out.Code, out.Body.String())
	}
}

func TestReportExplicitStaleReviewIsNotRedirectedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "report-stale-review", PlanPro, 9462)
	b, old := feedbackRound(t, h, tenant, "old-agent")
	current, err := h.svc.RequestReview(WithAgentID(context.Background(), "new-agent"), b, "新回合", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	out := postReport(t, h, key, b.ID, HumanReport{ID: "stale-review-report", ReviewID: old.ID, Text: "舊回合的回饋"}, nil)
	if out.Code != http.StatusConflict {
		t.Fatalf("stale explicit destination was redirected: %d %s", out.Code, out.Body.String())
	}
	stored, err := h.store.GetReview(context.Background(), tenant.TenantID, b.ID, current.ID)
	if err != nil || stored.Status != "waiting" {
		t.Fatalf("stale report closed another review: %+v %v", stored, err)
	}
}
