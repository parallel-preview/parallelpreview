package boxes

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The row waiting for the person (waiting.go): boxes with a review still waiting, boxes where a takeover the AI
// asked for is still open, and designs not final, newest first; takeovers the person started and boxes without a
// review do not count. Each box's waiting in the app's /v1/boxes uses the same check as WaitingForPerson;
// stopping a box or deleting a design (one function for the app and MCP) removes it.
func TestWaitingForPersonAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	coldHosts(t, h, "h1")
	tenant, key := seedTenant(t, h.pool, "tenant-waiting", PlanPro, 9811)
	bindMember(t, h, tenant.TenantID)
	other, _ := seedTenant(t, h.pool, "tenant-waiting-other", PlanPro, 9812)
	h.svc.SetDesignRenderer(&fakeRenderer{})
	ctx := WithAgentID(context.Background(), "conv-a")
	start := func(p Principal, name string) *Box {
		t.Helper()
		b, err := h.svc.Start(ctx, p, StartRequest{Name: name, Goal: name + " goal", Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	older := start(tenant, "older review")
	newer := start(tenant, "newer review")
	asked := start(tenant, "asked takeover")
	human := start(tenant, "human takeover")
	idle := start(tenant, "nothing waiting")
	notMine := start(other, "other account")
	_ = idle
	h.sql(`INSERT INTO reviews (id, box_id, tenant_id, agent_id, status, what, created_at, closed_at) VALUES
		('rv-old-done', $1, $3, 'conv-a', 'done', 'earlier round', now() - interval '20 minutes', now() - interval '10 minutes'),
		('rv-older', $1, $3, 'conv-a', 'waiting', 'try the list', now() - interval '3 minutes', NULL),
		('rv-newer', $2, $3, 'conv-b', 'waiting', 'try sign in', now() - interval '1 minute', NULL),
		('rv-other', $4, $5, 'conv-x', 'waiting', 'not yours', now(), NULL)`, older.ID, newer.ID, tenant.TenantID, notMine.ID, other.TenantID)
	h.sql(`INSERT INTO takeovers (id, box_id, tenant_id, status, note, by_human, expires_at, created_at, taken_at) VALUES
		('tk-asked', $1, $3, 'waiting', 'sign in with the code on your phone', false, now() + interval '30 minutes', now() - interval '2 minutes', NULL),
		('tk-human', $2, $3, 'active', '', true, now() + interval '30 minutes', now() - interval '10 seconds', now())`, asked.ID, human.ID, tenant.TenantID)

	spec := json.RawMessage(`{"boards":[]}`)
	draw := func(topic string, ago time.Duration) *Design {
		t.Helper()
		d, _, err := h.svc.CreateDesign(ctx, tenant.TenantID, nil, DesignInput{Topic: topic, Spec: spec})
		if err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-ago)
		h.sql(`UPDATE design_versions SET created_at = $2 WHERE id = $1`, d.ID, at)
		h.sql(`UPDATE designs SET updated_at = $2 WHERE id = $1`, d.DesignID, at)
		return d
	}
	newDraft := draw("首頁", 30*time.Second)
	oldDraft := draw("設定頁", 4*time.Minute)
	finalDraft := draw("定案的", 5*time.Second)
	if _, err := h.svc.SetDesignFinal(ctx, tenant.TenantID, finalDraft.DesignID, true, 0); err != nil {
		t.Fatal(err)
	}

	order := func() []string {
		t.Helper()
		got, err := h.svc.WaitingForPerson(ctx, tenant.TenantID)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, it := range got.Items {
			if it.Type == "box" {
				ids = append(ids, it.BoxID)
			} else {
				ids = append(ids, it.DesignID)
			}
		}
		if got.Count != len(got.Items) || got.Boxes+got.Designs != got.Count {
			t.Fatalf("counts: %+v", got)
		}
		return ids
	}
	want := []string{newDraft.DesignID, newer.ID, asked.ID, older.ID, oldDraft.DesignID}
	if got := order(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order: %v, want %v", got, want)
	}

	got, err := h.svc.WaitingForPerson(ctx, tenant.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]WaitingItem{}
	for _, it := range got.Items {
		byKey[it.BoxID+it.DesignID] = it
	}
	if it := byKey[older.ID]; it.Waiting != WaitingReview || it.ReviewID != "rv-older" || it.What != "try the list" || it.Name != "older review" ||
		it.Goal != "older review goal" || !strings.Contains(shortTarget(t, it.URL), "/review/"+older.ID+"/rv-older#") || it.Conversation == nil ||
		it.Conversation.ID != "conv-a" || !it.Conversation.ThisConversation {
		t.Fatalf("review handed by this conversation: %+v %+v", it, it.Conversation)
	}
	if it := byKey[newer.ID]; it.Conversation == nil || it.Conversation.ID != "conv-b" || it.Conversation.ThisConversation {
		t.Fatalf("review handed by another conversation: %+v", it.Conversation)
	}
	if it := byKey[asked.ID]; it.Waiting != WaitingTakeover || it.What != "sign in with the code on your phone" || it.TakenOver ||
		!strings.Contains(it.URL, "/box/"+asked.ID+"?t=") {
		t.Fatalf("takeover the AI asked for: %+v", it)
	}
	if it := byKey[newDraft.DesignID]; it.Kind != DesignDraft || it.Topic != "首頁" || it.Version != 1 || !strings.HasSuffix(it.URL, "/design/"+newDraft.DesignID) {
		t.Fatalf("design: %+v", it)
	}

	// The list the app reads: each box's waiting is the same check
	waitingOf := func() map[string]string {
		t.Helper()
		code, body := h.call(h.rest, http.MethodGet, "/v1/boxes?archived=1", key, nil, nil)
		var out struct {
			Boxes []boxSummary `json:"boxes"`
		}
		if code != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil {
			t.Fatalf("/v1/boxes: %d %s", code, body)
		}
		kinds := map[string]string{}
		for _, b := range out.Boxes {
			if b.Waiting != nil {
				kinds[b.ID] = b.Waiting.Kind
			}
		}
		return kinds
	}
	if kinds := waitingOf(); len(kinds) != 3 || kinds[older.ID] != WaitingReview || kinds[newer.ID] != WaitingReview || kinds[asked.ID] != WaitingTakeover {
		t.Fatalf("REST waiting: %v", kinds)
	}

	// Clearing: stop a box (the app card's close, MCP sandbox_stop) and delete a design (the app's design page, MCP sandbox_design_delete)
	answerUnsavedCheck(h)
	cur, err := h.svc.Store().Get(ctx, newer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.StopAndArchive(ctx, cur, "sandbox_stop by test", "claude-code"); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.DeleteDesign(ctx, tenant.TenantID, oldDraft.DesignID); err != nil {
		t.Fatal(err)
	}
	want = []string{newDraft.DesignID, asked.ID, older.ID}
	if got := order(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("after clearing: %v, want %v", got, want)
	}
	if kinds := waitingOf(); len(kinds) != 2 || kinds[newer.ID] != "" {
		t.Fatalf("REST waiting after stop: %v", kinds)
	}
}

// boxWaiting: a stopped box is not waiting; a review wins over a takeover request; takeovers the person started or
// already handed back do not count; an archived box still waits.
func TestBoxWaiting(t *testing.T) {
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	review := &Review{Status: ReviewWaiting, CreatedAt: at}
	asked := &Takeover{Status: TakeoverWaiting, CreatedAt: at.Add(time.Minute)}
	cases := []struct {
		name   string
		box    *Box
		review *Review
		tk     *Takeover
		want   string
	}{
		{"review", &Box{Status: StatusReady}, review, nil, WaitingReview},
		{"review wins over takeover", &Box{Status: StatusTakeover}, review, asked, WaitingReview},
		{"asked takeover", &Box{Status: StatusTakeover}, nil, asked, WaitingTakeover},
		{"taken takeover still waits for hand back", &Box{Status: StatusTakeover}, nil, &Takeover{Status: TakeoverActive}, WaitingTakeover},
		{"human takeover", &Box{Status: StatusTakeover}, nil, &Takeover{Status: TakeoverActive, ByHuman: true}, ""},
		{"returned takeover", &Box{Status: StatusReady}, nil, &Takeover{Status: TakeoverReturned}, ""},
		{"done review", &Box{Status: StatusReady}, &Review{Status: ReviewDone}, nil, ""},
		{"frozen", &Box{Status: StatusFrozen}, review, nil, WaitingReview},
		{"archived", &Box{Status: StatusTerminated, ColdURI: "s3://x"}, review, nil, WaitingReview},
		{"terminated", &Box{Status: StatusTerminated}, review, nil, ""},
		{"interrupted", &Box{Status: StatusInterrupted}, review, asked, ""},
		{"nothing", &Box{Status: StatusReady}, nil, nil, ""},
	}
	for _, c := range cases {
		got := boxWaiting(c.box, c.review, c.tk)
		kind := ""
		if got != nil {
			kind = got.Kind
		}
		if kind != c.want {
			t.Errorf("%s: %q, want %q", c.name, kind, c.want)
		}
	}
	if got := boxWaiting(&Box{Status: StatusReady}, review, nil); got.At != "2026-12-07T12:00:00Z" {
		t.Fatalf("at: %+v", got)
	}
}
