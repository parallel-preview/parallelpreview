package boxes

import (
	"context"
	"strings"
	"testing"
	"time"
)

// stuck_boxes_test.go — boxes and hosts that do not recover on their own: a box whose S3 import returned an error
// but is actually running keeps its export; a box whose freeze keeps failing waits a while before the next try;
// always-on boxes on a draining host move to another host; warm boxes that just took the last slot give way to a
// user's box.
// Needs a real Postgres (skipped when TEST_POSTGRES_URI is unset).

// The S3 import errors only after the guest is up (clock sync after resume failed): the box is in fact running in
// that slot and its data disk is still read on demand from the export. On the next wake hostd answers already:
// the export must not be deleted, or the data disk can never be filled in and freezing waits forever. A box
// resumed from its parked copy drops its export as before.
func TestThawOfABoxAlreadyRunningKeepsItsExportAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	fe := &frozenExports{fakeArtifacts: &fakeArtifacts{}, hostd: f}
	h.svc.artifacts = fe
	tenant, _ := seedTenant(t, h.pool, "tenant-already-running", PlanPro, 3421)
	frozen := func() (*Box, string) {
		t.Helper()
		b, err := h.svc.Start(ctx, tenant, StartRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.svc.Freeze(ctx, b); err != nil {
			t.Fatal(err)
		}
		cur, _ := h.store.Get(ctx, b.ID)
		exportNow(t, h, cur)
		cur, _ = h.store.Get(ctx, b.ID)
		return cur, strings.SplitN(cur.PlacementRef, "/", 2)[0]
	}

	b, host := frozen()
	// The previous resume from the export already started the box (the parked copy is gone), yet control got an error
	f.mu.Lock()
	delete(f.hosts[host].parked, b.ID)
	f.hosts[host].running[b.ID] = 7
	f.mu.Unlock()
	if err := h.svc.Wake(ctx, b); err != nil {
		t.Fatal(err)
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusReady {
		t.Fatalf("the box that already runs is ready again: %s", cur.Status)
	}
	if got := fe.deletedPrefixes(); len(got) != 0 {
		t.Fatalf("a box hostd already runs may still read its export: deleted %v", got)
	}

	parked, _ := frozen()
	if err := h.svc.Wake(ctx, parked); err != nil {
		t.Fatal(err)
	}
	if got := fe.deletedPrefixes(); len(got) != 1 || !strings.HasPrefix(got[0], "frozen/"+parked.ID+"/") {
		t.Fatalf("a box resumed from its parked copy drops its export: %v", got)
	}
}

// An idle freeze that keeps failing (data disk not filled in, hostd timeout): after freezeFailLimit failures in a
// row the reaper waits freezeFailBackoff before trying again, so one box does not stall every reaper pass; once a
// freeze works the box freezes as usual and the failure count is cleared.
func TestReaperBacksOffAFreezeThatKeepsFailingAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	fh := useMicroVM(t, h)
	tenant, _ := seedTenant(t, h.pool, "tenant-freeze-fails", PlanFree, 3422)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.PlacementKind != PlacementMicroVM {
		t.Fatalf("microVM box: %v %+v", err, b)
	}
	h.svc.freezeAfter = time.Minute
	h.boxd.mu.Lock()
	h.boxd.idleSec = 3600
	h.boxd.mu.Unlock()
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '2 hours' WHERE id = $1`, b.ID)
	fh.mu.Lock()
	fh.freeze500 = true
	fh.mu.Unlock()
	freezes := func() int {
		fh.mu.Lock()
		defer fh.mu.Unlock()
		n := 0
		for _, c := range fh.calls {
			if c == "POST /v1/boxes/"+b.ID+"/freeze" {
				n++
			}
		}
		return n
	}

	r := NewReaper(h.svc)
	for range freezeFailLimit + 2 {
		r.Once(ctx)
	}
	if got := freezes(); got != freezeFailLimit {
		t.Fatalf("after %d failed freezes the reaper waits before trying again: %d tries", freezeFailLimit, got)
	}
	if st, _ := h.boxState(b.ID); st != StatusReady {
		t.Fatalf("a box that cannot freeze keeps running: %s", st)
	}

	fh.mu.Lock()
	fh.freeze500 = false
	fh.mu.Unlock()
	r.freezeFails.Store(b.ID, freezeFailure{count: freezeFailLimit, until: time.Now().Add(-time.Second)})
	r.Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("the reaper tries again after the backoff: %s", st)
	}
	if _, ok := r.freezeFails.Load(b.ID); ok {
		t.Fatal("a freeze that works clears the failure count")
	}
}

// Refilling warm boxes and a user's start race for the last slot on a host: the heartbeat still shows free slots
// but hostd is full. The start treats it as no free slot, has that host's warm boxes give way and retries there,
// instead of returning no capacity.
func TestStartEvictsWarmBoxesWhenItsHostFilledUpAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	warm := fillWarm(t, h, NewWarmPool(h.svc, WarmConfig{SizeOne: {Min: 2, Max: 2}}, &WarmPlan{}), 2)
	tenant, _ := seedTenant(t, h.pool, "tenant-warm-race", PlanMax, 3424)
	var vms []HostVMReport
	for _, w := range warm {
		vms = append(vms, HostVMReport{VMID: w.ID, State: "running"})
	}
	// Heartbeat: two warm boxes use 2 of 5 slots and the table shows 3 free; on hostd those free slots were just taken
	f.heartbeatSlots(t, "h1", 5, 2, 0, vms)
	f.mu.Lock()
	f.hosts["h1"].fullUnlessEvict = true
	f.mu.Unlock()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Size: 2 * SizeOne})
	if err != nil {
		t.Fatalf("warm boxes give way instead of no capacity: %v", err)
	}
	f.mu.Lock()
	got := f.evicts[b.ID]
	f.mu.Unlock()
	if len(got) != 2 || !strings.HasPrefix(b.PlacementRef, "h1/") {
		t.Fatalf("both warm boxes make room on h1: evict %v, placed %s", got, b.PlacementRef)
	}
}
