package boxes

import (
	"context"
	"net"
	"testing"
	"time"
)

// stop_detach_test.go: when whoever stops a box disconnects mid-freeze (sandbox_stop, curl timeout, app closed), freezing and archiving still finish;
// the reaper does not reclaim as unreachable a box that is freezing or finished freezing after it read the list. Needs real Postgres (skipped when TEST_POSTGRES_URI is unset).

// The stopper disconnects mid-freeze: once frozen on the host, the database also records it frozen and stopping, and the reaper archives it as usual. It must not leave a box frozen on the host
// but still ready in the database (its heartbeat would then be gone for 3 minutes and it would be reclaimed as unreachable).
func TestStopFinishesWhenTheCallerGivesUpAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	f, _ := coldHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-stop-gone", PlanPro, 3341)
	ctx := context.Background()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Name: "stop me and leave"})
	if err != nil {
		t.Fatal(err)
	}
	answerUnsavedCheck(h)
	cctx, cancel := context.WithCancel(ctx)
	f.mu.Lock()
	f.onFreeze = cancel
	f.mu.Unlock()

	out, err := h.svc.StopAndArchive(cctx, b, "sandbox_stop by test", "claude-code")
	if err != nil || !out.Archived {
		t.Fatalf("a stop whose caller left must still finish: %+v %v", out, err)
	}
	got, _ := h.store.Get(ctx, b.ID)
	if got.Status != StatusFrozen || got.StopRequestedAt == nil {
		t.Fatalf("frozen and marked to stop: status=%s stopRequestedAt=%v", got.Status, got.StopRequestedAt)
	}
	if freezing, _ := h.store.Freezing(ctx, b.ID); freezing {
		t.Fatal("the freeze claim must be released")
	}
}

// A box with no heartbeat whose boxd does not answer: not marked interrupted if it is freezing (hold taken) or finished freezing after this round read the list
// (while freezing the VM is paused to save the snapshot, so boxd cannot answer). If it still does not answer after the hold is released it is frozen; no host here can take
// a cold snapshot, so its memory is kept and a wake resumes it.
func TestReaperLeavesBoxesBeingFrozenAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	setupParkHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-reap-freezing", PlanPro, 3342)
	ctx := context.Background()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	// stale is the copy the reaper read at the start of this round: no heartbeat for 10 minutes, boxd unreachable
	stale := func(b *Box) *Box {
		cur, err := h.store.Get(ctx, b.ID)
		if err != nil {
			t.Fatal(err)
		}
		cur.UpdatedAt = time.Now().Add(-10 * time.Minute)
		cur.BoxdPort = closedPort
		return cur
	}
	r := NewReaper(h.svc)

	freezing, err := h.svc.Start(ctx, tenant, StartRequest{Name: "freezing"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := h.store.BeginFreeze(ctx, freezing.ID, time.Time{}, time.Minute, true); err != nil || !ok {
		t.Fatalf("begin freeze: %v %v", ok, err)
	}
	r.checkMicroVM(ctx, []*Box{stale(freezing)}, time.Now())
	if got, _ := h.store.Get(ctx, freezing.ID); got.Status != StatusReady {
		t.Fatalf("a box being frozen must not be interrupted: %s %q", got.Status, got.StatusReason)
	}

	frozen, err := h.svc.Start(ctx, tenant, StartRequest{Name: "frozen since"})
	if err != nil {
		t.Fatal(err)
	}
	listed := stale(frozen)
	if err := h.svc.Freeze(ctx, frozen); err != nil {
		t.Fatal(err)
	}
	r.checkMicroVM(ctx, []*Box{listed}, time.Now())
	if got, _ := h.store.Get(ctx, frozen.ID); got.Status != StatusFrozen {
		t.Fatalf("a box frozen after the list was read must stay frozen: %s %q", got.Status, got.StatusReason)
	}

	if err := h.store.EndFreeze(ctx, freezing.ID); err != nil {
		t.Fatal(err)
	}
	r.checkMicroVM(ctx, []*Box{stale(freezing)}, time.Now())
	got, _ := h.store.Get(ctx, freezing.ID)
	if got.Status != StatusFrozen || got.StatusReason != "boxd unreachable for "+heartbeatDeadline.String() || stopRequested(got) {
		t.Fatalf("no freeze and still unreachable: frozen where it is, got %s %q", got.Status, got.StatusReason)
	}
	if err := h.svc.Wake(ctx, got); err != nil {
		t.Fatalf("it wakes like any frozen box: %v", err)
	}
}

// No heartbeat and boxd not answering, but the VM is still on the host (memory full in the box, boxd squeezed out): not judged interrupted (that would make hostd reclaim the VM with /work),
// instead frozen and marked for stop, review kept; once the reaper takes the cold snapshot it is archived, and any later open boots the same box from its data disk.
func TestReaperArchivesABoxThatStopsAnsweringAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	f, _ := coldHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-reap-unanswering", PlanPro, 3343)
	ctx := context.Background()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	b, err := h.svc.Start(ctx, tenant, StartRequest{Name: "stops answering"})
	if err != nil {
		t.Fatal(err)
	}
	h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what) VALUES ($1, $2, $3, 'waiting', 'try it')`, "rv-"+b.ID, b.ID, tenant.TenantID)
	listed, err := h.store.Get(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	listed.UpdatedAt = time.Now().Add(-10 * time.Minute)
	listed.BoxdPort = closedPort

	r := NewReaper(h.svc)
	r.checkMicroVM(ctx, []*Box{listed}, time.Now())
	got, _ := h.store.Get(ctx, b.ID)
	if got.Status != StatusFrozen || got.StopRequestedAt == nil {
		t.Fatalf("a box whose VM is still on its host is frozen to archive, not interrupted: %s %q stopRequestedAt=%v", got.Status, got.StatusReason, got.StopRequestedAt)
	}
	if st := reviewStatus(t, h, "rv-"+b.ID); st != "waiting" {
		t.Fatalf("its review stays waiting: %s", st)
	}

	r.Once(ctx)
	r.Once(ctx)
	got, _ = h.store.Get(ctx, b.ID)
	if !got.Archived() {
		t.Fatalf("archived with /work once the cold snapshot is taken: %s %q cold=%q (calls %v)", got.Status, got.StatusReason, got.ColdURI, f.calls)
	}
	if st := reviewStatus(t, h, "rv-"+b.ID); st != "waiting" {
		t.Fatalf("its review stays waiting after it is archived: %s", st)
	}
}
