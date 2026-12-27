package boxes

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

// frozen_exports_test.go — frozen exports keep only the copy the box still needs (dropFrozenExports).

const exportBucket = "s3://parallelsandbox-artifacts-dev/"

// A new export is written (a background export finished, or a heartbeat brought one back): all earlier exports are deleted; the new
// one and the /work saved before a spot reclaim are kept.
func TestNewExportDropsOlderExportsAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	fe := &frozenExports{fakeArtifacts: &fakeArtifacts{}, hostd: f}
	h.svc.artifacts = fe
	tenant, _ := seedTenant(t, h.pool, "tenant-new-export", PlanPro, 3441)
	frozenWithOld := func() *Box {
		t.Helper()
		b, err := h.svc.Start(ctx, tenant, StartRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.svc.Freeze(ctx, b); err != nil {
			t.Fatal(err)
		}
		h.sql(`UPDATE boxes SET frozen_at = now() - interval '1 hour' WHERE id = $1`, b.ID)
		f.mu.Lock()
		f.s3[exportBucket+"frozen/"+b.ID+"/20261001T000000Z/"] = b.ID
		f.s3[exportBucket+"frozen/"+b.ID+"/work/"] = b.ID
		f.mu.Unlock()
		cur, _ := h.store.Get(ctx, b.ID)
		return cur
	}
	kept := func(b *Box, want ...string) {
		t.Helper()
		f.mu.Lock()
		defer f.mu.Unlock()
		var got []string
		for uri := range f.s3 {
			if rest, ok := strings.CutPrefix(uri, exportBucket+"frozen/"+b.ID+"/"); ok {
				got = append(got, rest)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("exports of %s left: %v, want %v (deleted %v)", b.ID, got, want, fe.deletedPrefixes())
		}
	}

	// Background export
	b := frozenWithOld()
	ex := NewFrozenExporter(h.svc, 30*time.Minute)
	ex.Once(ctx)
	kept(b, "20261001T000000Z/", "work/")
	ex.Once(ctx)
	cur, _ := h.store.Get(ctx, b.ID)
	if cur.ParkedURI != exportBucket+"frozen/"+b.ID+"/20261002T100000Z/" {
		t.Fatalf("the new export is recorded: %q", cur.ParkedURI)
	}
	kept(b, "20261002T100000Z/", "work/")

	// Brought back by a heartbeat
	b2 := frozenWithOld()
	uri := exportBucket + "frozen/" + b2.ID + "/20261003T100000Z/"
	f.mu.Lock()
	f.s3[uri] = b2.ID
	f.mu.Unlock()
	f.heartbeat(t, "h1", 0, 1, []HostVMReport{{VMID: b2.ID, State: "frozen", Parked: true, Exported: uri}})
	if cur, _ := h.store.Get(ctx, b2.ID); cur.ParkedURI != uri {
		t.Fatalf("the reported export is recorded: %q", cur.ParkedURI)
	}
	kept(b2, "20261003T100000Z/", "work/")
}

// The export of a box restored with on-demand reads is kept (the data disk is still reading from it); once the box is removed later,
// that copy is deleted.
func TestLazyThawedExportGoesWhenTheBoxStopsAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	fe := &frozenExports{fakeArtifacts: &fakeArtifacts{}, hostd: f}
	h.svc.artifacts = fe
	tenant, _ := seedTenant(t, h.pool, "tenant-lazy-stop", PlanPro, 3442)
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
	f.lazyThaw = map[string]bool{"h1": true, "h2": true}
	delete(f.hosts[from].parked, b.ID)
	f.mu.Unlock()
	cur, _ = h.store.Get(ctx, b.ID)
	if err := h.svc.Wake(ctx, cur); err != nil {
		t.Fatal(err)
	}
	if got := fe.deletedPrefixes(); len(got) != 0 {
		t.Fatalf("the export a lazily thawed box reads stays: %v", got)
	}
	cur, _ = h.store.Get(ctx, b.ID)
	if err := h.svc.Stop(ctx, cur, "test stop"); err != nil {
		t.Fatal(err)
	}
	if got := fe.deletedPrefixes(); len(got) != 1 || got[0] != "frozen/"+b.ID+"/20261002T100000Z/" {
		t.Fatalf("the export goes with the box: %v", got)
	}
}
