package boxes

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// events_test.go — activity log: agent actions must leave a record so the list page can show what each box is doing (requires Postgres).

func TestBoxEventsRecordAgentActionsAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-events", PlanPro, 3001)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "npm ci --legacy-peer-deps"}); err != nil {
		t.Fatal(err)
	}
	h.boxd.buildFP = "fp-events-1"
	if _, err := h.svc.Build(ctx, b, BuildRequest{Dir: "refunds", Cmd: "go build ./...", Out: []string{"bin/app"}}); err != nil {
		t.Fatal(err)
	}

	events, err := h.store.ListBoxEvents(ctx, b.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]BoxEvent{}
	for _, e := range events {
		kinds[e.Kind] = e
	}
	if e, ok := kinds[EventExec]; !ok || e.Summary != "npm ci --legacy-peer-deps" || e.MS == nil || !e.OK {
		t.Fatalf("exec must record an event with a command summary: %+v", events)
	}
	if e, ok := kinds[EventBuild]; !ok || !e.OK {
		t.Fatalf("build must record an event: %+v", events)
	}

	// The list page needs the latest event per box.
	last, err := h.store.LastBoxEvents(ctx, []string{b.ID})
	if err != nil {
		t.Fatal(err)
	}
	if last[b.ID].Kind == "" {
		t.Fatalf("latest event must be retrievable: %+v", last)
	}

	// Output is not recorded, only a summary; overly long commands are truncated.
	long := make([]byte, 400)
	for i := range long {
		long[i] = 'x'
	}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: string(long)}); err != nil {
		t.Fatal(err)
	}
	events, _ = h.store.ListBoxEvents(ctx, b.ID, 1)
	if len(events) != 1 || len([]rune(events[0].Summary)) > eventSummaryMax+1 {
		t.Fatalf("summary must be truncated: %d", len(events[0].Summary))
	}
}

// Activity events store raw content only; the app builds sentences per language, so control must not write words in any language.
func TestBoxEventsStoreRawContentOnlyAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-events-raw", PlanPro, 3002)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "sleep 60", Background: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.ExecHuman(ctx, b, ExecRequest{Cmd: "ls"}); err != nil {
		t.Fatal(err)
	}
	h.boxd.buildFP = "fp-events-raw"
	if _, err := h.svc.Build(ctx, b, BuildRequest{Dir: "refunds/cmd", Cmd: "go build ./...", Out: []string{"bin/app"}}); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Say(ctx, b, "building the refund service"); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.SendHumanMessage(ctx, b, "keep going", nil); err != nil {
		t.Fatal(err)
	}
	_, _ = h.svc.Wire(ctx, b, "api", "box", 0, 0, nil)
	if err := h.svc.Stop(ctx, b, "done"); err != nil {
		t.Fatal(err)
	}

	events, err := h.store.ListBoxEvents(ctx, b.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	find := func(kind, actor, summary string) BoxEvent {
		t.Helper()
		for _, e := range events {
			if e.Kind == kind && e.Actor == actor && e.Summary == summary {
				return e
			}
		}
		t.Fatalf("not found kind=%s actor=%q summary=%q: %+v", kind, actor, summary, events)
		return BoxEvent{}
	}
	if e := find(EventExec, "", "sleep 60"); e.Detail != DetailBackground {
		t.Fatalf("background exec is recorded in detail: %+v", e)
	}
	if e := find(EventExec, ActorHuman, "ls"); e.Detail != "" {
		t.Fatalf("a foreground command run by a human has no detail: %+v", e)
	}
	if e := find(EventBuild, "", "go build ./..."); e.Target != "refunds" || e.Detail != "" {
		t.Fatalf("build records the command and the top-level directory: %+v", e)
	}
	find(EventSay, "", "building the refund service")
	find(EventSay, ActorHuman, "keep going")
	if e := find(EventWire, "", "api"); e.Detail != "box" {
		t.Fatalf("wire records the service name and mode: %+v", e)
	}
	find(EventStop, "", "done")
	for _, e := range events {
		for _, r := range e.Summary + e.Detail + e.Actor {
			if (r >= 0x3000 && r <= 0x9fff) || (r >= 0xff00 && r <= 0xffef) {
				t.Fatalf("control wrote language text: %+v", e)
			}
		}
	}
}

// A human pressing takeover in the app is recorded as done by a human, with no default note and no push; only an agent asking a human to take over sends a push.
func TestHumanTakeoverIsMarkedAndNotPushedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "tenant-takeover-human", PlanPro, 3003)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var pushed []string
	h.svc.onTakeoverRequested = func(_ context.Context, _ *Box, tk *Takeover, _ string) {
		mu.Lock()
		pushed = append(pushed, tk.ID)
		mu.Unlock()
	}

	code, body := h.call(h.rest, "POST", "/v1/boxes/"+b.ID+"/takeover", key, []byte(`{}`), nil)
	if code != 200 || !strings.Contains(body, `"byHuman":true`) || !strings.Contains(body, `"note":""`) {
		t.Fatalf("human takeover: %d %s", code, body)
	}
	human, err := h.store.GetOpenTakeoverByBox(ctx, b.ID)
	if err != nil || !human.ByHuman || human.Note != "" {
		t.Fatalf("human takeover must be marked by_human with no default note: %+v %v", human, err)
	}
	if _, err := h.svc.ReturnTakeover(ctx, tenant.TenantID, human.ID, "", false); err != nil {
		t.Fatal(err)
	}
	agent, err := h.svc.RequestTakeover(ctx, b, "please log in", false)
	if err != nil || agent.ByHuman {
		t.Fatalf("agent takeover request: %+v %v", agent, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(pushed)
		mu.Unlock()
		if n > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	if len(pushed) != 1 || pushed[0] != agent.ID {
		t.Fatalf("only an agent takeover request sends a push: %v (agent %s)", pushed, agent.ID)
	}
	mu.Unlock()

	events, _ := h.store.ListBoxEvents(ctx, b.ID, 20)
	var humanTakeover, humanReturn, agentTakeover bool
	for _, e := range events {
		switch {
		case e.Kind == EventTakeover && e.Actor == ActorHuman && e.Summary == "":
			humanTakeover = true
		case e.Kind == EventReturn && e.Actor == ActorHuman && e.Summary == "":
			humanReturn = true
		case e.Kind == EventTakeover && e.Actor == "" && e.Summary == "please log in":
			agentTakeover = true
		}
	}
	if !humanTakeover || !humanReturn || !agentTakeover {
		t.Fatalf("takeover and return events must show who did them: %+v", events)
	}
}

// Chinese messages and notes over the limit must still be stored: truncating by bytes cuts a character in half and Postgres rejects the whole row.
func TestBoxEventsKeepLongChineseTextAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-events-cjk", PlanPro, 3004)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("編譯退款服務並跑完整測試", 30) // 360 characters
	if err := h.svc.SendHumanMessage(ctx, b, long, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "go test ./...", Note: long}); err != nil {
		t.Fatal(err)
	}
	events, err := h.store.ListBoxEvents(ctx, b.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	var say, exec *BoxEvent
	for i := range events {
		switch events[i].Kind {
		case EventSay:
			say = &events[i]
		case EventExec:
			exec = &events[i]
		}
	}
	if say == nil || exec == nil {
		t.Fatalf("long Chinese message and note must both be stored: %+v", events)
	}
	for _, s := range []string{say.Summary, exec.Note} {
		if !utf8.ValidString(s) || utf8.RuneCountInString(s) != eventSummaryMax+1 || !strings.HasSuffix(s, "…") {
			t.Fatalf("must truncate at %d characters plus an ellipsis: %d characters %q", eventSummaryMax, utf8.RuneCountInString(s), s)
		}
	}
}

// The adapter tells the agent how many files actually changed in the box (changedOnBox), so control must not drop the changed count boxd returns.
func TestSyncPassesBoxdChangedCountAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-sync-changed", PlanPro, 3001)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.svc.Sync(ctx, b, "app", "", strings.NewReader("tar"))
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.Dest != "app" || res.Changed != 3 {
		t.Fatalf("sync result must carry boxd's changed: %+v", res)
	}
}

// Card labels list repos only: synced git working trees count, scratch directories (tools, deps) do not.
func TestBoxReposOnlyListGitReposAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-repos", PlanPro, 3001)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	body := strings.NewReader("tar")
	if _, err := h.svc.Sync(ctx, b, "desktop_app", "desktop_app", body); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Sync(ctx, b, "tools", "", strings.NewReader("tar")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Sync(ctx, b, "worktrees/refunds", "worker", strings.NewReader("tar")); err != nil {
		t.Fatal(err)
	}

	repos, err := h.store.BoxRepos(ctx, []string{b.ID})
	if err != nil {
		t.Fatal(err)
	}
	got := repos[b.ID]
	want := map[string]bool{"desktop_app": true, "worker": true}
	if len(got) != len(want) {
		t.Fatalf("only git repos should be listed: %v", got)
	}
	for _, r := range got {
		if !want[r] {
			t.Fatalf("a non-repo directory ended up in the labels: %v", got)
		}
	}
}
