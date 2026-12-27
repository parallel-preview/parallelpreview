package boxes

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFeedbackCardToken(t *testing.T) {
	s := mustSigner()
	now := time.Now()
	claims := FeedbackCardClaims{TenantID: "t1", BoxID: "b1", ReviewID: "r1", Exp: now.Add(time.Hour).Unix()}
	token := s.MintFeedbackCardToken(claims)
	if got, err := s.VerifyFeedbackCardToken(token, now); err != nil || got != claims {
		t.Fatalf("rejects a token it issued itself: %+v %v", got, err)
	}
	if _, err := s.VerifyFeedbackCardToken(token+"x", now); err == nil {
		t.Fatal("a token with a tampered signature must fail")
	}
	if _, err := s.VerifyFeedbackCardToken(token, now.Add(2*time.Hour)); err == nil {
		t.Fatal("an expired token must fail")
	}
	if _, err := s.VerifyFeedbackCardToken("rr1.a.b", now); err == nil {
		t.Fatal("a token of another kind must fail")
	}
}

// When a report should be posted back to the conversation: post it if nobody has; wait if another card is posting or it was posted and the AI has not read it yet; after two automatic posts fail, leave it for the person to press.
func TestFeedbackCardAction(t *testing.T) {
	now := time.Now()
	at := func(d time.Duration) sql.NullTime { return sql.NullTime{Time: now.Add(d), Valid: true} }
	claimed := func(instance string, attempts int64) feedbackCardRow {
		return feedbackCardRow{instance: sql.NullString{String: instance, Valid: true}, attempts: sql.NullInt64{Int64: attempts, Valid: true}, leaseUntil: at(-time.Hour)}
	}
	with := func(r feedbackCardRow, f func(*feedbackCardRow)) feedbackCardRow { f(&r); return r }
	for name, tc := range map[string]struct {
		row  feedbackCardRow
		want string
	}{
		"nobody posted":                          {feedbackCardRow{}, FeedbackCardSend},
		"AI read it":                             {feedbackCardRow{deliveredAt: at(-time.Minute)}, FeedbackCardNone},
		"a hook owns it":                         {feedbackCardRow{dispatched: true}, FeedbackCardNone},
		"another card is posting":                {with(claimed("other", 1), func(r *feedbackCardRow) { r.leaseUntil = at(time.Minute) }), FeedbackCardWait},
		"another card claimed without reporting": {claimed("other", 1), FeedbackCardSend},
		"posted, waiting for AI":                 {with(claimed("me", 1), func(r *feedbackCardRow) { r.sentAt = at(-time.Minute) }), FeedbackCardWait},
		"posted long ago, unread, post again":    {with(claimed("me", 1), func(r *feedbackCardRow) { r.sentAt = at(-4 * time.Minute) }), FeedbackCardSend},
		"posted twice, unread, wait for a press": {with(claimed("me", 2), func(r *feedbackCardRow) { r.sentAt = at(-4 * time.Minute) }), FeedbackCardManual},
		"host refused, retry later":              {with(claimed("me", 1), func(r *feedbackCardRow) { r.failedAt = at(-5 * time.Second) }), FeedbackCardWait},
		"host refused a while ago, retry":        {with(claimed("me", 1), func(r *feedbackCardRow) { r.failedAt = at(-time.Minute) }), FeedbackCardSend},
		"host refused twice, wait for a press":   {with(claimed("me", 2), func(r *feedbackCardRow) { r.failedAt = at(-5 * time.Second) }), FeedbackCardManual},
	} {
		if got := feedbackCardAction(tc.row, "me", now); got != tc.want {
			t.Errorf("%s: want %s, got %s", name, tc.want, got)
		}
	}
}

func TestCleanFeedbackClient(t *testing.T) {
	for in, want := range map[string]string{"ChatGPT": "chatgpt", "openai-mcp": "chatgpt", "Claude": "claude", "Toffu - ParallelPreview": "toffu-parallelpreview", "": ""} {
		if got := CleanFeedbackClient(in); got != want {
			t.Errorf("%q: want %q, got %q", in, want, got)
		}
	}
}

// The sentence posted back to the conversation is the person stating a fact with the report id, not instructing the AI which tool to use (ChatGPT ignores instructions posted by widgets).
func TestFeedbackCardPromptNamesTheReport(t *testing.T) {
	if got := feedbackCardPrompt("zh-TW", FeedbackCardClaims{BoxID: "box1", ReviewID: "r1"}, []string{"passed-r1"}, true); got != "我按了「驗完了」，這一版就這樣通過（箱子 box1，回報 passed-r1）。" {
		t.Fatalf("the done-reviewing sentence says it passed, not that feedback was sent: %s", got)
	}
	waiting := func(passed bool) feedbackCardRow { return feedbackCardRow{passed: passed} }
	delivered := feedbackCardRow{deliveredAt: sql.NullTime{Valid: true}}
	if !feedbackCardPassed([]feedbackCardRow{waiting(true), delivered}) || feedbackCardPassed([]feedbackCardRow{waiting(true), waiting(false)}) || feedbackCardPassed([]feedbackCardRow{delivered}) {
		t.Fatal("say passed only when every waiting report is a pass")
	}
	review := feedbackCardPrompt("zh-TW", FeedbackCardClaims{BoxID: "box1", ReviewID: "r1"}, []string{"rep1", "rep2"}, false)
	if !strings.Contains(review, "交給 AI 改") || !strings.Contains(review, "box1") || !strings.Contains(review, "rep1, rep2") {
		t.Fatalf("handoff sentence: %s", review)
	}
	design := feedbackCardPrompt("en-US", FeedbackCardClaims{DesignID: "dsg_1", ReviewID: "dsn_1"}, []string{"rep3"}, false)
	if !strings.Contains(design, "report rep3") || strings.Contains(design, "dsg_1") {
		t.Fatalf("the design sentence carries no design id: %s", design)
	}
	if !strings.Contains(feedbackCardPrompt("fr-FR", FeedbackCardClaims{BoxID: "b"}, []string{"r"}, false), "Ask AI to fix") {
		t.Fatal("unsupported languages fall back to English")
	}
	for language := range feedbackCardPrompts {
		for _, text := range []string{feedbackCardPrompt(language, FeedbackCardClaims{BoxID: "b"}, []string{"r"}, false), feedbackCardPrompt(language, FeedbackCardClaims{DesignID: "d"}, []string{"r"}, false),
			feedbackCardPrompt(language, FeedbackCardClaims{BoxID: "b"}, []string{"r"}, true)} {
			if strings.Contains(text, "sandbox_") || strings.Contains(text, "%!") {
				t.Fatalf("%s names no tool and carries the report id: %s", language, text)
			}
		}
		if feedbackCardPrompts[language].passed == "" {
			t.Fatalf("%s has no done-reviewing sentence", language)
		}
	}
}

type cardHarness struct {
	h      *harness
	key    string
	box    *Box
	review *Review
	token  string
}

func newCardHarness(t *testing.T, tenantName string, gh int64) *cardHarness {
	t.Helper()
	h := newHarness(t)
	ctx := WithAgentID(context.Background(), "card-holder")
	tenant, key := seedTenant(t, h.pool, tenantName, PlanPro, gh)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
	if err != nil {
		t.Fatal(err)
	}
	r := &Review{ID: "round-1", BoxID: b.ID, TenantID: b.TenantID, What: "試登入", AgentID: "card-holder"}
	if _, err := h.store.InsertReview(ctx, r); err != nil {
		t.Fatal(err)
	}
	token, err := h.svc.IssueFeedbackCard(ctx, FeedbackCardInput{TenantID: b.TenantID, BoxID: b.ID, ReviewID: r.ID, Client: "chatgpt"})
	if err != nil {
		t.Fatal(err)
	}
	return &cardHarness{h: h, key: key, box: b, review: r, token: token}
}

func (c *cardHarness) claims(t *testing.T) FeedbackCardClaims {
	t.Helper()
	claims, err := c.h.signer.VerifyFeedbackCardToken(c.token, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return claims
}

func (c *cardHarness) state(t *testing.T, instance string) FeedbackCardState {
	t.Helper()
	code, body := c.h.call(c.h.rest, http.MethodGet, "/v1/feedback-card?t="+url.QueryEscape(c.token)+"&instance="+instance, "", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("card status check: %d %s", code, body)
	}
	var st FeedbackCardState
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// post calls the endpoint the way the card really does: text/plain, no Authorization.
func (c *cardHarness) post(t *testing.T, path string, body map[string]any) (int, string) {
	t.Helper()
	body["t"] = c.token
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/v1/feedback-card/"+path, strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Origin", "https://parallelsandbox-com.oaiusercontent.com")
	w := httptest.NewRecorder()
	c.h.rest.ServeHTTP(w, req)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("the card runs on the host's sandbox domain, so any origin is allowed: %q", got)
	}
	return w.Code, w.Body.String()
}

func (c *cardHarness) claim(t *testing.T, instance string, manual bool) FeedbackCardClaim {
	t.Helper()
	code, body := c.post(t, "claim", map[string]any{"instance": instance, "lang": "zh-TW", "manual": manual})
	if code != http.StatusOK {
		t.Fatalf("claim to post back: %d %s", code, body)
	}
	var claim FeedbackCardClaim
	if err := json.Unmarshal([]byte(body), &claim); err != nil {
		t.Fatal(err)
	}
	return claim
}

func (c *cardHarness) report(t *testing.T, id string) {
	t.Helper()
	if w := postReport(t, c.h, c.key, c.box.ID, HumanReport{ID: id, ReviewID: c.review.ID, Text: "按鈕太小"}, nil); w.Code != http.StatusOK {
		t.Fatalf("send report: %d %s", w.Code, w.Body.String())
	}
}

const (
	cardA = "instance-aaaa"
	cardB = "instance-bbbb"
)

// A full round: waiting for the person → report arrives → only one card wins the claim → posted back to the conversation → AI reads it → the person adds another report, posted again → AI hands over a new version and the card ends.
func TestFeedbackCardRoundAgainstPostgres(t *testing.T) {
	c := newCardHarness(t, "card-round", 9101)
	ctx := WithAgentID(context.Background(), "card-holder")
	if st := c.state(t, cardA); st.Phase != FeedbackCardWaiting || st.Action != FeedbackCardNone || st.PollSec == 0 {
		t.Fatalf("no feedback yet: %+v", st)
	}
	var seen sql.NullTime
	if err := c.h.pool.QueryRow(`SELECT first_seen_at FROM feedback_cards WHERE review_id = $1`, c.review.ID).Scan(&seen); err != nil || !seen.Valid {
		t.Fatalf("a card that checked in is recorded as open: %v %v", seen, err)
	}
	if claim := c.claim(t, cardA, false); claim.Granted {
		t.Fatalf("no claim without a report: %+v", claim)
	}

	c.report(t, "rep-1")
	st := c.state(t, cardA)
	if st.Phase != FeedbackCardPending || st.Action != FeedbackCardSend || len(st.Reports) != 1 || st.Reports[0] != "rep-1" {
		t.Fatalf("report received: %+v", st)
	}
	claim := c.claim(t, cardA, false)
	if !claim.Granted || !strings.Contains(claim.Prompt, "rep-1") || !strings.Contains(claim.Prompt, c.box.ID) || !strings.Contains(claim.Prompt, "交給 AI 改") {
		t.Fatalf("the first card wins the claim with the text to post: %+v", claim)
	}
	if other := c.claim(t, cardB, false); other.Granted || other.Action != FeedbackCardWait {
		t.Fatalf("only one card posts at a time: %+v", other)
	}
	if st := c.state(t, cardB); st.Action != FeedbackCardWait {
		t.Fatalf("other cards wait: %+v", st)
	}
	if code, body := c.post(t, "sent", map[string]any{"instance": cardB, "reports": []string{"rep-1"}, "ok": true}); code != http.StatusConflict {
		t.Fatalf("a card without the claim cannot report: %d %s", code, body)
	}
	if code, body := c.post(t, "sent", map[string]any{"instance": cardA, "reports": []string{"rep-1"}, "ok": true}); code != http.StatusOK {
		t.Fatalf("report posted: %d %s", code, body)
	}
	st = c.state(t, cardA)
	if st.Phase != FeedbackCardSent || st.Action != FeedbackCardWait {
		t.Fatalf("after posting, wait for the AI to read: %+v", st)
	}
	if again := c.claim(t, cardA, false); again.Granted {
		t.Fatalf("not posted again once posted: %+v", again)
	}
	receipt := c.receipt(t, "rep-1")
	if receipt.Conversation == nil || receipt.Conversation.Client != "chatgpt" || !receipt.Conversation.CardOpen || receipt.Conversation.SentAt == nil {
		t.Fatalf("the handoff page knows the feedback was posted back: %+v", receipt.Conversation)
	}

	if err := c.h.svc.DeliverReport(ctx, c.box, "rep-1", func(msgs []BoxMessage) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if st := c.state(t, cardA); st.Phase != FeedbackCardDelivered || st.Action != FeedbackCardNone {
		t.Fatalf("AI read it: %+v", st)
	}

	c.report(t, "rep-2")
	st = c.state(t, cardB)
	if st.Phase != FeedbackCardPending || st.Action != FeedbackCardSend || len(st.Reports) != 1 || st.Reports[0] != "rep-2" {
		t.Fatalf("the person adds another report midway: %+v", st)
	}

	next := &Review{ID: "round-2", BoxID: c.box.ID, TenantID: c.box.TenantID, What: "下一版", AgentID: "card-holder"}
	if _, err := c.h.store.InsertReview(ctx, next); err != nil {
		t.Fatal(err)
	}
	if err := c.h.svc.DeliverReport(ctx, c.box, "rep-2", func(msgs []BoxMessage) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if st := c.state(t, cardA); st.Phase != FeedbackCardClosed || st.Reason != ReviewSuperseded || st.PollSec != 0 {
		t.Fatalf("the AI handed over a new version, the old card ends: %+v", st)
	}
}

func (c *cardHarness) receipt(t *testing.T, reportID string) ReportReceipt {
	t.Helper()
	code, body := c.h.call(c.h.rest, http.MethodGet, "/v1/boxes/"+c.box.ID+"/reports/"+reportID+"/receipt", c.key, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("receipt: %d %s", code, body)
	}
	var receipt ReportReceipt
	if err := json.Unmarshal([]byte(body), &receipt); err != nil {
		t.Fatal(err)
	}
	return receipt
}

// Host refusal: recorded, and a person's press still gets through; presses by a person are not limited by the automatic attempt count.
func TestFeedbackCardHostRefusedAgainstPostgres(t *testing.T) {
	c := newCardHarness(t, "card-refused", 9102)
	c.report(t, "rep-1")
	if claim := c.claim(t, cardA, false); !claim.Granted {
		t.Fatalf("claim: %+v", claim)
	}
	if code, body := c.post(t, "sent", map[string]any{"instance": cardA, "reports": []string{"rep-1"}, "ok": false, "error": "denied"}); code != http.StatusOK {
		t.Fatalf("report failure: %d %s", code, body)
	}
	if st := c.state(t, cardA); st.Phase != FeedbackCardPending || st.Action != FeedbackCardWait {
		t.Fatalf("just refused, wait a moment: %+v", st)
	}
	if _, err := c.h.pool.Exec(`UPDATE feedback_card_sends SET failed_at = now() - interval '1 minute', attempts = 2`); err != nil {
		t.Fatal(err)
	}
	if st := c.state(t, cardA); st.Action != FeedbackCardManual {
		t.Fatalf("after two automatic tries, wait for a press: %+v", st)
	}
	if claim := c.claim(t, cardA, false); claim.Granted {
		t.Fatalf("not granted unless a person pressed: %+v", claim)
	}
	if claim := c.claim(t, cardA, true); !claim.Granted || claim.Prompt == "" {
		t.Fatalf("granted when a person pressed: %+v", claim)
	}
}

// Several cards claim at once: only one wins.
func TestFeedbackCardClaimIsExclusiveAgainstPostgres(t *testing.T) {
	c := newCardHarness(t, "card-race", 9103)
	c.report(t, "rep-1")
	claims := c.claims(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	granted := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			claim, err := c.h.svc.ClaimFeedbackCard(context.Background(), claims, "instance-race-"+string(rune('a'+i)), "en", false)
			if err != nil {
				t.Error(err)
				return
			}
			if claim.Granted {
				mu.Lock()
				granted++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if granted != 1 {
		t.Fatalf("%d cards won the claim", granted)
	}
}

// A card's permission covers only this round: a bad token gets nothing, and other routes are not usable with it.
func TestFeedbackCardAccessAgainstPostgres(t *testing.T) {
	c := newCardHarness(t, "card-access", 9104)
	code, _ := c.h.call(c.h.rest, http.MethodGet, "/v1/feedback-card?t=nope&instance="+cardA, "", nil, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", code)
	}
	code, _ = c.h.call(c.h.rest, http.MethodGet, "/v1/feedback-card?t="+url.QueryEscape(c.token)+"&instance=x", "", nil, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("bad instance: %d", code)
	}
	code, _ = c.h.call(c.h.rest, http.MethodGet, "/v1/boxes/"+c.box.ID, c.token, nil, nil)
	if code == http.StatusOK {
		t.Fatal("a card token cannot read the box")
	}
}

type nudgeMail struct {
	mu   sync.Mutex
	sent []string
}

func (m *nudgeMail) SendHTMLWithHeaders(_ context.Context, to, subject, html string, _ map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, to+"|"+subject+"|"+html)
	return nil
}

// Whether mail can be sent to an account without a phone: when it cannot, the reason is known (nudge skipped in the log).
func TestNudgeMailSkip(t *testing.T) {
	cases := []struct {
		mailer, off bool
		email, want string
	}{
		{true, false, "owner@example.com", ""},
		{false, false, "owner@example.com", "no-mailer"},
		{true, true, "owner@example.com", "email-off"},
		{true, false, "", "no-email"},
		{true, false, "abc@PrivateRelay.AppleID.com", "apple-relay"},
	}
	for _, c := range cases {
		if got := nudgeMailSkip(c.mailer, c.off, c.email); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
}

// Reports that are too old get no reminder: a reminder is useful right after the person sends, and enabling the rule does not send reminders for earlier reports.
func TestFeedbackNudgeSkipsOldReportsAgainstPostgres(t *testing.T) {
	c := newCardHarness(t, "card-nudge-old", 9112)
	if _, err := c.h.pool.Exec(`UPDATE tenants SET email = 'owner@example.com' WHERE id = $1`, c.box.TenantID); err != nil {
		t.Fatal(err)
	}
	mail := &nudgeMail{}
	nudger := NewFeedbackNudger(c.h.svc, mail, nil, 10*time.Minute, "https://api.example.test")
	c.report(t, "rep-old")
	if _, err := c.h.pool.Exec(`UPDATE box_messages SET at = now() - interval '3 hours' WHERE report_id = 'rep-old'`); err != nil {
		t.Fatal(err)
	}
	if n := nudger.Sweep(context.Background()); n != 0 || len(mail.sent) != 0 {
		t.Fatalf("old reports get no reminder: %d %v", n, mail.sent)
	}
}

// Feedback that waits too long without reaching the AI: email without a phone, push with one; one reminder per report, none once it reaches the AI.
func TestFeedbackNudgeAgainstPostgres(t *testing.T) {
	c := newCardHarness(t, "card-nudge", 9105)
	if _, err := c.h.pool.Exec(`UPDATE tenants SET email = 'owner@example.com', language = 'zh-Hant' WHERE id = $1`, c.box.TenantID); err != nil {
		t.Fatal(err)
	}
	mail := &nudgeMail{}
	nudger := NewFeedbackNudger(c.h.svc, mail, nil, 10*time.Minute, "https://api.example.test")
	ctx := context.Background()
	c.report(t, "rep-1")
	if n := nudger.Sweep(ctx); n != 0 {
		t.Fatalf("not waited long enough: %d", n)
	}
	if _, err := c.h.pool.Exec(`UPDATE box_messages SET at = now() - interval '11 minutes' WHERE report_id = 'rep-1'`); err != nil {
		t.Fatal(err)
	}
	if n := nudger.Sweep(ctx); n != 1 || len(mail.sent) != 1 {
		t.Fatalf("one mail expected: %d %v", n, mail.sent)
	}
	for _, want := range []string{"owner@example.com", "還沒送到 AI", "ChatGPT", "https://chatgpt.com/", "/review-email/off?t="} {
		if !strings.Contains(mail.sent[0], want) {
			t.Fatalf("mail is missing %q: %s", want, mail.sent[0])
		}
	}
	if n := nudger.Sweep(ctx); n != 0 || len(mail.sent) != 1 {
		t.Fatalf("one reminder per report: %d", n)
	}

	// Within an hour the same account gets no further reminder; after an hour, other reports are reminded as usual, but not ones that already reached the AI
	c.report(t, "rep-2")
	if _, err := c.h.pool.Exec(`UPDATE box_messages SET at = now() - interval '11 minutes' WHERE report_id = 'rep-2'`); err != nil {
		t.Fatal(err)
	}
	if n := nudger.Sweep(ctx); n != 0 {
		t.Fatalf("no repeat reminder within an hour: %d", n)
	}
	if _, err := c.h.pool.Exec(`UPDATE box_messages SET nudged_at = now() - interval '2 hours' WHERE report_id = 'rep-1'`); err != nil {
		t.Fatal(err)
	}
	holder := WithAgentID(ctx, "card-holder")
	if err := c.h.svc.DeliverReport(holder, c.box, "rep-2", func(msgs []BoxMessage) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if n := nudger.Sweep(ctx); n != 0 {
		t.Fatalf("no reminder once delivered to the AI: %d", n)
	}

	// With a phone, push instead of mail
	c.report(t, "rep-3")
	if _, err := c.h.pool.Exec(`UPDATE box_messages SET at = now() - interval '11 minutes' WHERE report_id = 'rep-3'`); err != nil {
		t.Fatal(err)
	}
	pushed := 0
	withPush := NewFeedbackNudger(c.h.svc, mail, func(_ context.Context, n FeedbackNudge) int {
		pushed++
		if n.ReportID != "rep-3" || n.Client != "chatgpt" {
			t.Errorf("the push carries this report: %+v", n)
		}
		return 1
	}, 10*time.Minute, "https://api.example.test")
	if n := withPush.Sweep(ctx); n != 1 || pushed != 1 || len(mail.sent) != 1 {
		t.Fatalf("with a phone, push only: %d %d %d", n, pushed, len(mail.sent))
	}

	// Codex and unrecognized clients get no reminder: there is nothing to say that does not ask the person to act
	for i, client := range []string{"codex", "toffu"} {
		if _, err := c.h.pool.Exec(`UPDATE box_messages SET nudged_at = now() - interval '2 hours' WHERE nudged_at IS NOT NULL`); err != nil {
			t.Fatal(err)
		}
		if _, err := c.h.pool.Exec(`UPDATE feedback_cards SET client = $1 WHERE tenant_id = $2`, client, c.box.TenantID); err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprintf("rep-skip-%d", i)
		c.report(t, id)
		if _, err := c.h.pool.Exec(`UPDATE box_messages SET at = now() - interval '11 minutes' WHERE report_id = $1`, id); err != nil {
			t.Fatal(err)
		}
		if n := withPush.Sweep(ctx); n != 0 || pushed != 1 || len(mail.sent) != 1 {
			t.Fatalf("%s gets no reminder: %d %d %d", client, n, pushed, len(mail.sent))
		}
	}
}

func TestFeedbackNudgeEmailLanguages(t *testing.T) {
	for language, want := range map[string]string{"en": "hasn't reached", "zh-Hant": "還沒送到", "ja": "届いていません", "": "hasn't reached"} {
		subject, body := FeedbackNudgeEmail(language, "chatgpt", "訂單頁 <改版>", "https://api.example.test/off", 10)
		if !strings.Contains(subject, want) || !strings.Contains(body, "訂單頁 &lt;改版&gt;") || !strings.Contains(body, "https://chatgpt.com/") {
			t.Fatalf("%s: %s\n%s", language, subject, body)
		}
	}
	// Says only that the feedback is saved and goes in automatically while that conversation is open, with a button to open that AI; never asks the person to go back and tell the AI
	_, zh := FeedbackNudgeEmail("zh-Hant", "claude", "訂單頁", "https://api.example.test/off", 10)
	for _, want := range []string{"當初請 Claude 做這一版的那個對話開著時，回饋會自動送進去。", "打開 Claude", "https://claude.ai/"} {
		if !strings.Contains(zh, want) {
			t.Fatalf("zh-Hant reminder mail is missing %q: %s", want, zh)
		}
	}
	for language := range feedbackNudgeCopies {
		for _, client := range []string{"chatgpt", "claude", "codex", "toffu"} {
			_, body := FeedbackNudgeEmail(language, client, "訂單頁", "https://api.example.test/off", 10)
			for _, bad := range []string{"I sent my feedback", "我送出回饋了", "說一聲", "tell it", "Go back", "回到"} {
				if strings.Contains(body, bad) {
					t.Fatalf("%s %s reminder mail must not ask the person to go back and tell the AI (%q): %s", language, client, bad, body)
				}
			}
		}
	}
	// Codex and unrecognized clients never get reminded here (feedbackNudgeClients); if one is built anyway it has no open-the-conversation sentence or button
	_, codex := FeedbackNudgeEmail("zh-Hant", "codex", "訂單頁", "https://api.example.test/off", 10)
	if strings.Contains(codex, "Codex") || strings.Contains(codex, "打開") || strings.Contains(codex, "對話開著時") {
		t.Fatalf("Codex has no open-the-conversation sentence or button: %s", codex)
	}
}

// Codex handing over through the ChatGPT plugin: the receipt, the account's own list and the review page opened from a link all say which Codex conversation the feedback returns to.
func TestFeedbackCardCodexConversationAgainstPostgres(t *testing.T) {
	const thread = "01a1fe6b-2184-7a60-baad-c0e080b25791"
	h := newHarness(t)
	ctx := WithAgentID(context.Background(), "card-holder")
	tenant, key := seedTenant(t, h.pool, "card-codex", PlanPro, 9105)
	b := h.readyBox(tenant, nil, nil)
	r := &Review{ID: "round-codex", BoxID: b.ID, TenantID: b.TenantID, What: "試登入", AgentID: "card-holder"}
	if _, err := h.store.InsertReview(ctx, r); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.IssueFeedbackCard(ctx, FeedbackCardInput{TenantID: b.TenantID, BoxID: b.ID, ReviewID: r.ID, Client: "codex", Conversation: thread}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.IssueFeedbackCard(ctx, FeedbackCardInput{TenantID: b.TenantID, BoxID: b.ID, ReviewID: r.ID, Client: "codex"}); err != nil {
		t.Fatal(err)
	}
	wantURL := "codex://threads/" + thread
	status, body := h.call(h.rest, http.MethodGet, "/v1/boxes", key, nil, nil)
	var reply struct{ Boxes []boxSummary }
	if status != http.StatusOK || json.Unmarshal([]byte(body), &reply) != nil {
		t.Fatalf("list: %d %s", status, body)
	}
	var listed *reviewView
	for _, sum := range reply.Boxes {
		if sum.ID == b.ID {
			listed = sum.Review
		}
	}
	if listed == nil || listed.Conversation == nil || listed.Conversation.Client != "codex" || listed.Conversation.OpenURL != wantURL {
		t.Fatalf("the account's own list says which Codex conversation it returns to (a new card in the same round does not erase it): %+v", listed)
	}
	rev, err := h.store.GetWaitingReviewByBox(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	status, body = h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/review-access", h.svc.ReviewAccessToken(b, rev), nil, nil)
	var guest boxSummary
	if status != http.StatusOK || json.Unmarshal([]byte(body), &guest) != nil || guest.Review == nil || guest.Review.Conversation == nil || guest.Review.Conversation.OpenURL != wantURL {
		t.Fatalf("the review page opened from a link knows the Codex conversation before sending: %d %s", status, body)
	}
	if w := postReport(t, h, key, b.ID, HumanReport{ID: "rep-codex", ReviewID: r.ID, Text: "按鈕太小"}, nil); w.Code != http.StatusOK {
		t.Fatalf("send report: %d %s", w.Code, w.Body.String())
	}
	status, body = h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/reports/rep-codex/receipt", key, nil, nil)
	var receipt ReportReceipt
	if status != http.StatusOK || json.Unmarshal([]byte(body), &receipt) != nil || receipt.Conversation == nil || receipt.Conversation.Client != "codex" || receipt.Conversation.OpenURL != wantURL {
		t.Fatalf("the receipt lets the person open that conversation in Codex: %d %s", status, body)
	}
}

// The person presses "Done reviewing": a ChatGPT card wins the claim too, and the sentence posted back says it passed, not that feedback was sent.
func TestFeedbackCardPassedAgainstPostgres(t *testing.T) {
	c := newCardHarness(t, "card-passed", 9102)
	if _, err := c.h.svc.FinishReview(context.Background(), c.box, c.review.ID, nil); err != nil {
		t.Fatal(err)
	}
	if st := c.state(t, cardA); st.Phase != FeedbackCardPending || st.Action != FeedbackCardSend || len(st.Reports) != 1 || st.Reports[0] != "passed-"+c.review.ID {
		t.Fatalf("done reviewing is posted back to the conversation: %+v", st)
	}
	claim := c.claim(t, cardA, false)
	if !claim.Granted || claim.Prompt != "我按了「驗完了」，這一版就這樣通過（箱子 "+c.box.ID+"，回報 passed-"+c.review.ID+"）。" {
		t.Fatalf("done-reviewing sentence: %+v", claim)
	}
}
