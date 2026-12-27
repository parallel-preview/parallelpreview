package boxes

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// status_extras_test.go — extra fields in sandbox_status, sandbox_list and REST:
// boxdVersion/imageId, freeze (when it freezes and what keeps it awake), the test database connection file, recent notes,
// boxes without a conversation id, clearing activity records, and a clear 423 during a human takeover. Needs a real Postgres (skipped without TEST_POSTGRES_URI).

func TestStatusSaysImageBoxdAndWhatKeepsItAwake(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	useMicroVM(t, h)
	h.svc.freezeAfter, h.svc.backgroundBusy, h.svc.urlBusy = 10*time.Minute, time.Hour, 2*time.Hour
	tenant, _ := seedTenant(t, h.pool, "tenant-status-x", PlanPro, 3301)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.PlacementKind != PlacementMicroVM {
		t.Fatalf("microVM box: %v %+v", err, b)
	}
	h.boxd.mu.Lock()
	h.boxd.procSummary = ProcSummary{Running: 2}
	h.boxd.containers = []map[string]any{{"name": "psbx-testdb-ci", "image": "postgres:16-alpine", "status": "Up 3 minutes"}, {"name": "redis", "image": "redis:7"}}
	h.boxd.mu.Unlock()
	fresh, _ := h.store.Get(ctx, b.ID)
	v := h.svc.Status(ctx, fresh)
	if v.ImageID != "img1" || v.BoxdVersion != "test" {
		t.Fatalf("status must say the box image and the live boxd version: image=%q boxd=%q", v.ImageID, v.BoxdVersion)
	}
	if v.Freeze == nil || v.Freeze.At == "" || len(v.Freeze.BlockedBy) != 1 || v.Freeze.BlockedBy[0].Reason != "background" || v.Freeze.BlockedBy[0].Until == "" {
		t.Fatalf("background commands keep it awake until a time, and the freeze time follows: %+v", v.Freeze)
	}
	until, _ := time.Parse(time.RFC3339, v.Freeze.BlockedBy[0].Until)
	at, _ := time.Parse(time.RFC3339, v.Freeze.At)
	if !at.Equal(until) || at.Sub(lastUse(fresh)) < 59*time.Minute {
		t.Fatalf("freeze.at should be the background limit, an hour after the last call: at=%s until=%s last=%s", at, until, lastUse(fresh))
	}
	if v.Running == nil || len(v.Running.Containers) != 2 || v.Running.Containers[0]["envFile"] != "/work/.sbx/testdb/ci.env" || v.Running.Containers[1]["envFile"] != nil {
		t.Fatalf("a psbx-testdb container must point at its connection file: %+v", v.Running)
	}
	// A human is taking over: no deadline, so no at
	if _, err := h.svc.RequestTakeover(ctx, fresh, "sign in", true); err != nil {
		t.Fatal(err)
	}
	fresh, _ = h.store.Get(ctx, b.ID)
	v = h.svc.Status(ctx, fresh)
	if v.Freeze == nil || v.Freeze.At != "" || v.Freeze.BlockedBy[0].Reason != "takeover" {
		t.Fatalf("a takeover keeps it awake until it ends: %+v", v.Freeze)
	}
}

func TestListShowsRecentNotesAndUntrackedCallers(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-list-notes", PlanPro, 3302)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, note := range []string{"安裝依賴", "用 dev 測試帳號 3 登入", "跑 e2e", "截圖"} {
		cp := *b
		if _, err := h.svc.Exec(ctx, &cp, ExecRequest{Cmd: "true", Note: note}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := h.svc.ListBoxes(ctx, tenant.TenantID, false)
	if err != nil || len(list.Boxes) != 1 {
		t.Fatalf("list: %+v %v", list, err)
	}
	item := list.Boxes[0]
	if strings.Join(item.RecentNotes, "|") != "用 dev 測試帳號 3 登入|跑 e2e|截圖" {
		t.Fatalf("recentNotes should be the last three notes, oldest first: %v", item.RecentNotes)
	}
	// A box opened and used by calls without a conversation id (API key scripts) is marked untracked, so it does not look like another conversation is still using it
	if item.Agent == nil || !item.Agent.Untracked {
		t.Fatalf("a box used without a conversation id must be marked untracked: %+v", item.Agent)
	}
	cp := *b
	if _, err := h.svc.Exec(WithAgentID(WithToolCall(ctx), "adapter-agent-9"), &cp, ExecRequest{Cmd: "true", Note: "from the adapter"}); err != nil {
		t.Fatal(err)
	}
	list, _ = h.svc.ListBoxes(WithAgentID(ctx, "adapter-agent-9"), tenant.TenantID, false)
	if a := list.Boxes[0].Agent; a == nil || a.Untracked || !a.ThisConversation {
		t.Fatalf("after a call from a conversation it is tracked: %+v", a)
	}
}

func TestDeleteBoxEventsClearsTheTimeline(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "tenant-clear-events", PlanPro, 3303)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cp := *b
	if _, err := h.svc.Exec(ctx, &cp, ExecRequest{Cmd: "true", Note: "用中文寫的測試步驟"}); err != nil {
		t.Fatal(err)
	}
	if evs, _ := h.store.ListBoxEvents(ctx, b.ID, 50); len(evs) == 0 {
		t.Fatal("expected some events before clearing")
	}
	_, otherKey := seedTenant(t, h.pool, "tenant-clear-other", PlanPro, 3304)
	if code, _ := h.call(h.rest, "DELETE", "/v1/boxes/"+b.ID+"/events", otherKey, nil, nil); code != 404 {
		t.Fatalf("another tenant must not clear it: %d", code)
	}
	code, body := h.call(h.rest, "DELETE", "/v1/boxes/"+b.ID+"/events", key, nil, nil)
	if code != 200 || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("clear events: %d %s", code, body)
	}
	if evs, _ := h.store.ListBoxEvents(ctx, b.ID, 50); len(evs) != 0 {
		t.Fatalf("timeline should be empty: %+v", evs)
	}
}

func TestTakeoverLockedSaysSinceWhenAndWhatStillWorks(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-locked", PlanPro, 3305)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.RequestTakeover(ctx, b, "please sign in", false); err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	h.boxd.viewers = 1
	h.boxd.mu.Unlock()
	fresh, _ := h.store.Get(ctx, b.ID)
	_, err = h.svc.Exec(ctx, fresh, ExecRequest{Cmd: "true", Note: "x"})
	var ue *UserError
	if !errors.As(err, &ue) || ue.Status != 423 || !strings.Contains(ue.Msg, "since ") || !strings.Contains(ue.Msg, "a sandbox_takeover asked them to") ||
		!strings.Contains(ue.Msg, "at the latest") || !strings.Contains(ue.Msg, "sandbox_status") {
		t.Fatalf("423 must say since when, why and what still works: %v", err)
	}
}

// Scene URL forwarding failures reported by boxd are attached to services by targetPort; unmatched ones (port 0) and links are not attached.
func TestProxyErrorsLandOnTheServiceByTargetPort(t *testing.T) {
	at := time.Date(2026, 10, 6, 1, 0, 0, 0, time.UTC)
	services := []ServiceView{
		{ServiceSpec: ServiceSpec{Name: "web", Port: 80, TargetPort: 5173, Web: true}},
		{ServiceSpec: ServiceSpec{Name: "api", Port: 3000}},
		{ServiceSpec: ServiceSpec{Name: "other", Port: 5173, FromBox: "otherbox"}},
	}
	attachProxyErrors(services, &Health{SceneErrors: []SceneProxyError{
		{Target: "http://127.0.0.1:5173", Port: 5173, At: at, Status: 502, Error: "dial tcp 127.0.0.1:5173: connect: connection refused", Count: 3},
		{Target: "", Port: 0, At: at, Status: 502, Error: "scene URL x: no web service"},
	}})
	if e := services[0].LastProxyError; e == nil || e.Count != 3 || !strings.Contains(e.Error, "refused") {
		t.Fatalf("web service should carry the proxy error: %+v", services[0].LastProxyError)
	}
	if services[1].LastProxyError != nil || services[2].LastProxyError != nil {
		t.Fatalf("other services must stay clean: %+v %+v", services[1].LastProxyError, services[2].LastProxyError)
	}
	attachProxyErrors(services, nil)
}
