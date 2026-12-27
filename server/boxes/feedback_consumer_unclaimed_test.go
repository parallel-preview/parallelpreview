package boxes

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// These are real Postgres/REST contract tests. The existing harness supplies
// boxd preparation; this is not a native Gemini or App submission E2E.
func TestGeminiFeedbackConsumerBindsAndClaimsOriginalReviewAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "feedback-gemini-native", PlanPro, 9401)
	ctx := WithAgentID(context.Background(), "gemini-native-agent")
	b, r := feedbackRound(t, h, tenant, "gemini-native-agent")
	bind := feedbackBind("gemini-native-session", b, r)
	bind.Host = "gemini"
	bind.Capability = "native-exact-session-resume"
	if code, body := postFeedbackJSON(t, h, key, "gemini-native-agent", "/v1/feedback-consumers", bind); code != http.StatusOK {
		t.Fatalf("Gemini original review binding: %d %s", code, body)
	}
	postFeedbackReport(t, h, key, b, r, "gemini-native-report")
	events := requireFeedbackClaim(t, h, key, "gemini-native-agent", bind.ConsumerID)
	if len(events) != 1 || events[0].BoxID != b.ID || events[0].ReviewID != r.ID || events[0].ReportID != "gemini-native-report" || events[0].LeaseToken == "" {
		t.Fatalf("Gemini original report claim: %+v", events)
	}
	if err := h.svc.AckFeedback(ctx, tenant.TenantID, bind.ConsumerID, ackOf(events[0], "read")); err != nil {
		t.Fatal(err)
	}
	if again := requireFeedbackClaim(t, h, key, "gemini-native-agent", bind.ConsumerID); len(again) != 0 {
		t.Fatalf("Gemini acknowledged report dispatched again: %+v", again)
	}
	var host string
	if err := h.pool.QueryRow(`SELECT host FROM feedback_consumers WHERE tenant_id=$1 AND consumer_id=$2`, tenant.TenantID, bind.ConsumerID).Scan(&host); err != nil || host != "gemini" {
		t.Fatalf("Gemini host identity changed: %q %v", host, err)
	}
}

func TestFeedbackBoundUnclaimedReportRemainsForOriginalHostAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "feedback-bound-unclaimed", PlanPro, 9402)
	ctx := WithAgentID(context.Background(), "unclaimed-native-agent")
	b, r := feedbackRound(t, h, tenant, "unclaimed-native-agent")
	bind := feedbackBind("unclaimed-native-session", b, r)
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, bind); err != nil {
		t.Fatal(err)
	}
	const reportID = "bound-but-unclaimed-report"
	postFeedbackReport(t, h, key, b, r, reportID)

	// The original native turn may still be running, so no dispatcher has
	// claimed the report yet. Foreground tools cannot consume this gap.
	prepared := false
	if err := h.svc.DeliverPendingForAgent(ctx, b, func([]BoxMessage) error { prepared = true; return nil }); err != nil || prepared {
		t.Fatalf("unclaimed bound feedback reached pending delivery: prepared=%v err=%v", prepared, err)
	}
	if err := h.svc.DeliverReviewReport(ctx, b, reportID, func([]BoxMessage) error { prepared = true; return nil }); !errors.Is(err, ErrFeedbackDispatched) || prepared {
		t.Fatalf("unclaimed bound feedback reached foreground review: prepared=%v err=%v", prepared, err)
	}

	// Explicit durable replay may read the complete report, but must not mark
	// host acceptance or make the future consumer claim lose the work.
	replayed := false
	if err := h.svc.DeliverReport(ctx, b, reportID, func(messages []BoxMessage) error {
		replayed = len(messages) == 1 && messages[0].Report != nil && messages[0].Report.ID == reportID && messages[0].Report.Text == "請把按鈕加大"
		return nil
	}); err != nil || !replayed {
		t.Fatalf("unclaimed durable replay was lost: replayed=%v err=%v", replayed, err)
	}
	var deliveredAt *time.Time
	var dispatches int
	if err := h.pool.QueryRow(`SELECT delivered_at FROM box_messages WHERE tenant_id=$1 AND box_id=$2 AND report_id=$3`, tenant.TenantID, b.ID, reportID).Scan(&deliveredAt); err != nil || deliveredAt != nil {
		t.Fatalf("unclaimed replay falsely marked delivered: %v %v", deliveredAt, err)
	}
	if err := h.pool.QueryRow(`SELECT count(*) FROM feedback_dispatches WHERE tenant_id=$1 AND box_id=$2 AND report_id=$3`, tenant.TenantID, b.ID, reportID).Scan(&dispatches); err != nil || dispatches != 0 {
		t.Fatalf("replay created a dispatch or ack: count=%d err=%v", dispatches, err)
	}
	events := requireFeedbackClaim(t, h, key, "unclaimed-native-agent", bind.ConsumerID)
	if len(events) != 1 || events[0].ReportID != reportID {
		t.Fatalf("foreground replay consumed the original host's later claim: %+v", events)
	}
}
