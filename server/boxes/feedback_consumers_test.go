package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// These contracts use real Postgres transactions and the real REST handlers.
// Existing boxd/artifact unit fixtures supply only review preparation/media.
func feedbackRound(t *testing.T, h *harness, tenant Principal, agent string) (*Box, *Review) {
	t.Helper()
	ctx := WithAgentID(context.Background(), agent)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := h.svc.RequestReview(ctx, b, "請試用這一版", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	return b, r
}

func feedbackBind(consumer string, b *Box, r *Review) FeedbackConsumerBind {
	return FeedbackConsumerBind{ConsumerID: consumer, BoxID: b.ID, ReviewID: r.ID, Host: "codex", Capability: "same-thread-turn-start"}
}

func postFeedbackJSON(t *testing.T, h *harness, key, agent, path string, body any) (int, string) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return h.call(h.rest, http.MethodPost, path, key, raw, map[string]string{AgentHeader: agent})
}

func postFeedbackReport(t *testing.T, h *harness, key string, b *Box, r *Review, id string) {
	t.Helper()
	report := HumanReport{ID: id, ReviewID: r.ID, Text: "請把按鈕加大", Notes: []json.RawMessage{}, Recordings: []json.RawMessage{}}
	if out := postReport(t, h, key, b.ID, report, nil); out.Code != http.StatusOK {
		t.Fatalf("report: %d %s", out.Code, out.Body.String())
	}
}

func requireFeedbackClaim(t *testing.T, h *harness, key, agent, consumer string) []FeedbackEvent {
	t.Helper()
	code, body := postFeedbackJSON(t, h, key, agent, "/v1/feedback-consumers/"+consumer+"/claim", map[string]int{"waitSec": 0})
	var got struct {
		Events []FeedbackEvent `json:"events"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &got) != nil || got.Events == nil {
		t.Fatalf("claim: %d %s", code, body)
	}
	return got.Events
}

func ackOf(event FeedbackEvent, state string) FeedbackAck {
	return FeedbackAck{EventID: event.EventID, ReportID: event.ReportID, LeaseToken: event.LeaseToken, State: state}
}

func expireFeedbackLease(t *testing.T, h *harness, event FeedbackEvent) {
	t.Helper()
	if _, err := h.pool.Exec(`UPDATE feedback_dispatches SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE event_id=$1`, event.EventID); err != nil {
		t.Fatal(err)
	}
}

func TestFeedbackConsumerBindsOnlyImmutableReviewCreatorAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "feedback-owner", PlanPro, 9301)
	_, foreignKey := seedTenant(t, h.pool, "feedback-foreign", PlanPro, 9302)
	b, r := feedbackRound(t, h, tenant, "original-agent")
	if r.AgentID != "original-agent" {
		t.Fatalf("review did not persist its original agent: %+v", r)
	}
	if err := h.store.Touch(WithAgentID(context.Background(), "later-holder"), b.ID); err != nil {
		t.Fatal(err)
	}
	stored, err := h.store.GetReview(context.Background(), tenant.TenantID, b.ID, r.ID)
	if err != nil || stored.AgentID != "original-agent" {
		t.Fatalf("Touch changed the round's creator: %+v %v", stored, err)
	}
	req := feedbackBind("original-thread", b, r)
	for _, tc := range []struct {
		key, agent string
		want       int
	}{
		{foreignKey, "original-agent", http.StatusNotFound},
		{key, "later-holder", http.StatusForbidden},
		{key, "", http.StatusBadRequest},
		{key, "bad agent", http.StatusBadRequest},
		{"invalid-key", "original-agent", http.StatusUnauthorized},
	} {
		if code, body := postFeedbackJSON(t, h, tc.key, tc.agent, "/v1/feedback-consumers", req); code != tc.want {
			t.Fatalf("bind owner/tenant: %d %s; want %d", code, body, tc.want)
		}
	}
	for i := 0; i < 2; i++ {
		if code, body := postFeedbackJSON(t, h, key, "original-agent", "/v1/feedback-consumers", req); code != http.StatusOK {
			t.Fatalf("original creator/idempotent bind: %d %s", code, body)
		}
	}
	// A scoped App review link cannot become an agent identity by supplying
	// the original creator's header, even when it names the right round.
	guestToken := h.svc.ReviewAccessToken(b, r)
	for _, tc := range []struct {
		path string
		body any
	}{
		{"/v1/feedback-consumers", req},
		{"/v1/feedback-consumers/original-thread/claim", map[string]int{"waitSec": 0}},
		{"/v1/feedback-consumers/original-thread/ack", FeedbackAck{EventID: "event", ReportID: "report", LeaseToken: "lease", State: "read"}},
	} {
		if code, body := postFeedbackJSON(t, h, guestToken, "original-agent", tc.path, tc.body); code != http.StatusForbidden {
			t.Fatalf("review guest impersonated the original agent at %s: %d %s", tc.path, code, body)
		}
	}
	for _, mutate := range []func(*FeedbackConsumerBind){
		func(v *FeedbackConsumerBind) { v.Host = "claude-code" },
		func(v *FeedbackConsumerBind) { v.Capability = "another-capability" },
		func(v *FeedbackConsumerBind) { v.ConsumerID = "another-thread" },
	} {
		changed := req
		mutate(&changed)
		if code, body := postFeedbackJSON(t, h, key, "original-agent", "/v1/feedback-consumers", changed); code != http.StatusConflict {
			t.Fatalf("immutable registry/one destination: %d %s", code, body)
		}
	}
	// Legacy rounds cannot infer their destination from whichever agent touched
	// the box later. The empty creator remains empty and binding is rejected.
	legacy, err := h.svc.RequestReview(context.Background(), b, "舊客戶端交件", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	if code, body := postFeedbackJSON(t, h, key, "later-holder", "/v1/feedback-consumers", feedbackBind("legacy-thread", b, legacy)); code != http.StatusForbidden {
		t.Fatalf("legacy creator was guessed: %d %s", code, body)
	}
}

// Any client name that passes feedbackHostPattern binds; the table accepts
// the same names as the handler (including custom worker clients that bind under their own name).
func TestFeedbackConsumerAcceptsEveryWellFormedHostAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "feedback-hosts", PlanPro, 9310)
	for _, host := range []string{"my-worker", "cursor", "some-new-client"} {
		b, r := feedbackRound(t, h, tenant, "host-agent")
		req := feedbackBind(host+"-thread", b, r)
		req.Host = host
		if code, body := postFeedbackJSON(t, h, key, "host-agent", "/v1/feedback-consumers", req); code != http.StatusOK {
			t.Fatalf("bind host %s: %d %s", host, code, body)
		}
	}
}

func TestFeedbackConsumerSupportsMultipleRoundsAndSameReportIDInTwoBoxesAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "feedback-rounds", PlanPro, 9303)
	ctx := WithAgentID(context.Background(), "one-thread-agent")
	first, r1 := feedbackRound(t, h, tenant, "one-thread-agent")
	postFeedbackReport(t, h, key, first, r1, "same-report-id") // Bind may arrive after submission.
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, feedbackBind("one-thread", first, r1)); err != nil {
		t.Fatal(err)
	}
	second, r2 := feedbackRound(t, h, tenant, "one-thread-agent")
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, feedbackBind("one-thread", second, r2)); err != nil {
		t.Fatal(err)
	}
	postFeedbackReport(t, h, key, second, r2, "same-report-id")
	one := requireFeedbackClaim(t, h, key, "one-thread-agent", "one-thread")
	two := requireFeedbackClaim(t, h, key, "one-thread-agent", "one-thread")
	if len(one) != 1 || len(two) != 1 || one[0].ReportID != two[0].ReportID || one[0].EventID == two[0].EventID || one[0].BoxID == two[0].BoxID {
		t.Fatalf("box/report identities conflated: %+v %+v", one, two)
	}
	wrong := ackOf(one[0], "host_accepted")
	wrong.LeaseToken = two[0].LeaseToken
	if err := h.svc.AckFeedback(ctx, tenant.TenantID, "one-thread", wrong); err == nil {
		t.Fatal("same report ID in another box accepted the wrong lease")
	}
	for _, event := range []FeedbackEvent{one[0], two[0]} {
		if err := h.svc.AckFeedback(ctx, tenant.TenantID, "one-thread", ackOf(event, "host_accepted")); err != nil {
			t.Fatal(err)
		}
	}
	r3, err := h.svc.RequestReview(ctx, first, "第二輪，回到同一個箱子", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, feedbackBind("one-thread", first, r3)); err != nil {
		t.Fatal(err)
	}
	postFeedbackReport(t, h, key, first, r3, "next-round-report")
	three := requireFeedbackClaim(t, h, key, "one-thread-agent", "one-thread")
	if len(three) != 1 || three[0].ReviewID != r3.ID || three[0].BoxID != first.ID {
		t.Fatalf("consumer could not bind a later round in the same box: %+v", three)
	}
}

func TestFeedbackConcurrentClaimsLeaseExpiryAndAcknowledgementAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	otherTask := h.task()
	tenant, key := seedTenant(t, h.pool, "feedback-leases", PlanPro, 9304)
	_, foreignKey := seedTenant(t, h.pool, "feedback-leases-foreign", PlanPro, 9305)
	ctx := WithAgentID(context.Background(), "lease-agent")
	b, r := feedbackRound(t, h, tenant, "lease-agent")
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, feedbackBind("lease-thread", b, r)); err != nil {
		t.Fatal(err)
	}
	postFeedbackReport(t, h, key, b, r, "lease-report")
	type outcome struct {
		events []FeedbackEvent
		err    error
	}
	start := make(chan struct{})
	results := make(chan outcome, 2)
	for _, service := range []*Service{h.svc, otherTask.svc} {
		go func(s *Service) {
			<-start
			events, err := s.ClaimFeedback(ctx, tenant.TenantID, "lease-thread", 0)
			results <- outcome{events, err}
		}(service)
	}
	close(start)
	var claimed []FeedbackEvent
	for i := 0; i < 2; i++ {
		got := <-results
		if got.err != nil {
			t.Fatal(got.err)
		}
		claimed = append(claimed, got.events...)
	}
	if len(claimed) != 1 || time.Until(claimed[0].LeaseExpiresAt) > FeedbackLeaseDuration || time.Until(claimed[0].LeaseExpiresAt) < FeedbackLeaseDuration-5*time.Second {
		t.Fatalf("concurrent claims did not produce one bounded lease: %+v", claimed)
	}
	first := claimed[0]
	for _, tc := range []struct {
		key, agent string
		want       int
	}{
		{foreignKey, "lease-agent", http.StatusNotFound},
		{key, "another-agent", http.StatusForbidden},
	} {
		for path, body := range map[string]any{
			"/claim": map[string]int{"waitSec": 0}, "/ack": ackOf(first, "read"),
		} {
			if code, response := postFeedbackJSON(t, h, tc.key, tc.agent, "/v1/feedback-consumers/lease-thread"+path, body); code != tc.want {
				t.Fatalf("claim/ack owner: %d %s; want %d", code, response, tc.want)
			}
		}
	}
	wrong := ackOf(first, "host_accepted")
	wrong.LeaseToken = "wrong-token"
	if code, body := postFeedbackJSON(t, h, key, "lease-agent", "/v1/feedback-consumers/lease-thread/ack", wrong); code != http.StatusConflict {
		t.Fatalf("bad ack token: %d %s", code, body)
	}
	expireFeedbackLease(t, h, first)
	if code, body := postFeedbackJSON(t, h, key, "lease-agent", "/v1/feedback-consumers/lease-thread/ack", ackOf(first, "read")); code != http.StatusConflict {
		t.Fatalf("expired lease acknowledged: %d %s", code, body)
	}
	// A different service instance recovers the durable binding and lease.
	retry, err := otherTask.svc.ClaimFeedback(ctx, tenant.TenantID, "lease-thread", 0)
	if err != nil || len(retry) != 1 || retry[0].EventID != first.EventID || retry[0].LeaseToken == first.LeaseToken {
		t.Fatalf("restart/lease retry: %+v %v", retry, err)
	}
	if err := h.svc.AckFeedback(ctx, tenant.TenantID, "lease-thread", ackOf(first, "read")); err == nil {
		t.Fatal("old lease token acknowledged a renewed lease")
	}
	var beforeAck *time.Time
	if err := h.pool.QueryRow(`SELECT delivered_at FROM box_messages WHERE tenant_id=$1 AND box_id=$2 AND report_id=$3`, tenant.TenantID, b.ID, first.ReportID).Scan(&beforeAck); err != nil || beforeAck != nil {
		t.Fatalf("bad/stale ACK changed the App receipt: %v %v", beforeAck, err)
	}
	for _, state := range []string{"host_accepted", "host_accepted", "read", "host_accepted"} {
		if err := h.svc.AckFeedback(ctx, tenant.TenantID, "lease-thread", ackOf(retry[0], state)); err != nil {
			t.Fatalf("idempotent ack/state upgrade: %v", err)
		}
	}
	var state string
	var ackedAt *time.Time
	if err := h.pool.QueryRow(`SELECT state,acknowledged_at FROM feedback_dispatches WHERE event_id=$1`, first.EventID).Scan(&state, &ackedAt); err != nil || state != "read" || ackedAt == nil {
		t.Fatalf("read acknowledgement was downgraded or lost: %s %v %v", state, ackedAt, err)
	}
	var deliveredAt *time.Time
	if err := h.pool.QueryRow(`SELECT delivered_at FROM box_messages WHERE tenant_id=$1 AND box_id=$2 AND report_id=$3`, tenant.TenantID, b.ID, first.ReportID).Scan(&deliveredAt); err != nil || deliveredAt == nil || deliveredAt.Before(*ackedAt) || deliveredAt.Sub(*ackedAt) > time.Second {
		t.Fatalf("successful ACK did not update the App receipt in the same transaction: %v %v", deliveredAt, err)
	}
	if got := requireFeedbackClaim(t, h, key, "lease-agent", "lease-thread"); len(got) != 0 {
		t.Fatalf("acknowledged report was dispatched again: %+v", got)
	}
	if got := pendingForAgent(t, h, ctx, b); len(got) != 0 {
		t.Fatal("acknowledged host feedback reached the model pending path again")
	}
}

func TestFeedbackDispatchReplayDoesNotLoseUnacknowledgedWorkAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "feedback-replay", PlanPro, 9306)
	ctx := WithAgentID(context.Background(), "replay-agent")
	b, r := feedbackRound(t, h, tenant, "replay-agent")
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, feedbackBind("replay-thread", b, r)); err != nil {
		t.Fatal(err)
	}
	report := HumanReport{ID: "replay-report", ReviewID: r.ID, Text: "這裡卡住",
		Notes:      []json.RawMessage{json.RawMessage(`{"id":"note","image":"frame","source":{"seconds":4.331}}`)},
		Recordings: []json.RawMessage{json.RawMessage(`{"id":"recording","video":"video","transcript":[{"startMs":4331,"endMs":7031,"text":"按鈕沒有反應"}]}`)},
	}
	if out := postReport(t, h, key, b.ID, report, map[string][]byte{"frame": testPNG(t), "video": []byte("\x00\x00\x00\x18ftypisom")}); out.Code != http.StatusOK {
		t.Fatalf("multipart report: %d %s", out.Code, out.Body.String())
	}
	claimed := requireFeedbackClaim(t, h, key, "replay-agent", "replay-thread")
	if len(claimed) != 1 {
		t.Fatalf("missing dispatch: %+v", claimed)
	}
	for i := 0; i < 2; i++ {
		if err := h.svc.DeliverReport(ctx, b, report.ID, func(messages []BoxMessage) error {
			if len(messages) != 1 || messages[0].Report == nil || len(messages[0].Images) != 1 {
				return errors.New("missing report/image")
			}
			view, err := h.svc.HumanReportView(ctx, messages[0].Report)
			if err != nil {
				return err
			}
			if len(view.Files) != 2 || len(view.Notes) != 1 || len(view.Recordings) != 1 || !strings.Contains(string(view.Recordings[0]), "4331") || !strings.Contains(view.Files["frame"].URL, "/get/messages/") {
				return errors.New("replay lost attachments, URLs or timed transcript")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	var deliveredAt *time.Time
	var state string
	if err := h.pool.QueryRow(`SELECT m.delivered_at,d.state FROM box_messages m JOIN feedback_dispatches d ON d.message_id=m.id WHERE d.event_id=$1`, claimed[0].EventID).Scan(&deliveredAt, &state); err != nil || deliveredAt != nil || state != "leased" {
		t.Fatalf("reading was incorrectly treated as host acceptance: %v %s %v", deliveredAt, state, err)
	}
	if err := h.svc.DeliverReviewReport(ctx, b, report.ID, func([]BoxMessage) error { t.Error("leased report reached foreground"); return nil }); !errors.Is(err, ErrFeedbackDispatched) {
		t.Fatalf("foreground must honor dispatch: %v", err)
	}
	if out := postMessage(t, h, key, b.ID, "一般留言仍可交付"); out.Code != http.StatusOK {
		t.Fatal("could not submit unrelated message")
	}
	if messages := pendingForAgent(t, h, ctx, b); len(messages) != 1 || messages[0].Report != nil && messages[0].Report.ID != "" || messages[0].Text != "一般留言仍可交付" {
		t.Fatalf("pending path mixed dispatch and unrelated messages: %+v", messages)
	}
	expireFeedbackLease(t, h, claimed[0])
	if err := h.svc.DeliverReviewReport(ctx, b, report.ID, func([]BoxMessage) error { t.Error("expired dispatch reached foreground"); return nil }); !errors.Is(err, ErrFeedbackDispatched) {
		t.Fatalf("lease expiry must retain the host's exclusive delivery route: %v", err)
	}
	if messages := pendingForAgent(t, h, ctx, b); len(messages) != 0 {
		t.Fatalf("expired dispatch reached normal pending delivery: %+v", messages)
	}
	if err := h.svc.DeliverReport(ctx, b, report.ID, func([]BoxMessage) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if retry := requireFeedbackClaim(t, h, key, "replay-agent", "replay-thread"); len(retry) != 1 || retry[0].EventID != claimed[0].EventID {
		t.Fatalf("reading then crashing lost the durable retry: %+v", retry)
	}
}

func TestFeedbackExplicitReplayAndHostClaimShareTheMessageLockAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	otherTask := h.task()
	tenant, key := seedTenant(t, h.pool, "feedback-handoff", PlanPro, 9307)
	ctx := WithAgentID(context.Background(), "handoff-agent")
	b, r := feedbackRound(t, h, tenant, "handoff-agent")
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, feedbackBind("handoff-thread", b, r)); err != nil {
		t.Fatal(err)
	}
	postFeedbackReport(t, h, key, b, r, "foreground-report")
	if done, id, err := h.svc.WaitReview(ctx, b, r.ID, time.Second, nil); err != nil || done.Status != ReviewDone || id != "foreground-report" {
		t.Fatalf("same-round foreground wait: %+v %s %v", done, id, err)
	}
	preparing := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	finished := make(chan error, 1)
	go func() {
		finished <- h.svc.DeliverReport(ctx, b, "foreground-report", func([]BoxMessage) error {
			close(preparing)
			<-release
			return nil
		})
	}()
	select {
	case <-preparing:
	case <-time.After(3 * time.Second):
		t.Fatal("foreground preparation did not acquire the message lock")
	}
	if events, err := otherTask.svc.ClaimFeedback(ctx, tenant.TenantID, "handoff-thread", 0); err != nil || len(events) != 0 {
		t.Fatalf("host claimed an in-flight foreground handoff: %+v %v", events, err)
	}
	unblock()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if events := requireFeedbackClaim(t, h, key, "handoff-agent", "handoff-thread"); len(events) != 1 || events[0].ReportID != "foreground-report" {
		t.Fatalf("explicit replay stole the original consumer's delivery: %+v", events)
	}
	// Preparation failure rolls back its delivery marker, making dispatch viable.
	next, err := h.svc.RequestReview(ctx, b, "再試一次", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, feedbackBind("handoff-thread", b, next)); err != nil {
		t.Fatal(err)
	}
	postFeedbackReport(t, h, key, b, next, "preparation-failed")
	if err := h.svc.DeliverReport(ctx, b, "preparation-failed", func([]BoxMessage) error { return errors.New("image read failed") }); err == nil {
		t.Fatal("preparation failure disappeared")
	}
	if events := requireFeedbackClaim(t, h, key, "handoff-agent", "handoff-thread"); len(events) != 1 || events[0].ReportID != "preparation-failed" {
		t.Fatalf("failed normal handoff lost the report: %+v", events)
	}
}

func TestFeedbackConsumerValidationLongPollAndCallerCancellationAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "feedback-poll", PlanPro, 9308)
	ctx := WithAgentID(context.Background(), "poll-agent")
	b, r := feedbackRound(t, h, tenant, "poll-agent")
	req := feedbackBind("poll-thread", b, r)
	req.Host = "claude-code"
	req.Capability = "same-session-resume"
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, req); err != nil {
		t.Fatal(err)
	}
	for _, body := range []any{nil, map[string]any{"waitSec": nil}, map[string]int{"waitSec": -1}, map[string]int{"waitSec": 26}, map[string]float64{"waitSec": 0.5}, map[string]any{"waitSec": 0, "sessionId": "other-session"}} {
		if code, response := postFeedbackJSON(t, h, key, "poll-agent", "/v1/feedback-consumers/poll-thread/claim", body); code != http.StatusBadRequest {
			t.Fatalf("invalid claim: %d %s", code, response)
		}
	}
	if code, response := postFeedbackJSON(t, h, key, "poll-agent", "/v1/feedback-consumers/poll-thread/ack", FeedbackAck{EventID: "event", ReportID: "report", LeaseToken: "lease", State: "processed"}); code != http.StatusBadRequest {
		t.Fatalf("AI completion must not be an acknowledgement: %d %s", code, response)
	}
	for _, invalid := range []string{strings.Repeat("a", 65), "unsafe/id", ""} {
		changed := req
		changed.ConsumerID = invalid
		if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, changed); err == nil {
			t.Fatalf("invalid consumerId accepted: %q", invalid)
		}
	}
	started := time.Now()
	if events, err := h.svc.ClaimFeedback(ctx, tenant.TenantID, "poll-thread", 1); err != nil || len(events) != 0 || time.Since(started) > 2*time.Second {
		t.Fatalf("bounded empty long poll: %+v %v", events, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := h.svc.ClaimFeedback(cancelled, tenant.TenantID, "poll-thread", 25); !errors.Is(err, context.Canceled) {
		t.Fatalf("caller cancellation not propagated: %v", err)
	}
	result := make(chan []FeedbackEvent, 1)
	errCh := make(chan error, 1)
	go func() {
		events, err := h.svc.ClaimFeedback(ctx, tenant.TenantID, "poll-thread", 3)
		result <- events
		errCh <- err
	}()
	postFeedbackReport(t, h, key, b, r, "after-model-stopped")
	if events, err := <-result, <-errCh; err != nil || len(events) != 1 || events[0].ReportID != "after-model-stopped" {
		t.Fatalf("later submission did not reach the durable poll: %+v %v", events, err)
	}
}

func TestFeedbackRetentionAndReviewCascadeKeepNewRoundBindingsAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "feedback-retention", PlanPro, 9309)
	ctx := WithAgentID(context.Background(), "retention-agent")
	b, old := feedbackRound(t, h, tenant, "retention-agent")
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, feedbackBind("shared-thread", b, old)); err != nil {
		t.Fatal(err)
	}
	postFeedbackReport(t, h, key, b, old, "old-shared-report")
	if events := requireFeedbackClaim(t, h, key, "retention-agent", "shared-thread"); len(events) != 1 {
		t.Fatal("old shared report was not claimed")
	}
	current, err := h.svc.RequestReview(ctx, b, "這一輪還在保留期內", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, feedbackBind("shared-thread", b, current)); err != nil {
		t.Fatal(err)
	}
	postFeedbackReport(t, h, key, b, current, "current-report")
	if events := requireFeedbackClaim(t, h, key, "retention-agent", "shared-thread"); len(events) != 1 {
		t.Fatal("current report was not claimed")
	}
	retiredBox, retired := feedbackRound(t, h, tenant, "retention-agent")
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, feedbackBind("retired-thread", retiredBox, retired)); err != nil {
		t.Fatal(err)
	}
	postFeedbackReport(t, h, key, retiredBox, retired, "old-retired-report")
	if events := requireFeedbackClaim(t, h, key, "retention-agent", "retired-thread"); len(events) != 1 {
		t.Fatal("retired report was not claimed")
	}
	for _, statement := range []string{
		`UPDATE reviews SET closed_at=now()-interval '8 days' WHERE id IN ($1,$2)`,
		`UPDATE box_messages SET at=now()-interval '8 days' WHERE report->>'reviewId' IN ($1,$2)`,
	} {
		if _, err := h.pool.Exec(statement, old.ID, retired.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.pool.Exec(`UPDATE feedback_consumers SET created_at=now()-interval '8 days' WHERE tenant_id=$1`, tenant.TenantID); err != nil {
		t.Fatal(err)
	}
	if n, _, err := h.store.DeleteOldBoxMessages(ctx, time.Now().Add(-7*24*time.Hour)); err != nil || n != 2 {
		t.Fatalf("existing report cleanup was blocked: %d %v", n, err)
	}
	count := func(table string, want int) {
		t.Helper()
		var got int
		if err := h.pool.QueryRow(`SELECT count(*) FROM `+table+` WHERE tenant_id=$1`, tenant.TenantID).Scan(&got); err != nil || got != want {
			t.Fatalf("%s after retention: %d, want %d; %v", table, got, want, err)
		}
	}
	count("feedback_review_bindings", 1)
	count("feedback_dispatches", 1)
	count("feedback_consumers", 1) // Shared connection survives while its new round exists.
	if _, err := h.pool.Exec(`DELETE FROM reviews WHERE id=$1`, current.ID); err != nil {
		t.Fatalf("review deletion was blocked by the new bindings: %v", err)
	}
	count("feedback_review_bindings", 0)
	count("feedback_dispatches", 0)
	if _, _, err := h.store.DeleteOldBoxMessages(ctx, time.Now().Add(-7*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	count("feedback_consumers", 0)
	// Existing box foreign keys require removing reviews and usage events first.
	// The new binding/dispatch rows must cascade away without adding a blocker.
	for _, statement := range []string{
		`DELETE FROM reviews WHERE box_id=$1`,
		`DELETE FROM usage_events WHERE box_id=$1`,
	} {
		if _, err := h.pool.Exec(statement, b.ID); err != nil {
			t.Fatal(err)
		}
	}
	result, err := h.pool.Exec(`DELETE FROM boxes WHERE id=$1`, b.ID)
	if err != nil {
		t.Fatalf("box deletion was blocked by feedback retention: %v", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("box deletion: %d %v", n, err)
	}
}
