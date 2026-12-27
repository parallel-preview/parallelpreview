package boxes

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/lang"
)

// review_open_test.go — whether a handoff was opened (migration 103), and the reminder email for accounts with no registered phone.
// Database tests need a real Postgres (skipped when TEST_POSTGRES_URI is unset).

func insertWaitingReview(t *testing.T, h *harness, b *Box, what string) *Review {
	t.Helper()
	ctx := context.Background()
	if _, err := h.store.InsertReview(ctx, &Review{ID: NewID(), BoxID: b.ID, TenantID: b.TenantID, What: what, Screen: true}); err != nil {
		t.Fatal(err)
	}
	r, err := h.store.GetWaitingReviewByBox(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// Opening via the share link is recorded as link, the account owner opening in the app as app; only the first time is recorded. The account's handoff open history is computed from this.
func TestReviewOpenedByLinkAndAppAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "rv-open", PlanPro, 95101)
	b := h.readyBox(tenant, nil, nil)
	first := insertWaitingReview(t, h, b, "試登入頁")
	if first.OpenedAt != nil || first.OpenedVia != "" {
		t.Fatalf("a fresh handoff must not be opened yet: %+v", first)
	}
	if hist, err := h.svc.ReviewHistoryOf(ctx, b.TenantID, first.ID); err != nil || hist.OpenedAny || hist.UnopenedInARow != 0 {
		t.Fatalf("none opened yet, the fresh one does not count: %+v %v", hist, err)
	}

	token := h.svc.ReviewAccessToken(b, first)
	if code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/review-access", token, nil, nil); code != http.StatusOK {
		t.Fatalf("share link opening the handoff page: HTTP %d %s", code, body)
	}
	got, err := h.store.GetReview(ctx, b.TenantID, b.ID, first.ID)
	if err != nil || got.OpenedAt == nil || got.OpenedVia != ReviewOpenedLink {
		t.Fatalf("opening via share link must be recorded as link: %+v %v", got, err)
	}
	openedAt := *got.OpenedAt
	// The account owner opens the box later: the first time and source stay unchanged
	if code, body := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/wake", key, []byte(`{"presence":true}`), nil); code >= 400 {
		t.Fatalf("account owner opening the box: HTTP %d %s", code, body)
	}
	if again, _ := h.store.GetReview(ctx, b.TenantID, b.ID, first.ID); !again.OpenedAt.Equal(openedAt) || again.OpenedVia != ReviewOpenedLink {
		t.Fatalf("opening again must not change the first record: %+v", again)
	}

	// The next two handoffs are not opened: two unopened in a row (the fresh one not counted)
	insertWaitingReview(t, h, b, "第二版")
	third := insertWaitingReview(t, h, b, "第三版")
	if hist, err := h.svc.ReviewHistoryOf(ctx, b.TenantID, third.ID); err != nil || !hist.OpenedAny || hist.UnopenedInARow != 1 {
		t.Fatalf("first opened, second unopened, third is fresh: %+v %v", hist, err)
	}
	fourth := insertWaitingReview(t, h, b, "第四版")
	if hist, _ := h.svc.ReviewHistoryOf(ctx, b.TenantID, fourth.ID); hist.UnopenedInARow != 2 {
		t.Fatalf("second and third both unopened: %+v", hist)
	}

	// The account owner opens the box in the app: recorded on the handoff the box is waiting on, as app
	if code, body := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/wake", key, []byte(`{"presence":true}`), nil); code >= 400 {
		t.Fatalf("account owner opening the box: HTTP %d %s", code, body)
	}
	if got, _ := h.store.GetReview(ctx, b.TenantID, b.ID, fourth.ID); got.OpenedAt == nil || got.OpenedVia != ReviewOpenedApp {
		t.Fatalf("owner opening must be recorded on the waiting handoff as app: %+v", got)
	}
	if hist, _ := h.svc.ReviewHistoryOf(ctx, b.TenantID, ""); hist.UnopenedInARow != 0 {
		t.Fatalf("latest one opened, unopened streak resets: %+v", hist)
	}

	// A report on a handoff already closed is still recorded (older apps can send a report without opening first)
	if _, err := h.store.FinishReview(ctx, b, "", "", nil); err != nil {
		t.Fatal(err)
	}
	h.svc.MarkReviewOpened(ctx, b, third.ID, ReviewOpenedReport)
	if got, _ := h.store.GetReview(ctx, b.TenantID, b.ID, third.ID); got.OpenedVia != ReviewOpenedReport {
		t.Fatalf("the handoff that got a report must be recorded as report: %+v", got)
	}
}

type sentReviewMail struct {
	to, subject, body string
	headers           map[string]string
}

type fakeReviewMail struct {
	mu   sync.Mutex
	sent []sentReviewMail
}

func (f *fakeReviewMail) SendHTMLWithHeaders(_ context.Context, to, subject, html string, headers map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sentReviewMail{to, subject, html, headers})
	return nil
}

// Sent only when a handoff has gone unopened for 10 minutes and the account has no registered phone; one per account per 24 hours; not sent for accounts with a phone, employee boxes, or reminders turned off; one click in the email turns it off.
func TestReviewMailerAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	mailbox := &fakeReviewMail{}
	m := NewReviewMailer(h.svc, mailbox, 10*time.Minute, "https://api.example.com/")
	newAccount := func(id string, gh int64, email string) *Box {
		tenant, _ := seedTenant(t, h.pool, id, PlanPro, gh)
		bindMember(t, h, id)
		if _, err := h.pool.Exec(`UPDATE tenants SET email = $2, language = 'en' WHERE id = $1`, id, email); err != nil {
			t.Fatal(err)
		}
		return h.readyBox(tenant, nil, nil)
	}
	paulo := newAccount("rv-mail-paulo", 95201, "paulo@example.com")
	phone := newAccount("rv-mail-phone", 95202, "phone@example.com")
	staff := newAccount("rv-mail-staff", 95203, "staff@example.com")
	off := newAccount("rv-mail-off", 95204, "off@example.com")
	apple := newAccount("rv-mail-apple", 95205, "x1@privaterelay.appleid.com")
	for _, q := range []string{
		`INSERT INTO push_devices (token, tenant_id, platform) VALUES ('rv-mail-token', 'rv-mail-phone', 'ios')`,
		`UPDATE boxes SET employee = true WHERE tenant_id = 'rv-mail-staff'`,
		`UPDATE tenants SET review_email_off = true WHERE id = 'rv-mail-off'`,
	} {
		if _, err := h.pool.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	rev := insertWaitingReview(t, h, paulo, "Try the <b>checkout</b> page")
	for _, b := range []*Box{phone, staff, off, apple} {
		insertWaitingReview(t, h, b, "Try it")
	}

	if n := m.Sweep(ctx); n != 0 {
		t.Fatalf("nothing before 10 minutes, sent %d", n)
	}
	later := time.Now().Add(11 * time.Minute)
	h.svc.now = func() time.Time { return later }
	if n := m.Sweep(ctx); n != 1 || len(mailbox.sent) != 1 {
		t.Fatalf("only the account with no phone, not employee, not turned off, not an Apple relay address gets one email: %d %+v", n, mailbox.sent)
	}
	mail := mailbox.sent[0]
	if mail.to != "paulo@example.com" || mail.subject != reviewEmailCopies["en"].Subject {
		t.Fatalf("wrong recipient or language: %+v", mail)
	}
	for _, want := range []string{
		"https://pp.example.test/go/review?",
		"Try the &lt;b&gt;checkout&lt;/b&gt; page",
		HowItWorksURL("en"),
		"https://api.example.com/review-email/off?t=mo1.",
		"waited 10 minutes",
	} {
		if !strings.Contains(mail.body, want) {
			t.Fatalf("email is missing %q:\n%s", want, mail.body)
		}
	}
	if !strings.HasPrefix(mail.headers["List-Unsubscribe"], "<https://api.example.com/review-email/off?t=mo1.") || mail.headers["List-Unsubscribe-Post"] != "List-Unsubscribe=One-Click" {
		t.Fatalf("must carry one-click unsubscribe headers: %+v", mail.headers)
	}
	got, _ := h.store.GetReview(ctx, paulo.TenantID, paulo.ID, rev.ID)
	if got == nil {
		t.Fatal("handoff is gone")
	}
	if !strings.HasPrefix(shortTarget(t, got.ShortURL), "https://app.example.com/review/"+paulo.ID+"/"+rev.ID+"#rv1.") {
		t.Fatalf("the email's short URL must point to this handoff's sign-in-free review page: %q", got.ShortURL)
	}

	// The same handoff is not mailed again; a new handoff of the same account within 24 hours is not mailed either
	insertWaitingReview(t, h, paulo, "第二版")
	h.svc.now = func() time.Time { return later.Add(15 * time.Minute) }
	if n := m.Sweep(ctx); n != 0 {
		t.Fatalf("no second email to the same account within 24 hours, sent %d", n)
	}

	// The email's unsubscribe link: turns it off without signing in, nothing is sent afterwards
	u, err := url.Parse(strings.Trim(mail.headers["List-Unsubscribe"], "<>"))
	if err != nil {
		t.Fatal(err)
	}
	if code, body := h.call(h.rest, http.MethodGet, "/review-email/off?t="+url.QueryEscape(u.Query().Get("t")), "", nil, nil); code != http.StatusOK || !strings.Contains(body, reviewMailOffCopies["en"].Title) {
		t.Fatalf("unsubscribe: HTTP %d %s", code, body)
	}
	var mailOff bool
	if err := h.pool.QueryRow(`SELECT review_email_off FROM tenants WHERE id = $1`, paulo.TenantID).Scan(&mailOff); err != nil || !mailOff {
		t.Fatalf("unsubscribe must be recorded: %v %v", mailOff, err)
	}
	if code, _ := h.call(h.rest, http.MethodPost, "/review-email/off?t=mo1."+paulo.TenantID+".forged", "", nil, nil); code != http.StatusBadRequest {
		t.Fatalf("an unsubscribe link with a bad signature must be rejected, got HTTP %d", code)
	}
}

func TestReviewEmailCopies(t *testing.T) {
	for _, language := range append(append([]string{}, lang.Supported...), "", "fr") {
		subject, body := ReviewEmail(language, `<script>alert(1)</script>`, "https://app.example.test/review/b1/r1#rv1.x", "https://api.example.test/review-email/off?t=mo1.t1.sig", 10)
		want := language
		if _, ok := reviewEmailCopies[language]; !ok {
			want = "en"
		}
		c := reviewEmailCopies[want]
		if subject != c.Subject || !strings.Contains(body, c.Open) || !strings.Contains(body, c.Stop) || !strings.Contains(body, HowItWorksURL(want)) {
			t.Fatalf("%q must use the %s copy and canonical link: %s %s", language, want, subject, body)
		}
		if strings.Contains(body, "<script>") || !strings.Contains(body, "&lt;script&gt;") {
			t.Fatalf("AI-written text must be escaped: %s", body)
		}
		if strings.Contains(body, "%d") || strings.Contains(body, "%!") {
			t.Fatalf("minutes not filled in: %s", body)
		}
		if strings.Contains(body, "**") || !strings.Contains(body, `<strong style="white-space:nowrap">`) {
			t.Fatalf("button name must be bold and non-breaking: %s", body)
		}
	}
	for language, c := range reviewEmailCopies {
		for _, v := range []string{c.Subject, c.Intro, c.Open, c.How, c.More, c.Why, c.Stop, c.Signature} {
			if strings.TrimSpace(v) == "" {
				t.Fatalf("%s copy has an empty field: %+v", language, c)
			}
		}
	}
}

func TestReviewMailOffToken(t *testing.T) {
	signer := mustSigner()
	token := signer.MintReviewMailOffToken("tenant-a")
	if got, err := signer.VerifyReviewMailOffToken(token); err != nil || got != "tenant-a" {
		t.Fatalf("own signature must verify: %q %v", got, err)
	}
	other := strings.Replace(token, "tenant-a", "tenant-b", 1)
	for _, bad := range []string{"", "mo1.tenant-a", other, token + "x", strings.Replace(token, "mo1.", "rv1.", 1)} {
		if _, err := signer.VerifyReviewMailOffToken(bad); err == nil {
			t.Fatalf("%q must not verify", bad)
		}
	}
}
