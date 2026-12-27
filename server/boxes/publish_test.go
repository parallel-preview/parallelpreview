package boxes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/ai"
)

// fakePublishBackend records holds, payouts and refunds; the model answers with answer.
type fakePublishBackend struct {
	mu      sync.Mutex
	ops     []string
	balance map[string]int
	answer  string
	prompts []ai.Request
	// answerFor, when non-nil, answers per request (AI testers and the review twin ask several kinds at once).
	answerFor func(req ai.Request) string
}

func (f *fakePublishBackend) EscrowHold(ctx context.Context, poster, requestID, holdID string, amount int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.balance[poster] < amount {
		return &ai.StatusError{Status: http.StatusConflict}
	}
	f.balance[poster] -= amount
	f.ops = append(f.ops, fmt.Sprintf("hold %s %d", poster, amount))
	return nil
}

func (f *fakePublishBackend) EscrowRelease(ctx context.Context, poster, taker, requestID, applicationID string, amount int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.balance[taker] += amount
	f.ops = append(f.ops, fmt.Sprintf("release %s %d", taker, amount))
	return nil
}

func (f *fakePublishBackend) EscrowRefund(ctx context.Context, poster, requestID, refundID string, amount int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.balance[poster] += amount
	f.ops = append(f.ops, fmt.Sprintf("refund %s %d", poster, amount))
	return nil
}

func (f *fakePublishBackend) Prompt(ctx context.Context, member string, req ai.Request) (*ai.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prompts = append(f.prompts, req)
	if f.answerFor != nil {
		return &ai.Result{Content: f.answerFor(req), Model: "fake-" + req.Model}, nil
	}
	return &ai.Result{Content: f.answer, Model: "fake-vision"}, nil
}

func (f *fakePublishBackend) ResolveMember(ctx context.Context, token string) (string, error) {
	if token == "tester-member-token" {
		return "member-tester", nil
	}
	return "", errors.New("denied")
}

func publishFixture(t *testing.T) (*harness, *Box, *Review, *fakePublishBackend, string) {
	t.Helper()
	h, b, rev, _ := reviewAccessFixture(t)
	if _, err := h.pool.Exec(`INSERT INTO member_bindings(tenant_id, member_id) VALUES($1, 'member-owner')`, b.TenantID); err != nil {
		t.Fatal(err)
	}
	backend := &fakePublishBackend{balance: map[string]int{"member-owner": 1000},
		answer: "```json\n{\"findings\":[{\"text\":\"日期要往右滑才看得到週六\",\"image\":\"IMG 1\"},{\"text\":\"按了預約沒反應\",\"image\":\"\"}]}\n```"}
	h.svc.publish, h.svc.ai = backend, backend
	if h.svc.cipher == nil {
		c, err := NewCipher(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
		if err != nil {
			t.Fatal(err)
		}
		h.svc.cipher = c
	}
	return h, b, rev, backend, keyFor(t, b.TenantID)
}

type publishOut struct {
	Publish *publishView `json:"publish"`
	Testers []testerView `json:"testers"`
}

func putPublish(t *testing.T, h *harness, b *Box, owner, settings string) (int, publishOut) {
	t.Helper()
	code, body := h.call(h.rest, http.MethodPut, "/v1/boxes/"+b.ID+"/publish", owner, []byte(settings), nil)
	var out publishOut
	if code == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatal(err)
		}
	}
	return code, out
}

func getPublishView(t *testing.T, h *harness, b *Box, owner string) publishOut {
	t.Helper()
	code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/publish", owner, nil, nil)
	var out publishOut
	if code != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil {
		t.Fatalf("publish view: %d %s", code, body)
	}
	return out
}

func linkToken(t *testing.T, link string) string {
	t.Helper()
	_, token, ok := strings.Cut(shortTarget(t, link), "#")
	if !ok || !strings.HasPrefix(token, publishAccessTokenVersion+".") {
		t.Fatalf("publish link without a pb1 token: %q", link)
	}
	return token
}

func waitTester(t *testing.T, h *harness, tenantID, testerID, status string) *PublishTester {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		tester, err := h.store.GetPublishTester(context.Background(), tenantID, testerID)
		if err != nil {
			t.Fatal(err)
		}
		if tester.Status == status {
			return tester
		}
		if time.Now().After(deadline) {
			t.Fatalf("tester %s stayed %s (%s), want %s", testerID, tester.Status, tester.Error, status)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestPublishLinkKeepsTesterReportsForTheOwnerAgainstPostgres(t *testing.T) {
	h, b, rev, backend, owner := publishFixture(t)
	ctx := context.Background()
	code, out := putPublish(t, h, b, owner, `{"humans":2,"rewardKind":"none","rewardAmount":0,"ais":0,"aiAuto":false,"reportMode":"pick"}`)
	if code != http.StatusOK || out.Publish == nil || out.Publish.Link == "" {
		t.Fatalf("publish: %d %+v", code, out)
	}
	token := linkToken(t, out.Publish.Link)
	// What the poster shares is a short link: created under their linked member account, and looking again returns the same link
	if short, _ := url.Parse(out.Publish.Link); short.Query().Get("member") != "member-owner" || short.Query().Get("key") != "publish:"+out.Publish.ID {
		t.Fatalf("publish short link: %q", out.Publish.Link)
	}
	if p, err := h.store.LatestPublish(ctx, b.TenantID, b.ID); err != nil || p.ShortURL != out.Publish.Link {
		t.Fatalf("the short link is kept with the publish: %+v %v", p, err)
	}
	// A tester opens it: sees this item and the open spots
	code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/review-access", token, nil, nil)
	if code != http.StatusOK || !strings.Contains(body, rev.ID) || !strings.Contains(body, `"slotsLeft":2`) || !strings.Contains(body, `"rewardKind":"none"`) {
		t.Fatalf("tester page: %d %s", code, body)
	}
	if code, _ := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/review/done", token, []byte(`{}`), nil); code != http.StatusForbidden {
		t.Fatalf("a tester passed the owner's version: %d", code)
	}
	if code, _ := h.call(h.rest, http.MethodPost, "/v1/transcription/token", token, nil, nil); code != http.StatusOK {
		t.Fatalf("a tester cannot talk: %d", code)
	}
	reports := "/v1/boxes/" + b.ID + "/reports"
	sent := sendFeedback(t, h, reports, token, HumanReport{ID: "pub-tester-a", Text: "找週六的課找很久", From: &ReportSender{GuestID: "a1a1a1a1a1a1", Name: "小林"}}, nil)
	if sent.Code != http.StatusOK {
		t.Fatalf("tester report: %d %s", sent.Code, sent.Body.String())
	}
	var receipt struct {
		TesterID string `json:"testerId"`
		Claim    string `json:"claim"`
	}
	if json.Unmarshal(sent.Body.Bytes(), &receipt) != nil || receipt.TesterID == "" || receipt.Claim == "" {
		t.Fatalf("tester receipt: %s", sent.Body.String())
	}
	// Reported to the poster: does not close the handover and does not enter the AI's messages
	if still, err := h.store.GetReview(ctx, b.TenantID, b.ID, rev.ID); err != nil || still.Status != ReviewWaiting {
		t.Fatalf("a tester report closed the review: %+v %v", still, err)
	}
	if got := reportIDs(listMessages(t, h, "/v1/boxes/"+b.ID+"/messages", owner)); len(got) != 0 {
		t.Fatalf("tester reports leaked into the AI conversation: %v", got)
	}
	var sender string
	if err := h.pool.QueryRow(`SELECT sender FROM box_messages WHERE report_id='pub-tester-a'`).Scan(&sender); err != nil || sender != SenderTester {
		t.Fatalf("tester report stored as %q: %v", sender, err)
	}
	// Summarized: two points; the first is accepted without an image (the report had none attached)
	waitTester(t, h, b.TenantID, receipt.TesterID, TesterReady)
	view := getPublishView(t, h, b, owner)
	if view.Publish.HumansDone != 1 || len(view.Testers) != 1 || len(view.Testers[0].Findings) != 2 || view.Testers[0].Name != "小林" {
		t.Fatalf("owner view: %+v", view)
	}
	if len(backend.prompts) != 1 || !strings.Contains(backend.prompts[0].Prompt, "找週六的課找很久") || !strings.Contains(backend.prompts[0].SystemPrompt, "Traditional Chinese") {
		t.Fatalf("organizer prompt: %+v", backend.prompts)
	}
	// The same person sends again: appended to their entry without taking another spot, both are summarized, and the raw reports are kept in order
	again := sendFeedback(t, h, reports, token, HumanReport{ID: "pub-tester-a2", Text: "補一句", From: &ReportSender{GuestID: "a1a1a1a1a1a1"}}, nil)
	var againReceipt struct {
		TesterID string `json:"testerId"`
		Claim    string `json:"claim"`
	}
	if again.Code != http.StatusOK || json.Unmarshal(again.Body.Bytes(), &againReceipt) != nil || againReceipt != receipt {
		t.Fatalf("same tester again: %d %s", again.Code, again.Body.String())
	}
	if done := waitTester(t, h, b.TenantID, receipt.TesterID, TesterReady); done.Organized != 2 || len(done.ReportIDs) != 2 {
		t.Fatalf("second report not organized: %+v", done)
	}
	if view := getPublishView(t, h, b, owner); view.Publish.HumansDone != 1 || len(view.Testers) != 1 || len(view.Testers[0].Findings) != 4 || len(backend.prompts) != 2 {
		t.Fatalf("one person sent twice: %+v (%d prompts)", view, len(backend.prompts))
	}
	code, body = h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/publish/testers/"+receipt.TesterID+"/reports", owner, nil, nil)
	var raw struct {
		Reports []HumanReport `json:"reports"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &raw) != nil || len(raw.Reports) != 2 || raw.Reports[0].ID != "pub-tester-a" || raw.Reports[1].ID != "pub-tester-a2" {
		t.Fatalf("raw reports: %d %s", code, body)
	}
	// The second person fills the last spot, the third is blocked
	if out := sendFeedback(t, h, reports, token, HumanReport{ID: "pub-tester-b", Text: "字太小", From: &ReportSender{GuestID: "b2b2b2b2b2b2"}}, nil); out.Code != http.StatusOK {
		t.Fatalf("second tester: %d %s", out.Code, out.Body.String())
	}
	if out := sendFeedback(t, h, reports, token, HumanReport{ID: "pub-tester-c", Text: "沒名額了", From: &ReportSender{GuestID: "c3c3c3c3c3c3"}}, nil); out.Code != http.StatusConflict {
		t.Fatalf("a third tester took a place that is not there: %d %s", out.Code, out.Body.String())
	}
	// Someone holding the link cannot see the published test and cannot change it
	if code, _ := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/publish", token, nil, nil); code != http.StatusForbidden {
		t.Fatalf("a tester read the owner's results: %d", code)
	}
	// A new version is handed over: the same link follows the new version
	next := &Review{ID: NewID(), BoxID: b.ID, TenantID: b.TenantID, What: "next version", Screen: true}
	if _, err := h.store.InsertReview(ctx, next); err != nil {
		t.Fatal(err)
	}
	if code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/review-access", token, nil, nil); code != http.StatusOK || !strings.Contains(body, next.ID) {
		t.Fatalf("the test link stayed on the old version: %d %s", code, body)
	}
	// Closed: the link stops working
	if code, _ := h.call(h.rest, http.MethodDelete, "/v1/boxes/"+b.ID+"/publish", owner, nil, nil); code != http.StatusOK {
		t.Fatalf("close: %d", code)
	}
	if code, _ := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/review-access", token, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("a closed test link still opens: %d", code)
	}
}

func TestPublishPointsRewardHoldReleaseRefundAgainstPostgres(t *testing.T) {
	h, b, _, backend, owner := publishFixture(t)
	if code, _ := putPublish(t, h, b, owner, `{"humans":20,"rewardKind":"points","rewardAmount":100,"ais":0,"aiAuto":false,"reportMode":"pick"}`); code != http.StatusPaymentRequired {
		t.Fatalf("published without enough points: %d", code)
	}
	if n := len(backend.ops); n != 0 {
		t.Fatalf("a refused publish still moved points: %v", backend.ops)
	}
	code, out := putPublish(t, h, b, owner, `{"humans":3,"rewardKind":"points","rewardAmount":100,"ais":0,"aiAuto":false,"reportMode":"pick"}`)
	if code != http.StatusOK || backend.balance["member-owner"] != 700 {
		t.Fatalf("hold 3 × 100: %d %v", code, backend.ops)
	}
	token := linkToken(t, out.Publish.Link)
	reports := "/v1/boxes/" + b.ID + "/reports"
	claims := map[string]string{}
	var ids []string
	for _, g := range []string{"a1a1a1a1a1a1", "b2b2b2b2b2b2"} {
		sent := sendFeedback(t, h, reports, token, HumanReport{ID: "pts-" + g, Text: "回報 " + g, From: &ReportSender{GuestID: g}}, nil)
		var r struct {
			TesterID string `json:"testerId"`
			Claim    string `json:"claim"`
		}
		if sent.Code != http.StatusOK || json.Unmarshal(sent.Body.Bytes(), &r) != nil {
			t.Fatalf("report %s: %d %s", g, sent.Code, sent.Body.String())
		}
		claims[r.TesterID] = r.Claim
		ids = append(ids, r.TesterID)
	}
	accepted, rejected := ids[0], ids[1]
	// The same person sending again is still the same tester with the same claim code: accepting pays out only once
	again := sendFeedback(t, h, reports, token, HumanReport{ID: "pts-a1a1a1a1a1a1-2", Text: "再補", From: &ReportSender{GuestID: "a1a1a1a1a1a1"}}, nil)
	if again.Code != http.StatusOK || !strings.Contains(again.Body.String(), accepted) || !strings.Contains(again.Body.String(), claims[accepted]) {
		t.Fatalf("the same person became another tester: %d %s", again.Code, again.Body.String())
	}
	decide := func(id string, accept bool) int {
		code, _ := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/publish/testers/"+id+"/decision", owner, []byte(fmt.Sprintf(`{"accept":%v}`, accept)), nil)
		return code
	}
	// Accepted: the tester has not signed in to claim it yet, so nothing is paid out yet
	if code := decide(accepted, true); code != http.StatusOK || backend.balance["member-tester"] != 0 {
		t.Fatalf("accept before claim: %d %v", code, backend.ops)
	}
	// A wrong claim code cannot claim; with the right one and signed in, it pays out
	claimPath := "/v1/boxes/" + b.ID + "/publish/testers/" + accepted + "/claim"
	if code, _ := h.call(h.rest, http.MethodPost, claimPath, token, []byte(`{"claim":"wrong","account":"tester-member-token"}`), nil); code != http.StatusForbidden {
		t.Fatalf("claimed with a wrong claim: %d", code)
	}
	if code, body := h.call(h.rest, http.MethodPost, claimPath, token, []byte(fmt.Sprintf(`{"claim":%q,"account":"tester-member-token"}`, claims[accepted])), nil); code != http.StatusOK || backend.balance["member-tester"] != 100 {
		t.Fatalf("claim: %d %s %v", code, body, backend.ops)
	}
	// Declined: that share is refunded; the decision cannot be changed
	if code := decide(rejected, false); code != http.StatusOK || backend.balance["member-owner"] != 800 {
		t.Fatalf("reject refunds the share: %d %v", code, backend.ops)
	}
	if code := decide(rejected, true); code != http.StatusConflict {
		t.Fatalf("changed a decision: %d", code)
	}
	// Closed: the one unused spot is refunded
	if code, _ := h.call(h.rest, http.MethodDelete, "/v1/boxes/"+b.ID+"/publish", owner, nil, nil); code != http.StatusOK || backend.balance["member-owner"] != 900 {
		t.Fatalf("close refunds the unused place: %d %v", code, backend.ops)
	}
	var held int
	if err := h.pool.QueryRow(`SELECT held FROM publishes WHERE box_id=$1`, b.ID).Scan(&held); err != nil || held != 0 {
		t.Fatalf("points still held after close: %d %v", held, err)
	}
}

func TestPublishCashAccountOnlyAfterAcceptAgainstPostgres(t *testing.T) {
	h, b, _, _, owner := publishFixture(t)
	code, out := putPublish(t, h, b, owner, `{"humans":1,"rewardKind":"cash","rewardAmount":300,"ais":0,"aiAuto":false,"reportMode":"pick"}`)
	if code != http.StatusOK {
		t.Fatalf("publish cash: %d", code)
	}
	token := linkToken(t, out.Publish.Link)
	sent := sendFeedback(t, h, "/v1/boxes/"+b.ID+"/reports", token, HumanReport{ID: "cash-a", Text: "按鈕太小", From: &ReportSender{GuestID: "a1a1a1a1a1a1", Name: "小林"}}, nil)
	var r struct {
		TesterID string `json:"testerId"`
		Claim    string `json:"claim"`
	}
	if sent.Code != http.StatusOK || json.Unmarshal(sent.Body.Bytes(), &r) != nil {
		t.Fatalf("report: %d %s", sent.Code, sent.Body.String())
	}
	account := fmt.Sprintf(`{"claim":%q,"name":"林小華","bank":"台新銀行（812）","number":"2888-1234-5678"}`, r.Claim)
	if code, body := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/publish/testers/"+r.TesterID+"/account", token, []byte(account), nil); code != http.StatusOK {
		t.Fatalf("save account: %d %s", code, body)
	}
	if v := getPublishView(t, h, b, owner); v.Testers[0].Account != nil {
		t.Fatalf("the owner saw the account before accepting: %+v", v.Testers[0].Account)
	}
	if code, _ := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/publish/testers/"+r.TesterID+"/decision", owner, []byte(`{"accept":true}`), nil); code != http.StatusOK {
		t.Fatalf("accept: %d", code)
	}
	if v := getPublishView(t, h, b, owner); v.Testers[0].Account == nil || v.Testers[0].Account.Number != "2888-1234-5678" {
		t.Fatalf("the owner cannot see the account after accepting: %+v", v.Testers[0])
	}
	if code, _ := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/publish/testers/"+r.TesterID+"/paid", owner, nil, nil); code != http.StatusOK {
		t.Fatalf("paid: %d", code)
	}
	var sealed []byte
	if err := h.pool.QueryRow(`SELECT account FROM publish_testers WHERE id=$1`, r.TesterID).Scan(&sealed); err != nil || sealed != nil {
		t.Fatalf("the account stayed after paying: %v %v", sealed, err)
	}
	if v := getPublishView(t, h, b, owner); v.Testers[0].Account != nil || !v.Testers[0].Rewarded {
		t.Fatalf("after paying: %+v", v.Testers[0])
	}
}

func TestPublishDirectModeSendsFindingsToTheAIAgainstPostgres(t *testing.T) {
	h, b, rev, _, owner := publishFixture(t)
	code, out := putPublish(t, h, b, owner, `{"humans":1,"rewardKind":"none","rewardAmount":0,"ais":0,"aiAuto":false,"reportMode":"direct"}`)
	if code != http.StatusOK {
		t.Fatalf("publish direct: %d", code)
	}
	token := linkToken(t, out.Publish.Link)
	sent := sendFeedback(t, h, "/v1/boxes/"+b.ID+"/reports", token, HumanReport{ID: "direct-a", Text: "找不到週六", From: &ReportSender{GuestID: "a1a1a1a1a1a1", Name: "小林"}}, nil)
	var r struct {
		TesterID string `json:"testerId"`
	}
	if sent.Code != http.StatusOK || json.Unmarshal(sent.Body.Bytes(), &r) != nil {
		t.Fatalf("report: %d %s", sent.Code, sent.Body.String())
	}
	waitTester(t, h, b.TenantID, r.TesterID, TesterReady)
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := reportIDs(listMessages(t, h, "/v1/boxes/"+b.ID+"/messages", owner))
		if len(got) == 1 && got[0] == "tester-"+r.TesterID+"-1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("findings did not reach the AI: %v", got)
		}
		time.Sleep(50 * time.Millisecond)
	}
	report, text := savedReport(t, h, "tester-"+r.TesterID+"-1")
	if len(report.Notes) != 2 || report.ReviewID != rev.ID || !strings.Contains(text, "小林") {
		t.Fatalf("direct report: %+v %q", report, text)
	}
	if done, err := h.store.GetReview(context.Background(), b.TenantID, b.ID, rev.ID); err != nil || done.Status != ReviewDone {
		t.Fatalf("the direct report did not end the round for the AI: %+v %v", done, err)
	}
}

// A tester's recording is waited for before the report is organized: the model gets its images, so the findings have pictures.
func TestPublishOrganizeWaitsForRecordingViewsAgainstPostgres(t *testing.T) {
	frameData = testJPEG(t)
	h, b, _, backend, owner := publishFixture(t)
	h.svc.recordingViewEvery = 20 * time.Millisecond
	h.svc.recordingViews = &fakeRecordingViewer{readyAt: time.Now().Add(500 * time.Millisecond)}
	code, out := putPublish(t, h, b, owner, `{"humans":1,"rewardKind":"none","rewardAmount":0,"ais":0,"aiAuto":false,"reportMode":"pick"}`)
	if code != http.StatusOK {
		t.Fatalf("publish: %d", code)
	}
	sent := postReport(t, h, linkToken(t, out.Publish.Link), b.ID, HumanReport{ID: "tester-recording", From: &ReportSender{GuestID: "a1a1a1a1a1a1", Name: "Lin"},
		Recordings: []json.RawMessage{json.RawMessage(`{"id":"rec-1","video":"screen","startedAt":1791015278000,"durationMs":9000}`)}},
		map[string][]byte{"screen": []byte("\x00\x00\x00\x18ftypisom")})
	var receipt struct {
		TesterID string `json:"testerId"`
	}
	if sent.Code != http.StatusOK || json.Unmarshal(sent.Body.Bytes(), &receipt) != nil {
		t.Fatalf("report: %d %s", sent.Code, sent.Body.String())
	}
	waitTester(t, h, b.TenantID, receipt.TesterID, TesterReady)
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.prompts) != 1 || len(backend.prompts[0].Images) != 1 || !strings.Contains(backend.prompts[0].Prompt, "IMG 1") {
		t.Fatalf("the model should get the recording's image: %+v", backend.prompts)
	}
}
