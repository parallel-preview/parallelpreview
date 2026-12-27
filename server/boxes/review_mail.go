package boxes

import (
	"context"
	"fmt"
	"html"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/parallel-preview/parallelpreview/server/brand"
)

// review_mail.go — when a hand-over has waited a while unopened and the account has no registered phone (so gets no push), send a reminder to the account's email.
//
// Why: accounts that use ParallelPreview only from the AI side have no phone app and get no push, so they would not know the AI handed something over.
// Rules: mail only when a hand-over is still unopened after REVIEW_EMAIL_AFTER_MIN minutes, at most one per account per 24 hours, with a one-click off in the mail (tenants.review_email_off).
// Employee boxes are not mailed (the hosted version notifies those hand-overs itself), nor are Apple private relay addresses (they bounce unless forwarding is registered).
// Runs only on the leader (control-singletons), sweeping every minute; enabled only when REVIEW_EMAIL_AFTER_MIN is set.

// ReviewMailSender is the mail-sending side (mail.SES).
type ReviewMailSender interface {
	SendHTMLWithHeaders(ctx context.Context, to, subject, html string, headers map[string]string) error
}

const (
	// reviewMailEvery is the minimum gap between two reminder mails to the same account.
	reviewMailEvery = 24 * time.Hour
	// reviewMailMaxAge is how old a hand-over can be and still be mailed: when the rule is first switched on, hand-overs left unopened for days are not mailed retroactively.
	reviewMailMaxAge = 24 * time.Hour
)

type ReviewMailer struct {
	svc   *Service
	mail  ReviewMailSender
	after time.Duration
	// apiURL is control's public URL (CONTROL_URL): unsubscribe links point back here.
	apiURL string
}

func NewReviewMailer(svc *Service, mail ReviewMailSender, after time.Duration, apiURL string) *ReviewMailer {
	return &ReviewMailer{svc: svc, mail: mail, after: after, apiURL: strings.TrimRight(apiURL, "/")}
}

func (m *ReviewMailer) Run(ctx context.Context) {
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

// Sweep sends this round's reminder mails and returns how many were sent.
func (m *ReviewMailer) Sweep(ctx context.Context) int {
	due, err := m.svc.store.reviewMailsDue(ctx, m.after, m.svc.now())
	if err != nil {
		log.Printf("[review] find hand-overs due a reminder mail: %v", err)
		return 0
	}
	sent := 0
	for _, d := range due {
		if m.send(ctx, d) {
			sent++
		}
	}
	return sent
}

// reviewMailDue is a hand-over due a reminder mail, with the account's email and language.
type reviewMailDue struct {
	review   *Review
	email    string
	language string
}

// reviewMailsDue picks one per account: still waiting, unopened, not yet mailed, waiting at least after (and less than reviewMailMaxAge),
// account has no registered phone, nothing mailed in 24 hours, reminders not turned off; with several per account, the newest one.
func (s *Store) reviewMailsDue(ctx context.Context, after time.Duration, now time.Time) ([]reviewMailDue, error) {
	cols := strings.Split(reviewCols, ", ")
	for i, c := range cols {
		cols[i] = "r." + c
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT ON (r.tenant_id) `+strings.Join(cols, ", ")+`, t.email, t.language
		FROM reviews r JOIN tenants t ON t.id = r.tenant_id JOIN boxes b ON b.id = r.box_id
		WHERE r.status = 'waiting' AND r.opened_at IS NULL AND r.emailed_at IS NULL
			AND r.created_at <= $1 AND r.created_at > $2
			AND NOT b.employee AND NOT t.review_email_off
			AND t.email <> '' AND lower(t.email) NOT LIKE '%@privaterelay.appleid.com'
			AND NOT EXISTS (SELECT 1 FROM push_devices d WHERE d.tenant_id = r.tenant_id)
			AND NOT EXISTS (SELECT 1 FROM reviews e WHERE e.tenant_id = r.tenant_id AND e.emailed_at > $3)
		ORDER BY r.tenant_id, r.created_at DESC
		LIMIT 100`, now.Add(-after), now.Add(-reviewMailMaxAge), now.Add(-reviewMailEvery))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []reviewMailDue
	for rows.Next() {
		var d reviewMailDue
		var email, language string
		r, err := scanReview(scanTail{rows, []any{&email, &language}})
		if err != nil {
			return nil, err
		}
		d.review, d.email, d.language = r, email, language
		out = append(out, d)
	}
	return out, rows.Err()
}

// scanTail lets scanReview read the review's columns and then read the extra selected columns into tail.
type scanTail struct {
	row  interface{ Scan(...any) error }
	tail []any
}

func (t scanTail) Scan(dest ...any) error { return t.row.Scan(append(dest, t.tail...)...) }

// claimReviewMail claims this hand-over's reminder mail: only if not yet mailed, still waiting and unopened (recorded before sending, so a failed send is not retried and it never mails repeatedly).
func (s *Store) claimReviewMail(ctx context.Context, reviewID string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE reviews SET emailed_at = now()
		WHERE id = $1 AND emailed_at IS NULL AND opened_at IS NULL AND status = 'waiting'`, reviewID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (m *ReviewMailer) send(ctx context.Context, d reviewMailDue) bool {
	r := d.review
	b, err := m.svc.store.Get(ctx, r.BoxID)
	if err != nil {
		log.Printf("[review] reminder mail: read box box=%s review=%s: %v", r.BoxID, r.ID, err)
		return false
	}
	open, err := m.svc.ReviewShareURL(ctx, b, r)
	if err != nil {
		log.Printf("[review] reminder mail: build hand-over link review=%s: %v", r.ID, err)
		return false
	}
	if open == "" {
		return false
	}
	claimed, err := m.svc.store.claimReviewMail(ctx, r.ID)
	if err != nil || !claimed {
		if err != nil {
			log.Printf("[review] reminder mail: record sending review=%s: %v", r.ID, err)
		}
		return false
	}
	off := m.apiURL + "/review-email/off?t=" + url.QueryEscape(m.svc.signer.MintReviewMailOffToken(r.TenantID))
	subject, body := ReviewEmail(d.language, r.What, open, off, int(m.after/time.Minute))
	headers := map[string]string{"List-Unsubscribe": "<" + off + ">", "List-Unsubscribe-Post": "List-Unsubscribe=One-Click"}
	if err := m.mail.SendHTMLWithHeaders(ctx, strings.TrimSpace(d.email), subject, body, headers); err != nil {
		log.Printf("[review] sending reminder mail failed tenant=%s review=%s: %v", r.TenantID, r.ID, err)
		return false
	}
	log.Printf("[review] emailed tenant=%s box=%s review=%s after=%ds language=%s", r.TenantID, r.BoxID, r.ID, int(m.svc.now().Sub(r.CreatedAt).Seconds()), d.language)
	return true
}

type reviewEmailCopy struct{ Subject, Intro, Open, How, More, Why, Stop, Signature string }

// reviewEmailCopies is chosen by the account language (tenants.language); accounts without a chosen language get English.
// Button names (Laser pointer, Ask AI to fix) match the app's wording; the full how-to is only at HowItWorksURL, with one sentence here.
var reviewEmailCopies = map[string]reviewEmailCopy{
	"en": {
		Subject:   "Your AI is waiting for you to try something",
		Intro:     "Your AI handed you a version to try in " + brand.Name + ". Here is what it asks you to check:",
		Open:      "Open and try it",
		How:       "It opens on your phone or computer, with no sign-in. Try it the way a user would; wherever something is off, point at it with the **Laser pointer** and say what you see, then press **Ask AI to fix**. Your feedback goes back to the AI conversation that made it.",
		More:      "How " + brand.Name + " works",
		Why:       "You are getting this because something your AI handed over in your " + brand.Name + " account has waited %d minutes without being opened, and no phone app is signed in to notify you. We send at most one of these a day.",
		Stop:      "Stop these emails",
		Signature: "— " + brand.Name,
	},
	"zh-Hant": {
		Subject:   "你的 AI 交了一版給你試，還沒有人打開",
		Intro:     "你的 AI 在" + brand.NameZhHant + "交了一版給你試，它請你看這些：",
		Open:      "打開來試",
		How:       "手機或電腦都能開，不用登入。像使用者一樣試；哪裡不對，就用「**雷射筆**」指著那裡講你看到什麼，再按「**交給 AI 改**」。你的回饋會回到做出這一版的 AI 對話。",
		More:      brand.NameZhHant + "怎麼用",
		Why:       "你會收到這封信，是因為你帳號裡 AI 交給你的東西等了 %d 分鐘還沒有人打開，而且沒有登入的手機 App 可以通知你。這種信一天最多一封。",
		Stop:      "不要再寄這種信",
		Signature: "—— " + brand.NameZhHant,
	},
	"ja": {
		Subject:   "AI が試してほしいものを渡しています",
		Intro:     "あなたの AI が " + brand.Name + " で試してほしいバージョンを渡しました。確認してほしいこと：",
		Open:      "開いて試す",
		How:       "スマートフォンでもパソコンでも、ログインなしで開けます。ユーザーとして試し、おかしいところは「**レーザーポインター**」で指して見えていることを話し、「**AI に修正を依頼**」を押してください。フィードバックは、これを作った AI の会話に戻ります。",
		More:      brand.Name + " の使い方",
		Why:       "このメールは、あなたのアカウントで AI が渡したものが %d 分間開かれておらず、通知を受け取れるスマートフォンのアプリにログインしていないためお送りしています。お送りするのは 1 日 1 通までです。",
		Stop:      "このメールを停止する",
		Signature: "—— " + brand.Name,
	},
	"ko": {
		Subject:   "AI가 체험해 볼 버전을 전달했어요",
		Intro:     "회원님의 AI가 " + brand.Name + "에서 체험해 볼 버전을 전달했어요. AI가 확인을 부탁한 내용이에요:",
		Open:      "열어서 체험하기",
		How:       "휴대폰이나 컴퓨터에서 로그인 없이 열려요. 실제 사용자처럼 써 보고, 이상한 곳이 있으면 **레이저 포인터**로 그곳을 가리키며 보이는 것을 말한 다음 **AI에게 수정 요청**을 눌러 주세요. 피드백은 이 버전을 만든 AI 대화로 돌아가요.",
		More:      brand.Name + " 사용 방법",
		Why:       "회원님의 " + brand.Name + " 계정에서 AI가 전달한 버전이 %d분 동안 열리지 않았고, 알림을 받을 수 있는 휴대폰 앱에 로그인되어 있지 않아 이 메일을 보내 드려요. 이 메일은 하루에 최대 한 통만 보내요.",
		Stop:      "이런 메일 그만 받기",
		Signature: "— " + brand.Name,
	},
	"vi": {
		Subject:   "AI của bạn đã bàn giao một phiên bản để bạn dùng thử",
		Intro:     "AI của bạn đã bàn giao một phiên bản để bạn dùng thử trên " + brand.Name + ". Đây là những gì AI nhờ bạn kiểm tra:",
		Open:      "Mở và dùng thử",
		How:       "Mở được trên điện thoại hoặc máy tính, không cần đăng nhập. Hãy dùng thử như một người dùng thật; chỗ nào chưa ổn, dùng **Bút laser** chỉ vào đó và nói điều bạn thấy, rồi nhấn **Nhờ AI sửa**. Phản hồi của bạn sẽ quay về cuộc trò chuyện AI đã làm ra phiên bản này.",
		More:      "Cách dùng " + brand.Name,
		Why:       "Bạn nhận được email này vì một phiên bản AI bàn giao trong tài khoản " + brand.Name + " của bạn đã chờ %d phút mà chưa được mở, và không có ứng dụng điện thoại nào đăng nhập để thông báo cho bạn. Mỗi ngày chúng tôi gửi tối đa một email như thế này.",
		Stop:      "Ngừng nhận các email này",
		Signature: "— " + brand.Name,
	},
}

// ReviewEmail builds the reminder mail's subject and HTML: the AI's text (the card's words) in a blockquote, then an open button, one line on giving feedback, the how-it-works link,
// the signature, and finally why it was received and how to unsubscribe. **Button names** in the copy are printed bold and unbroken so they stand out.
func ReviewEmail(language, what, openURL, offURL string, afterMin int) (subject, body string) {
	c, ok := reviewEmailCopies[language]
	if !ok {
		c = reviewEmailCopies["en"]
		language = "en"
	}
	esc := html.EscapeString
	body = fmt.Sprintf(`<div style="font-family:sans-serif;line-height:1.6;color:#222;max-width:560px">`+
		`<p>%s</p>`+
		`<blockquote style="border-left:3px solid #ddd;margin:0 0 16px;padding-left:12px;color:#444;white-space:pre-wrap">%s</blockquote>`+
		`<p><a href="%s" style="display:inline-block;background:#151713;color:#fff;text-decoration:none;padding:10px 20px;border-radius:8px">%s</a></p>`+
		`<p>%s</p>`+
		`<p><a href="%s" style="color:#2F5884">%s</a></p>`+
		`<p style="color:#666">%s</p>`+
		`<p style="color:#666;font-size:13px">%s <a href="%s" style="color:#666">%s</a></p></div>`,
		esc(c.Intro), esc(what), esc(openURL), esc(c.Open), boldMarks(esc(c.How)), esc(HowItWorksURL(language)), esc(c.More),
		esc(c.Signature), esc(fmt.Sprintf(c.Why, afterMin)), esc(offURL), esc(c.Stop))
	return c.Subject, body
}

// boldMarks turns paired **...** in already-escaped copy into unbroken bold text.
func boldMarks(s string) string {
	parts := strings.Split(s, "**")
	var b strings.Builder
	for i, part := range parts {
		if i%2 == 1 && i < len(parts)-1 {
			b.WriteString(`<strong style="white-space:nowrap">` + part + `</strong>`)
			continue
		}
		if i > 0 && i%2 == 1 {
			b.WriteString("**")
		}
		b.WriteString(part)
	}
	return b.String()
}

type reviewMailOffCopy struct{ Title, Body, Invalid string }

var reviewMailOffCopies = map[string]reviewMailOffCopy{
	"en": {
		Title:   "These emails are off",
		Body:    "You will no longer get emails about things your AI handed over that nobody has opened. They still show under Ready for you in the " + brand.Name + " app.",
		Invalid: "This link is not valid.",
	},
	"zh-Hant": {
		Title:   "已經不會再寄這種信",
		Body:    "之後 AI 交給你的東西沒人打開時，不會再寄信給你。交件照樣會出現在" + brand.NameZhHant + " App 的「待驗收」。",
		Invalid: "這個連結無效。",
	},
	"ja": {
		Title:   "このメールを停止しました",
		Body:    "AI が渡したものが開かれていないときのメールは、今後お送りしません。渡されたものは引き続き " + brand.Name + " アプリの「確認待ち」に表示されます。",
		Invalid: "このリンクは無効です。",
	},
	"ko": {
		Title:   "이런 메일을 더 이상 보내지 않아요",
		Body:    "AI가 전달한 버전이 열리지 않았을 때 보내던 메일을 이제 보내지 않아요. 전달된 버전은 계속 " + brand.Name + " 앱의 ‘검수 대기’에 표시돼요.",
		Invalid: "유효하지 않은 링크예요.",
	},
	"vi": {
		Title:   "Đã ngừng gửi các email này",
		Body:    "Từ nay bạn sẽ không nhận email khi những gì AI bàn giao chưa được mở. Các bản bàn giao vẫn hiển thị trong mục “Chờ bạn kiểm tra” của ứng dụng " + brand.Name + ".",
		Invalid: "Liên kết này không hợp lệ.",
	},
}

// reviewMailOff is the mail's "stop sending" link: GET (a person clicking) and POST (the mailbox's one-click unsubscribe, RFC 8058) both turn off this account's hand-over reminders.
// No sign-in: the token can only turn off this one account's reminders (Signer.MintReviewMailOffToken).
func (a *REST) reviewMailOff(c *gin.Context) {
	tenantID, err := a.svc.signer.VerifyReviewMailOffToken(c.Query("t"))
	if err != nil {
		c.Data(http.StatusBadRequest, "text/html; charset=utf-8", []byte(reviewMailOffPage("en", false, a.svc.appURL)))
		return
	}
	ctx := c.Request.Context()
	if _, err := a.svc.store.db.ExecContext(ctx, `UPDATE tenants SET review_email_off = true WHERE id = $1`, tenantID); err != nil {
		WriteError(c, err)
		return
	}
	log.Printf("[review] email off tenant=%s", tenantID)
	language, err := a.svc.store.TenantLanguage(ctx, tenantID)
	if err != nil {
		language = "en"
	}
	c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(reviewMailOffPage(language, true, a.svc.appURL)))
}

// reviewMailOffPage is the page returned after unsubscribing (appURL is the app's URL for the environment).
func reviewMailOffPage(language string, ok bool, appURL string) string {
	c, found := reviewMailOffCopies[language]
	if !found {
		c = reviewMailOffCopies["en"]
	}
	esc := html.EscapeString
	if !ok {
		return `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">` +
			`<body style="font-family:sans-serif;max-width:560px;margin:48px auto;padding:0 16px;color:#222"><p>` + esc(c.Invalid) + `</p></body>`
	}
	return `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">` +
		`<title>` + esc(c.Title) + `</title>` +
		`<body style="font-family:sans-serif;line-height:1.6;max-width:560px;margin:48px auto;padding:0 16px;color:#222">` +
		`<h1 style="font-size:20px">` + esc(c.Title) + `</h1><p>` + esc(c.Body) + `</p>` +
		`<p><a href="` + esc(appURL) + `">` + esc(strings.TrimPrefix(appURL, "https://")) + `</a></p></body>`
}
