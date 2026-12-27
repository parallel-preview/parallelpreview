package boxes

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// All four feedback fields are required; what gets stored is trimmed of surrounding whitespace and truncated to the limit.
func TestSubmitFeedbackAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-feedback", PlanPro, 3201)

	if _, err := h.svc.SubmitFeedback(ctx, Feedback{TenantID: tenant.TenantID, Task: "go test", Usage: "sync", Problems: "  ", Suggestions: "無"}); err == nil || !strings.Contains(err.Error(), "problems is required") {
		t.Fatalf("blank problems must be rejected: %v", err)
	}
	// When several fields are missing, list them all at once rather than one at a time.
	if _, err := h.svc.SubmitFeedback(ctx, Feedback{TenantID: tenant.TenantID, Usage: "sync"}); err == nil || !strings.Contains(err.Error(), "task, problems, suggestions are required") {
		t.Fatalf("missing fields must be listed together: %v", err)
	}

	long := strings.Repeat("坑", feedbackFieldMax+10)
	id, err := h.svc.SubmitFeedback(ctx, Feedback{TenantID: tenant.TenantID, ClientName: "claude-code", Task: " go test ", Usage: "sandbox_sync → sandbox_exec", Problems: long, Suggestions: "無"})
	if err != nil {
		t.Fatal(err)
	}
	f, err := h.store.GetFeedback(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if f.Task != "go test" || f.ClientName != "claude-code" || len([]rune(f.Problems)) != feedbackFieldMax+1 || f.Status != FeedbackOpen {
		t.Fatalf("stored: task=%q client=%q problems length=%d status=%q", f.Task, f.ClientName, len([]rune(f.Problems)), f.Status)
	}
}

// The team's /internal/feedback: rejected without a token; create, list (across tenants, filter by status and tenant, page toward older), get one, update status and note, delete.
func TestInternalFeedbackCRUDAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	a, _ := seedTenant(t, h.pool, "tenant-fb-a", PlanPro, 3301)
	b, _ := seedTenant(t, h.pool, "tenant-fb-b", PlanFree, 3302)
	it := map[string]string{"X-Internal-Token": "internal-token"}

	if code, _ := h.call(h.internal, "GET", "/internal/feedback", "", nil, nil); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := h.call(h.internal, "GET", "/internal/feedback", "", nil, map[string]string{"X-Internal-Token": "wrong"}); code != 401 {
		t.Fatalf("wrong token: %d", code)
	}

	create := func(tenant, task string) Feedback {
		raw, _ := json.Marshal(map[string]string{"tenantId": tenant, "boxId": "box1", "clientName": "claude-code", "task": task, "usage": "sync", "problems": "none", "suggestions": "無"})
		code, body := h.call(h.internal, "POST", "/internal/feedback", "", raw, it)
		if code != 201 {
			t.Fatalf("create: %d %s", code, body)
		}
		var f Feedback
		_ = json.Unmarshal([]byte(body), &f)
		return f
	}
	f1 := create(a.TenantID, "第一筆")
	create(b.TenantID, "第二筆")
	f3 := create(a.TenantID, "第三筆")
	if f1.TenantLogin == "" || f1.Status != FeedbackOpen {
		t.Fatalf("created item must carry the account login and status open: %+v", f1)
	}
	if code, _ := h.call(h.internal, "POST", "/internal/feedback", "", []byte(`{"task":"x","usage":"x","problems":"x","suggestions":"x"}`), it); code != 400 {
		t.Fatalf("missing tenantId must give 400: %d", code)
	}

	list := func(query string) (out struct {
		Feedback   []Feedback `json:"feedback"`
		NextBefore int64      `json:"nextBefore"`
	}) {
		code, body := h.call(h.internal, "GET", "/internal/feedback"+query, "", nil, it)
		if code != 200 {
			t.Fatalf("list %s: %d %s", query, code, body)
		}
		_ = json.Unmarshal([]byte(body), &out)
		return out
	}
	if all := list(""); len(all.Feedback) != 3 || all.Feedback[0].ID != f3.ID {
		t.Fatalf("all tenants, newest first: %+v", all.Feedback)
	}
	if onlyA := list("?tenant=" + a.TenantID); len(onlyA.Feedback) != 2 {
		t.Fatalf("filter by tenant: %d items", len(onlyA.Feedback))
	}
	page := list("?limit=2")
	if len(page.Feedback) != 2 || page.NextBefore == 0 {
		t.Fatalf("first page: %+v", page)
	}
	if next := list(fmt.Sprintf("?limit=2&before=%d", page.NextBefore)); len(next.Feedback) != 1 || next.Feedback[0].ID != f1.ID || next.NextBefore != 0 {
		t.Fatalf("second page: %+v", next)
	}

	path := fmt.Sprintf("/internal/feedback/%d", f1.ID)
	if code, body := h.call(h.internal, "PATCH", path, "", []byte(`{"status":"done","teamNote":"已加預拉 postgres"}`), it); code != 200 || !strings.Contains(body, `"status":"done"`) || !strings.Contains(body, "已加預拉 postgres") {
		t.Fatalf("update status and note: %d %s", code, body)
	}
	if code, _ := h.call(h.internal, "PATCH", path, "", []byte(`{"status":"maybe"}`), it); code != 400 {
		t.Fatalf("invalid status must give 400: %d", code)
	}
	if code, _ := h.call(h.internal, "PATCH", path, "", []byte(`{"task":"  "}`), it); code != 400 {
		t.Fatalf("emptying a field must give 400: %d", code)
	}
	if open := list("?status=open"); len(open.Feedback) != 2 {
		t.Fatalf("filter open: %d items", len(open.Feedback))
	}
	if code, body := h.call(h.internal, "GET", path, "", nil, it); code != 200 || !strings.Contains(body, `"task":"第一筆"`) {
		t.Fatalf("get one: %d %s", code, body)
	}

	if code, _ := h.call(h.internal, "DELETE", path, "", nil, it); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	if code, _ := h.call(h.internal, "GET", path, "", nil, it); code != 404 {
		t.Fatalf("must be 404 after delete: %d", code)
	}
	if code, _ := h.call(h.internal, "DELETE", path, "", nil, it); code != 404 {
		t.Fatalf("deleting again must give 404: %d", code)
	}
}
