package boxes

import (
	"context"
	"strings"
	"testing"
)

// snapshot_format_test.go — which export format to use (microvm.go exportFormat): hostd is told to write the
// chunked second format (snapshotV2) only when every host that may import exports (ready, not retiring) reads
// it; one old hostd keeps the first format, so a resume on another host never lands on one that cannot import
// it. Gone, draining and retiring hosts do not count.
// Needs a real Postgres (skipped when TEST_POSTGRES_URI is unset).
func TestExportUsesTheSecondFormatOnlyWhenEveryHostReadsItAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	tenant, _ := seedTenant(t, h.pool, "tenant-snapv2", PlanPro, 3408)
	freeze := func() *Box {
		t.Helper()
		b, err := h.svc.Start(ctx, tenant, StartRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.svc.Freeze(ctx, b); err != nil {
			t.Fatal(err)
		}
		cur, _ := h.store.Get(ctx, b.ID)
		return cur
	}

	// h1 reads it, h2 is old: first format
	f.features["h1"] = []string{HostFeatureSnapshotV2}
	f.heartbeat(t, "h1", 0, 0, nil)
	f.heartbeat(t, "h2", 0, 0, nil)
	b1 := freeze()
	exportNow(t, h, b1)
	if got := f.exportFormats[b1.ID]; got != "" {
		t.Fatalf("one old host left: the export stays in the first format, got format=%q", got)
	}

	// Both read it: second format
	f.features["h2"] = []string{HostFeatureSnapshotV2}
	f.heartbeat(t, "h2", 0, 0, nil)
	b2 := freeze()
	exportNow(t, h, b2)
	if got := f.exportFormats[b2.ID]; got != "2" {
		t.Fatalf("every host reads the second format: format=%q", got)
	}

	// Another old host joins: back to the first format; once it is gone it no longer counts
	f.mu.Lock()
	f.hosts["h3"] = &parkHost{running: map[string]int{}, parked: map[string]bool{}, exported: map[string]string{}, exports: map[string]int{}, colds: map[string]int{}}
	f.mu.Unlock()
	if err := h.store.InsertHost(ctx, "h3"); err != nil {
		t.Fatal(err)
	}
	f.heartbeat(t, "h3", 0, 0, nil)
	b3 := freeze()
	exportNow(t, h, b3)
	if got := f.exportFormats[b3.ID]; got != "" {
		t.Fatalf("a new host without snapshotV2 sends exports back to the first format: format=%q", got)
	}
	h.sql(`UPDATE hosts SET state = 'draining' WHERE host_id = 'h3'`)
	b4 := freeze()
	exportNow(t, h, b4)
	if got := f.exportFormats[b4.ID]; got != "2" {
		t.Fatalf("a draining host does not import, so it does not hold the format back: format=%q", got)
	}
	h.sql(`UPDATE hosts SET state = 'ready', retiring_at = now() WHERE host_id = 'h3'`)
	b5 := freeze()
	exportNow(t, h, b5)
	if got := f.exportFormats[b5.ID]; got != "2" {
		t.Fatalf("a host being retired does not hold the format back: format=%q", got)
	}
	h.sql(`UPDATE hosts SET state = 'gone', retiring_at = NULL WHERE host_id = 'h3'`)
	b6 := freeze()
	exportNow(t, h, b6)
	if got := f.exportFormats[b6.ID]; got != "2" {
		t.Fatalf("a gone host does not hold the format back: format=%q", got)
	}
}

// When a resume on another host reads the data disk on demand (hostd returns lazy: true), the box still wakes
// and the S3 export is still being read, so it is kept; an export pulled down whole is deleted as before.
func TestLazyThawKeepsTheExportAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	fe := &frozenExports{fakeArtifacts: &fakeArtifacts{}, hostd: f}
	h.svc.artifacts = fe
	tenant, _ := seedTenant(t, h.pool, "tenant-lazy", PlanPro, 3409)
	moved := func(lazy bool) *Box {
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
		from := strings.SplitN(cur.PlacementRef, "/", 2)[0]
		f.mu.Lock()
		f.lazyThaw = map[string]bool{"h1": lazy, "h2": lazy}
		delete(f.hosts[from].parked, b.ID) // the original host's parked copy is gone: only an S3 import works
		f.mu.Unlock()
		cur, _ = h.store.Get(ctx, b.ID)
		if err := h.svc.Wake(ctx, cur); err != nil {
			t.Fatal(err)
		}
		if cur, _ = h.store.Get(ctx, b.ID); cur.Status != StatusReady {
			t.Fatalf("the box resumes from its export: %s", cur.Status)
		}
		return cur
	}
	lazy := moved(true)
	if got := fe.deletedPrefixes(); len(got) != 0 {
		t.Fatalf("a box whose data disk is still read from the export keeps it: deleted %v (box %s)", got, lazy.ID)
	}
	full := moved(false)
	if got := fe.deletedPrefixes(); len(got) != 1 || !strings.HasPrefix(got[0], "frozen/"+full.ID+"/") {
		t.Fatalf("a box imported whole drops its export: %v", got)
	}
}
