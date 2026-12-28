package boxes

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/placement"
)

// dead_box_test.go: the VM is gone and the data disk is still on the host (hostd's parkDead): the heartbeat that says so records the box
// frozen and archives it, and the next call brings it back from that disk, which is newer than any export on S3.
// Needs a real Postgres (skipped when TEST_POSTGRES_URI is unset).

func TestDeadVMComesBackFromItsDisk(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1", "h2")
	fastRescue(t)
	f.mu.Lock()
	f.features["h2"] = append(f.features["h2"], HostFeatureParkDead)
	f.mu.Unlock()
	tenant, _ := seedTenant(t, h.pool, "tenant-dead1", PlanPro, 3711)
	b := movedBox(t, h, f, tenant)
	h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what) VALUES ($1, $2, $3, 'waiting', 'try it')`, "rv-"+b.ID, b.ID, tenant.TenantID)

	// hostd says it died before releasing the slot: from then on control no longer says ready
	f.killVM("h2", b.ID)
	f.reportVMs(t, "h2", []HostVMReport{{VMID: b.ID, State: "running"}})
	dead, _ := h.store.Get(ctx, b.ID)
	if dead.Status != StatusFrozen || !stopRequested(dead) || dead.ParkedURI != "" {
		t.Fatalf("a dead box is kept from its disk: %s %q parked=%q", dead.Status, dead.StatusReason, dead.ParkedURI)
	}
	f.parkDead("h2", b.ID)
	f.reportVMs(t, "h2", []HostVMReport{{VMID: b.ID, State: "frozen", Parked: true, DiskOnly: true}})

	r := NewReaper(h.svc)
	r.Once(ctx)
	r.Once(ctx)
	archived, _ := h.store.Get(ctx, b.ID)
	if !archived.Archived() {
		t.Fatalf("its disk is archived: %s %q", archived.Status, archived.StatusReason)
	}
	if rv, err := h.store.GetWaitingReviewByBox(ctx, b.ID); err != nil || rv == nil {
		t.Fatalf("its review keeps waiting: %v", err)
	}
	wantRuns(t, h, b.ID)
}

// A call arrives before the reaper archived it: it is brought back from its data disk on the spot, with the same id, and the caller is told this call did not run.
func TestCallOnADeadBoxRestartsItFromItsDisk(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1")
	fastRescue(t)
	tenant, _ := seedTenant(t, h.pool, "tenant-dead2", PlanPro, 3712)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	f.parkDead("h1", b.ID)
	f.reportVMs(t, "h1", []HostVMReport{{VMID: b.ID, State: "frozen", Parked: true, DiskOnly: true}})
	dead := waitStatus(t, h.store, b.ID, StatusFrozen)
	_, err = h.svc.Exec(WithToolCall(ctx), dead, ExecRequest{Cmd: "echo first"})
	wantConflict(t, err, "its VM is gone", "/work", "send it again")
	wantRuns(t, h, b.ID)
}

// deadBox is a box whose VM died on h1, with only its data disk left there and a handover waiting.
func deadBox(t *testing.T, h *harness, f *parkHostd, tenant Principal) *Box {
	t.Helper()
	b, err := h.svc.Start(context.Background(), tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what) VALUES ($1, $2, $3, 'waiting', 'try it')`, "rv-"+b.ID, b.ID, tenant.TenantID)
	f.parkDead("h1", b.ID)
	f.reportVMs(t, "h1", []HostVMReport{{VMID: b.ID, State: "frozen", Parked: true, DiskOnly: true}})
	return waitStatus(t, h.store, b.ID, StatusFrozen)
}

func (f *parkHostd) failColds(hostID, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hosts[hostID].cold500 = text
}

// Its host cannot save the disk for a moment (hostd restarting, S3 failing) just when a call arrives: the disk is the only copy, so it stays, and a later call brings the box back from it.
func TestDeadBoxKeepsItsDiskWhileItCannotBeSaved(t *testing.T) {
	h := newHarness(t)
	f, _ := coldHosts(t, h, "h1")
	fastRescue(t)
	tenant, _ := seedTenant(t, h.pool, "tenant-dead5", PlanPro, 3715)
	b := deadBox(t, h, f, tenant)
	f.failColds("h1", "s3: connection reset by peer")
	wantNotSavedYet(t, h, f, "h1", b.ID)
	f.failColds("h1", "")
	dead, _ := h.store.Get(context.Background(), b.ID)
	_, err := h.svc.Exec(WithToolCall(context.Background()), dead, ExecRequest{Cmd: "echo second"})
	wantConflict(t, err, "/work", "send it again")
	wantRuns(t, h, b.ID)
}

// The reaper cannot save the disk for hours: it neither gives up nor deletes it, and archives the box once it can. Only after as long as an archive would have been kept is it reclaimed.
func TestReaperKeepsADeadBoxUntilItsDiskIsSaved(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1")
	fastRescue(t)
	tenant, _ := seedTenant(t, h.pool, "tenant-dead6", PlanPro, 3716)
	r := NewReaper(h.svc)
	due := func(id, ago string) {
		h.sql(`UPDATE boxes SET frozen_at = now() - $2::interval, stop_requested_at = now() - $2::interval, last_used_at = now() - $2::interval WHERE id = $1`, id, ago)
	}

	b := deadBox(t, h, f, tenant)
	f.failColds("h1", "s3: connection reset by peer")
	tries := func() int { return f.called("h1 POST /v1/boxes/" + b.ID + "/coldsnap") }
	for _, c := range []struct {
		ago   string
		tries int // in two rounds: every round at first, then once per unsavedRetryEvery
	}{{"1 minute", 2}, {"3 hours", 1}, {"6 days", 1}} {
		due(b.ID, c.ago)
		r.unsaved.Clear()
		before := tries()
		r.Once(ctx)
		r.Once(ctx)
		wantKept(t, h, f, "h1", b.ID)
		if n := tries() - before; n != c.tries {
			t.Fatalf("due for %s: tried to save it %d times in two rounds, want %d", c.ago, n, c.tries)
		}
	}
	f.failColds("h1", "")
	for range 2 {
		r.unsaved.Clear() // unsavedRetryEvery later
		r.Once(ctx)
	}
	if got, _ := h.store.Get(ctx, b.ID); !got.Archived() {
		t.Fatalf("archived once it can be saved: %s %q", got.Status, got.StatusReason)
	}
	if rv, err := h.store.GetWaitingReviewByBox(ctx, b.ID); err != nil || rv == nil {
		t.Fatalf("its review keeps waiting: %v", err)
	}
	wantRuns(t, h, b.ID)

	lost := deadBox(t, h, f, tenant)
	f.failColds("h1", "s3: connection reset by peer")
	due(lost.ID, "8 days")
	r.Once(ctx)
	if got, _ := h.store.Get(ctx, lost.ID); got.Status != StatusTerminated || got.Archived() {
		t.Fatalf("not kept forever: %s %q", got.Status, got.StatusReason)
	}
}

// A call bringing the box back and the reaper archiving it take turns: the reaper leaves a box a call holds alone, and a call that waited while the box was archived gets it back from the archive.
func TestReaperAndCallTakeTurnsOnADeadBox(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, fe := coldHosts(t, h, "h1")
	fastRescue(t)
	old := thawWaitEvery
	thawWaitEvery = 10 * time.Millisecond
	t.Cleanup(func() { thawWaitEvery = old })
	tenant, _ := seedTenant(t, h.pool, "tenant-dead7", PlanPro, 3717)
	b := deadBox(t, h, f, tenant)
	if ok, err := h.store.ClaimThaw(ctx, b.ID, time.Minute); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	NewReaper(h.svc).Once(ctx)
	if n := f.called("h1 POST /v1/boxes/" + b.ID + "/coldsnap"); n != 0 {
		t.Fatalf("the reaper leaves a box being brought back alone: %d", n)
	}

	// The other way round: the reaper holds it and archives it while a call waits
	type result struct {
		res ExecResult
		err error
	}
	done := make(chan result, 1)
	held, _ := h.store.Get(ctx, b.ID)
	go func() {
		res, err := h.svc.Exec(WithToolCall(ctx), b, ExecRequest{Cmd: "echo waited"})
		done <- result{res, err}
	}()
	time.Sleep(100 * time.Millisecond)
	h.svc.coldStep(ctx, held)
	if got := h.svc.coldStep(ctx, held); got != coldDone {
		t.Fatalf("cold snapshot: %v", got)
	}
	if err := h.svc.archive(ctx, held, "test"); err != nil {
		t.Fatal(err)
	}
	if err := h.store.ReleaseThaw(ctx, held.ID); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.err != nil || got.res.Stdout != "ran: echo waited" {
		t.Fatalf("the call that waited runs on the box restored from its archive: %q %v", got.res.Stdout, got.err)
	}

	// A snapshot that could not be recorded for another reason than the box having moved on is left on S3: the table may point at it already
	gone, cancel := context.WithCancel(ctx)
	cancel()
	before := len(fe.deletedPrefixes())
	uri := coldPrefix(fe.Bucket(), held)
	if err := h.svc.recordCold(gone, held, placement.ColdSnapResult{URI: uri}); err == nil || len(fe.deletedPrefixes()) != before {
		t.Fatalf("kept on S3: %v %v", err, fe.deletedPrefixes())
	}
}

// Someone opens the handover link before the reaper archived the box: they get the box, not an error meant for a tool call that has to be sent again.
func TestPersonOpeningADeadBoxGetsItBack(t *testing.T) {
	h := newHarness(t)
	f, _ := coldHosts(t, h, "h1")
	fastRescue(t)
	tenant, _ := seedTenant(t, h.pool, "tenant-dead8", PlanPro, 3718)
	b := deadBox(t, h, f, tenant)
	got, err := h.svc.WakeForPerson(context.Background(), b, false)
	if err != nil || got.ID != b.ID || got.Status != StatusReady {
		t.Fatalf("the person gets the box: %+v %v", got, err)
	}
	if rv, err := h.store.GetWaitingReviewByBox(context.Background(), b.ID); err != nil || rv == nil {
		t.Fatalf("its review keeps waiting: %v", err)
	}
}

// No host can take a cold snapshot right now, and S3 still has the export of an earlier freeze: the data disk is newer, so it is kept rather than traded for the export.
// Only once the host no longer has it does the box go back to the export.
func TestDeadBoxGoesBackToItsExportOnlyOnceItsDiskIsGone(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1", "h2")
	fastRescue(t)
	tenant, _ := seedTenant(t, h.pool, "tenant-dead3", PlanPro, 3713)
	b := movedBox(t, h, f, tenant)
	h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what) VALUES ($1, $2, $3, 'waiting', 'try it')`, "rv-"+b.ID, b.ID, tenant.TenantID)
	onH2 := []HostVMReport{{VMID: b.ID, State: "frozen", Parked: true, DiskOnly: true}}
	f.parkDead("h2", b.ID)
	f.reportVMs(t, "h2", onH2)
	waitStatus(t, h.store, b.ID, StatusFrozen)
	f.mu.Lock()
	for _, id := range []string{"h1", "h2"} {
		f.features[id] = slices.DeleteFunc(f.features[id], func(s string) bool { return s == HostFeatureColdSnapshot })
	}
	f.mu.Unlock()
	f.reportVMs(t, "h1", nil)
	f.reportVMs(t, "h2", onH2)
	wantNotSavedYet(t, h, f, "h2", b.ID)

	f.loseVM("h2", b.ID)
	dead, _ := h.store.Get(ctx, b.ID)
	_, err := h.svc.Exec(WithToolCall(ctx), dead, ExecRequest{Cmd: "echo second"})
	wantConflict(t, err, "2026-10-02T10:00:00Z", "send it again")
	wantRuns(t, h, b.ID)
}

// A hostd without parkDead reports a dead VM: wait until it removes the slot and treat the box as missing from the report; recorded frozen before that, a thaw would be answered "already running".
func TestDeadVMOnAnOlderHostWaitsForItsSlotToGo(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-dead4", PlanPro, 3714)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	f.killVM("h1", b.ID)
	f.reportVMs(t, "h1", []HostVMReport{{VMID: b.ID, State: "running"}})
	time.Sleep(200 * time.Millisecond)
	if got, _ := h.store.Get(ctx, b.ID); got.Status != StatusReady {
		t.Fatalf("not yet: %s", got.Status)
	}
	f.loseVM("h1", b.ID)
	f.reportVMs(t, "h1", nil)
	waitStatus(t, h.store, b.ID, StatusInterrupted)
}
