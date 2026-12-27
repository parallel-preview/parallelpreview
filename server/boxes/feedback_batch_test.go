package boxes

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

type batchClaim struct {
	Events []FeedbackClaimedEvent `json:"events"`
	Gone   []string               `json:"gone"`
}

func postBatchClaim(t *testing.T, h *harness, key string, body any) (int, batchClaim, string) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	code, response := h.call(h.rest, http.MethodPost, "/v1/feedback-consumers/claim", key, raw, nil)
	var got batchClaim
	if code == http.StatusOK && (json.Unmarshal([]byte(response), &got) != nil || got.Events == nil || got.Gone == nil) {
		t.Fatalf("batch claim body: %s", response)
	}
	return code, got, response
}

// One machine's relay claims reports for all its conversations in one call: it only gets consumers bound to its own
// tenant and its own conversations, and the rest come back as gone. A report submitted mid long-poll returns at once;
// the lease it hands out is the same as a single-consumer claim and is confirmed with the usual ack.
func TestFeedbackBatchClaimAcrossConversationsAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "feedback-batch", PlanPro, 9471)
	_, foreignKey := seedTenant(t, h.pool, "feedback-batch-foreign", PlanPro, 9472)
	bindFor := func(agent, consumer string) (*Box, *Review) {
		b, r := feedbackRound(t, h, tenant, agent)
		req := feedbackBind(consumer, b, r)
		req.Host, req.Capability = "claude-code", "claude-code/async-rewake"
		if err := h.svc.BindFeedbackConsumer(WithAgentID(context.Background(), agent), tenant.TenantID, req); err != nil {
			t.Fatal(err)
		}
		return b, r
	}
	bA, rA := bindFor("agent-a", "fr_a")
	bB, rB := bindFor("agent-b", "fr_b")
	all := map[string]any{"waitSec": 0, "consumers": []FeedbackClaimTarget{
		{ConsumerID: "fr_a", AgentID: "agent-a"},
		{ConsumerID: "fr_b", AgentID: "agent-b"},
		{ConsumerID: "fr_b", AgentID: "agent-b"}, // listing one twice is not an error
		{ConsumerID: "fr_wrong_agent", AgentID: "agent-x"},
		{ConsumerID: "fr_never_bound", AgentID: "agent-a"},
	}}
	if _, err := h.pool.Exec(`INSERT INTO feedback_consumers(tenant_id,consumer_id,agent_id,host,capability) VALUES($1,'fr_wrong_agent','agent-y','claude-code','x')`, tenant.TenantID); err != nil {
		t.Fatal(err)
	}

	code, got, body := postBatchClaim(t, h, key, all)
	if code != http.StatusOK || len(got.Events) != 0 || strings.Join(got.Gone, ",") != "fr_wrong_agent,fr_never_bound" {
		t.Fatalf("nothing submitted yet: %d %s", code, body)
	}
	// Another tenant sending the same list: everything is gone and nothing is claimed.
	postFeedbackReport(t, h, key, bB, rB, "report-b")
	if code, got, body := postBatchClaim(t, h, foreignKey, all); code != http.StatusOK || len(got.Events) != 0 || len(got.Gone) != 4 {
		t.Fatalf("another tenant: %d %s", code, body)
	}
	code, got, body = postBatchClaim(t, h, key, all)
	if code != http.StatusOK || len(got.Events) != 1 || got.Events[0].ConsumerID != "fr_b" || got.Events[0].ReportID != "report-b" || got.Events[0].BoxID != bB.ID || got.Events[0].LeaseToken == "" {
		t.Fatalf("the submitted report: %d %s", code, body)
	}
	leased := got.Events[0]
	if code, again, body := postBatchClaim(t, h, key, all); code != http.StatusOK || len(again.Events) != 0 {
		t.Fatalf("a leased report is not handed out twice: %d %s", code, body)
	}
	if code, response := postFeedbackJSON(t, h, key, "agent-b", "/v1/feedback-consumers/fr_b/ack", ackOf(leased.FeedbackEvent, "host_accepted")); code != http.StatusOK {
		t.Fatalf("ack a batch lease with the per-consumer endpoint: %d %s", code, response)
	}

	// Long poll: when A's conversation receives a report while waiting, it returns at once (without waiting the full waitSec).
	type result struct {
		code int
		got  batchClaim
		body string
	}
	done := make(chan result, 1)
	started := time.Now()
	go func() {
		wait := map[string]any{"waitSec": 10, "consumers": []FeedbackClaimTarget{{ConsumerID: "fr_a", AgentID: "agent-a"}, {ConsumerID: "fr_b", AgentID: "agent-b"}}}
		code, got, body := postBatchClaim(t, h, key, wait)
		done <- result{code, got, body}
	}()
	time.Sleep(300 * time.Millisecond)
	postFeedbackReport(t, h, key, bA, rA, "report-a")
	r := <-done
	if r.code != http.StatusOK || len(r.got.Events) != 1 || r.got.Events[0].ConsumerID != "fr_a" || time.Since(started) > 5*time.Second {
		t.Fatalf("long poll: %d %s after %s", r.code, r.body, time.Since(started))
	}
	// With no report it waits the full waitSec and returns empty.
	started = time.Now()
	if events, gone, err := h.svc.ClaimFeedbackBatch(context.Background(), tenant.TenantID, []FeedbackClaimTarget{{ConsumerID: "fr_b", AgentID: "agent-b"}}, 1); err != nil || len(events) != 0 || len(gone) != 0 || time.Since(started) < time.Second || time.Since(started) > 3*time.Second {
		t.Fatalf("bounded empty long poll: %+v %v %v after %s", events, gone, err, time.Since(started))
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := h.svc.ClaimFeedbackBatch(cancelled, tenant.TenantID, []FeedbackClaimTarget{{ConsumerID: "fr_b", AgentID: "agent-b"}}, 25); err == nil {
		t.Fatal("caller cancellation must not look like an empty claim")
	}

	many := make([]FeedbackClaimTarget, FeedbackClaimConsumersMax+1)
	for i := range many {
		many[i] = FeedbackClaimTarget{ConsumerID: "fr_" + strings.Repeat("x", i%40+1), AgentID: "agent-a"}
	}
	for _, bad := range []any{
		map[string]any{"waitSec": 0},
		map[string]any{"waitSec": 0, "consumers": []FeedbackClaimTarget{}},
		map[string]any{"waitSec": 0, "consumers": many},
		map[string]any{"waitSec": 26, "consumers": []FeedbackClaimTarget{{ConsumerID: "fr_a", AgentID: "agent-a"}}},
		map[string]any{"waitSec": 0, "consumers": []FeedbackClaimTarget{{ConsumerID: "fr_a"}}},
		map[string]any{"waitSec": 0, "consumers": []FeedbackClaimTarget{{ConsumerID: "unsafe/id", AgentID: "agent-a"}}},
		map[string]any{"waitSec": 0, "consumers": []FeedbackClaimTarget{{ConsumerID: "fr_a", AgentID: "agent-a"}, {ConsumerID: "fr_a", AgentID: "agent-b"}}},
		map[string]any{"waitSec": 0, "consumers": []FeedbackClaimTarget{{ConsumerID: "fr_a", AgentID: "agent-a"}}, "extra": true},
	} {
		if code, _, body := postBatchClaim(t, h, key, bad); code != http.StatusBadRequest {
			t.Fatalf("invalid batch claim accepted: %d %s", code, body)
		}
	}
	if code, response := postFeedbackJSON(t, h, key, "agent-a", "/v1/feedback-consumers/fr_a/claim", map[string]int{"waitSec": 0}); code != http.StatusOK {
		t.Fatalf("the per-consumer claim route still answers next to the batch one: %d %s", code, response)
	}
}

// The relay heartbeats every live adapter on this machine at once: same result as one at a time (records the latest, revokes leave, an empty client does not overwrite).
func TestAgentHeartbeatsBatchAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "agent-beats", PlanPro, 9473)
	post := func(body string) (int, string) {
		return h.call(h.rest, http.MethodPost, "/v1/agents/heartbeat", key, []byte(body), nil)
	}
	if code, body := post(`{"agents":[{"id":"conv-1","client":"claude-code/2.1"},{"id":"conv-2","client":""},{"id":"conv-1","client":"claude-code/2.1"}]}`); code != http.StatusOK || !strings.Contains(body, `"count":2`) {
		t.Fatalf("batch heartbeat: %d %s", code, body)
	}
	if err := h.svc.store.AgentLeave(context.Background(), tenant.TenantID, "conv-1"); err != nil {
		t.Fatal(err)
	}
	if code, body := post(`{"agents":[{"id":"conv-1","client":""}]}`); code != http.StatusOK {
		t.Fatalf("heartbeat after leave: %d %s", code, body)
	}
	var client string
	var left *time.Time
	if err := h.pool.QueryRow(`SELECT client, left_at FROM agents WHERE tenant_id=$1 AND id='conv-1'`, tenant.TenantID).Scan(&client, &left); err != nil || client != "claude-code/2.1" || left != nil {
		t.Fatalf("conv-1: client=%q left=%v err=%v", client, left, err)
	}
	presence, err := h.svc.store.AgentPresences(context.Background(), tenant.TenantID, []string{"conv-1", "conv-2"})
	if err != nil || len(presence) != 2 || time.Since(presence["conv-2"].LastSeenAt) > time.Minute {
		t.Fatalf("both agents are seen: %+v %v", presence, err)
	}
	for _, bad := range []string{`{"agents":[]}`, `{}`, `{"agents":[{"id":"unsafe/id"}]}`, `{"agents":[{"id":"` + strings.Repeat("a", 65) + `"}]}`, `not json`} {
		if code, body := post(bad); code != http.StatusBadRequest {
			t.Fatalf("invalid batch heartbeat accepted: %s → %d %s", bad, code, body)
		}
	}
	if code, body := h.call(h.rest, http.MethodPost, "/v1/agents/conv-3/heartbeat", key, []byte(`{"client":"codex"}`), nil); code != http.StatusOK {
		t.Fatalf("the per-agent heartbeat still answers next to the batch one: %d %s", code, body)
	}
}
