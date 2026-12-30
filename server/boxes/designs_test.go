package boxes

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/parallel-preview/parallelpreview/drafts"
)

// fakeRenderer doesn't run python: like render.py it returns a fake PNG with two phone positions, and records the inputs it received.
type fakeRenderer struct {
	inputs []map[string]any
	err    error
}

func (r *fakeRenderer) Render(_ context.Context, input []byte) (*drafts.Rendered, error) {
	if r.err != nil {
		return nil, r.err
	}
	var m map[string]any
	_ = json.Unmarshal(input, &m)
	r.inputs = append(r.inputs, m)
	return &drafts.Rendered{Images: []drafts.Image{{Data: []byte("\x89PNG\r\n\x1a\nfake"), Width: 1240, Height: 1700,
		Phones: []drafts.Rect{{X: 36, Y: 210, W: 568, H: 1522}, {X: 646, Y: 210, W: 568, H: 1522}}}}}, nil
}

func designHarness(t *testing.T) (*harness, Principal, string, *Box, *fakeRenderer) {
	t.Helper()
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "design-owner", PlanPro, 9401)
	r := &fakeRenderer{}
	h.svc.SetDesignRenderer(r)
	h.spare()
	b, err := h.svc.Start(WithAgentID(context.Background(), "designer"), tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
	if err != nil {
		t.Fatal(err)
	}
	return h, tenant, key, b, r
}

func TestDesignVersionsListsAndStageAgainstPostgres(t *testing.T) {
	h, tenant, key, b, r := designHarness(t)
	ctx := WithAgentID(context.Background(), "designer")
	spec := json.RawMessage(`{"boards":[{"title":"清單","phones":[{"items":[{"type":"title","text":"清單"}]}]}]}`)
	d1, rendered, err := h.svc.CreateDesign(ctx, tenant.TenantID, b, DesignInput{Topic: "箱子頁改版", Spec: spec})
	if err != nil || d1.Version != 1 || len(rendered.Images) != 1 || len(d1.Images) != 1 || !strings.HasPrefix(d1.ID, DesignIDPrefix) ||
		!strings.HasPrefix(d1.DesignID, DesignSeriesPrefix) || d1.BoxID != b.ID {
		t.Fatalf("first draft: %+v %+v %v", d1, rendered, err)
	}
	d2, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, b, DesignInput{Topic: " 箱子頁改版 ", Note: "接管放回右上角", Spec: spec})
	if err != nil || d2.Version != 2 || d2.DesignID != d1.DesignID {
		t.Fatalf("second draft should be v2 of the same design: %+v %v", d2, err)
	}
	if got := r.inputs[1]; got["version"].(float64) != 2 || got["note"] != "接管放回右上角" || got["topic"] != "箱子頁改版" {
		t.Fatalf("renderer input: %#v", got)
	}
	if _, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, b, DesignInput{Topic: "訂課＋提醒", Spec: spec}); err != nil {
		t.Fatal(err)
	}

	code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/designs", key, nil, nil)
	var perBox struct {
		Designs []DesignView `json:"designs"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &perBox) != nil || len(perBox.Designs) != 3 || perBox.Designs[0].Topic != "訂課＋提醒" ||
		perBox.Designs[1].Version != 2 || perBox.Designs[1].Note != "接管放回右上角" || len(perBox.Designs[1].Images) != 1 || perBox.Designs[1].Images[0].URL == "" ||
		perBox.Designs[1].DesignID != d1.DesignID || perBox.Designs[1].BoxID != b.ID {
		t.Fatalf("box designs: %d %s", code, body)
	}
	for _, v := range perBox.Designs {
		if v.Kind != DesignDraft {
			t.Fatalf("every design is a draft: %+v", v)
		}
	}
	// Each draft image carries the position of each phone (pixels, left to right); designs carry no spec
	if ph := perBox.Designs[1].Images[0].Phones; len(ph) != 2 || ph[1] != (drafts.Rect{X: 646, Y: 210, W: 568, H: 1522}) {
		t.Fatalf("draft phones: %+v", ph)
	}
	if !strings.Contains(body, `"phones":[{"x":36,"y":210,"w":568,"h":1522},{"x":646,"y":210,"w":568,"h":1522}]`) {
		t.Fatalf("phones JSON shape: %s", body)
	}
	if strings.Count(body, `"phones"`) != 3 || strings.Contains(body, `"spec"`) {
		t.Fatalf("every version carries phones and no spec: %s", body)
	}
	code, body = h.call(h.rest, http.MethodGet, "/v1/designs", key, nil, nil)
	var latest struct {
		Designs []DesignView `json:"designs"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &latest) != nil || len(latest.Designs) != 2 {
		t.Fatalf("latest designs: %d %s", code, body)
	}
	for _, d := range latest.Designs {
		if d.Topic == "箱子頁改版" && d.Version != 2 {
			t.Fatalf("latest draft should be v2: %+v", d)
		}
		if d.BoxStatus == "" || d.BoxID != b.ID || d.DesignID == "" {
			t.Fatalf("latest designs carry the design id and the associated box: %+v", d)
		}
	}

	stage := func() (map[string]int, string) {
		t.Helper()
		code, body := h.call(h.rest, http.MethodGet, "/v1/boxes", key, nil, nil)
		var list struct {
			Boxes []boxSummary `json:"boxes"`
		}
		if code != http.StatusOK || json.Unmarshal([]byte(body), &list) != nil || len(list.Boxes) != 1 {
			t.Fatalf("list: %d %s", code, body)
		}
		return list.Boxes[0].Designs, list.Boxes[0].Stage
	}
	if counts, s := stage(); len(counts) != 1 || counts[DesignDraft] != 2 || s != DesignDraft {
		t.Fatalf("stage after the drafts: %v %q", counts, s)
	}
	if _, err := h.svc.RequestReview(ctx, b, "請試用", reviewWeb5173); err != nil {
		t.Fatal(err)
	}
	if _, s := stage(); s != "review" {
		t.Fatalf("stage after a review: %q", s)
	}
	if _, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, b, DesignInput{Topic: "箱子頁改版", Note: "清單改兩欄", Spec: spec}); err != nil {
		t.Fatal(err)
	}
	if _, s := stage(); s != DesignDraft {
		t.Fatalf("stage follows the newest thing the AI sent: %q", s)
	}
	view := h.svc.Status(ctx, b)
	if view.Stage != DesignDraft || len(view.Designs) != 1 || view.Designs[DesignDraft] != 2 {
		t.Fatalf("status designs: %v %q", view.Designs, view.Stage)
	}
}

// Designs are not tied to a box: they can be drawn and get new versions without opening one; giving a box records the link (the last one given wins); after the box stops and its media is cleared the designs remain,
// and a stopped box can still get new versions. Images live under the account, not under the box.
func TestDesignWithoutBoxAgainstPostgres(t *testing.T) {
	h, tenant, key, b, _ := designHarness(t)
	ctx := WithAgentID(context.Background(), "designer")
	spec := json.RawMessage(`{"boards":[]}`)
	d1, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, nil, DesignInput{Topic: "首頁", Spec: spec})
	if err != nil || d1.Version != 1 || d1.BoxID != "" || !strings.HasPrefix(d1.DesignID, DesignSeriesPrefix) || len(d1.Images) != 1 ||
		!strings.HasPrefix(d1.Images[0].Key, "tenants/"+tenant.TenantID+"/designs/") {
		t.Fatalf("a design without a box: %+v %v", d1, err)
	}
	code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/designs", key, nil, nil)
	if code != http.StatusOK || body != `{"designs":[]}` {
		t.Fatalf("a design drawn without the box is not on its page: %d %s", code, body)
	}
	d2, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, b, DesignInput{Topic: "首頁", Note: "加清單", Spec: spec})
	if err != nil || d2.Version != 2 || d2.DesignID != d1.DesignID || d2.BoxID != b.ID {
		t.Fatalf("the same topic with a box is the next version, now on that box: %+v %v", d2, err)
	}
	d3, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, nil, DesignInput{Topic: "首頁", Spec: spec})
	if err != nil || d3.Version != 3 || d3.BoxID != b.ID {
		t.Fatalf("leaving the box out keeps the association: %+v %v", d3, err)
	}
	versions := func(path string) []DesignView {
		t.Helper()
		code, body := h.call(h.rest, http.MethodGet, path, key, nil, nil)
		var list struct {
			Designs []DesignView `json:"designs"`
		}
		if code != http.StatusOK || json.Unmarshal([]byte(body), &list) != nil {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		return list.Designs
	}
	if got := versions("/v1/boxes/" + b.ID + "/designs"); len(got) != 3 || got[0].Version != 3 {
		t.Fatalf("all versions of an associated design are on the box page: %+v", got)
	}
	if got := versions("/v1/designs/" + d1.DesignID); len(got) != 3 || got[0].Version != 3 || got[2].Version != 1 || got[0].BoxID != b.ID {
		t.Fatalf("design page: %+v", got)
	}
	if err := h.svc.Stop(ctx, b, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DeleteBoxMedia(ctx, b); err != nil {
		t.Fatal(err)
	}
	ended, _ := h.store.Get(ctx, b.ID)
	d4, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, ended, DesignInput{Topic: "首頁", Spec: spec})
	if err != nil || d4.Version != 4 {
		t.Fatalf("an ended box does not stop the next version: %+v %v", d4, err)
	}
	latest := versions("/v1/designs")
	if len(latest) != 1 || latest[0].Version != 4 || latest[0].DesignID != d1.DesignID || latest[0].BoxStatus != StatusTerminated {
		t.Fatalf("the design stays listed after its box stops: %+v", latest)
	}
	artifacts := h.svc.artifacts.(*fakeArtifacts)
	if _, err := artifacts.Get(ctx, d1.Images[0].Key); err != nil {
		t.Fatalf("clearing the box's media keeps the design's pictures: %v", err)
	}
	if got := versions("/v1/designs/" + d1.DesignID); len(got) != 4 {
		t.Fatalf("clearing the box's media keeps the design: %+v", got)
	}
	// The design page is viewable by link: other accounts, signed-out or expired sessions see every version, but are not the owner and don't see the linked box
	page := func(token string) (bool, []DesignView) {
		t.Helper()
		code, body := h.call(h.rest, http.MethodGet, "/v1/designs/"+d1.DesignID, token, nil, nil)
		var out struct {
			Designs []DesignView `json:"designs"`
			Owner   bool         `json:"owner"`
		}
		if code != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil {
			t.Fatalf("design page with %q: %d %s", token, code, body)
		}
		return out.Owner, out.Designs
	}
	if owner, got := page(key); !owner || len(got) != 4 || got[0].BoxID != b.ID {
		t.Fatalf("the account that drew it owns it and sees its box: %v %+v", owner, got)
	}
	_, otherKey := seedTenant(t, h.pool, "design-stranger", PlanPro, 9402)
	for _, token := range []string{otherKey, "", "not-a-key"} {
		owner, got := page(token)
		if owner || len(got) != 4 || got[0].Version != 4 || len(got[0].Images) != 1 || got[0].Images[0].URL == "" {
			t.Fatalf("anyone with the link sees every version, read-only (%q): %v %+v", token, owner, got)
		}
		for _, v := range got {
			if v.BoxID != "" || v.BoxName != "" || v.BoxStatus != "" || v.Unseen {
				t.Fatalf("only the owner sees the design's box (%q): %+v", token, v)
			}
		}
	}
	if code, body := h.call(h.rest, http.MethodGet, "/v1/designs/dsg_00000000000000000000", "", nil, nil); code != http.StatusNotFound {
		t.Fatalf("a design that does not exist: %d %s", code, body)
	}
	// The account's design list still requires sign-in
	if code, body := h.call(h.rest, http.MethodGet, "/v1/designs", "", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("the design list needs the account: %d %s", code, body)
	}
}

func TestDesignInputValidation(t *testing.T) {
	h, tenant, _, b, r := designHarness(t)
	ctx := WithAgentID(context.Background(), "designer")
	spec := json.RawMessage(`{"boards":[]}`)
	for _, in := range []DesignInput{
		{Topic: "  ", Spec: spec},
		{Topic: strings.Repeat("長", designTopicMax+1), Spec: spec},
		{Topic: "x", Note: strings.Repeat("長", designNoteMax+1), Spec: spec},
		{Topic: "x", Spec: json.RawMessage(`[]`)},
		{Topic: "x", Spec: json.RawMessage(`{"boards":[` + strings.Repeat(`"x",`, designSpecMax/4) + `"x"]}`)},
	} {
		var ue *UserError
		if _, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, nil, in); !errors.As(err, &ue) || ue.Status != http.StatusBadRequest {
			t.Fatalf("%q should be a 400: %v", in.Topic, err)
		}
	}
	r.err = userErr(http.StatusBadRequest, "spec: boards[0].phones: at most 4 phones")
	var ue *UserError
	if _, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, nil, DesignInput{Topic: "x", Spec: spec}); !errors.As(err, &ue) || !strings.Contains(ue.Msg, "at most 4 phones") {
		t.Fatalf("renderer input errors go back to the AI: %v", err)
	}
	r.err = nil
	if _, _, err := h.svc.CreateDesign(ctx, "another-tenant", b, DesignInput{Topic: "x", Spec: spec}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a box of another account cannot be associated: %v", err)
	}
}

func postDesignReport(t *testing.T, h *harness, key, designID string, report HumanReport) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	raw, _ := json.Marshal(report)
	_ = form.WriteField("report", string(raw))
	_ = form.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/designs/"+designID+"/reports", &body)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", form.FormDataContentType())
	out := httptest.NewRecorder()
	h.rest.ServeHTTP(out, req)
	return out
}

// A report on one version of a design: sent to the design API without a box, it takes the same pipeline back to the original conversation as a handoff (the binding has no box, the claim carries designId),
// and touches no handoff; the box report API rejects design reports, and so does another design's version. The receipt is readable with the account or the receipt token.
func TestDesignFeedbackRoutesToOriginalConversationAgainstPostgres(t *testing.T) {
	h, tenant, key, b, _ := designHarness(t)
	ctx := WithAgentID(context.Background(), "designer")
	review, err := h.svc.RequestReview(ctx, b, "請試用", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	d, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, nil, DesignInput{Topic: "箱子頁改版", Spec: json.RawMessage(`{"boards":[]}`)})
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, nil, DesignInput{Topic: "別的", Spec: json.RawMessage(`{"boards":[]}`)})
	if err != nil {
		t.Fatal(err)
	}
	// Older adapters also send the box id: the design binding ignores it
	bind := FeedbackConsumerBind{ConsumerID: "design-thread", BoxID: b.ID, ReviewID: d.ID, Host: "codex", Capability: "same-thread-turn-start"}
	if code, body := postFeedbackJSON(t, h, key, "someone-else", "/v1/feedback-consumers", bind); code != http.StatusForbidden {
		t.Fatalf("another agent bound this design's feedback: %d %s", code, body)
	}
	if code, body := postFeedbackJSON(t, h, key, "designer", "/v1/feedback-consumers", bind); code != http.StatusOK || strings.Contains(body, "boxId") {
		t.Fatalf("bind design: %d %s", code, body)
	}
	var boundBox sql.NullString
	if err := h.pool.QueryRow(`SELECT box_id FROM feedback_review_bindings WHERE review_id=$1`, d.ID).Scan(&boundBox); err != nil || boundBox.Valid {
		t.Fatalf("a design binding has no box: %v %v", boundBox, err)
	}
	label, _ := json.Marshal(map[string]any{"text": "改成紅色", "source": map[string]any{"kind": "design", "label": "草稿「箱子頁改版」v1"},
		"labels": []map[string]any{{"text": "Redis 排隊", "x": 0.12, "y": 0.83}}})
	report := HumanReport{ID: "design-report-1", ReviewID: d.ID, Text: "接管放右上角", Notes: []json.RawMessage{label}, Recordings: []json.RawMessage{}}
	if out := postReport(t, h, key, b.ID, report, nil); out.Code != http.StatusBadRequest || !strings.Contains(out.Body.String(), "/v1/designs/") {
		t.Fatalf("the box's report API refuses design feedback: %d %s", out.Code, out.Body.String())
	}
	out := postDesignReport(t, h, key, d.DesignID, report)
	var sent struct {
		ReportID, ReviewID, ReceiptToken string
	}
	if out.Code != http.StatusOK || json.Unmarshal(out.Body.Bytes(), &sent) != nil || sent.ReviewID != d.ID || sent.ReceiptToken == "" {
		t.Fatalf("design report: %d %s", out.Code, out.Body.String())
	}
	if again := postDesignReport(t, h, key, d.DesignID, report); again.Code != http.StatusOK {
		t.Fatalf("resending the same report is safe: %d %s", again.Code, again.Body.String())
	}
	var text, raw, designID string
	var box sql.NullString
	if err := h.pool.QueryRow(`SELECT text, report::text, box_id, design_id FROM box_messages WHERE report_id='design-report-1'`).Scan(&text, &raw, &box, &designID); err != nil {
		t.Fatal(err)
	}
	if box.Valid || designID != d.DesignID || !strings.Contains(text, `Feedback on draft "箱子頁改版" v1`) || !strings.Contains(text, "sandbox_draft") || !strings.Contains(raw, "Redis 排隊") {
		t.Fatalf("design feedback row: box=%v design=%s %q %s", box, designID, text, raw)
	}
	still, err := h.store.GetReview(context.Background(), tenant.TenantID, b.ID, review.ID)
	if err != nil || still.Status != "waiting" {
		t.Fatalf("a design report must not close the waiting review: %+v %v", still, err)
	}
	stray := HumanReport{ID: "design-report-2", ReviewID: other.ID, Text: "x", Notes: []json.RawMessage{}, Recordings: []json.RawMessage{}}
	if out := postDesignReport(t, h, key, d.DesignID, stray); out.Code != http.StatusConflict {
		t.Fatalf("a version of another design: %d %s", out.Code, out.Body.String())
	}
	stray.ReviewID = ""
	if out := postDesignReport(t, h, key, d.DesignID, stray); out.Code != http.StatusBadRequest {
		t.Fatalf("design feedback names its version: %d %s", out.Code, out.Body.String())
	}

	events := requireFeedbackClaim(t, h, key, "designer", "design-thread")
	if len(events) != 1 || events[0].ReviewID != d.ID || events[0].ReportID != "design-report-1" || events[0].DesignID != d.DesignID || events[0].BoxID != "" {
		t.Fatalf("claim: %+v", events)
	}
	if code, body := postFeedbackJSON(t, h, key, "designer", "/v1/feedback-consumers/design-thread/ack", ackOf(events[0], "host_accepted")); code != http.StatusOK {
		t.Fatalf("ack: %d %s", code, body)
	}
	for _, auth := range []string{key, sent.ReceiptToken} {
		code, body := h.call(h.rest, http.MethodGet, "/v1/designs/"+d.DesignID+"/reports/design-report-1/receipt", auth, nil, nil)
		var receipt ReportReceipt
		if code != http.StatusOK || json.Unmarshal([]byte(body), &receipt) != nil || receipt.DispatchState != "host_accepted" || receipt.DeliveredAt == nil || receipt.Host != "codex" {
			t.Fatalf("design receipt: %d %s", code, body)
		}
	}
	if code, body := h.call(h.rest, http.MethodGet, "/v1/designs/"+other.DesignID+"/reports/design-report-1/receipt", sent.ReceiptToken, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("a receipt token is for its own design only: %d %s", code, body)
	}
}

// A design report no hook claimed: the conversation that drew that version gets it on its next call (designs aren't tied to a box, so the box holder doesn't matter); other conversations don't;
// re-reading by reportId doesn't change delivery state or pick up other pending reports.
func TestDesignFeedbackWithoutConsumerGoesToTheDrawingConversationAgainstPostgres(t *testing.T) {
	h, tenant, key, _, _ := designHarness(t)
	ctx := WithAgentID(context.Background(), "designer")
	d, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, nil, DesignInput{Topic: "設計不綁箱子", Spec: json.RawMessage(`{"boards":[]}`)})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"design-report-a", "design-report-b"} {
		report := HumanReport{ID: id, ReviewID: d.ID, Text: "可以，就這樣。", Notes: []json.RawMessage{}, Recordings: []json.RawMessage{}}
		if out := postDesignReport(t, h, key, d.DesignID, report); out.Code != http.StatusOK {
			t.Fatalf("report: %d %s", out.Code, out.Body.String())
		}
	}
	taken := func(ctx context.Context) []string {
		t.Helper()
		var got []string
		if err := h.svc.DeliverPendingConversationFeedback(ctx, tenant.TenantID, func(msgs []BoxMessage) error {
			for _, m := range msgs {
				got = append(got, m.Report.ID)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := taken(WithAgentID(context.Background(), "someone-else")); len(got) != 0 {
		t.Fatalf("another conversation took the design's feedback: %v", got)
	}
	var replayed []string
	if err := h.svc.DeliverDesignReport(WithAgentID(context.Background(), "someone-else"), tenant.TenantID, "design-report-a", func(msgs []BoxMessage) error {
		for _, m := range msgs {
			replayed = append(replayed, m.Report.ID)
		}
		return nil
	}); err != nil || len(replayed) != 1 || replayed[0] != "design-report-a" {
		t.Fatalf("replay one report by id: %v %v", replayed, err)
	}
	// Re-reading also counts as delivered to the tool (a report with no hook): only b is still pending
	if got := taken(ctx); len(got) != 1 || got[0] != "design-report-b" {
		t.Fatalf("the drawing conversation gets the rest: %v", got)
	}
	if got := taken(ctx); len(got) != 0 {
		t.Fatalf("delivered once: %v", got)
	}
	if err := h.svc.DeliverDesignReport(ctx, tenant.TenantID, "no-such-report", func([]BoxMessage) error { return nil }); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown report: %v", err)
	}
}

// Reports on a design use the same format as box messages (the app's design cells order "human" turns and delivery status by it): every version's reports are there, newest first,
// with deliveredAt once handed to the AI; only this design's are listed and the box's messages don't include them; the account that drew it sees all, others only what they sent.
func TestDesignMessagesListTheDesignsReportsAgainstPostgres(t *testing.T) {
	h, tenant, key, b, _ := designHarness(t)
	ctx := WithAgentID(context.Background(), "designer")
	spec := json.RawMessage(`{"boards":[]}`)
	v1, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, b, DesignInput{Topic: "新手引導", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	v2, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, b, DesignInput{Topic: "新手引導", Spec: spec})
	if err != nil || v2.DesignID != v1.DesignID {
		t.Fatalf("second version: %+v %v", v2, err)
	}
	other, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, nil, DesignInput{Topic: "別的", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []HumanReport{
		{ID: "report-v1", ReviewID: v1.ID, Text: "第 2 張太擠"},
		{ID: "report-v2", ReviewID: v2.ID, Text: "可以了"},
	} {
		r.Notes, r.Recordings = []json.RawMessage{}, []json.RawMessage{}
		if out := postDesignReport(t, h, key, v1.DesignID, r); out.Code != http.StatusOK {
			t.Fatalf("report %s: %d %s", r.ID, out.Code, out.Body.String())
		}
	}
	stray := HumanReport{ID: "report-other", ReviewID: other.ID, Text: "x", Notes: []json.RawMessage{}, Recordings: []json.RawMessage{}}
	if out := postDesignReport(t, h, key, other.DesignID, stray); out.Code != http.StatusOK {
		t.Fatalf("report on the other design: %d %s", out.Code, out.Body.String())
	}
	list := func(token string) (int, []messageView) {
		t.Helper()
		code, body := h.call(h.rest, http.MethodGet, "/v1/designs/"+v1.DesignID+"/messages", token, nil, nil)
		var got struct {
			Messages []messageView `json:"messages"`
		}
		if code == http.StatusOK && json.Unmarshal([]byte(body), &got) != nil {
			t.Fatalf("messages body: %s", body)
		}
		return code, got.Messages
	}
	code, msgs := list(key)
	if code != http.StatusOK || len(msgs) != 2 || msgs[0].Report == nil || msgs[0].Report.ID != "report-v2" || msgs[0].Report.ReviewID != v2.ID ||
		msgs[1].Report.ID != "report-v1" || msgs[1].Report.ReviewID != v1.ID || msgs[0].Sender != SenderHuman || msgs[0].DeliveredAt != nil {
		t.Fatalf("design messages: %d %+v", code, msgs)
	}
	if err := h.svc.DeliverPendingConversationFeedback(ctx, tenant.TenantID, func([]BoxMessage) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, msgs = list(key); len(msgs) != 2 || msgs[0].DeliveredAt == nil || msgs[1].DeliveredAt == nil {
		t.Fatalf("delivered reports carry deliveredAt: %+v", msgs)
	}
	if code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/messages", key, nil, nil); code != http.StatusOK || strings.Contains(body, "report-v") {
		t.Fatalf("the box's messages do not carry design reports: %d %s", code, body)
	}
	// Others with the link can read this design's report list, but only what they sent: other accounts and visitors without a visitor id get an empty list
	_, strangerKey := seedTenant(t, h.pool, "design-reader", PlanPro, 9404)
	for _, token := range []string{strangerKey, ""} {
		if code, msgs := list(token); code != http.StatusOK || len(msgs) != 0 {
			t.Fatalf("someone else sees the owner's reports (%q): %d %+v", token, code, msgs)
		}
	}
	if code, _ := h.call(h.rest, http.MethodGet, "/v1/designs/dsg_nosuchdesign/messages", key, nil, nil); code != http.StatusNotFound {
		t.Fatalf("unknown design: %d", code)
	}
}

// Images drawn before migration 093 lived under the box: at startup they move under the account, the table is updated and old files deleted; a second run does nothing.
func TestMoveBoxedDesignImagesAgainstPostgres(t *testing.T) {
	h, tenant, _, b, _ := designHarness(t)
	ctx := WithAgentID(context.Background(), "designer")
	d, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, b, DesignInput{Topic: "舊草稿", Spec: json.RawMessage(`{"boards":[]}`)})
	if err != nil {
		t.Fatal(err)
	}
	artifacts := h.svc.artifacts.(*fakeArtifacts)
	old := BoxArtifactPrefix(tenant.TenantID, b.ID) + "designs/20261012T155610-" + d.ID + "-1.png"
	_ = artifacts.Put(ctx, old, "image/png", []byte("\x89PNG old"))
	raw, _ := json.Marshal([]DesignImage{{Key: old, Width: 10, Height: 10}})
	if _, err := h.pool.Exec(`UPDATE design_versions SET images = $2 WHERE id = $1`, d.ID, raw); err != nil {
		t.Fatal(err)
	}
	n, err := h.svc.MoveBoxedDesignImages(ctx)
	if err != nil || n != 1 {
		t.Fatalf("move: %d %v", n, err)
	}
	want := "tenants/" + tenant.TenantID + "/designs/20261012T155610-" + d.ID + "-1.png"
	var stored string
	if err := h.pool.QueryRow(`SELECT images->0->>'key' FROM design_versions WHERE id = $1`, d.ID).Scan(&stored); err != nil || stored != want {
		t.Fatalf("moved key: %q %v", stored, err)
	}
	if data, err := artifacts.Get(ctx, want); err != nil || string(data) != "\x89PNG old" {
		t.Fatalf("picture copied: %q %v", data, err)
	}
	if _, err := artifacts.Get(ctx, old); err == nil {
		t.Fatal("old picture deleted")
	}
	if n, err := h.svc.MoveBoxedDesignImages(ctx); err != nil || n != 0 {
		t.Fatalf("second run moves nothing: %d %v", n, err)
	}
}

// A mistake in the draft goes back to the AI as a 400 that names the field.
func TestDraftMistakeIsTheAIsToFixAgainstPostgres(t *testing.T) {
	h, _, _, b, _ := designHarness(t)
	h.svc.SetDesignRenderer(mistakeRenderer{})
	_, _, err := h.svc.CreateDesign(WithAgentID(context.Background(), "designer"), b.TenantID, b, DesignInput{Topic: "x", Spec: json.RawMessage(`{"boards":[]}`)})
	var ue *UserError
	if !errors.As(err, &ue) || ue.Status != http.StatusBadRequest || !strings.Contains(ue.Msg, "boards[0].title") {
		t.Fatalf("err = %v", err)
	}
}

type mistakeRenderer struct{}

func (mistakeRenderer) Render(context.Context, []byte) (*drafts.Rendered, error) {
	return nil, &drafts.InputError{Message: "boards[0].title: required"}
}

// If the renderer produced no image the renderer is broken, and nothing may be saved as a version.
func TestDesignWithoutPicturesIsNotSavedAgainstPostgres(t *testing.T) {
	h, _, _, b, _ := designHarness(t)
	ctx := WithAgentID(context.Background(), "designer")
	h.svc.SetDesignRenderer(noPictureRenderer{})
	if _, _, err := h.svc.CreateDesign(ctx, b.TenantID, b, DesignInput{Topic: "x", Spec: json.RawMessage(`{"boards":[]}`)}); err == nil {
		t.Fatal("a draft without pictures must not be saved")
	}
	var n int
	if err := h.pool.QueryRow(`SELECT COUNT(*) FROM design_versions`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("nothing saved: %d %v", n, err)
	}
}

type noPictureRenderer struct{}

func (noPictureRenderer) Render(context.Context, []byte) (*drafts.Rendered, error) {
	return &drafts.Rendered{}, nil
}

// Remote clients (ChatGPT...) don't send X-Psbx-Agent. Drawing a design records the host's conversation id (openai/session), and reports go back to that conversation;
// a version with no recorded conversation id goes to the remote conversation working on the design's linked box (otherwise draft reports never reach the conversation
// that keeps working on that box). While a conversation with an agent id holds the box, remote conversations don't get them.
func TestRemoteClientDesignFeedbackAgainstPostgres(t *testing.T) {
	h, tenant, key, _, _ := designHarness(t)
	h.spare()
	b, err := h.svc.Start(context.Background(), tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
	if err != nil {
		t.Fatal(err)
	}
	chat := WithRemoteConversation(context.Background(), "chatgpt-conversation-a")
	other := WithRemoteConversation(context.Background(), "chatgpt-conversation-b")
	spec := json.RawMessage(`{"boards":[]}`)
	report := func(d *Design, id string) {
		t.Helper()
		r := HumanReport{ID: id, ReviewID: d.ID, Text: "相簿放第一個", Notes: []json.RawMessage{}, Recordings: []json.RawMessage{}}
		if out := postDesignReport(t, h, key, d.DesignID, r); out.Code != http.StatusOK {
			t.Fatalf("report: %d %s", out.Code, out.Body.String())
		}
	}
	collect := func(got *[]string) func([]BoxMessage) error {
		return func(msgs []BoxMessage) error {
			for _, m := range msgs {
				*got = append(*got, m.Report.ID)
			}
			return nil
		}
	}
	taken := func(ctx context.Context) []string {
		t.Helper()
		var got []string
		if err := h.svc.DeliverPendingConversationFeedback(ctx, tenant.TenantID, collect(&got)); err != nil {
			t.Fatal(err)
		}
		return got
	}
	takenWithBox := func(ctx context.Context) []string {
		t.Helper()
		var got []string
		if err := h.svc.DeliverPendingBoxDesignFeedback(ctx, b, collect(&got)); err != nil {
			t.Fatal(err)
		}
		return got
	}

	loose, _, err := h.svc.CreateDesign(chat, tenant.TenantID, nil, DesignInput{Topic: "相簿首頁", Spec: spec})
	if err != nil || loose.AgentID != ConversationIDFrom(chat) || loose.AgentID == "" {
		t.Fatalf("design drawn in a ChatGPT conversation: %+v %v", loose, err)
	}
	report(loose, "remote-loose")
	if got := taken(other); len(got) != 0 {
		t.Fatalf("another ChatGPT conversation took it: %v", got)
	}
	if got := taken(context.Background()); len(got) != 0 {
		t.Fatalf("a call without a conversation took it: %v", got)
	}
	if got := taken(chat); len(got) != 1 || got[0] != "remote-loose" {
		t.Fatalf("the drawing conversation gets it: %v", got)
	}

	bound, _, err := h.svc.CreateDesign(context.Background(), tenant.TenantID, b, DesignInput{Topic: "相簿分頁", Spec: spec})
	if err != nil || bound.AgentID != "" || bound.BoxID != b.ID {
		t.Fatalf("design without a conversation id, linked to the box: %+v %v", bound, err)
	}
	report(bound, "remote-bound")
	if got := taken(other); len(got) != 0 {
		t.Fatalf("no conversation drew it, so the tenant-wide path does not hand it out: %v", got)
	}
	if got := takenWithBox(WithAgentID(context.Background(), "claude-code")); len(got) != 0 {
		t.Fatalf("a conversation with an agent id took it through the box: %v", got)
	}
	if got := takenWithBox(other); len(got) != 1 || got[0] != "remote-bound" {
		t.Fatalf("the remote conversation using the box gets it: %v", got)
	}
	if got := takenWithBox(other); len(got) != 0 {
		t.Fatalf("delivered once: %v", got)
	}

	held, _, err := h.svc.CreateDesign(context.Background(), tenant.TenantID, b, DesignInput{Topic: "相簿設定", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	report(held, "remote-held")
	if _, err := h.pool.Exec(`UPDATE boxes SET agent_id='claude-code' WHERE id=$1`, b.ID); err != nil {
		t.Fatal(err)
	}
	if got := takenWithBox(other); len(got) != 0 {
		t.Fatalf("the box is held by a conversation with an agent id: %v", got)
	}
}
