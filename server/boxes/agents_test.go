package boxes

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// agents_test.go — "what the AI is doing now" on list cards, and what an agent taking over needs (goal, steps).
// "Frozen" is not a state shown to people: they need to know whether the AI is still there and whose move it is.

func TestAgentStateOf(t *testing.T) {
	now := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { v := now.Add(-d); return &v }
	alive := map[string]AgentPresence{"a1": {LastSeenAt: now.Add(-30 * time.Second)}}
	gone := map[string]AgentPresence{"a1": {LastSeenAt: now.Add(-4 * time.Minute)}}
	left := map[string]AgentPresence{"a1": {LastSeenAt: now.Add(-30 * time.Second), LeftAt: ago(20 * time.Second)}}
	box := func(status string, idle time.Duration, agent string) *Box {
		return &Box{Status: status, CreatedAt: now.Add(-2 * time.Hour), LastUsedAt: ago(idle), AgentID: agent}
	}
	for _, c := range []struct {
		name     string
		b        *Box
		presence map[string]AgentPresence
		want     string
	}{
		{"called just now", box(StatusReady, time.Minute, "a1"), alive, AgentWorking},
		{"older adapter without id: go by idle time", box(StatusReady, time.Minute, ""), nil, AgentWorking},
		{"conversation alive, untouched past the freeze threshold: busy elsewhere", box(StatusReady, 15*time.Minute, "a1"), alive, AgentAway},
		{"frozen, conversation alive: busy elsewhere", box(StatusFrozen, 11*time.Minute, "a1"), alive, AgentAway},
		{"conversation said it is leaving", box(StatusReady, time.Minute, "a1"), left, AgentLeft},
		{"no heartbeat for three minutes: conversation gone", box(StatusFrozen, 20*time.Minute, "a1"), gone, AgentLeft},
		{"conversation alive but untouched for an hour: stopped", box(StatusFrozen, 61*time.Minute, "a1"), alive, AgentIdle},
		{"unknown caller, untouched for an hour: stopped", box(StatusFrozen, 2*time.Hour, ""), nil, AgentIdle},
		{"id not in agents table (cleaned up): go by idle time", box(StatusReady, time.Minute, "a9"), alive, AgentWorking},
		{"takeover also has a state", box(StatusTakeover, time.Minute, "a1"), alive, AgentWorking},
	} {
		got := agentStateOf(c.b, c.presence, now, 10*time.Minute)
		if got == nil || got.State != c.want {
			t.Errorf("%s: want %s, got %+v", c.name, c.want, got)
		}
	}
	for _, status := range []string{StatusTerminated, StatusStopping, StatusInterrupted, StatusSpare} {
		if got := agentStateOf(box(status, time.Minute, "a1"), alive, now, 10*time.Minute); got != nil {
			t.Errorf("a %s box has no next step for a person, so no AI state: %+v", status, got)
		}
	}
	if got := agentStateOf(box(StatusReady, 90*time.Second, "a1"), alive, now, 10*time.Minute); got.IdleSec != 90 {
		t.Errorf("idleSec must be computed from last_used_at: %d", got.IdleSec)
	}
}

func TestScreenActive(t *testing.T) {
	now := time.Now()
	at := func(d time.Duration) *time.Time { v := now.Add(-d); return &v }
	for _, c := range []struct {
		name string
		b    Box
		want bool
	}{
		{"screen changed just now", Box{Status: StatusReady, ScreenInUse: true, ScreenChangedAt: at(30 * time.Second)}, true},
		{"unchanged for over two minutes still counts: the AI is running tests on a still screen", Box{Status: StatusReady, ScreenInUse: true, ScreenChangedAt: at(3 * time.Minute)}, true},
		{"older boxd without change time still counts", Box{Status: StatusReady, ScreenInUse: true}, true},
		{"nothing on screen", Box{Status: StatusReady, ScreenInUse: false, ScreenChangedAt: at(time.Second)}, false},
		{"a frozen box has no live screen", Box{Status: StatusFrozen, ScreenInUse: true, ScreenChangedAt: at(time.Second)}, false},
	} {
		if got := screenActive(&c.b); got != c.want {
			t.Errorf("%s: want %v, got %v", c.name, c.want, got)
		}
	}
}

func TestCleanAgentID(t *testing.T) {
	for in, want := range map[string]string{
		"a1b2-c3_d4":            "a1b2-c3_d4",
		"  ok  ":                "ok",
		"":                      "",
		"has space":             "",
		"../etc":                "",
		strings.Repeat("x", 65): "",
	} {
		if got := CleanAgentID(in); got != want {
			t.Errorf("CleanAgentID(%q) = %q, want %q", in, got, want)
		}
	}
}

// A poster is given only when the screen had something: a box without a screen would capture just a black desktop and a cursor before freezing.
func TestPosterOnlyWhenTheScreenHadSomething(t *testing.T) {
	s := &Service{}
	if got := s.PosterURL(context.Background(), &Box{PosterKey: "t/b/poster/screen.png", ScreenInUse: false}); got != "" {
		t.Fatalf("a box with nothing on screen must have no poster: %q", got)
	}
}

func TestAgentHeartbeatAndLeaveShowOnTheList(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "ag-list", "free", 8901)

	h.spare()
	actx := WithAgentID(ctx, "agent-one")
	b, err := h.svc.Start(actx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}},
		Name: "退款流程", Goal: "讓會員中心的退款按鈕真的把退款寫進帳本；在瀏覽器走完一次退款就算完成"})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := h.store.Get(ctx, b.ID)
	if got.Goal == "" || got.AgentID != "agent-one" {
		t.Fatalf("starting a box must record the goal and which agent started it: goal=%q agent=%q", got.Goal, got.AgentID)
	}

	hdr := map[string]string{AgentHeader: "agent-one"}
	if code, body := h.call(h.rest, "POST", "/v1/agents/agent-one/heartbeat", key, []byte(`{"client":"claude-code"}`), hdr); code != 200 {
		t.Fatalf("heartbeat: %d %s", code, body)
	}
	list := func() map[string]any {
		code, body := h.call(h.rest, "GET", "/v1/boxes", key, nil, nil)
		if code != 200 {
			t.Fatalf("list: %d %s", code, body)
		}
		var out struct {
			Boxes []map[string]any `json:"boxes"`
		}
		_ = json.Unmarshal([]byte(body), &out)
		for _, x := range out.Boxes {
			if x["id"] == b.ID {
				return x
			}
		}
		t.Fatalf("%s not in the list: %s", b.ID, body)
		return nil
	}
	first := list()
	if first["goal"] != got.Goal {
		t.Fatalf("list card must carry the goal: %v", first["goal"])
	}
	if a, _ := first["agent"].(map[string]any); a == nil || a["state"] != AgentWorking {
		t.Fatalf("just started, conversation alive: want working, got %v", first["agent"])
	}
	if first["screenActive"] != false {
		t.Fatalf("a box with nothing on screen has no screen: %v", first["screenActive"])
	}

	// conversation closed: the adapter calls leave; the box was neither handed over nor stopped, so the AI has stopped.
	if code, body := h.call(h.rest, "POST", "/v1/agents/agent-one/leave", key, nil, hdr); code != 200 {
		t.Fatalf("leave: %d %s", code, body)
	}
	if a, _ := list()["agent"].(map[string]any); a == nil || a["state"] != AgentLeft {
		t.Fatalf("after the conversation closes want left, got %v", a)
	}

	// a new conversation takes over: once it touches the box, the box is its own and the state returns to working.
	h.call(h.rest, "POST", "/v1/agents/agent-two/heartbeat", key, nil, map[string]string{AgentHeader: "agent-two"})
	if _, err := h.svc.Exec(WithAgentID(ctx, "agent-two"), b, ExecRequest{Cmd: "true", Note: "接手：先看看狀態"}); err != nil {
		t.Fatal(err)
	}
	if a, _ := list()["agent"].(map[string]any); a == nil || a["state"] != AgentWorking {
		t.Fatalf("after handing over want working again, got %v", a)
	}
	// a person acting on the box in the app (no agent id) does not reassign the box.
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "true", Note: "人跑的"}); err != nil {
		t.Fatal(err)
	}
	if after, _ := h.store.Get(ctx, b.ID); after.AgentID != "agent-two" {
		t.Fatalf("a call without agent id must not overwrite agent_id: %q", after.AgentID)
	}

	if code, _ := h.call(h.rest, "POST", "/v1/agents/bad%20id/heartbeat", key, nil, nil); code != 400 {
		t.Fatalf("invalid agent id must be 400, got %d", code)
	}
	// another tenant using the same id does not affect this tenant's agent.
	_, other := seedTenant(t, h.pool, "ag-other", "free", 8902)
	h.call(h.rest, "POST", "/v1/agents/agent-two/leave", other, nil, nil)
	if a, _ := list()["agent"].(map[string]any); a == nil || a["state"] != AgentWorking {
		t.Fatalf("another tenant's leave must not affect this box, got %v", a)
	}
}

// An agent taking over can see the AI state itself (teammates without the app rely on it too): sandbox_status and sandbox_list use the
// same logic as the list page, plus thisConversation, so working can be told apart as itself or another conversation.
func TestStatusAndListTellWhetherAnotherConversationIsOnTheBox(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "ag-pickup", "free", 8904)

	h.spare()
	one := WithAgentID(ctx, "agent-one")
	b, err := h.svc.Start(one, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}, Goal: "把結帳頁的地址記住"})
	if err != nil {
		t.Fatal(err)
	}
	h.call(h.rest, "POST", "/v1/agents/agent-one/heartbeat", key, nil, map[string]string{AgentHeader: "agent-one"})
	two := WithAgentID(ctx, "agent-two")
	listed := func(c context.Context) *AgentView {
		res, err := h.svc.ListBoxes(c, tenant.TenantID, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range res.Boxes {
			if x.ID == b.ID {
				return x.Agent
			}
		}
		t.Fatalf("%s not in sandbox_list", b.ID)
		return nil
	}
	fresh := func() *Box {
		got, err := h.store.Get(ctx, b.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	// the conversation that started the box is alive: it sees thisConversation; another conversation sees working but not itself.
	if a := h.svc.Status(one, fresh()).Agent; a == nil || a.State != AgentWorking || !a.ThisConversation {
		t.Fatalf("the starting conversation viewing its own box: %+v", a)
	}
	if a := h.svc.Status(two, fresh()).Agent; a == nil || a.State != AgentWorking || a.ThisConversation {
		t.Fatalf("another conversation should see someone else using it, got %+v", a)
	}
	if a := listed(two); a == nil || a.State != AgentWorking || a.ThisConversation {
		t.Fatalf("sandbox_list must carry the AI state too: %+v", a)
	}
	// reading status does not touch the box: after agent-two reads it, the box still belongs to agent-one.
	if got := fresh(); got.AgentID != "agent-one" {
		t.Fatalf("sandbox_status/sandbox_list are read-only and must not assign the box to the reader: %q", got.AgentID)
	}

	// the starting conversation closes: the one taking over sees left, and the box becomes its own after it acts.
	h.call(h.rest, "POST", "/v1/agents/agent-one/leave", key, nil, map[string]string{AgentHeader: "agent-one"})
	if a := h.svc.Status(two, fresh()).Agent; a == nil || a.State != AgentLeft {
		t.Fatalf("after the conversation closes want left: %+v", a)
	}
	h.call(h.rest, "POST", "/v1/agents/agent-two/heartbeat", key, nil, map[string]string{AgentHeader: "agent-two"})
	if _, err := h.svc.Exec(two, fresh(), ExecRequest{Cmd: "true", Note: "接手"}); err != nil {
		t.Fatal(err)
	}
	if a := listed(two); a == nil || a.State != AgentWorking || !a.ThisConversation {
		t.Fatalf("after taking over it is in use by this conversation: %+v", a)
	}
	// the app (no agent id) viewing the list: never thisConversation.
	if a := listed(ctx); a == nil || a.ThisConversation {
		t.Fatalf("a call without agent id is never thisConversation: %+v", a)
	}
}

func TestHeartbeatRecordsWhenTheScreenLastChanged(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	b := h.spare()
	still := 40
	if err := h.store.HeartbeatBoxd(ctx, b.ID, "v", nil, true, &still); err != nil {
		t.Fatal(err)
	}
	got, _ := h.store.Get(ctx, b.ID)
	if got.ScreenChangedAt == nil {
		t.Fatal("a reported screenStillSec must record the change time")
	}
	if d := time.Since(*got.ScreenChangedAt); d < 35*time.Second || d > 2*time.Minute {
		t.Fatalf("change time should be about 40s ago, off by %s", d)
	}
	if err := h.store.HeartbeatBoxd(ctx, b.ID, "v", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.store.Get(ctx, b.ID); got.ScreenChangedAt != nil {
		t.Fatalf("not reported (older boxd, no screen) means unknown: %v", got.ScreenChangedAt)
	}
}

func TestStatusGivesGoalAndStepsWithoutAdapterNoise(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "ag-steps", "free", 8903)

	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}, Goal: "把結帳頁的地址記住"})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []eventFields{
		{Kind: EventSync, Summary: "sync", Target: ".psbx-sync/abc123"},
		{Kind: EventExec, Summary: "node /work/.psbx-sync/abc123/compare.mjs /work/.psbx-sync/abc123/manifest '/work/app' 5000", Note: "Compare local files with app before syncing"},
		{Kind: EventSync, Summary: "sync", Target: "app"},
		{Kind: EventExec, Summary: "npm ci", Note: "裝相依套件"},
		{Kind: EventExec, Summary: "npm run dev", Note: "開 dev server", Detail: DetailBackground},
	} {
		if _, err := h.store.InsertBoxEvent(ctx, b.TenantID, b.ID, f, nil, true); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	v := h.svc.Status(ctx, b)
	if v.Goal != "把結帳頁的地址記住" {
		t.Fatalf("sandbox_status must return the goal: %q", v.Goal)
	}
	var got []string
	for _, e := range v.Steps {
		if strings.Contains(e.Summary, ".psbx-sync") || strings.HasPrefix(e.Target, ".psbx-sync") {
			t.Fatalf("adapter file-comparison housekeeping must not be shown to the agent taking over: %+v", e)
		}
		got = append(got, e.Kind+":"+e.Summary+e.Target)
	}
	joined := strings.Join(got, " | ")
	if !strings.Contains(joined, "sync:syncapp | exec:npm ci | exec:npm run dev") {
		t.Fatalf("steps must be oldest first and only real work: %s", joined)
	}
}
