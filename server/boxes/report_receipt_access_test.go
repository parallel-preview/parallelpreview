package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestReportReceiptTokenPurposeAndExactBindings(t *testing.T) {
	s := testSigner(t)
	now := time.Unix(1800000000, 0)
	token := s.MintReportReceiptToken("box-a", "report-a", now.Add(time.Hour))
	claims, err := s.VerifyReportReceiptToken("box-a", "report-a", token, now)
	if err != nil || claims.BoxID != "box-a" || claims.ReportID != "report-a" {
		t.Fatalf("receipt verification: %+v %v", claims, err)
	}
	for _, tc := range []struct {
		name, box, report, token string
		now                      time.Time
		want                     error
	}{
		{"other box", "box-b", "report-a", token, now, ErrTokenBox},
		{"other report", "box-a", "report-b", token, now, ErrTokenReport},
		{"tampered report", "box-a", "report-b", strings.Replace(token, "report-a", "report-b", 1), now, ErrTokenSig},
		{"tampered expiry", "box-a", "report-a", strings.Replace(token, "1800003600", "1800007200", 1), now, ErrTokenSig},
		{"expired", "box-a", "report-a", token, now.Add(time.Hour), ErrTokenExpired},
		{"review purpose", "box-a", "report-a", s.MintReviewAccessToken("box-a", "report-a", now.Add(time.Hour)), now, ErrTokenFormat},
		{"forged review prefix", "box-a", "report-a", strings.Replace(s.MintReviewAccessToken("box-a", "report-a", now.Add(time.Hour)), "rv1.", "rr1.", 1), now, ErrTokenSig},
		{"view purpose", "box-a", "report-a", s.MintViewToken("box-a", now.Add(time.Hour)), now, ErrTokenFormat},
		{"takeover purpose", "box-a", "report-a", s.MintTakeoverToken("box-a", now.Add(time.Hour), "report-a"), now, ErrTokenFormat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.VerifyReportReceiptToken(tc.box, tc.report, tc.token, tc.now); !errors.Is(err, tc.want) {
				t.Fatalf("receipt verification error: %v; want %v", err, tc.want)
			}
		})
	}
	if _, err := s.VerifyReviewAccessToken("box-a", token, now); err == nil {
		t.Fatal("receipt became review capability")
	}
	if err := s.VerifyViewToken("box-a", token, now); err == nil {
		t.Fatal("receipt became view capability")
	}
	if _, err := s.VerifyTakeoverToken("box-a", token, now); err == nil {
		t.Fatal("receipt became takeover capability")
	}
	if _, _, err := s.VerifyTranscriptionToken(token, now); err == nil {
		t.Fatal("receipt became transcription capability")
	}
}

func receiptURL(b *Box, reportID string) string {
	return "/v1/boxes/" + b.ID + "/reports/" + reportID + "/receipt"
}

func submittedReceiptToken(t *testing.T, h *harness, key string, b *Box, report HumanReport) string {
	t.Helper()
	response := postReport(t, h, key, b.ID, report, nil)
	var sent struct {
		OK           bool   `json:"ok"`
		ReportID     string `json:"reportId"`
		ReceiptToken string `json:"receiptToken"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &sent) != nil || !sent.OK || sent.ReportID != report.ID || !strings.HasPrefix(sent.ReceiptToken, "rr1.") {
		t.Fatalf("submission receipt: %d %s", response.Code, response.Body.String())
	}
	return sent.ReceiptToken
}

func readReceipt(t *testing.T, h *harness, b *Box, reportID, token string) ReportReceipt {
	t.Helper()
	code, body := h.call(h.rest, http.MethodGet, receiptURL(b, reportID), token, nil, nil)
	var receipt ReportReceipt
	if code != http.StatusOK || json.Unmarshal([]byte(body), &receipt) != nil || receipt.ReportID != reportID || receipt.ReportedAt.IsZero() {
		t.Fatalf("read receipt: %d %s", code, body)
	}
	// A receipt never discloses the report, media, lease token or other messages.
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(body), &fields) != nil {
		t.Fatalf("unexpected receipt fields: %s", body)
	}
	for name := range fields {
		switch name {
		case "reportId", "reportedAt", "deliveredAt", "dispatchState", "host", "hostInactive":
		default:
			t.Fatalf("unexpected receipt field %q: %s", name, body)
		}
	}
	for _, name := range []string{"reportId", "reportedAt", "deliveredAt", "dispatchState"} {
		if _, ok := fields[name]; !ok {
			t.Fatalf("receipt is missing %q: %s", name, body)
		}
	}
	return receipt
}

// Real Postgres transactions and REST handlers; existing boxd preparation
// fixtures are not a native-model or App-submit E2E claim.
func TestReportReceiptGuestSurvivesSubmissionAndReadsExactAcknowledgementAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "receipt-native-owner", PlanPro, 9451)
	_, foreignKey := seedTenant(t, h.pool, "receipt-other-owner", PlanPro, 9452)
	const agent = "receipt-native-agent"
	b, review := feedbackRound(t, h, tenant, agent)
	ctx := WithAgentID(context.Background(), agent)
	bind := feedbackBind("receipt-original-session", b, review)
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, bind); err != nil {
		t.Fatal(err)
	}
	guest := h.svc.ReviewAccessToken(b, review)
	report := HumanReport{ID: "submitted-guest-receipt", ReviewID: review.ID, Text: "ETF 配息日需要 YYYY/MM/DD"}
	token := submittedReceiptToken(t, h, guest, b, report)
	// One link may have been given to several people: submitting feedback does not revoke it, so others can still open it until the AI hands over the next version
	if status, _ := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID, guest, nil, nil); status != http.StatusOK {
		t.Fatal("one submission closed the link for others holding it")
	}
	queued := readReceipt(t, h, b, report.ID, token)
	if queued.DispatchState != "queued" || queued.DeliveredAt != nil {
		t.Fatalf("submission falsely acknowledged AI read: %+v", queued)
	}
	_ = readReceipt(t, h, b, report.ID, key) // Normal owner history remains available.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/boxes"}, {http.MethodGet, "/v1/boxes/" + b.ID},
		{http.MethodGet, "/v1/boxes/" + b.ID + "/messages"},
		{http.MethodPost, "/v1/boxes/" + b.ID + "/exec"},
		{http.MethodPost, "/v1/boxes/" + b.ID + "/review/done"},
		{http.MethodPost, "/v1/boxes/" + b.ID + "/reports"},
		{http.MethodPost, "/v1/boxes/" + b.ID + "/view-token"},
		{http.MethodPost, "/v1/transcription/token"},
		{http.MethodPost, "/v1/feedback-consumers/receipt-original-session/claim"},
		{http.MethodGet, "/v1/secrets"},
	} {
		if code, _ := h.call(h.rest, tc.method, tc.path, token, []byte(`{}`), nil); code != http.StatusForbidden {
			t.Fatalf("receipt escaped read-only scope %s %s: %d", tc.method, tc.path, code)
		}
	}
	other := h.readyBox(tenant, nil, nil)
	for _, path := range []string{receiptURL(b, "another-report"), receiptURL(other, report.ID)} {
		if code, _ := h.call(h.rest, http.MethodGet, path, token, nil, nil); code != http.StatusUnauthorized {
			t.Fatalf("receipt reached another report or box: %d", code)
		}
	}
	if code, _ := h.call(h.rest, http.MethodGet, receiptURL(b, report.ID), foreignKey, nil, nil); code != http.StatusNotFound {
		t.Fatalf("foreign owner receipt: %d", code)
	}
	events := requireFeedbackClaim(t, h, key, agent, bind.ConsumerID)
	if len(events) != 1 || events[0].ReportID != report.ID {
		t.Fatalf("reading queued receipt consumed report: %+v", events)
	}
	leased := readReceipt(t, h, b, report.ID, token)
	if leased.DispatchState != "leased" || leased.DeliveredAt != nil {
		t.Fatalf("lease falsely acknowledged AI read: %+v", leased)
	}
	if err := h.svc.AckFeedback(ctx, tenant.TenantID, bind.ConsumerID, ackOf(events[0], "host_accepted")); err != nil {
		t.Fatal(err)
	}
	accepted := readReceipt(t, h, b, report.ID, token)
	if accepted.DispatchState != "host_accepted" || accepted.DeliveredAt == nil {
		t.Fatalf("missing host acceptance receipt: %+v", accepted)
	}
	if err := h.svc.AckFeedback(ctx, tenant.TenantID, bind.ConsumerID, ackOf(events[0], "read")); err != nil {
		t.Fatal(err)
	}
	read := readReceipt(t, h, b, report.ID, token)
	if read.DispatchState != "read" || read.DeliveredAt == nil || !read.DeliveredAt.Equal(*accepted.DeliveredAt) {
		t.Fatalf("original host read ACK receipt: %+v", read)
	}
	if remaining := requireFeedbackClaim(t, h, key, agent, bind.ConsumerID); len(remaining) != 0 {
		t.Fatal("receipt polling repeated dispatch")
	}
}

// The local relay reports that the original conversation is not running while a
// leased report waits for it (Claude Desktop stopped the idle session). The receipt
// shows it without acknowledging delivery; host acceptance clears it.
func TestReportReceiptShowsInactiveHostUntilAcceptedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "receipt-host-inactive", PlanPro, 9454)
	const agent = "receipt-host-agent"
	b, review := feedbackRound(t, h, tenant, agent)
	ctx := WithAgentID(context.Background(), agent)
	bind := FeedbackConsumerBind{ConsumerID: "claude-session", BoxID: b.ID, ReviewID: review.ID, Host: "claude-code", Capability: "claude-code/async-rewake"}
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, bind); err != nil {
		t.Fatal(err)
	}
	guest := h.svc.ReviewAccessToken(b, review)
	report := HumanReport{ID: "host-inactive-report", ReviewID: review.ID, Text: "按鈕太小"}
	token := submittedReceiptToken(t, h, guest, b, report)
	if queued := readReceipt(t, h, b, report.ID, token); queued.Host != "" || queued.HostInactive {
		t.Fatalf("queued receipt names a host: %+v", queued)
	}
	ack := func(agent string, event FeedbackEvent, state string) int {
		code, _ := postFeedbackJSON(t, h, key, agent, "/v1/feedback-consumers/"+bind.ConsumerID+"/ack", ackOf(event, state))
		return code
	}
	events := requireFeedbackClaim(t, h, key, agent, bind.ConsumerID)
	if len(events) != 1 || events[0].ReportID != report.ID {
		t.Fatalf("claim: %+v", events)
	}
	if code := ack(agent, events[0], "host_inactive"); code != http.StatusOK {
		t.Fatalf("host_inactive: %d", code)
	}
	inactive := readReceipt(t, h, b, report.ID, token)
	if inactive.DispatchState != "leased" || inactive.Host != "claude-code" || !inactive.HostInactive || inactive.DeliveredAt != nil {
		t.Fatalf("inactive host was not shown, or was taken as delivery: %+v", inactive)
	}
	if code := ack("another-agent", events[0], "host_active"); code != http.StatusForbidden {
		t.Fatalf("another agent changed host status: %d", code)
	}
	if code := ack(agent, events[0], "host_active"); code != http.StatusOK {
		t.Fatalf("host_active: %d", code)
	}
	if active := readReceipt(t, h, b, report.ID, token); active.HostInactive || active.DispatchState != "leased" || active.Host != "claude-code" {
		t.Fatalf("host_active did not withdraw inactive: %+v", active)
	}
	if code := ack(agent, events[0], "host_inactive"); code != http.StatusOK {
		t.Fatalf("host_inactive again: %d", code)
	}
	expireFeedbackLease(t, h, events[0])
	if code := ack(agent, events[0], "host_active"); code != http.StatusConflict {
		t.Fatalf("stale lease changed host status: %d", code)
	}
	// The renewed lease keeps it: the person has not resumed the conversation yet.
	retry := requireFeedbackClaim(t, h, key, agent, bind.ConsumerID)
	if len(retry) != 1 || retry[0].EventID != events[0].EventID {
		t.Fatalf("lease renewal: %+v", retry)
	}
	if renewed := readReceipt(t, h, b, report.ID, token); !renewed.HostInactive {
		t.Fatalf("renewed lease lost the inactive host: %+v", renewed)
	}
	// The person resumed it: its waiter took the follow-up and the relay acknowledged that.
	if err := h.svc.AckFeedback(ctx, tenant.TenantID, bind.ConsumerID, ackOf(retry[0], "host_accepted")); err != nil {
		t.Fatal(err)
	}
	accepted := readReceipt(t, h, b, report.ID, token)
	if accepted.DispatchState != "host_accepted" || accepted.HostInactive || accepted.DeliveredAt == nil {
		t.Fatalf("acceptance kept the inactive host: %+v", accepted)
	}
	var inactiveAt *time.Time
	if err := h.pool.QueryRow(`SELECT host_inactive_at FROM feedback_dispatches WHERE event_id=$1`, retry[0].EventID).Scan(&inactiveAt); err != nil || inactiveAt != nil {
		t.Fatalf("acceptance did not clear host_inactive_at: %v %v", inactiveAt, err)
	}
	if code := ack(agent, retry[0], "host_inactive"); code != http.StatusConflict {
		t.Fatalf("an accepted report was marked inactive: %d", code)
	}
	if code := ack(agent, retry[0], "paused"); code != http.StatusBadRequest {
		t.Fatalf("unknown state: %d", code)
	}
}

func TestReportReceiptExpiryAndIdempotencyAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, ownerKey := seedTenant(t, h.pool, "receipt-idempotent-owner", PlanPro, 9453)
	b, review := feedbackRound(t, h, tenant, "receipt-expiry-agent")
	guest := h.svc.ReviewAccessToken(b, review)
	report := HumanReport{ID: "receipt-expiry", ReviewID: review.ID, Text: "配息日欄位"}
	token := submittedReceiptToken(t, h, guest, b, report)
	receipt := readReceipt(t, h, b, report.ID, token)
	if _, err := h.pool.Exec(`UPDATE boxes SET status='terminated' WHERE id=$1`, b.ID); err != nil {
		t.Fatal(err)
	}
	_ = readReceipt(t, h, b, report.ID, token) // Box/review closure does not restore general access or revoke a submitted receipt.
	claims, err := h.signer.VerifyReportReceiptToken(b.ID, report.ID, token, h.svc.now())
	if err != nil || claims.Exp.Sub(receipt.ReportedAt) > ReportReceiptTTL || claims.Exp.Sub(receipt.ReportedAt) < ReportReceiptTTL-time.Second {
		t.Fatalf("receipt expiry must stay anchored to original submission: %+v %v", claims, err)
	}
	overlong := h.signer.MintReportReceiptToken(b.ID, report.ID, receipt.ReportedAt.Add(ReportReceiptTTL+time.Hour))
	if code, _ := h.call(h.rest, http.MethodGet, receiptURL(b, report.ID), overlong, nil, nil); code != http.StatusUnauthorized {
		t.Fatal("even a signed overlong capability exceeded report lifetime")
	}
	h.svc.now = func() time.Time { return claims.Exp.Add(-time.Second) }
	_ = readReceipt(t, h, b, report.ID, token)
	h.svc.now = func() time.Time { return claims.Exp }
	if code, _ := h.call(h.rest, http.MethodGet, receiptURL(b, report.ID), token, nil, nil); code != http.StatusUnauthorized {
		t.Fatal("expired receipt still authorizes")
	}
	// Owner retry returns the same receipt; response loss cannot refresh expiry.
	h.svc.now = time.Now
	retried := submittedReceiptToken(t, h, ownerKey, b, report)
	if retried != token {
		t.Fatal("idempotent submission renewed or changed the receipt capability")
	}
}

func TestReportReceiptCannotBeMintedFromAnotherGuestReviewAgainstPostgres(t *testing.T) {
	h, b, review, guest := reviewAccessFixture(t)
	// An owner submitted an earlier report with a different review ID.
	other := HumanReport{ID: "other-round-receipt", Text: "另一轮的需求"}
	if _, err := h.pool.Exec(`INSERT INTO box_messages(tenant_id,box_id,sender,text,report,report_id)
		VALUES($1,$2,'human','prior owner report',$3,$4)`, b.TenantID, b.ID, `{"id":"other-round-receipt","reviewId":"another-review"}`, other.ID); err != nil {
		t.Fatal(err)
	}
	other.ReviewID = review.ID
	response := postReport(t, h, guest, b.ID, other, nil)
	if response.Code != http.StatusForbidden || strings.Contains(response.Body.String(), "receiptToken") {
		t.Fatalf("guest guessed another round's report ID and obtained receipt: %d %s", response.Code, response.Body.String())
	}
}
