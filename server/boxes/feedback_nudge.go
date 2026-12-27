package boxes

import (
	"context"
	"fmt"
	"html"
	"log"
	"net/url"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/parallel-preview/parallelpreview/server/brand"
)

// feedback_nudge.go — when feedback a person sent has waited a while without reaching the AI, tell them it is saved and will be
// delivered automatically while that conversation is open.
//
// Why: the feedback card in the conversation (feedback_card.go) can only be posted back while the conversation is open. If the
// person has closed ChatGPT, the feedback just waits and they never know.
// The message only says what happened and what will happen next; it does not ask the person to go back and tell the AI. So only
// clients that have a feedback card and whose conversation can be opened from a link are nudged (chatgpt, claude,
// feedbackNudgeClients); for Codex and unknown clients there is nothing to say that doesn't ask the person to act, so no nudge.
// Rules: nudge only when a report has not reached the AI after FEEDBACK_NUDGE_AFTER_MIN minutes, at most once per report and at
// most once an hour per account. Push to the account's registered phones; only without one, email the account's address, with
// one-click opt-out in the email (the same tenants.review_email_off as the review email). Reports handled by a local hook
// (feedback_dispatches, feedback_review_bindings), boxes of staff accounts and reports that are too old are not nudged; Apple
// private relay addresses are never emailed.
// Runs only on the leader, sweeping once a minute; enabled only when FEEDBACK_NUDGE_AFTER_MIN is set.

const (
	// feedbackNudgeEvery is the minimum interval between two nudges to the same account.
	feedbackNudgeEvery = time.Hour
	// feedbackNudgeMaxAge is the age after which a report is no longer nudged: a nudge is only useful right after the person sent
	// feedback, and enabling the rule must not send nudges for old reports.
	feedbackNudgeMaxAge = 2 * time.Hour
)

// FeedbackNudge is one report due for a nudge.
type FeedbackNudge struct {
	MessageID int64
	TenantID  string
	BoxID     string
	ReportID  string
	Client    string
	Name      string
	Email     string
	Language  string
	EmailOff  bool
	At        time.Time
}

// FeedbackNudgePush pushes to the account's phones and returns how many devices it reached (push.Notifier.FeedbackWaiting).
type FeedbackNudgePush func(ctx context.Context, n FeedbackNudge) int

type FeedbackNudger struct {
	svc    *Service
	mail   ReviewMailSender
	push   FeedbackNudgePush
	after  time.Duration
	apiURL string
}

func NewFeedbackNudger(svc *Service, mail ReviewMailSender, push FeedbackNudgePush, after time.Duration, apiURL string) *FeedbackNudger {
	return &FeedbackNudger{svc: svc, mail: mail, push: push, after: after, apiURL: strings.TrimRight(apiURL, "/")}
}

func (m *FeedbackNudger) Run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		m.Sweep(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Sweep nudges the reports due in this round and returns how many were nudged.
func (m *FeedbackNudger) Sweep(ctx context.Context) int {
	due, err := m.svc.store.feedbackNudgesDue(ctx, m.after, m.svc.now())
	if err != nil {
		log.Printf("[feedback] find reports to nudge: %v", err)
		return 0
	}
	sent := 0
	for _, n := range due {
		if m.nudge(ctx, n) {
			sent++
		}
	}
	return sent
}

// feedbackNudgeClients are the clients that get nudges: feedback returns through the feedback card in the conversation, and the
// email can open that conversation (NudgeClient has a URL for it).
var feedbackNudgeClients = []string{"chatgpt", "claude"}

// feedbackNudgesDue picks the newest report per account that: was sent by a human, has not reached the AI, has not been nudged,
// has waited at least after (but less than feedbackNudgeMaxAge), is not handled by a local hook, had its card issued by one of
// feedbackNudgeClients, and whose account has not been nudged in the last hour.
func (s *Store) feedbackNudgesDue(ctx context.Context, after time.Duration, now time.Time) ([]FeedbackNudge, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT ON (m.tenant_id) m.id, m.tenant_id, COALESCE(m.box_id, ''), m.report_id, m.at,
			c.client, COALESCE(NULLIF(b.name, ''), d.topic, ''), t.email, t.language, t.review_email_off
		FROM box_messages m
		JOIN tenants t ON t.id = m.tenant_id
		LEFT JOIN boxes b ON b.id = m.box_id
		LEFT JOIN designs d ON d.id = m.design_id
		JOIN feedback_cards c ON c.tenant_id = m.tenant_id AND c.review_id = m.report->>'reviewId'
		WHERE m.sender = 'human' AND m.report_id IS NOT NULL AND m.delivered_at IS NULL AND m.nudged_at IS NULL
			AND m.at <= $1 AND m.at > $2 AND c.client = ANY($4)
			AND NOT COALESCE(b.employee, false)
			AND NOT EXISTS (SELECT 1 FROM feedback_dispatches x WHERE x.message_id = m.id)
			AND NOT EXISTS (SELECT 1 FROM feedback_review_bindings x WHERE x.tenant_id = m.tenant_id AND x.review_id = m.report->>'reviewId')
			AND NOT EXISTS (SELECT 1 FROM box_messages e WHERE e.tenant_id = m.tenant_id AND e.nudged_at > $3)
		ORDER BY m.tenant_id, m.at DESC
		LIMIT 100`, now.Add(-after), now.Add(-feedbackNudgeMaxAge), now.Add(-feedbackNudgeEvery), pq.Array(feedbackNudgeClients))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FeedbackNudge
	for rows.Next() {
		var n FeedbackNudge
		if err := rows.Scan(&n.MessageID, &n.TenantID, &n.BoxID, &n.ReportID, &n.At, &n.Client, &n.Name, &n.Email, &n.Language, &n.EmailOff); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// claimFeedbackNudge claims the nudge for this report (recorded before nudging, so a failure is not retried and the person is never nudged repeatedly).
func (s *Store) claimFeedbackNudge(ctx context.Context, messageID int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE box_messages SET nudged_at = now() WHERE id = $1 AND nudged_at IS NULL AND delivered_at IS NULL`, messageID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (m *FeedbackNudger) nudge(ctx context.Context, n FeedbackNudge) bool {
	claimed, err := m.svc.store.claimFeedbackNudge(ctx, n.MessageID)
	if err != nil || !claimed {
		if err != nil {
			log.Printf("[feedback] record nudge report=%s: %v", n.ReportID, err)
		}
		return false
	}
	after := int(m.svc.now().Sub(n.At).Seconds())
	if m.push != nil {
		if devices := m.push(ctx, n); devices > 0 {
			log.Printf("[feedback] nudged tenant=%s box=%s report=%s via=push devices=%d after=%ds client=%s", n.TenantID, n.BoxID, n.ReportID, devices, after, n.Client)
			return true
		}
	}
	email := strings.TrimSpace(n.Email)
	if reason := nudgeMailSkip(m.mail != nil, n.EmailOff, email); reason != "" {
		// No phone and no email possible: the report stays marked as nudged (no endless retries), and this line records why no nudge went out.
		log.Printf("[feedback] nudge skipped tenant=%s box=%s report=%s reason=%s client=%s", n.TenantID, n.BoxID, n.ReportID, reason, n.Client)
		return false
	}
	off := m.apiURL + "/review-email/off?t=" + url.QueryEscape(m.svc.signer.MintReviewMailOffToken(n.TenantID))
	subject, body := FeedbackNudgeEmail(n.Language, n.Client, n.Name, off, int(m.after/time.Minute))
	headers := map[string]string{"List-Unsubscribe": "<" + off + ">", "List-Unsubscribe-Post": "List-Unsubscribe=One-Click"}
	if err := m.mail.SendHTMLWithHeaders(ctx, email, subject, body, headers); err != nil {
		log.Printf("[feedback] send nudge email failed tenant=%s report=%s: %v", n.TenantID, n.ReportID, err)
		return false
	}
	log.Printf("[feedback] nudged tenant=%s box=%s report=%s via=email after=%ds client=%s language=%s", n.TenantID, n.BoxID, n.ReportID, after, n.Client, n.Language)
	return true
}

// nudgeMailSkip says why no email is sent after the push reached no phone; an empty string means the email can be sent.
func nudgeMailSkip(hasMailer, off bool, email string) string {
	switch {
	case !hasMailer:
		return "no-mailer"
	case off:
		return "email-off"
	case email == "":
		return "no-email"
	case strings.HasSuffix(strings.ToLower(email), "@privaterelay.appleid.com"):
		return "apple-relay"
	}
	return ""
}

// feedbackNudgeCopy: Back says the feedback goes in by itself while that conversation is open, with %s the AI's name; Open is
// the button that opens it. The copy never asks the person to do anything.
type feedbackNudgeCopy struct{ Subject, Intro, IntroUnnamed, Back, Open, Why, Stop, Signature string }

// feedbackNudgeCopies is chosen by account language (tenants.language); accounts without a chosen language get English (same as the review email).
var feedbackNudgeCopies = map[string]feedbackNudgeCopy{
	"en": {
		Subject:      "Your feedback hasn't reached your AI yet",
		Intro:        "You sent feedback on “%s” in " + brand.Name + ". It is saved, but your AI hasn't read it yet.",
		IntroUnnamed: "You sent feedback in " + brand.Name + ". It is saved, but your AI hasn't read it yet.",
		Back:         "While the %s conversation where you asked for this version is open, your feedback goes in by itself.",
		Open:         "Open %s",
		Why:          "You are getting this because feedback you sent has waited %d minutes without reaching your AI.",
		Stop:         "Stop these emails",
		Signature:    "— " + brand.Name,
	},
	"zh-Hant": {
		Subject:      "你的回饋還沒送到 AI",
		Intro:        "你在" + brand.NameZhHant + "對「%s」送出的回饋已經存好，但 AI 還沒讀到。",
		IntroUnnamed: "你在" + brand.NameZhHant + "送出的回饋已經存好，但 AI 還沒讀到。",
		Back:         "當初請 %s 做這一版的那個對話開著時，回饋會自動送進去。",
		Open:         "打開 %s",
		Why:          "你會收到這封信，是因為你送出的回饋等了 %d 分鐘還沒送到 AI。",
		Stop:         "不要再寄這種信",
		Signature:    "—— " + brand.NameZhHant,
	},
	"ja": {
		Subject:      "フィードバックがまだ AI に届いていません",
		Intro:        brand.Name + " で「%s」に送ったフィードバックは保存されていますが、AI はまだ読んでいません。",
		IntroUnnamed: brand.Name + " で送ったフィードバックは保存されていますが、AI はまだ読んでいません。",
		Back:         "このバージョンを依頼した %s の会話が開いている間に、フィードバックは自動で届きます。",
		Open:         "%s を開く",
		Why:          "このメールは、送ったフィードバックが %d 分間 AI に届いていないためお送りしています。",
		Stop:         "このメールを停止する",
		Signature:    "—— " + brand.Name,
	},
	"ko": {
		Subject:      "피드백이 아직 AI에게 전달되지 않았어요",
		Intro:        brand.Name + "에서 ‘%s’에 보낸 피드백은 저장됐지만, AI가 아직 읽지 않았어요.",
		IntroUnnamed: brand.Name + "에서 보낸 피드백은 저장됐지만, AI가 아직 읽지 않았어요.",
		Back:         "이 버전을 요청했던 %s 대화가 열려 있는 동안 피드백이 알아서 전달돼요.",
		Open:         "%s 열기",
		Why:          "보낸 피드백이 %d분 동안 AI에게 전달되지 않아 이 메일을 보내 드려요.",
		Stop:         "이런 메일 그만 받기",
		Signature:    "— " + brand.Name,
	},
	"vi": {
		Subject:      "Phản hồi của bạn chưa đến được AI",
		Intro:        "Phản hồi bạn gửi cho “%s” trên " + brand.Name + " đã được lưu, nhưng AI chưa đọc.",
		IntroUnnamed: "Phản hồi bạn gửi trên " + brand.Name + " đã được lưu, nhưng AI chưa đọc.",
		Back:         "Khi cuộc trò chuyện %s nơi bạn đã nhờ làm phiên bản này đang mở, phản hồi sẽ tự được gửi vào.",
		Open:         "Mở %s",
		Why:          "Bạn nhận được email này vì phản hồi bạn gửi đã chờ %d phút mà chưa đến được AI.",
		Stop:         "Ngừng nhận các email này",
		Signature:    "— " + brand.Name,
	},
}

// NudgeClient returns the AI's display name for the nudge and a URL that opens it: only feedbackNudgeClients have one; others
// return empty strings (no nudge). The push (push.FeedbackWaitingMessage) also uses it for the AI's name.
func NudgeClient(client string) (name, link string) {
	switch client {
	case "chatgpt":
		return "ChatGPT", "https://chatgpt.com/"
	case "claude":
		return "Claude", "https://claude.ai/"
	}
	return "", ""
}

// FeedbackNudgeEmail builds the nudge email's subject and HTML. For a client outside feedbackNudgeClients (never nudged in
// practice) it has only the opening and closing paragraphs, without the middle sentence and button.
func FeedbackNudgeEmail(language, client, name, offURL string, afterMin int) (subject, body string) {
	c, ok := feedbackNudgeCopies[language]
	if !ok {
		c = feedbackNudgeCopies["en"]
	}
	esc := html.EscapeString
	intro := c.IntroUnnamed
	if name = strings.TrimSpace(name); name != "" {
		intro = fmt.Sprintf(c.Intro, name)
	}
	back := ""
	if clientName, link := NudgeClient(client); clientName != "" {
		back = fmt.Sprintf(`<p>%s</p><p><a href="%s" style="display:inline-block;background:#151713;color:#fff;text-decoration:none;padding:10px 20px;border-radius:8px">%s</a></p>`,
			esc(fmt.Sprintf(c.Back, clientName)), esc(link), esc(fmt.Sprintf(c.Open, clientName)))
	}
	body = fmt.Sprintf(`<div style="font-family:sans-serif;line-height:1.6;color:#222;max-width:560px">`+
		`<p>%s</p>%s<p style="color:#666">%s</p>`+
		`<p style="color:#666;font-size:13px">%s <a href="%s" style="color:#666">%s</a></p></div>`,
		esc(intro), back, esc(c.Signature), esc(fmt.Sprintf(c.Why, afterMin)), esc(offURL), esc(c.Stop))
	return c.Subject, body
}
