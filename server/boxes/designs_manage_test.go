package boxes

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"sort"
	"testing"
	"time"
)

// Final: a new design is open and under "Ready for you" (?status=open); marking it final takes it off, the full list and the design page show the state, people with the share link don't;
// a new version from the AI reopens it; a version from the app older than the latest doesn't count as final (the AI drew a new one at the moment of the tap); other accounts can't change it.
func TestDesignFinalAgainstPostgres(t *testing.T) {
	h, tenant, key, _, _ := designHarness(t)
	ctx := WithAgentID(context.Background(), "designer")
	spec := json.RawMessage(`{"boards":[]}`)
	draw := func() *Design {
		t.Helper()
		d, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, nil, DesignInput{Topic: "首頁", Spec: spec})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	list := func(path, auth string) map[string]DesignView {
		t.Helper()
		code, body := h.call(h.rest, http.MethodGet, path, auth, nil, nil)
		var out struct {
			Designs []DesignView `json:"designs"`
		}
		if code != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		byID := map[string]DesignView{}
		for _, d := range out.Designs {
			byID[d.ID] = d
		}
		return byID
	}
	final := func(designID, auth string, req map[string]any) (int, string) {
		t.Helper()
		body, _ := json.Marshal(req)
		return h.call(h.rest, http.MethodPost, "/v1/designs/"+designID+"/final", auth, body, map[string]string{"Content-Type": "application/json"})
	}

	d1 := draw()
	if got := list("/v1/designs?status=open", key); got[d1.ID].ID == "" || got[d1.ID].Final {
		t.Fatalf("a new design is open: %+v", got)
	}
	if code, body := final(d1.DesignID, key, map[string]any{"final": true, "version": 1}); code != http.StatusOK || body != `{"final":true}` {
		t.Fatalf("final: %d %s", code, body)
	}
	if got := list("/v1/designs?status=open", key); len(got) != 0 {
		t.Fatalf("a final design leaves the open list: %+v", got)
	}
	if got := list("/v1/designs", key); !got[d1.ID].Final {
		t.Fatalf("the whole list says it is final: %+v", got)
	}
	if got := list("/v1/designs/"+d1.DesignID, key); !got[d1.ID].Final {
		t.Fatalf("the design page says it is final: %+v", got)
	}
	if got := list("/v1/designs/"+d1.DesignID, ""); got[d1.ID].ID == "" || got[d1.ID].Final {
		t.Fatalf("someone with the link does not see the state: %+v", got)
	}
	d2 := draw()
	if got := list("/v1/designs?status=open", key); got[d2.ID].ID == "" || got[d2.ID].Final {
		t.Fatalf("a new version is open again: %+v", got)
	}
	if code, body := final(d1.DesignID, key, map[string]any{"final": true, "version": 1}); code != http.StatusOK || body != `{"final":false}` {
		t.Fatalf("a tap on the version before the latest does not make the latest final: %d %s", code, body)
	}
	if code, body := final(d1.DesignID, key, map[string]any{"final": true}); code != http.StatusOK || body != `{"final":true}` {
		t.Fatalf("no version means the latest: %d %s", code, body)
	}
	if code, body := final(d1.DesignID, key, map[string]any{"final": false}); code != http.StatusOK || body != `{"final":false}` {
		t.Fatalf("undo: %d %s", code, body)
	}
	if got := list("/v1/designs?status=open", key); got[d2.ID].ID == "" {
		t.Fatalf("undo puts it back on the open list: %+v", got)
	}
	if code, body := final(d1.DesignID, key, map[string]any{"version": 2}); code != http.StatusBadRequest {
		t.Fatalf("final is required: %d %s", code, body)
	}
	_, strangerKey := seedTenant(t, h.pool, "design-final-stranger", PlanPro, 9405)
	if code, body := final(d1.DesignID, strangerKey, map[string]any{"final": true}); code != http.StatusNotFound {
		t.Fatalf("another account cannot change it: %d %s", code, body)
	}
}

// "Ready for you" lists only designs waiting for the person: once they report on the latest version it leaves, like a handoff after its report; the full list still has it, and it isn't final.
// A report on an older version doesn't count; a new version from the AI brings it back, and a report on that version takes it off again.
func TestDesignReadyAfterReportAgainstPostgres(t *testing.T) {
	h, tenant, key, _, _ := designHarness(t)
	ctx := WithAgentID(context.Background(), "designer")
	spec := json.RawMessage(`{"boards":[]}`)
	draw := func() *Design {
		t.Helper()
		d, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, nil, DesignInput{Topic: "登入頁", Spec: spec})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	list := func(path string) map[string]DesignView {
		t.Helper()
		code, body := h.call(h.rest, http.MethodGet, path, key, nil, nil)
		var out struct {
			Designs []DesignView `json:"designs"`
		}
		if code != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		byID := map[string]DesignView{}
		for _, d := range out.Designs {
			byID[d.ID] = d
		}
		return byID
	}
	report := func(d *Design, reportID string) {
		t.Helper()
		r := HumanReport{ID: reportID, ReviewID: d.ID, Text: "改", Notes: []json.RawMessage{}, Recordings: []json.RawMessage{}}
		if out := postDesignReport(t, h, key, d.DesignID, r); out.Code != http.StatusOK {
			t.Fatalf("report on v%d: %d %s", d.Version, out.Code, out.Body.String())
		}
	}

	v1 := draw()
	if got := list("/v1/designs?status=open"); got[v1.ID].ID == "" {
		t.Fatalf("a new design waits for the person: %+v", got)
	}
	report(v1, "ready-report-v1")
	if got := list("/v1/designs?status=open"); len(got) != 0 {
		t.Fatalf("a reported version leaves Ready for you: %+v", got)
	}
	if got := list("/v1/designs"); got[v1.ID].ID == "" || got[v1.ID].Final {
		t.Fatalf("the whole list keeps it, not final: %+v", got)
	}
	v2 := draw()
	if got := list("/v1/designs?status=open"); got[v2.ID].ID == "" {
		t.Fatalf("the next version is back on Ready for you: %+v", got)
	}
	report(v1, "ready-report-v1-again")
	if got := list("/v1/designs?status=open"); got[v2.ID].ID == "" {
		t.Fatalf("a report on an older version leaves the latest waiting: %+v", got)
	}
	report(v2, "ready-report-v2")
	if got := list("/v1/designs?status=open"); len(got) != 0 {
		t.Fatalf("a report on the latest version takes it off again: %+v", got)
	}
}

// "Ready for you" keeps only designs drawn within designOpenFor: once the latest version has sat longer it leaves, the full list still has it and it isn't final; a new version from the AI brings it back.
func TestDesignReadyWithinOpenWindowAgainstPostgres(t *testing.T) {
	h, tenant, key, _, _ := designHarness(t)
	ctx := WithAgentID(context.Background(), "designer")
	draw := func() *Design {
		t.Helper()
		d, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, nil, DesignInput{Topic: "設定頁", Spec: json.RawMessage(`{"boards":[]}`)})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	list := func(path string) map[string]DesignView {
		t.Helper()
		code, body := h.call(h.rest, http.MethodGet, path, key, nil, nil)
		var out struct {
			Designs []DesignView `json:"designs"`
		}
		if code != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		byID := map[string]DesignView{}
		for _, d := range out.Designs {
			byID[d.ID] = d
		}
		return byID
	}
	drawnAgo := func(d *Design, ago time.Duration) {
		t.Helper()
		if _, err := h.pool.Exec(`UPDATE designs SET updated_at = now() - make_interval(secs => $2) WHERE id = $1`, d.DesignID, ago.Seconds()); err != nil {
			t.Fatal(err)
		}
	}

	v1 := draw()
	drawnAgo(v1, designOpenFor-time.Hour)
	if got := list("/v1/designs?status=open"); got[v1.ID].ID == "" {
		t.Fatalf("a design drawn within %s waits for the person: %+v", designOpenFor, got)
	}
	drawnAgo(v1, designOpenFor+time.Hour)
	if got := list("/v1/designs?status=open"); len(got) != 0 {
		t.Fatalf("a design left longer than %s leaves Ready for you: %+v", designOpenFor, got)
	}
	if got := list("/v1/designs"); got[v1.ID].ID == "" || got[v1.ID].Final {
		t.Fatalf("the whole list keeps it, not final: %+v", got)
	}
	v2 := draw()
	if got := list("/v1/designs?status=open"); got[v2.ID].ID == "" {
		t.Fatalf("the next version is back on Ready for you: %+v", got)
	}
}

// On handoff this work's designs become final automatically: those of the same conversation or the same box, not other conversations'; drawing more drafts doesn't finalize;
// those with no box yet get linked to the handed-over box so the box page still shows them; a new version reopens them.
func TestDesignsFinalWhenWorkMovesOnAgainstPostgres(t *testing.T) {
	h, tenant, key, b, _ := designHarness(t)
	conv := func(id string) context.Context { return WithAgentID(context.Background(), id) }
	spec := json.RawMessage(`{"boards":[]}`)
	draw := func(ctx context.Context, box *Box, topic string) {
		t.Helper()
		if _, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, box, DesignInput{Topic: topic, Spec: spec}); err != nil {
			t.Fatal(err)
		}
	}
	topics := func(path string) []string {
		t.Helper()
		code, body := h.call(h.rest, http.MethodGet, path, key, nil, nil)
		var out struct {
			Designs []DesignView `json:"designs"`
		}
		if code != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		seen := map[string]bool{}
		for _, d := range out.Designs {
			seen[d.Topic] = true
		}
		list := make([]string, 0, len(seen))
		for topic := range seen {
			list = append(list, topic)
		}
		sort.Strings(list)
		return list
	}
	open := func() []string { t.Helper(); return topics("/v1/designs?status=open") }
	want := func(step string, got []string, topics ...string) {
		t.Helper()
		sort.Strings(topics)
		if !reflect.DeepEqual(got, topics) {
			t.Fatalf("%s: got %v, want %v", step, got, topics)
		}
	}

	draw(conv("a"), nil, "首頁")
	draw(conv("a"), nil, "別份")
	draw(conv("a"), nil, "首頁")
	want("more drafts and new versions stay open", open(), "首頁", "別份")
	draw(conv("b"), nil, "別人的草稿")
	draw(conv("c"), b, "箱子的草稿")
	draw(conv("d"), b, "箱子的另一份")
	want("every draft waits for the person", open(), "首頁", "別份", "別人的草稿", "箱子的草稿", "箱子的另一份")

	if _, err := h.svc.RequestReview(conv("a"), b, "試試看", ReviewEntry{Open: ReviewOpenWeb, Port: 5173}); err != nil {
		t.Fatal(err)
	}
	want("handing over closes the designs of this conversation and this box", open(), "別人的草稿")
	// Final designs still show on the box page: those with the box and those this conversation drew without one, but not other conversations'
	want("the box page still shows them", topics("/v1/boxes/"+b.ID+"/designs"), "首頁", "別份", "箱子的草稿", "箱子的另一份")
	draw(conv("a"), nil, "別份")
	want("a new version after the handover opens it again", open(), "別人的草稿", "別份")
}

func TestDesignSeenAndDeleteAgainstPostgres(t *testing.T) {
	h, tenant, key, b, _ := designHarness(t)
	ctx := WithAgentID(context.Background(), "designer")
	spec := json.RawMessage(`{"boards":[]}`)
	d1, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, b, DesignInput{Topic: "首頁", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	d2, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, b, DesignInput{Topic: "首頁", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, nil, DesignInput{Topic: "服務", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	list := func(path string) map[string]DesignView {
		t.Helper()
		code, body := h.call(h.rest, http.MethodGet, path, key, nil, nil)
		var out struct {
			Designs []DesignView `json:"designs"`
		}
		if code != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		byID := map[string]DesignView{}
		for _, d := range out.Designs {
			byID[d.ID] = d
		}
		return byID
	}
	seen := func(designID string, version int, auth string) (int, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]int{"version": version})
		return h.call(h.rest, http.MethodPost, "/v1/designs/"+designID+"/seen", auth, body, map[string]string{"Content-Type": "application/json"})
	}

	if got := list("/v1/designs"); !got[d2.ID].Unseen || !got[other.ID].Unseen {
		t.Fatalf("new designs are unseen: %+v", got)
	}
	if code, body := seen(d1.DesignID, 1, key); code != http.StatusOK || body != `{"seenVersion":1}` {
		t.Fatalf("seen v1: %d %s", code, body)
	}
	if got := list("/v1/designs/" + d1.DesignID); got[d1.ID].Unseen || !got[d2.ID].Unseen {
		t.Fatalf("seeing v1 leaves v2 unseen: %+v", got)
	}
	if code, body := seen(d1.DesignID, 9, key); code != http.StatusOK || body != `{"seenVersion":2}` {
		t.Fatalf("seen is capped at the latest version: %d %s", code, body)
	}
	if code, body := seen(d1.DesignID, 1, key); code != http.StatusOK || body != `{"seenVersion":2}` {
		t.Fatalf("seen never goes back: %d %s", code, body)
	}
	if got := list("/v1/designs"); got[d2.ID].Unseen || !got[other.ID].Unseen {
		t.Fatalf("seeing one design leaves the others unseen: %+v", got)
	}
	d3, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, nil, DesignInput{Topic: "首頁", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	if got := list("/v1/designs"); !got[d3.ID].Unseen {
		t.Fatalf("a new version is unseen again: %+v", got)
	}
	if got := list("/v1/boxes/" + b.ID + "/designs"); got[d2.ID].Unseen || !got[d3.ID].Unseen {
		t.Fatalf("the box page marks each version: %+v", got)
	}
	if code, body := seen(d1.DesignID, 0, key); code != http.StatusBadRequest {
		t.Fatalf("seen names a version: %d %s", code, body)
	}
	_, strangerKey := seedTenant(t, h.pool, "design-stranger", PlanPro, 9404)
	if code, body := seen(d1.DesignID, 3, strangerKey); code != http.StatusNotFound {
		t.Fatalf("another account cannot mark this design: %d %s", code, body)
	}

	bind := FeedbackConsumerBind{ConsumerID: "design-thread", ReviewID: d3.ID, Host: "codex", Capability: "same-thread-turn-start"}
	if code, body := postFeedbackJSON(t, h, key, "designer", "/v1/feedback-consumers", bind); code != http.StatusOK {
		t.Fatalf("bind: %d %s", code, body)
	}
	report := HumanReport{ID: "design-report-del", ReviewID: d3.ID, Text: "改", Notes: []json.RawMessage{}, Recordings: []json.RawMessage{}}
	if out := postDesignReport(t, h, key, d1.DesignID, report); out.Code != http.StatusOK {
		t.Fatalf("report: %d %s", out.Code, out.Body.String())
	}
	artifacts := h.svc.artifacts.(*fakeArtifacts)
	reportFile := reportTarget{tenantID: tenant.TenantID, designID: d1.DesignID}.filePrefix() + "design-report-del/shot.png"
	_ = artifacts.Put(ctx, reportFile, "image/png", []byte("png"))

	if code, body := h.call(h.rest, http.MethodDelete, "/v1/designs/"+d1.DesignID, strangerKey, nil, nil); code != http.StatusNotFound {
		t.Fatalf("another account cannot delete this design: %d %s", code, body)
	}
	if code, body := h.call(h.rest, http.MethodDelete, "/v1/designs/"+d1.DesignID, key, nil, nil); code != http.StatusOK {
		t.Fatalf("delete: %d %s", code, body)
	}
	if code, body := h.call(h.rest, http.MethodGet, "/v1/designs/"+d1.DesignID, key, nil, nil); code != http.StatusNotFound {
		t.Fatalf("a deleted design is gone: %d %s", code, body)
	}
	if got := list("/v1/designs"); len(got) != 1 || got[other.ID].ID == "" {
		t.Fatalf("the list keeps the other designs: %+v", got)
	}
	if got := list("/v1/boxes/" + b.ID + "/designs"); len(got) != 0 {
		t.Fatalf("the box page no longer shows it: %+v", got)
	}
	for _, d := range []*Design{d1, d2, d3} {
		for _, img := range d.Images {
			if _, err := artifacts.Get(ctx, img.Key); err == nil {
				t.Fatalf("picture %s of v%d is still stored", img.Key, d.Version)
			}
		}
	}
	if _, err := artifacts.Get(ctx, reportFile); err == nil {
		t.Fatal("report files are still stored")
	}
	var messages, bindings int
	if err := h.pool.QueryRow(`SELECT count(*) FROM box_messages WHERE report_id = 'design-report-del'`).Scan(&messages); err != nil || messages != 0 {
		t.Fatalf("reports on the design: %d %v", messages, err)
	}
	if err := h.pool.QueryRow(`SELECT count(*) FROM feedback_review_bindings WHERE review_id = $1`, d3.ID).Scan(&bindings); err != nil || bindings != 0 {
		t.Fatalf("feedback bindings of the design: %d %v", bindings, err)
	}
	if code, body := h.call(h.rest, http.MethodDelete, "/v1/designs/"+d1.DesignID, key, nil, nil); code != http.StatusNotFound {
		t.Fatalf("deleting twice: %d %s", code, body)
	}
	again, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, nil, DesignInput{Topic: "首頁", Spec: spec})
	if err != nil || again.Version != 1 || again.DesignID == d1.DesignID {
		t.Fatalf("the same topic starts a new design: %+v %v", again, err)
	}
}
