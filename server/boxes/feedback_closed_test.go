package boxes

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// feedback_closed_test.go — a review round closed by the platform because the box could not come back
// (ReviewClosedByPlatform) is delivered with reports (closed) when a consumer is bound, and no longer after it is acknowledged;
// rounds closed because someone stopped the box (ReviewClosedByStop) are not delivered; both single and batch report fetches
// include it, labeled with its consumer. Needs a real Postgres (skipped when TEST_POSTGRES_URI is unset).

func reviewClosedBy(t *testing.T, h *harness, id string) string {
	t.Helper()
	var by string
	if err := h.pool.QueryRow(`SELECT closed_by FROM reviews WHERE id = $1`, id).Scan(&by); err != nil {
		t.Fatal(err)
	}
	return by
}

func TestFeedbackClosuresHandPlatformClosedRoundsAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "feedback-closed", PlanPro, 9471)
	const agent, consumer = "closed-agent", "closed-consumer"
	lost, lostReview := feedbackRound(t, h, tenant, agent)
	stopped, stoppedReview := feedbackRound(t, h, tenant, agent)
	for _, bind := range []FeedbackConsumerBind{feedbackBind(consumer, lost, lostReview), feedbackBind(consumer, stopped, stoppedReview)} {
		if err := h.svc.BindFeedbackConsumer(WithAgentID(ctx, agent), tenant.TenantID, bind); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.svc.MarkInterrupted(ctx, lost, "host failed"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.StopAndArchive(WithAgentID(ctx, "another-conversation"), stopped, "sandbox_stop by test", "test"); err != nil {
		t.Fatal(err)
	}
	if by := reviewClosedBy(t, h, lostReview.ID); by != ReviewClosedByPlatform {
		t.Fatalf("an interrupted box closes its review as the platform: %q", by)
	}
	if by := reviewClosedBy(t, h, stoppedReview.ID); by != ReviewClosedByStop {
		t.Fatalf("a stopped box closes its review as a stop: %q", by)
	}

	claim := func() []FeedbackClosure {
		t.Helper()
		code, body := postFeedbackJSON(t, h, key, agent, "/v1/feedback-consumers/"+consumer+"/claim", map[string]int{"waitSec": 0})
		var got struct {
			Events []FeedbackEvent   `json:"events"`
			Closed []FeedbackClosure `json:"closed"`
		}
		if code != http.StatusOK || json.Unmarshal([]byte(body), &got) != nil || got.Events == nil || got.Closed == nil {
			t.Fatalf("claim: %d %s", code, body)
		}
		return got.Closed
	}
	closed := claim()
	if len(closed) != 1 || closed[0].ReviewID != lostReview.ID || closed[0].BoxID != lost.ID || closed[0].ConsumerID != consumer ||
		!strings.Contains(closed[0].Reason, "host failed") || closed[0].ClosedAt.IsZero() {
		t.Fatalf("only the round the platform closed is handed over, with why: %+v", closed)
	}

	code, body := postFeedbackJSON(t, h, key, agent, "/v1/feedback-consumers/claim",
		map[string]any{"consumers": []map[string]string{{"consumerId": consumer, "agentId": agent}}, "waitSec": 0})
	var batch struct {
		Closed []FeedbackClosure `json:"closed"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &batch) != nil || len(batch.Closed) != 1 || batch.Closed[0].ConsumerID != consumer ||
		batch.Closed[0].ReviewID != lostReview.ID {
		t.Fatalf("a batch claim hands the closure over with its consumer: %d %s", code, body)
	}

	if code, body := postFeedbackJSON(t, h, key, "another-conversation", "/v1/feedback-consumers/"+consumer+"/closed", map[string]string{"reviewId": lostReview.ID}); code != http.StatusNotFound {
		t.Fatalf("another conversation cannot acknowledge it: %d %s", code, body)
	}
	for range 2 {
		if code, body := postFeedbackJSON(t, h, key, agent, "/v1/feedback-consumers/"+consumer+"/closed", map[string]string{"reviewId": lostReview.ID}); code != http.StatusOK {
			t.Fatalf("acknowledging a closure, again too: %d %s", code, body)
		}
	}
	if closed := claim(); len(closed) != 0 {
		t.Fatalf("an acknowledged closure is not handed over again: %+v", closed)
	}
	if code, body := postFeedbackJSON(t, h, key, agent, "/v1/feedback-consumers/"+consumer+"/closed", map[string]string{"reviewId": "rv-not-bound"}); code != http.StatusNotFound {
		t.Fatalf("a round this consumer is not bound to: %d %s", code, body)
	}
}
