package boxes

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"

	"github.com/parallel-preview/parallelpreview/server/lang"
)

// feedback_card.go — the feedback card embedded in the AI conversation (MCP Apps; the page is internal/mcp/feedback_card.html).
//
// Why: Claude Code and Codex have local hooks, so feedback returns to the conversation by itself. The server cannot wake a
// remote client such as ChatGPT, so after the person presses "Ask AI to fix", the feedback would sit in box_messages and the
// loop would never complete. Results of the review and design tools therefore carry a card; while the card is open it polls
// here for new feedback and, when there is some, posts one sentence back into the conversation (ui/message) so the AI reads
// the report and builds the next version.
//
// The card only holds a token (FeedbackCardClaims): it can see this round's state and claim the job of posting back, but it
// cannot read report contents; the AI still reads those with sandbox_report.
// One conversation may have several cards open (reloads, two devices, the AI re-reading the same round adds another), so a
// card must claim before posting: only one card at a time posts a given report.
// The box_messages row is the lock boundary, the same lock used by tool delivery (deliverMessages).

const (
	feedbackCardTokenVersion = "fc1"
	// FeedbackCardTTL is how long a card can poll: reports themselves are kept for only 7 days.
	FeedbackCardTTL = 7 * 24 * time.Hour
	// feedbackCardLease is how long after a claim without a reported result before another card may take over.
	feedbackCardLease = 30 * time.Second
	// feedbackCardResendAfter is how long to wait after posting for the AI to read before posting again.
	feedbackCardResendAfter = 3 * time.Minute
	// feedbackCardRetryAfter is how long to wait before retrying after the host refused (usually because the conversation is mid-reply).
	feedbackCardRetryAfter = 15 * time.Second
	// feedbackCardAutoAttempts is how many automatic posts to try; after that a button is left for the person instead of posting into the conversation repeatedly.
	feedbackCardAutoAttempts = 2
)

// Card phases (FeedbackCardState.Phase).
const (
	FeedbackCardWaiting   = "waiting"   // waiting for the person's feedback
	FeedbackCardPending   = "pending"   // feedback received, not yet posted to the conversation
	FeedbackCardSent      = "sent"      // posted to the conversation, AI has not read it yet
	FeedbackCardDelivered = "delivered" // the AI has read it
	FeedbackCardClosed    = "closed"    // this round is over (the person marked it done, or the AI handed over a new version)
)

// What the card should do next (FeedbackCardState.Action).
const (
	FeedbackCardSend   = "send"   // post to the conversation
	FeedbackCardWait   = "wait"   // another card is posting, or it was posted and is waiting for the AI to read it
	FeedbackCardManual = "manual" // automatic posting failed; waiting for the person to press the button
	FeedbackCardNone   = "none"
)

// FeedbackCardClaims is the card's permission: this round (one handed-over version or one design version). The token is bound to nothing beyond the box.
type FeedbackCardClaims struct {
	TenantID string `json:"t"`
	BoxID    string `json:"b,omitempty"`
	DesignID string `json:"d,omitempty"`
	ReviewID string `json:"r"`
	Exp      int64  `json:"e"`
}

func (s *Signer) MintFeedbackCardToken(c FeedbackCardClaims) string {
	raw, err := json.Marshal(c)
	if err != nil {
		panic(fmt.Sprintf("feedback card claims: %v", err))
	}
	p := feedbackCardTokenVersion + "." + base64.RawURLEncoding.EncodeToString(raw)
	return p + "." + signPayload(s.derive("feedback-card", ""), p)
}

func (s *Signer) VerifyFeedbackCardToken(token string, now time.Time) (FeedbackCardClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != feedbackCardTokenVersion || parts[1] == "" || parts[2] == "" {
		return FeedbackCardClaims{}, ErrTokenFormat
	}
	want := signPayload(s.derive("feedback-card", ""), parts[0]+"."+parts[1])
	if subtle.ConstantTimeCompare([]byte(want), []byte(parts[2])) != 1 {
		return FeedbackCardClaims{}, ErrTokenSig
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return FeedbackCardClaims{}, ErrTokenFormat
	}
	var c FeedbackCardClaims
	if err := json.Unmarshal(raw, &c); err != nil || c.TenantID == "" || c.ReviewID == "" {
		return FeedbackCardClaims{}, ErrTokenFormat
	}
	if !now.Before(time.Unix(c.Exp, 0)) {
		return FeedbackCardClaims{}, ErrTokenExpired
	}
	return c, nil
}

// FeedbackCardInput is what issuing a card needs: exactly one of BoxID (review) or DesignID (design); Client is which AI (CleanFeedbackClient).
type FeedbackCardInput struct {
	TenantID string
	BoxID    string
	DesignID string
	ReviewID string
	Client   string
	// Conversation is the Codex conversation's thread id when Codex hands over through the ChatGPT plugin (mcp's
	// codexConversationOf), empty otherwise; the receipt and review page use it to link to that conversation.
	Conversation string
	// Entry is the entry point this round was handed over through (mcp/entry.go): logged only, used to break delivery rates down by entry.
	Entry string
}

// ReviewConversation is the AI conversation this round's feedback returns to. Client is which AI (chatgpt, claude, codex, ...);
// OpenURL links to that conversation and only Codex can provide one (codex://threads/<id>, which opens only on a computer with
// Codex installed); it is empty otherwise.
type ReviewConversation struct {
	Client  string `json:"client"`
	OpenURL string `json:"openUrl,omitempty"`
}

// conversationOpenURL is the link that opens the original AI conversation: for Codex, the thread id locates the conversation.
func conversationOpenURL(client, conversationID string) string {
	if client == "codex" && conversationID != "" {
		return "codex://threads/" + conversationID
	}
	return ""
}

// ReviewConversations returns, for those of the given reviews that issued a feedback card, which AI conversation their feedback
// returns to (the review page says so before the person submits).
func (s *Store) ReviewConversations(ctx context.Context, tenantID string, reviewIDs []string) (map[string]ReviewConversation, error) {
	out := map[string]ReviewConversation{}
	if len(reviewIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT review_id, client, conversation_id FROM feedback_cards WHERE tenant_id = $1 AND review_id = ANY($2) AND client <> ''`, tenantID, pq.Array(reviewIDs))
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var reviewID, client, conversationID string
		if err := rows.Scan(&reviewID, &client, &conversationID); err != nil {
			return out, err
		}
		out[reviewID] = ReviewConversation{Client: client, OpenURL: conversationOpenURL(client, conversationID)}
	}
	return out, rows.Err()
}

// CleanFeedbackClient normalizes a client name to the short name used in stats and pages: chatgpt, claude, otherwise the lowercased name.
func CleanFeedbackClient(name string) string {
	l := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.Contains(l, "chatgpt"), strings.Contains(l, "openai"):
		return "chatgpt"
	case strings.Contains(l, "claude"):
		return "claude"
	}
	var b strings.Builder
	for _, r := range l {
		if b.Len() >= 32 {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// OAuthClientName is the MCP client this key was authorized from (oauth_clients.client_name); manual API keys have none and return an empty string.
func (s *Service) OAuthClientName(ctx context.Context, keyID string) string {
	if keyID == "" {
		return ""
	}
	var name string
	err := s.store.db.QueryRowContext(ctx, `SELECT c.client_name FROM api_keys k JOIN oauth_clients c ON c.client_id = k.client_id WHERE k.id = $1`, keyID).Scan(&name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("[feedback-card] read OAuth client key=%s: %v", keyID, err)
	}
	return name
}

// reportClient is the AI this report returns to (for stats): the card's client when a card was issued, otherwise the name reported when the box started.
func (s *Service) reportClient(ctx context.Context, t reportTarget, reviewID string) string {
	var client string
	if reviewID != "" {
		if err := s.store.db.QueryRowContext(ctx, `SELECT client FROM feedback_cards WHERE tenant_id = $1 AND review_id = $2`, t.tenantID, reviewID).Scan(&client); err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("[feedback-card] read card client review=%s: %v", reviewID, err)
		}
	}
	if client == "" && t.box != nil {
		client = t.box.ClientName
	}
	if client == "" {
		return "unknown"
	}
	return strings.ReplaceAll(client, " ", "_")
}

// PublicAPIURL is the control URL the card calls from inside the conversation (PUBLIC_API_URL): a host-approved plugin only allows this domain.
func (s *Service) PublicAPIURL() string { return s.publicAPIURL }

// AppURL is the app's URL.
func (s *Service) AppURL() string { return s.appURL }

// IssueFeedbackCard records that a card was issued for this round and returns the card's token. Issuing again for the same round (the AI re-reads the same version) reuses the row.
func (s *Service) IssueFeedbackCard(ctx context.Context, in FeedbackCardInput) (string, error) {
	var fresh bool
	err := s.store.db.QueryRowContext(ctx, `INSERT INTO feedback_cards (tenant_id, review_id, box_id, design_id, client, conversation_id)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (tenant_id, review_id) DO UPDATE SET client = CASE WHEN feedback_cards.client = '' THEN EXCLUDED.client ELSE feedback_cards.client END,
			conversation_id = CASE WHEN feedback_cards.conversation_id = '' THEN EXCLUDED.conversation_id ELSE feedback_cards.conversation_id END
		RETURNING (xmax = 0)`, in.TenantID, in.ReviewID, in.BoxID, in.DesignID, in.Client, in.Conversation).Scan(&fresh)
	if err != nil {
		return "", err
	}
	if fresh {
		log.Printf("[feedback-card] issued tenant=%s box=%s design=%s review=%s client=%s entry=%s conversation=%s", in.TenantID, in.BoxID, in.DesignID, in.ReviewID, in.Client, in.Entry, in.Conversation)
	}
	return s.signer.MintFeedbackCardToken(FeedbackCardClaims{TenantID: in.TenantID, BoxID: in.BoxID, DesignID: in.DesignID, ReviewID: in.ReviewID,
		Exp: s.now().Add(FeedbackCardTTL).Unix()}), nil
}

// FeedbackCardState is this round's state as returned to the card. Reports are the ids of reports not yet delivered to the AI.
type FeedbackCardState struct {
	Phase   string   `json:"phase"`
	Reason  string   `json:"reason,omitempty"`
	Action  string   `json:"action"`
	Reports []string `json:"reports,omitempty"`
	PollSec int      `json:"pollSec"`
}

// feedbackCardRow is one report of this round, together with which card is responsible for posting it back.
type feedbackCardRow struct {
	messageID   int64
	reportID    string
	passed      bool
	at          time.Time
	deliveredAt sql.NullTime
	dispatched  bool
	instance    sql.NullString
	attempts    sql.NullInt64
	leaseUntil  sql.NullTime
	sentAt      sql.NullTime
	failedAt    sql.NullTime
}

type feedbackCardQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// feedbackCardRows reads this round's reports; with lock, only the ones not yet delivered to the AI, holding their rows (the same lock
// as tool delivery). It locks first and reads after: when another card claimed them while this one waited for the lock, only a
// statement that starts after that sees the claim.
func feedbackCardRows(ctx context.Context, q feedbackCardQuerier, c FeedbackCardClaims, lock bool) ([]feedbackCardRow, error) {
	target, id := "m.box_id", c.BoxID
	if c.DesignID != "" {
		target, id = "m.design_id", c.DesignID
	}
	from := ` WHERE m.tenant_id = $1 AND ` + target + ` = $2 AND m.sender = 'human' AND m.report_id IS NOT NULL AND m.report->>'reviewId' = $3`
	args := []any{c.TenantID, id, c.ReviewID}
	if lock {
		held, err := lockedMessages(ctx, q, `SELECT m.id FROM box_messages m`+from+` AND m.delivered_at IS NULL ORDER BY m.at, m.id FOR UPDATE`, args...)
		if err != nil {
			return nil, err
		}
		from += ` AND m.id = ANY($4)`
		args = append(args, pq.Array(held))
	}
	rows, err := q.QueryContext(ctx, `SELECT m.id, m.report_id, m.report->>'passed' IS NOT NULL, m.at, m.delivered_at,
			EXISTS (SELECT 1 FROM feedback_dispatches d WHERE d.message_id = m.id),
			s.instance, s.attempts, s.lease_until, s.sent_at, s.failed_at
		FROM box_messages m LEFT JOIN feedback_card_sends s ON s.message_id = m.id`+from+` ORDER BY m.at, m.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []feedbackCardRow
	for rows.Next() {
		var r feedbackCardRow
		if err := rows.Scan(&r.messageID, &r.reportID, &r.passed, &r.at, &r.deliveredAt, &r.dispatched, &r.instance, &r.attempts, &r.leaseUntil, &r.sentAt, &r.failedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// lockedMessages runs a SELECT id ... FOR UPDATE and returns the ids it now holds.
func lockedMessages(ctx context.Context, q feedbackCardQuerier, query string, args ...any) ([]int64, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// waiting reports whether the report is still waiting for the AI: delivered by a tool or a hook means it is not.
func (r feedbackCardRow) waiting() bool { return !r.deliveredAt.Valid && !r.dispatched }

// feedbackCardPassed reports whether every report still waiting for the AI is a pass recorded when the person pressed "Done
// with this" (passReport): the posted sentence then says the version passed rather than that feedback was sent.
func feedbackCardPassed(rows []feedbackCardRow) bool {
	passed := false
	for _, r := range rows {
		if r.waiting() {
			if !r.passed {
				return false
			}
			passed = true
		}
	}
	return passed
}

// feedbackCardAction decides what to do with this report now.
func feedbackCardAction(r feedbackCardRow, instance string, now time.Time) string {
	switch {
	case !r.waiting():
		return FeedbackCardNone
	case !r.instance.Valid:
		return FeedbackCardSend
	case r.sentAt.Valid:
		if now.Before(r.sentAt.Time.Add(feedbackCardResendAfter)) {
			return FeedbackCardWait
		}
	case r.failedAt.Valid:
		if r.attempts.Int64 < feedbackCardAutoAttempts && now.Before(r.failedAt.Time.Add(feedbackCardRetryAfter)) {
			return FeedbackCardWait
		}
	case r.leaseUntil.Valid && r.leaseUntil.Time.After(now) && r.instance.String != instance:
		return FeedbackCardWait
	}
	if r.attempts.Int64 >= feedbackCardAutoAttempts {
		return FeedbackCardManual
	}
	return FeedbackCardSend
}

// feedbackCardCombine works out what to do for this round: post if any report needs posting, otherwise decide whether to wait for the person to press the button.
func feedbackCardCombine(rows []feedbackCardRow, instance string, now time.Time) (string, []string) {
	action, ids := FeedbackCardNone, []string{}
	rank := map[string]int{FeedbackCardNone: 0, FeedbackCardWait: 1, FeedbackCardManual: 2, FeedbackCardSend: 3}
	for _, r := range rows {
		if !r.waiting() {
			continue
		}
		ids = append(ids, r.reportID)
		if a := feedbackCardAction(r, instance, now); rank[a] > rank[action] {
			action = a
		}
	}
	return action, ids
}

// feedbackCardClosed reports whether this round is still waiting for the person: with no report and the round over it is
// closed, and the returned reason says how it ended.
func (s *Store) feedbackCardClosed(ctx context.Context, c FeedbackCardClaims) (string, error) {
	if c.DesignID != "" {
		var newer bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM design_versions n JOIN design_versions v
			ON v.tenant_id = n.tenant_id AND v.design_id = n.design_id WHERE v.tenant_id = $1 AND v.id = $2 AND n.version > v.version)`, c.TenantID, c.ReviewID).Scan(&newer)
		if err != nil || !newer {
			return "", err
		}
		return ReviewSuperseded, nil
	}
	// A round the person reported on is done and does not become superseded when the AI hands over the next version, so any newer review counts as superseding it.
	var status string
	var newer bool
	err := s.db.QueryRowContext(ctx, `SELECT r.status, EXISTS (SELECT 1 FROM reviews n WHERE n.tenant_id = r.tenant_id AND n.box_id = r.box_id AND n.created_at > r.created_at)
		FROM reviews r WHERE r.tenant_id = $1 AND r.box_id = $2 AND r.id = $3`, c.TenantID, c.BoxID, c.ReviewID).Scan(&status, &newer)
	if errors.Is(err, sql.ErrNoRows) {
		return ReviewCancelled, nil
	}
	if err != nil {
		return "", err
	}
	if newer {
		return ReviewSuperseded, nil
	}
	if status == ReviewWaiting {
		return "", nil
	}
	return status, nil
}

// FeedbackCardState returns this round's state and records that the card is open (showing whether the card actually rendered
// and whether the person came back to the conversation).
func (s *Service) FeedbackCardState(ctx context.Context, c FeedbackCardClaims, instance string) (*FeedbackCardState, error) {
	s.touchFeedbackCard(ctx, c)
	rows, err := feedbackCardRows(ctx, s.store.db, c, false)
	if err != nil {
		return nil, err
	}
	now := s.now()
	action, pending := feedbackCardCombine(rows, instance, now)
	if len(pending) > 0 {
		st := &FeedbackCardState{Phase: FeedbackCardPending, Action: action, Reports: pending, PollSec: 3}
		sent := true
		for _, r := range rows {
			if r.waiting() && !r.sentAt.Valid {
				sent = false
			}
		}
		if sent {
			st.Phase = FeedbackCardSent
		}
		return st, nil
	}
	closed, err := s.store.feedbackCardClosed(ctx, c)
	if err != nil {
		return nil, err
	}
	switch {
	case closed == ReviewSuperseded, closed == ReviewCancelled:
		return &FeedbackCardState{Phase: FeedbackCardClosed, Reason: closed, Action: FeedbackCardNone}, nil
	case len(rows) > 0:
		// All reports delivered: the person may add another while the AI works, so poll slowly.
		return &FeedbackCardState{Phase: FeedbackCardDelivered, Action: FeedbackCardNone, PollSec: 20}, nil
	case closed != "":
		return &FeedbackCardState{Phase: FeedbackCardClosed, Reason: closed, Action: FeedbackCardNone}, nil
	}
	return &FeedbackCardState{Phase: FeedbackCardWaiting, Action: FeedbackCardNone, PollSec: 4}, nil
}

// touchFeedbackCard writes at most once every 30 seconds: the card polls every few seconds and there is no need to write each time.
func (s *Service) touchFeedbackCard(ctx context.Context, c FeedbackCardClaims) {
	var first bool
	err := s.store.db.QueryRowContext(ctx, `UPDATE feedback_cards SET first_seen_at = COALESCE(first_seen_at, now()), last_seen_at = now()
		WHERE tenant_id = $1 AND review_id = $2 AND (last_seen_at IS NULL OR last_seen_at < now() - interval '30 seconds')
		RETURNING last_seen_at = first_seen_at`, c.TenantID, c.ReviewID).Scan(&first)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("[feedback-card] record card seen review=%s: %v", c.ReviewID, err)
		}
		return
	}
	if first {
		log.Printf("[feedback-card] seen tenant=%s box=%s design=%s review=%s", c.TenantID, c.BoxID, c.DesignID, c.ReviewID)
	}
}

// FeedbackCardClaim is the result of claiming the post-back: post Prompt only when Granted.
type FeedbackCardClaim struct {
	Granted bool     `json:"granted"`
	Action  string   `json:"action"`
	Reports []string `json:"reports,omitempty"`
	Prompt  string   `json:"prompt,omitempty"`
}

// ClaimFeedbackCard claims this round's reports not yet delivered to the AI so this card posts them to the conversation. manual
// means the person pressed the button: granted regardless of how many automatic attempts were made.
func (s *Service) ClaimFeedbackCard(ctx context.Context, c FeedbackCardClaims, instance, language string, manual bool) (*FeedbackCardClaim, error) {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := feedbackCardRows(ctx, tx, c, true)
	if err != nil {
		return nil, err
	}
	now := s.now()
	action, pending := feedbackCardCombine(rows, instance, now)
	if len(pending) == 0 {
		return &FeedbackCardClaim{Action: FeedbackCardNone}, nil
	}
	if !manual && action != FeedbackCardSend {
		return &FeedbackCardClaim{Action: action, Reports: pending}, nil
	}
	for _, r := range rows {
		if !r.waiting() {
			continue
		}
		if !manual && feedbackCardAction(r, instance, now) != FeedbackCardSend {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO feedback_card_sends (message_id, tenant_id, review_id, instance, lease_until)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (message_id) DO UPDATE SET instance = EXCLUDED.instance, lease_until = EXCLUDED.lease_until,
				attempts = feedback_card_sends.attempts + 1, sent_at = NULL, failed_at = NULL, error = '', updated_at = now()`,
			r.messageID, c.TenantID, c.ReviewID, instance, now.Add(feedbackCardLease)); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	log.Printf("[feedback-card] claimed tenant=%s box=%s design=%s review=%s reports=%s manual=%v", c.TenantID, c.BoxID, c.DesignID, c.ReviewID, strings.Join(pending, ","), manual)
	return &FeedbackCardClaim{Granted: true, Action: FeedbackCardSend, Reports: pending, Prompt: feedbackCardPrompt(language, c, pending, feedbackCardPassed(rows))}, nil
}

// FinishFeedbackCard records whether the host accepted the post. It only touches reports this card claimed.
func (s *Service) FinishFeedbackCard(ctx context.Context, c FeedbackCardClaims, instance string, reports []string, ok bool, failure string) error {
	if len(failure) > 300 {
		failure = failure[:300]
	}
	query := `UPDATE feedback_card_sends SET sent_at = now(), failed_at = NULL, error = '', updated_at = now()`
	args := []any{c.TenantID, c.ReviewID, instance, pq.Array(reports)}
	if !ok {
		query = `UPDATE feedback_card_sends SET failed_at = now(), lease_until = now(), error = $5, updated_at = now()`
		args = append(args, failure)
	}
	res, err := s.store.db.ExecContext(ctx, query+` WHERE tenant_id = $1 AND review_id = $2 AND instance = $3
		AND message_id IN (SELECT id FROM box_messages WHERE tenant_id = $1 AND report_id = ANY($4))`, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return userErr(http.StatusConflict, "this card does not hold these reports")
	}
	state := "sent"
	if !ok {
		state = "failed"
	}
	log.Printf("[feedback-card] %s tenant=%s box=%s design=%s review=%s reports=%s error=%q", state, c.TenantID, c.BoxID, c.DesignID, c.ReviewID, strings.Join(reports, ","), failure)
	return nil
}

// feedbackCardCopy holds the three sentences posted back: feedback on a review, feedback on a design, and passing this version with "Done with this".
type feedbackCardCopy struct{ review, design, passed string }

// feedbackCardPrompts is the sentence posted into the conversation. It is written as the person stating a fact, not as
// instructions to the AI: ChatGPT treats instructions posted by a widget as untrusted, and given "use tool X to read Y and apply
// it" it only reads, then stops and waits for the person to ask again. Pressing "Ask AI to fix" already means the person wants
// the next version.
var feedbackCardPrompts = map[string]feedbackCardCopy{
	"en": {
		review: "I pressed Ask AI to fix and sent my feedback on this version (box %s, report %s).",
		design: "I pressed Ask AI to fix and sent my feedback on this design (report %s).",
		passed: "I pressed Done with this: this version passes as it is (box %s, report %s).",
	},
	"zh-Hant": {
		review: "我按了「交給 AI 改」，這一版的回饋送出了（箱子 %s，回報 %s）。",
		design: "我按了「交給 AI 改」，這份設計的回饋送出了（回報 %s）。",
		passed: "我按了「驗完了」，這一版就這樣通過（箱子 %s，回報 %s）。",
	},
	"ja": {
		review: "「AI に修正を依頼」を押して、この版へのフィードバックを送りました（ボックス %s、レポート %s）。",
		design: "「AI に修正を依頼」を押して、このデザインへのフィードバックを送りました（レポート %s）。",
		passed: "「確認しました」を押しました。この版はこのままで OK です（ボックス %s、レポート %s）。",
	},
	"ko": {
		review: "‘AI에게 수정 요청’을 눌러 이 버전에 대한 피드백을 보냈어요(박스 %s, 리포트 %s).",
		design: "‘AI에게 수정 요청’을 눌러 이 디자인에 대한 피드백을 보냈어요(리포트 %s).",
		passed: "‘확인했어요’를 눌렀어요. 이 버전은 이대로 통과예요(박스 %s, 리포트 %s).",
	},
	"vi": {
		review: "Tôi đã nhấn “Nhờ AI sửa” và gửi phản hồi về phiên bản này (box %s, báo cáo %s).",
		design: "Tôi đã nhấn “Nhờ AI sửa” và gửi phản hồi về thiết kế này (báo cáo %s).",
		passed: "Tôi đã nhấn “Đã xem xong”: phiên bản này đạt, giữ nguyên như vậy (box %s, báo cáo %s).",
	},
}

// FeedbackCardLanguage maps the host's locale (zh-TW, ja-JP, ko-KR, vi-VN, en-US, ...) to a language the card supports, defaulting to English.
func FeedbackCardLanguage(locale string) string {
	return lang.Or(locale, lang.En)
}

// feedbackCardPrompt is the sentence posted into the conversation; passed means all these reports are passes (feedbackCardPassed).
func feedbackCardPrompt(language string, c FeedbackCardClaims, reports []string, passed bool) string {
	text := feedbackCardPrompts[FeedbackCardLanguage(language)]
	ids := strings.Join(reports, ", ")
	switch {
	case c.DesignID != "":
		return fmt.Sprintf(text.design, ids)
	case passed:
		return fmt.Sprintf(text.passed, c.BoxID, ids)
	}
	return fmt.Sprintf(text.review, c.BoxID, ids)
}

var feedbackCardInstancePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// feedbackCardAccess verifies the card's token. The card lives on the host's sandbox domain (different per host and per
// conversation), and the token is the permission with no cookies involved, so any origin is allowed.
func (a *REST) feedbackCardAccess(c *gin.Context, token string) (FeedbackCardClaims, bool) {
	c.Header("Access-Control-Allow-Origin", "*")
	c.Header("Cache-Control", "no-store")
	claims, err := a.svc.signer.VerifyFeedbackCardToken(token, a.svc.now())
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "this card has expired"})
		return claims, false
	}
	return claims, true
}

// feedbackCardState serves GET /v1/feedback-card?t=&instance=: the card asks for this round's state.
func (a *REST) feedbackCardState(c *gin.Context) {
	claims, ok := a.feedbackCardAccess(c, c.Query("t"))
	if !ok {
		return
	}
	instance := c.Query("instance")
	if !feedbackCardInstancePattern.MatchString(instance) {
		WriteError(c, userErr(http.StatusBadRequest, "valid instance is required"))
		return
	}
	state, err := a.svc.FeedbackCardState(c.Request.Context(), claims, instance)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, state)
}

// feedbackCardBody is the JSON the card sends. The card sends it as text/plain (so the browser skips the CORS preflight), so it is decoded here by hand.
type feedbackCardBody struct {
	Token    string   `json:"t"`
	Instance string   `json:"instance"`
	Language string   `json:"lang"`
	Manual   bool     `json:"manual"`
	Reports  []string `json:"reports"`
	OK       bool     `json:"ok"`
	Error    string   `json:"error"`
}

func (a *REST) feedbackCardBody(c *gin.Context) (feedbackCardBody, FeedbackCardClaims, bool) {
	var body feedbackCardBody
	c.Header("Access-Control-Allow-Origin", "*")
	if err := json.NewDecoder(c.Request.Body).Decode(&body); err != nil {
		WriteError(c, userErr(http.StatusBadRequest, "invalid card request"))
		return body, FeedbackCardClaims{}, false
	}
	claims, ok := a.feedbackCardAccess(c, body.Token)
	if !ok {
		return body, claims, false
	}
	if !feedbackCardInstancePattern.MatchString(body.Instance) {
		WriteError(c, userErr(http.StatusBadRequest, "valid instance is required"))
		return body, claims, false
	}
	return body, claims, true
}

// feedbackCardClaim serves POST /v1/feedback-card/claim: the card claims the post-back job and gets the sentence to post.
func (a *REST) feedbackCardClaim(c *gin.Context) {
	body, claims, ok := a.feedbackCardBody(c)
	if !ok {
		return
	}
	claim, err := a.svc.ClaimFeedbackCard(c.Request.Context(), claims, body.Instance, body.Language, body.Manual)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, claim)
}

// feedbackCardSent serves POST /v1/feedback-card/sent: the card reports whether the host accepted the post.
func (a *REST) feedbackCardSent(c *gin.Context) {
	body, claims, ok := a.feedbackCardBody(c)
	if !ok {
		return
	}
	if len(body.Reports) == 0 || len(body.Reports) > 50 {
		WriteError(c, userErr(http.StatusBadRequest, "reports are required"))
		return
	}
	if err := a.svc.FinishFeedbackCard(c.Request.Context(), claims, body.Instance, body.Reports, body.OK, body.Error); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
