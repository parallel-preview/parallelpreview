package boxes

import (
	"context"
	"slices"
	"testing"
	"time"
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

// No cold snapshot can be taken from its data disk: it goes back to the export on S3 instead of being interrupted.
func TestDeadBoxWhoseDiskCannotBeSavedUsesItsExport(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1", "h2")
	fastRescue(t)
	tenant, _ := seedTenant(t, h.pool, "tenant-dead3", PlanPro, 3713)
	b := movedBox(t, h, f, tenant)
	f.parkDead("h2", b.ID)
	f.reportVMs(t, "h2", []HostVMReport{{VMID: b.ID, State: "frozen", Parked: true, DiskOnly: true}})
	dead := waitStatus(t, h.store, b.ID, StatusFrozen)
	f.mu.Lock()
	for _, id := range []string{"h1", "h2"} { // no host can take a cold snapshot any more
		f.features[id] = slices.DeleteFunc(f.features[id], func(s string) bool { return s == HostFeatureColdSnapshot })
	}
	f.mu.Unlock()
	f.reportVMs(t, "h1", nil)
	f.reportVMs(t, "h2", []HostVMReport{{VMID: b.ID, State: "frozen", Parked: true, DiskOnly: true}})
	_, err := h.svc.Exec(WithToolCall(ctx), dead, ExecRequest{Cmd: "echo first"})
	wantConflict(t, err, "2026-10-02T10:00:00Z", "next call")
	back, _ := h.store.Get(ctx, b.ID)
	_, err = h.svc.Exec(WithToolCall(ctx), back, ExecRequest{Cmd: "echo second"})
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
