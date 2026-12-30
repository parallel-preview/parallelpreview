package boxes

import (
	"context"
	"errors"
	"testing"
	"time"
)

// freeze_race_test.go — idle freezing and tool calls exclude each other (migration 081). Without that, a sandbox_sync
// arriving while the reaper is freezing a box (taking the cover shot, saving the snapshot) still reaches boxd, the box
// freezes underneath it, the call returns 409 "frozen while this call was running", the files never arrive, and the
// following exec runs anyway.
// Needs a real Postgres (skipped when TEST_POSTGRES_URI is unset).

func fastFreezingPoll(t *testing.T) {
	t.Helper()
	old := freezingPollEvery
	freezingPollEvery = 10 * time.Millisecond
	t.Cleanup(func() { freezingPollEvery = old })
}

func (h *harness) execCount() int {
	h.boxd.mu.Lock()
	defer h.boxd.mu.Unlock()
	return len(h.boxd.execs)
}

// A call arriving while the box's memory is already being saved (claimed, past CommitFreeze, not frozen yet) is not sent to boxd: it waits
// for the freeze to finish, thaws the box, then runs and returns a normal result, not 409.
func TestCallDuringIdleFreezeWaitsThenThaws(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	fastFreezingPoll(t)
	tenant, _ := seedTenant(t, h.pool, "tenant-frace1", PlanPro, 3201)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	// The reaper's half: claimed, its machine being saved (not done yet).
	ok, err := h.store.BeginFreeze(ctx, b.ID, time.Time{}, time.Minute, false)
	if err != nil || !ok {
		t.Fatalf("begin freeze: %v %v", ok, err)
	}
	before := h.execCount()
	done := make(chan error, 1)
	go func() {
		cp := *b
		_, err := h.svc.Exec(WithToolCall(ctx), &cp, ExecRequest{Cmd: "cp a b", Note: "copy"})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("a call must wait while the box is being frozen, got %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if h.execCount() != before {
		t.Fatal("the call reached boxd while the box was being frozen")
	}
	// Frozen.
	if err := h.svc.microvm.Freeze(ctx, b, false); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Freeze(ctx, b.ID, "idle", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the call should thaw the box and run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the call never finished")
	}
	if h.execCount() != before+1 {
		t.Fatalf("exec should reach boxd once after the thaw: %d", h.execCount()-before)
	}
	got, _ := h.store.Get(ctx, b.ID)
	if got.Status != StatusReady || f.called("h1 POST /v1/boxes/"+b.ID+"/thaw") != 1 {
		t.Fatalf("after: status=%s thaw calls=%d", got.Status, f.called("h1 POST /v1/boxes/"+b.ID+"/thaw"))
	}
	if freezing, _ := h.store.Freezing(ctx, b.ID); freezing {
		t.Fatal("freezing claim must be cleared once the box froze")
	}
}

// A call that arrives after the reaper decided to freeze (the call records use as it starts): this round does not
// freeze and hostd gets no freeze; a box nobody used still freezes.
func TestIdleFreezeSkipsABoxUsedAfterTheDecision(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-frace2", PlanPro, 3202)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(`UPDATE boxes SET last_used_at = now() - interval '20 minutes' WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	decided := time.Now().Add(-10 * time.Minute)
	fresh, _ := h.store.Get(ctx, b.ID) // the copy the reaper read: idle for 20 minutes
	// A tool call came in after the decision and is still running (stuck in boxd): ready() recorded use at its start, so this round must not freeze.
	inExec, release := make(chan struct{}), make(chan struct{})
	h.boxd.mu.Lock()
	h.boxd.execResult = func(ExecRequest) *ExecResult {
		close(inExec)
		<-release
		return nil
	}
	h.boxd.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		cp := *b
		_, err := h.svc.Exec(WithToolCall(ctx), &cp, ExecRequest{Cmd: "rsync big", Note: "copy"})
		done <- err
	}()
	<-inExec
	if err := h.svc.freezeIdle(ctx, fresh, decided); !errors.Is(err, errFreezeSkipped) {
		t.Fatalf("a box with a call in flight must not freeze: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("the call in flight: %v", err)
	}
	h.boxd.mu.Lock()
	h.boxd.execResult = nil
	h.boxd.mu.Unlock()
	if f.called("h1 POST /v1/boxes/"+b.ID+"/freeze") != 0 {
		t.Fatal("hostd must not be asked to freeze a box in use")
	}
	if got, _ := h.store.Get(ctx, b.ID); got.Status != StatusReady {
		t.Fatalf("status: %s", got.Status)
	}
	// Idle again: freezes as usual.
	if _, err := h.pool.Exec(`UPDATE boxes SET last_used_at = now() - interval '20 minutes' WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	fresh, _ = h.store.Get(ctx, b.ID)
	if err := h.svc.freezeIdle(ctx, fresh, time.Now().Add(-10*time.Minute)); err != nil {
		t.Fatalf("idle box should freeze: %v", err)
	}
	if got, _ := h.store.Get(ctx, b.ID); got.Status != StatusFrozen {
		t.Fatalf("status after idle freeze: %s", got.Status)
	}
}

// A freeze that fails (hostd returns an error) must release its claim, so later calls come through instead of waiting forever.
func TestFailedFreezeReleasesTheClaim(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-frace3", PlanPro, 3203)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.hosts["h1"].dead = true
	f.mu.Unlock()
	if err := h.svc.Freeze(ctx, b); err == nil {
		t.Fatal("freeze on a dead host should fail")
	}
	if freezing, _ := h.store.Freezing(ctx, b.ID); freezing {
		t.Fatal("a failed freeze must release its claim")
	}
	f.mu.Lock()
	f.hosts["h1"].dead = false
	f.mu.Unlock()
	cp := *b
	if _, err := h.svc.Exec(ctx, &cp, ExecRequest{Cmd: "true", Note: "check"}); err != nil {
		t.Fatalf("exec after a failed freeze: %v", err)
	}
}

// Boxes that must be woken first: frozen ones, and ready boxes the reaper is freezing; other statuses read as stored.
func TestAsleepIsFrozenOrBeingFrozen(t *testing.T) {
	for _, c := range []struct {
		status   string
		freezing bool
		asleep   bool
	}{
		{StatusReady, false, false},
		{StatusReady, true, true},
		{StatusFrozen, false, true},
		{StatusTakeover, false, false},
		{StatusClaimed, false, false},
		{StatusTerminated, false, false},
	} {
		b := &Box{Status: c.status, Freezing: c.freezing}
		if b.Asleep() != c.asleep {
			t.Errorf("status %s freezing %v: asleep %v, want %v", c.status, c.freezing, b.Asleep(), c.asleep)
		}
	}
}

// A person opens the box (app, review link, its URL in a browser) while its memory is already being saved (claimed, past CommitFreeze, not
// frozen yet): the box counts as frozen, the edge serves the wake page and wake progress says it is still waiting for
// the box. The wake waits for the freeze to finish, then thaws and records one use, rather than reporting the box awake
// and opening the page into a box that is saving its snapshot.
func TestPersonOpeningDuringIdleFreezeWaitsThenThaws(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	fastFreezingPoll(t)
	tenant, _ := seedTenant(t, h.pool, "tenant-frace4", PlanPro, 3206)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(`UPDATE boxes SET last_used_at = now() - interval '3 hours' WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	ok, err := h.store.BeginFreeze(ctx, b.ID, time.Time{}, time.Minute, false)
	if err != nil || !ok {
		t.Fatalf("begin freeze: %v %v", ok, err)
	}
	seen, err := h.store.Get(ctx, b.ID)
	if err != nil || seen.Status != StatusReady || !seen.Freezing || !seen.Asleep() {
		t.Fatalf("a box being frozen must read as asleep: %+v %v", seen, err)
	}
	if got, err := h.store.EdgeTarget(ctx, b.ID); err != nil || got.Status != StatusFrozen {
		t.Fatalf("the edge must see a box being frozen as frozen: %+v %v", got, err)
	}
	if p, err := h.svc.WakeProgress(ctx, b.ID); err != nil || p.Awake() || p.Phase != WakePhaseBox || p.Status != StatusFrozen || p.Doing != WakeFreezing {
		t.Fatalf("waking a box being frozen still waits for the box, which is going to sleep: %+v %v", p, err)
	}
	type woke struct {
		box *Box
		err error
	}
	done := make(chan woke, 1)
	go func() {
		fresh, err := h.svc.WakeForPerson(ctx, seen, false)
		done <- woke{fresh, err}
	}()
	select {
	case r := <-done:
		t.Fatalf("a person's wake must wait while the box is being frozen, got %+v %v", r.box, r.err)
	case <-time.After(150 * time.Millisecond):
	}
	// Frozen.
	if err := h.svc.microvm.Freeze(ctx, b, false); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Freeze(ctx, b.ID, "idle", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.err != nil || r.box == nil || r.box.Status != StatusReady {
			t.Fatalf("the wake should thaw the box once it froze: %+v %v", r.box, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the wake never finished")
	}
	if n := f.called("h1 POST /v1/boxes/" + b.ID + "/thaw"); n != 1 {
		t.Fatalf("thaw calls: %d", n)
	}
	got, _ := h.store.Get(ctx, b.ID)
	if got.Freezing || got.Asleep() || got.LastUsedAt == nil || time.Since(*got.LastUsedAt) > time.Minute {
		t.Fatalf("after the wake: freezing=%v last used %v", got.Freezing, got.LastUsedAt)
	}
	if tgt, err := h.store.EdgeTarget(ctx, b.ID); err != nil || tgt.Status != StatusReady {
		t.Fatalf("the edge sees the woken box: %+v %v", tgt, err)
	}
}
