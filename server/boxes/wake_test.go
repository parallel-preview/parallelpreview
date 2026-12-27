package boxes

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// The edge wakes a frozen box for a person opening its page in a browser: POST /v1/internal/boxes/:id/wake with
// X-Internal-Token. No credits: 402 (the box stays frozen); with credits it thaws and records a use; unknown box
// 404; ended box 410.
func TestInternalWakeAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	useMicroVM(t, h)
	tenant, _ := seedTenant(t, h.pool, "tenant-url-wake", PlanFree, 2120)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.PlacementKind != PlacementMicroVM {
		t.Fatalf("microVM box: %v %+v", err, b)
	}
	path := "/v1/internal/boxes/" + b.ID + "/wake"
	token := map[string]string{"X-Internal-Token": "internal-token"}

	for _, hdr := range []map[string]string{nil, {"X-Internal-Token": "wrong"}} {
		if code, body := h.call(h.internal, "POST", path, "", nil, hdr); code != 401 {
			t.Fatalf("wake without the internal token: %d %s", code, body)
		}
	}
	// The box's boot token is refused too: this route is for the edge only
	if code, _ := h.call(h.internal, "POST", path, h.signer.BootToken(b.ID), nil, nil); code != 401 {
		t.Fatalf("boot token must not wake: %d", code)
	}
	if code, body := h.call(h.internal, "POST", "/v1/internal/boxes/nosuchbox000/wake", "", nil, token); code != 404 {
		t.Fatalf("unknown box: %d %s", code, body)
	}
	// A ready box: 200, records a use
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '3 hours' WHERE id = $1`, b.ID)
	if code, body := h.call(h.internal, "POST", path, "", nil, token); code != 200 || !strings.Contains(body, `"status":"ready"`) {
		t.Fatalf("wake a ready box: %d %s", code, body)
	}
	if got, _ := h.store.Get(ctx, b.ID); got.LastUsedAt == nil || time.Since(*got.LastUsedAt) > time.Minute {
		t.Fatalf("a wake counts as a use: %v", got.LastUsedAt)
	}

	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	// No credits: 402 with NoCreditsMessage, the box stays frozen
	h.svc.canStartBox = func(context.Context, string, bool) (CreditGate, error) { return CreditGate{}, nil }
	code, body := h.call(h.internal, "POST", path, "", nil, token)
	if code != 402 || !strings.Contains(body, "INSUFFICIENT_CREDITS") {
		t.Fatalf("out of credits: %d %s", code, body)
	}
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("out of credits keeps the box frozen: %s", st)
	}
	// With credits: thaws and records a use
	h.svc.canStartBox = func(context.Context, string, bool) (CreditGate, error) { return CreditGate{Allowed: true}, nil }
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '3 hours' WHERE id = $1`, b.ID)
	if code, body := h.call(h.internal, "POST", path, "", nil, token); code != 200 || !strings.Contains(body, `"status":"ready"`) {
		t.Fatalf("wake a frozen box: %d %s", code, body)
	}
	got, _ := h.store.Get(ctx, b.ID)
	if got.Status != StatusReady || got.LastUsedAt == nil || time.Since(*got.LastUsedAt) > time.Minute {
		t.Fatalf("woken box: %s last used %v", got.Status, got.LastUsedAt)
	}

	h.sql(`UPDATE boxes SET status = 'terminated' WHERE id = $1`, b.ID)
	if code, body := h.call(h.internal, "POST", path, "", nil, token); code != 410 || !strings.Contains(body, "box is terminated") {
		t.Fatalf("terminated box: %d %s", code, body)
	}
}

// While a wake is not done yet, wake returns the reason, so the edge's waking page can say what it waits for and
// roughly how long, instead of spinning on "Waking this box…" for minutes:
// every host full and none starting: 503 no_room (demand is recorded); a new host booting, or up but still making
// the golden for this size: 503 host_starting; moving hosts and not thawed within wakeAnswerWait: 202 moving, and
// the thaw still finishes in the background and records a use.
func TestInternalWakeSaysWhyTheBoxIsStillFrozenAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	tenant, _ := seedTenant(t, h.pool, "tenant-url-wake-reason", PlanPro, 2123)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.hosts["h1"].full, f.hosts["h2"].full = true, true
	f.mu.Unlock()
	path := "/v1/internal/boxes/" + b.ID + "/wake"
	token := map[string]string{"X-Internal-Token": "internal-token"}
	wake := func() (int, map[string]string) {
		t.Helper()
		code, body := h.call(h.internal, "POST", path, "", nil, token)
		var out map[string]string
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatalf("wake answered %d %s: %v", code, body, err)
		}
		return code, out
	}

	code, out := wake()
	if code != 503 || out["reason"] != WakeNoRoom || !strings.Contains(out["error"], "no host has room") {
		t.Fatalf("both hosts full and none starting: %d %v", code, out)
	}
	if waits, _ := h.store.RecentWaits(ctx, DemandWindow); len(waits) == 0 {
		t.Fatal("a wake that found no room must ask the host pool for a host")
	}
	// The host pool started a host, still booting
	if err := h.store.InsertHost(ctx, "h3"); err != nil {
		t.Fatal(err)
	}
	if code, out := wake(); code != 503 || out["reason"] != WakeHostStarting {
		t.Fatalf("a new host is booting: %d %v", code, out)
	}
	// Up, but the golden for this size is not made yet (made smallest first): still waiting for a new host
	h.sql(`UPDATE hosts SET state = 'ready', slots_total = 4, golden_sizes = '{0.5}' WHERE host_id = 'h3'`)
	if code, out := wake(); code != 503 || out["reason"] != WakeHostStarting {
		t.Fatalf("a new host still making the golden for this size: %d %v", code, out)
	}
	// A host too small for this size, or a long-running host back in booting (switching image): not waiting for a new host
	h.sql(`UPDATE hosts SET slots_total = 0.5 WHERE host_id = 'h3'`)
	if code, out := wake(); code != 503 || out["reason"] != WakeNoRoom {
		t.Fatalf("a host too small for the box: %d %v", code, out)
	}
	h.sql(`UPDATE hosts SET state = 'booting', created_at = now() - interval '3 hours' WHERE host_id = 'h3'`)
	if code, out := wake(); code != 503 || out["reason"] != WakeNoRoom {
		t.Fatalf("an old host switching image: %d %v", code, out)
	}
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("no room keeps the box frozen: %s", st)
	}

	// h2 has room now, but moving takes a while (the fake hostd waits during resume): 202 moving first, the thaw finishes in the background and records a use
	old := wakeAnswerWait
	wakeAnswerWait = 50 * time.Millisecond
	t.Cleanup(func() { wakeAnswerWait = old })
	f.mu.Lock()
	f.hosts["h2"].full = false
	f.onThaw = func() { time.Sleep(500 * time.Millisecond) }
	f.mu.Unlock()
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '3 hours' WHERE id = $1`, b.ID)
	if code, out := wake(); code != 202 || out["reason"] != WakeMoving || out["status"] != StatusFrozen {
		t.Fatalf("a thaw still moving the box: %d %v", code, out)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		got, _ := h.store.Get(ctx, b.ID)
		if got.Status == StatusReady && got.LastUsedAt != nil && time.Since(*got.LastUsedAt) < time.Minute {
			if !strings.HasPrefix(got.PlacementRef, "h2/") {
				t.Fatalf("the box should have moved to h2: %s", got.PlacementRef)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the move must finish after wake answered, and count as a use: %s %v", got.Status, got.LastUsedAt)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if code, out := wake(); code != 200 || out["status"] != StatusReady {
		t.Fatalf("after the move: %d %v", code, out)
	}
}

// A box kept busy only by requests to its URL (boxd's idleSec is small, control not called for a long time) is
// not frozen within urlBusy of the last call, and freezes as usual after that; a person taking over still keeps
// it awake. urlBusy 0 counts URL requests indefinitely.
func TestURLActivityKeepsABoxAwakeOnlyForAWhileAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	useMicroVM(t, h)
	tenant, _ := seedTenant(t, h.pool, "tenant-url-busy", PlanFree, 2121)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.PlacementKind != PlacementMicroVM {
		t.Fatalf("microVM box: %v %+v", err, b)
	}
	h.svc.freezeAfter = 10 * time.Minute
	boxd := func(idleSec, viewers int) {
		h.boxd.mu.Lock()
		h.boxd.idleSec, h.boxd.viewers = idleSec, viewers
		h.boxd.mu.Unlock()
	}
	boxd(30, 0) // an open tab calls every few seconds
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '3 hours' WHERE id = $1`, b.ID)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusReady {
		t.Fatalf("urlBusy 0 keeps counting URL requests: %s", st)
	}

	h.svc.urlBusy = 2 * time.Hour
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '90 minutes' WHERE id = $1`, b.ID)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusReady {
		t.Fatalf("URL requests within 2 hours of the last call keep the box awake: %s", st)
	}
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '3 hours' WHERE id = $1`, b.ID)
	boxd(30, 1)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusReady {
		t.Fatalf("a person taking over still keeps the box awake: %s", st)
	}
	boxd(30, 0)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("past the cap URL requests alone must not keep the box awake: %s", st)
	}
}

// A box on EC2 cannot be frozen and is stopped once idle, so URL requests count for longer (dedicatedURLBusy, not urlBusy).
func TestURLActivityOnADedicatedBoxAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-url-busy-ec2", PlanFree, 2122)
	spare := h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.ID != spare.ID || b.PlacementKind != PlacementEC2 {
		t.Fatalf("EC2 box: %v %+v", err, b)
	}
	h.svc.dedicatedIdleStop, h.svc.urlBusy, h.svc.dedicatedURLBusy = time.Hour, 2*time.Hour, 8*time.Hour
	h.boxd.mu.Lock()
	h.boxd.idleSec = 30
	h.boxd.mu.Unlock()

	h.sql(`UPDATE boxes SET last_used_at = now() - interval '3 hours' WHERE id = $1`, b.ID)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusReady {
		t.Fatalf("a dedicated box counts URL requests for 8 hours: %s", st)
	}
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '9 hours' WHERE id = $1`, b.ID)
	NewReaper(h.svc).Once(ctx)
	if st, reason := h.boxState(b.ID); st != StatusTerminated || !strings.Contains(reason, "on a dedicated machine, which cannot be frozen") {
		t.Fatalf("past 8 hours URL requests alone must not keep a dedicated box running: %s %q", st, reason)
	}
}
