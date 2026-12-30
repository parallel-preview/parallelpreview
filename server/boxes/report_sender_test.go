package boxes

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCleanSenderName(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"  小明  ", "小明"},
		{"Ann\n\tLee", "Ann Lee"},
		{"a\x00b", "a b"},
		{strings.Repeat("長", 50), strings.Repeat("長", senderNameMax)},
		{"", ""},
	} {
		if got := cleanSenderName(tc.in); got != tc.want {
			t.Fatalf("cleanSenderName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := guestSender(&ReportSender{Kind: SenderAccount, TenantID: "owner", GuestID: "bad id", Name: " 小明 "}); got.Kind != SenderGuest || got.TenantID != "" || got.GuestID != "" || got.Name != "小明" {
		t.Fatalf("a guest cannot claim an account: %+v", got)
	}
	if got := guestSender(nil); got.Kind != SenderGuest || got.GuestID != "" || got.Name != "" {
		t.Fatalf("a guest without details: %+v", got)
	}
}

func TestSenderNote(t *testing.T) {
	for _, tc := range []struct {
		from *ReportSender
		want string
	}{
		{nil, ""},
		{&ReportSender{Kind: SenderAccount, TenantID: "owner", Name: "Run"}, ""},
		{&ReportSender{Kind: SenderAccount, TenantID: "other", Name: "Bob"}, `Sent by "Bob", a different ParallelPreview account`},
		{&ReportSender{Kind: SenderAccount, TenantID: "other"}, "a different ParallelPreview account"},
		{&ReportSender{Kind: SenderGuest, GuestID: "g-123456789", Name: "小明"}, `a guest named "小明"`},
		{&ReportSender{Kind: SenderGuest, GuestID: "g-123456789"}, "(guest g-1234)"},
		{&ReportSender{Kind: SenderGuest}, "a guest who opened the link without signing in."},
	} {
		got := senderNote(tc.from, "owner")
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Fatalf("senderNote(%+v) = %q, want %q", tc.from, got, tc.want)
		}
	}
}

// sendFeedback sends one report: an empty token means signed out; fields are extra multipart fields (account, for the account signed in on the review link).
func sendFeedback(t *testing.T, h *harness, path, token string, report HumanReport, fields map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	if report.Notes == nil {
		report.Notes = []json.RawMessage{}
	}
	if report.Recordings == nil {
		report.Recordings = []json.RawMessage{}
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	raw, _ := json.Marshal(report)
	_ = form.WriteField("report", string(raw))
	for name, value := range fields {
		_ = form.WriteField(name, value)
	}
	_ = form.Close()
	req := httptest.NewRequest(http.MethodPost, path, &body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	out := httptest.NewRecorder()
	h.rest.ServeHTTP(out, req)
	return out
}

// keyFor is a test account's API key (recorded in testKeys by seedTenant).
func keyFor(t *testing.T, tenantID string) string {
	t.Helper()
	for key, p := range testKeys {
		if p.TenantID == tenantID {
			return key
		}
	}
	t.Fatalf("no key for %s", tenantID)
	return ""
}

func savedReport(t *testing.T, h *harness, reportID string) (HumanReport, string) {
	t.Helper()
	var raw []byte
	var text string
	if err := h.pool.QueryRow(`SELECT report, text FROM box_messages WHERE report_id=$1`, reportID).Scan(&raw, &text); err != nil {
		t.Fatalf("report %s was not stored: %v", reportID, err)
	}
	var report HumanReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	return report, text
}

func listMessages(t *testing.T, h *harness, path, token string) []messageView {
	t.Helper()
	code, body := h.call(h.rest, http.MethodGet, path, token, nil, nil)
	var got struct {
		Messages []messageView `json:"messages"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &got) != nil {
		t.Fatalf("messages %s with %q: %d %s", path, token, code, body)
	}
	return got.Messages
}

func reportIDs(msgs []messageView) []string {
	var ids []string
	for _, m := range msgs {
		if m.Report != nil {
			ids = append(ids, m.Report.ID)
		}
	}
	return ids
}

// Anyone with the link can give feedback on a design page: signed out, another account, or the drawing account; reports land under the drawing account and go back to the conversation that drew that version.
// Each records who sent it (guests cannot impersonate accounts), and the line for the AI says who; the drawing account sees the whole list, others only their own; other accounts can only read their own receipts.
func TestDesignFeedbackFromAnyoneWithTheLinkAgainstPostgres(t *testing.T) {
	h, tenant, key, _, _ := designHarness(t)
	if _, err := h.pool.Exec(`UPDATE tenants SET display_name='Run' WHERE id=$1`, tenant.TenantID); err != nil {
		t.Fatal(err)
	}
	ctx := WithAgentID(context.Background(), "designer")
	d, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, nil, DesignInput{Topic: "首頁", Spec: json.RawMessage(`{"boards":[]}`)})
	if err != nil {
		t.Fatal(err)
	}
	other, otherKey := seedTenant(t, h.pool, "design-friend", PlanFree, 9411)
	if _, err := h.pool.Exec(`UPDATE tenants SET display_name='Bob' WHERE id=$1`, other.TenantID); err != nil {
		t.Fatal(err)
	}
	path := "/v1/designs/" + d.DesignID + "/reports"
	if err := h.svc.BindFeedbackConsumer(ctx, tenant.TenantID, FeedbackConsumerBind{ConsumerID: "design-thread", ReviewID: d.ID, Host: "claude-code", Capability: "claude-channel"}); err != nil {
		t.Fatal(err)
	}
	guestA := &ReportSender{Kind: SenderAccount, TenantID: tenant.TenantID, GuestID: "a1a1a1a1a1a1", Name: "小明"}
	sent := map[string]string{}
	for _, tc := range []struct {
		id, token string
		from      *ReportSender
	}{
		{"report-guest-a", "", guestA},
		{"report-guest-b", "", &ReportSender{GuestID: "b2b2b2b2b2b2"}},
		{"report-friend", otherKey, &ReportSender{GuestID: "c3c3c3c3c3c3", Name: "冒名"}},
		{"report-owner", key, nil},
	} {
		out := sendFeedback(t, h, path, tc.token, HumanReport{ID: tc.id, ReviewID: d.ID, Text: "按鈕太小", From: tc.from}, nil)
		var res struct {
			OK           bool   `json:"ok"`
			ReceiptToken string `json:"receiptToken"`
		}
		if out.Code != http.StatusOK || json.Unmarshal(out.Body.Bytes(), &res) != nil || !res.OK || res.ReceiptToken == "" {
			t.Fatalf("%s: %d %s", tc.id, out.Code, out.Body.String())
		}
		sent[tc.id] = res.ReceiptToken
	}
	if out := sendFeedback(t, h, path, "not-a-key", HumanReport{ID: "report-bad-token", ReviewID: d.ID, Text: "x"}, nil); out.Code != http.StatusUnauthorized {
		t.Fatalf("a signed-in request with a bad token is not quietly a guest: %d %s", out.Code, out.Body.String())
	}
	if out := sendFeedback(t, h, "/v1/designs/dsg_nosuchdesign/reports", "", HumanReport{ID: "report-nowhere", ReviewID: d.ID, Text: "x"}, nil); out.Code != http.StatusNotFound {
		t.Fatalf("an unknown design: %d %s", out.Code, out.Body.String())
	}

	for id, want := range map[string]struct {
		from ReportSender
		note string
	}{
		"report-guest-a": {ReportSender{Kind: SenderGuest, GuestID: "a1a1a1a1a1a1", Name: "小明"}, `a guest named "小明"`},
		"report-guest-b": {ReportSender{Kind: SenderGuest, GuestID: "b2b2b2b2b2b2"}, "(guest b2b2b2)"},
		"report-friend":  {ReportSender{Kind: SenderAccount, TenantID: other.TenantID, Name: "Bob"}, `"Bob", a different ParallelPreview account`},
		"report-owner":   {ReportSender{Kind: SenderAccount, TenantID: tenant.TenantID, Name: "Run"}, ""},
	} {
		report, text := savedReport(t, h, id)
		if report.From == nil || *report.From != want.from {
			t.Fatalf("%s from = %+v, want %+v", id, report.From, want.from)
		}
		if !strings.Contains(text, `Feedback on draft "首頁" v1`) || (want.note == "") != !strings.Contains(text, "Sent by") || !strings.Contains(text, want.note) {
			t.Fatalf("%s text = %q", id, text)
		}
	}
	// the conversation that claims the reports knows who sent each: from is there for someone else's, not for the drawing account's own
	claimed := map[string]*ReportSender{}
	for range 4 {
		events, err := h.svc.ClaimFeedback(ctx, tenant.TenantID, "design-thread", 0)
		if err != nil || len(events) != 1 {
			t.Fatalf("claim: %+v %v", events, err)
		}
		claimed[events[0].ReportID] = events[0].From
	}
	if from := claimed["report-guest-a"]; from == nil || from.Kind != SenderGuest || from.Name != "小明" {
		t.Fatalf("guest event from = %+v", from)
	}
	if from := claimed["report-friend"]; from == nil || from.Kind != SenderAccount || from.Name != "Bob" {
		t.Fatalf("friend event from = %+v", from)
	}
	if from, ok := claimed["report-owner"]; !ok || from != nil {
		t.Fatalf("owner event from = %+v (claimed %v)", from, ok)
	}
	var tenants []string
	rows, err := h.pool.Query(`SELECT DISTINCT tenant_id FROM box_messages WHERE design_id=$1`, d.DesignID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		tenants = append(tenants, id)
	}
	rows.Close()
	if len(tenants) != 1 || tenants[0] != tenant.TenantID {
		t.Fatalf("every report is kept under the account that drew it: %v", tenants)
	}

	messages := "/v1/designs/" + d.DesignID + "/messages"
	if got := reportIDs(listMessages(t, h, messages, key)); len(got) != 4 {
		t.Fatalf("the owner sees every report: %v", got)
	}
	for _, tc := range []struct {
		token, query string
		want         []string
	}{
		{otherKey, "", []string{"report-friend"}},
		{"", "?guest=a1a1a1a1a1a1", []string{"report-guest-a"}},
		{"", "?guest=b2b2b2b2b2b2", []string{"report-guest-b"}},
		{"", "?guest=f6f6f6f6f6f6", nil},
		{"", "", nil},
	} {
		if got := reportIDs(listMessages(t, h, messages+tc.query, tc.token)); strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Fatalf("messages for %q%s = %v, want %v", tc.token, tc.query, got, tc.want)
		}
	}

	receipt := func(token, reportID string) int {
		code, _ := h.call(h.rest, http.MethodGet, "/v1/designs/"+d.DesignID+"/reports/"+reportID+"/receipt", token, nil, nil)
		return code
	}
	for _, tc := range []struct {
		token, reportID string
		want            int
	}{
		{key, "report-friend", http.StatusOK},
		{otherKey, "report-friend", http.StatusOK},
		{otherKey, "report-guest-a", http.StatusNotFound},
		{otherKey, "report-owner", http.StatusNotFound},
		{sent["report-guest-a"], "report-guest-a", http.StatusOK},
	} {
		if got := receipt(tc.token, tc.reportID); got != tc.want {
			t.Fatalf("receipt of %s: %d, want %d", tc.reportID, got, tc.want)
		}
	}

	// Signed-out voice feedback: the voice token is recorded under the drawing account
	code, body := h.call(h.rest, http.MethodPost, "/v1/designs/"+d.DesignID+"/transcription/token", "", nil, nil)
	var voice struct {
		Token string `json:"token"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &voice) != nil {
		t.Fatalf("guest voice token: %d %s", code, body)
	}
	if voiceTenant, owner, err := h.signer.VerifyTranscriptionToken(voice.Token, h.svc.now()); err != nil || voiceTenant != tenant.TenantID || owner {
		t.Fatalf("guest voice is kept under the owner: %q %v", voiceTenant, err)
	}
	if code, _ := h.call(h.rest, http.MethodPost, "/v1/designs/dsg_nosuchdesign/transcription/token", "", nil, nil); code != http.StatusNotFound {
		t.Fatalf("voice token for an unknown design: %d", code)
	}
}

// A test box handed to several people: on the same review link, after one sends feedback or marks done, the others can still open and send, and each report records who sent it;
// guests only see their own; a device signed into an account records that account; once the AI hands over the next one, the same link follows.
func TestReviewLinkCollectsFeedbackFromSeveralTestersAgainstPostgres(t *testing.T) {
	h, b, rev, token := reviewAccessFixture(t)
	ctx := context.Background()
	friend, friendKey := seedTenant(t, h.pool, "review-friend", PlanFree, 95011)
	if _, err := h.pool.Exec(`UPDATE tenants SET display_name='Bob' WHERE id=$1`, friend.TenantID); err != nil {
		t.Fatal(err)
	}
	reports := "/v1/boxes/" + b.ID + "/reports"
	first := sendFeedback(t, h, reports, token, HumanReport{ID: "tester-a", Text: "存檔沒反應", From: &ReportSender{GuestID: "a1a1a1a1a1a1", Name: "小明"}}, nil)
	if first.Code != http.StatusOK {
		t.Fatalf("first tester: %d %s", first.Code, first.Body.String())
	}
	if done, err := h.store.GetReview(ctx, b.TenantID, b.ID, rev.ID); err != nil || done.Status != ReviewDone {
		t.Fatalf("the first report ends the round for the AI: %+v %v", done, err)
	}
	// The second tester with the same link: can still open, talk and send
	if code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/review-access", token, nil, nil); code != http.StatusOK || !strings.Contains(body, rev.ID) {
		t.Fatalf("the link closed for the next tester: %d %s", code, body)
	}
	if code, _ := h.call(h.rest, http.MethodPost, "/v1/transcription/token", token, nil, nil); code != http.StatusOK {
		t.Fatalf("the next tester cannot talk: %d", code)
	}
	if out := sendFeedback(t, h, reports, token, HumanReport{ID: "tester-b", Text: "字太小", From: &ReportSender{GuestID: "b2b2b2b2b2b2"}}, nil); out.Code != http.StatusOK {
		t.Fatalf("second tester: %d %s", out.Code, out.Body.String())
	}
	// The third marks done, the fourth (signed into their own account) adds more later; all count
	if code, body := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/review/done", token, []byte(`{}`), nil); code != http.StatusOK {
		t.Fatalf("finishing a round someone already finished: %d %s", code, body)
	}
	if out := sendFeedback(t, h, reports, token, HumanReport{ID: "tester-d", Text: "登入後看到", From: &ReportSender{GuestID: "d4d4d4d4d4d4", Name: "冒名"}}, map[string]string{"account": friendKey}); out.Code != http.StatusOK {
		t.Fatalf("signed-in tester: %d %s", out.Code, out.Body.String())
	}
	if out := sendFeedback(t, h, reports, token, HumanReport{ID: "tester-e", Text: "壞的帳號", From: &ReportSender{GuestID: "e5e5e5e5e5e5"}}, map[string]string{"account": "not-a-key"}); out.Code != http.StatusOK {
		t.Fatalf("a tester with a stale account token is a guest: %d %s", out.Code, out.Body.String())
	}
	for id, want := range map[string]ReportSender{
		"tester-a": {Kind: SenderGuest, GuestID: "a1a1a1a1a1a1", Name: "小明"},
		"tester-b": {Kind: SenderGuest, GuestID: "b2b2b2b2b2b2"},
		"tester-d": {Kind: SenderAccount, TenantID: friend.TenantID, Name: "Bob"},
		"tester-e": {Kind: SenderGuest, GuestID: "e5e5e5e5e5e5"},
	} {
		report, text := savedReport(t, h, id)
		if report.From == nil || *report.From != want || report.ReviewID != rev.ID || !strings.Contains(text, "Sent by") {
			t.Fatalf("%s: from=%+v review=%s text=%q", id, report.From, report.ReviewID, text)
		}
	}
	// Guests see only the AI side and their own reports; the account owner sees everything
	messages := "/v1/boxes/" + b.ID + "/messages"
	if got := reportIDs(listMessages(t, h, messages+"?guest=b2b2b2b2b2b2", token)); strings.Join(got, ",") != "tester-b" {
		t.Fatalf("a tester sees others' reports: %v", got)
	}
	if got := reportIDs(listMessages(t, h, messages, token)); len(got) != 0 {
		t.Fatalf("a guest without an id sees reports: %v", got)
	}
	if got := reportIDs(listMessages(t, h, messages, keyFor(t, b.TenantID))); len(got) != 4 {
		t.Fatalf("the owner sees every tester's report: %v", got)
	}
	// The AI handed over the next one: the same link opens the new one
	next := &Review{ID: NewID(), BoxID: b.ID, TenantID: b.TenantID, What: "next version", Screen: true}
	if _, err := h.store.InsertReview(ctx, next); err != nil {
		t.Fatal(err)
	}
	if _, got, err := h.svc.AuthorizeReviewAccessToken(ctx, b.ID, token); err != nil || got.ID != next.ID {
		t.Fatalf("the link did not follow to the next version: %v", err)
	}
}
