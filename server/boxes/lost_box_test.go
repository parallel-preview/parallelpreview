package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// lost_box_test.go: a box was thawed on another host and its VM there is gone (the host ran out of memory and the kernel killed its
// Firecracker). It comes back from the data disk if that is still there, otherwise from the export on S3, and is interrupted only without
// either; it must not keep saying ready while nothing can reach it. Needs a real Postgres (skipped when TEST_POSTGRES_URI is unset).

// reportVMs sends one heartbeat of this host as of now, with its features (f.features) and these VMs.
func (f *parkHostd) reportVMs(t *testing.T, hostID string, vms []HostVMReport) {
	t.Helper()
	f.mu.Lock()
	features := append([]string{HostFeatureParkFrozen, HostFeatureExportFrozen}, f.features[hostID]...)
	f.mu.Unlock()
	rep := HostReportBody{HostID: hostID, InstanceID: "i-" + hostID, InstanceType: "r8id.4xlarge", AZ: "ap-northeast-1a", IP: "127.0.0.1",
		Features: features, VMs: vms, At: time.Now().Add(2 * time.Second).UTC().Format(time.RFC3339)}
	rep.Slots.Total, rep.Slots.Free = 5, 5
	rep.Images = append(rep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1, 2, 4}})
	raw, _ := json.Marshal(rep)
	if code, body := f.h.call(f.h.internal, "POST", "/v1/internal/hosts/"+hostID+"/heartbeat", f.h.signer.HostToken(hostID), raw, nil); code != 200 {
		t.Fatalf("heartbeat %s: %d %s", hostID, code, body)
	}
}

// movedBox starts a box, freezes it on h1, fills h1, and wakes it onto h2 (its data disk is read from S3 on demand, so the export stays). Returns the moved, running box.
func movedBox(t *testing.T, h *harness, f *parkHostd, tenant Principal) *Box {
	t.Helper()
	ctx := context.Background()
	b := frozenOn(t, h, tenant, "h1")
	f.mu.Lock()
	f.hosts["h1"].full = true
	f.lazyThaw = map[string]bool{"h2": true}
	f.mu.Unlock()
	if err := h.svc.Wake(ctx, b); err != nil {
		t.Fatal(err)
	}
	moved, _ := h.store.Get(ctx, b.ID)
	if moved.Status != StatusReady || !strings.HasPrefix(moved.PlacementRef, "h2/") {
		t.Fatalf("the box should run on h2 now: %s %s", moved.Status, moved.PlacementRef)
	}
	return moved
}

func wantConflict(t *testing.T, err error, texts ...string) {
	t.Helper()
	var ue *UserError
	if !errors.As(err, &ue) || ue.Status != 409 {
		t.Fatalf("want a plain-language 409: %v", err)
	}
	for _, text := range texts {
		if !strings.Contains(ue.Msg, text) {
			t.Fatalf("the caller should be told %q: %s", text, ue.Msg)
		}
	}
}

func wantRuns(t *testing.T, h *harness, id string) {
	t.Helper()
	ctx := context.Background()
	b, _ := h.store.Get(ctx, id)
	res, err := h.svc.Exec(WithToolCall(ctx), b, ExecRequest{Cmd: "echo back"})
	if err != nil || res.Stdout != "ran: echo back" {
		t.Fatalf("the box runs commands again: %+v %v", res, err)
	}
	if cur, _ := h.store.Get(ctx, id); cur.Status != StatusReady || cur.ID != id {
		t.Fatalf("the box is ready: %s %q", cur.Status, cur.StatusReason)
	}
}

// Nothing is left on the new host, not even the data disk: from the next heartbeat on it no longer says ready and points at its export on S3;
// the next call resumes it from there and says which moment it went back to, and the call after that runs. The export is not deleted.
func TestBoxLostAfterMovingHostsComesBackFromItsExport(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, fe := coldHosts(t, h, "h1", "h2")
	tenant, _ := seedTenant(t, h.pool, "tenant-lost1", PlanPro, 3701)
	b := movedBox(t, h, f, tenant)
	h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what) VALUES ($1, $2, $3, 'waiting', 'try it')`, "rv-"+b.ID, b.ID, tenant.TenantID)
	f.loseVM("h2", b.ID)
	f.reportVMs(t, "h2", nil)

	lost := waitStatus(t, h.store, b.ID, StatusFrozen)
	uri := exportBucket + "frozen/" + b.ID + "/20261002T100000Z/"
	for deadline := time.Now().Add(5 * time.Second); lost.ParkedURI != uri; lost, _ = h.store.Get(ctx, b.ID) {
		if time.Now().After(deadline) {
			t.Fatalf("the box points at its export: %q %q", lost.ParkedURI, lost.StatusReason)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if r, err := h.store.GetWaitingReviewByBox(ctx, b.ID); err != nil || r == nil {
		t.Fatalf("its review keeps waiting: %v", err)
	}

	_, err := h.svc.Exec(WithToolCall(ctx), lost, ExecRequest{Cmd: "echo first"})
	wantConflict(t, err, "2026-10-02T10:00:00Z", "send it again")
	wantRuns(t, h, b.ID)
	for _, p := range fe.deletedPrefixes() {
		if strings.HasPrefix(p, "frozen/") {
			t.Fatalf("the copy it was brought back from must stay while its disk hydrates: %v", fe.deletedPrefixes())
		}
	}
	// An ordinary freeze and wake later no longer mention it
	cur, _ := h.store.Get(ctx, b.ID)
	if err := h.svc.Freeze(ctx, cur); err != nil {
		t.Fatal(err)
	}
	cur, _ = h.store.Get(ctx, b.ID)
	if err := h.svc.Wake(ctx, cur); err != nil {
		t.Fatalf("an ordinary wake says nothing about the old copy: %v", err)
	}
}

// No export to come back from: the heartbeat interrupts it, and it no longer says ready.
func TestBoxLostWithoutAnExportIsInterrupted(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-lost2", PlanPro, 3702)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	f.loseVM("h1", b.ID)
	f.reportVMs(t, "h1", nil)
	if got := waitStatus(t, h.store, b.ID, StatusInterrupted); got.StatusReason != "vm gone on host" {
		t.Fatalf("reason: %q", got.StatusReason)
	}
}

// Missing from a report while its host says it still runs (the report was stale): left alone.
func TestBoxMissingFromAReportIsCheckedFirst(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-lost3", PlanPro, 3703)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	f.reportVMs(t, "h1", nil)
	time.Sleep(300 * time.Millisecond)
	if got, _ := h.store.Get(ctx, b.ID); got.Status != StatusReady {
		t.Fatalf("a box its host still runs stays ready: %s %q", got.Status, got.StatusReason)
	}
}

// The whole host is gone: a running box with an export goes back to it as well, not interrupted.
func TestBoxOnAGoneHostComesBackFromItsExport(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, fe := coldHosts(t, h, "h1", "h2")
	tenant, _ := seedTenant(t, h.pool, "tenant-lost4", PlanPro, 3704)
	b := movedBox(t, h, f, tenant)
	f.mu.Lock()
	f.hosts["h2"].dead = true
	f.hosts["h1"].full = false
	f.mu.Unlock()
	h.sql(`UPDATE hosts SET last_heartbeat_at = now() - interval '1 hour' WHERE host_id = 'h2'`)
	h.sql(`UPDATE boxes SET private_ip = '' WHERE id = $1`, b.ID) // the box does not answer either (all boxes share one fake boxd)
	// S3 cannot be read in the round that finds the host gone: nothing is decided, and a later round finishes it
	r := NewReaper(h.svc)
	h.svc.artifacts = unreadableExports{fe}
	r.checkHosts(ctx)
	h.sql(`UPDATE boxes SET private_ip = '127.0.0.1' WHERE id = $1`, b.ID)
	stale := stopsAnswering(t, h, b.ID)
	if stale.Status != StatusReady {
		t.Fatalf("not decided while S3 cannot be read: %s %q", stale.Status, stale.StatusReason)
	}
	r.checkMicroVM(ctx, []*Box{stale}, time.Now())
	h.svc.artifacts = fe
	r.checkMicroVM(ctx, []*Box{stale}, time.Now())
	lost := waitStatus(t, h.store, b.ID, StatusFrozen)
	_, err := h.svc.Exec(WithToolCall(ctx), lost, ExecRequest{Cmd: "echo first"})
	wantConflict(t, err, "2026-10-02T10:00:00Z")
	wantRuns(t, h, b.ID)
}

// Stopped before a heartbeat noticed: it must not say "still running and nothing was deleted". With an export the stop archives that copy and says from when it is; without one it is interrupted.
func TestStoppingALostBoxSaysWhatIsLeft(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1", "h2")
	tenant, _ := seedTenant(t, h.pool, "tenant-lost5", PlanPro, 3705)
	b := movedBox(t, h, f, tenant)
	f.loseVM("h2", b.ID)
	out, err := h.svc.StopAndArchive(ctx, b, "sandbox_stop", "")
	if err != nil || !out.Archived || !strings.Contains(out.CheckNote, "2026-10-02T10:00:00Z") {
		t.Fatalf("stopping it archives its last copy and says so: %+v %v", out, err)
	}

	f.mu.Lock()
	f.hosts["h1"].full = false
	f.mu.Unlock()
	b2, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	f.loseVM(strings.Split(b2.PlacementRef, "/")[0], b2.ID)
	_, err = h.svc.StopAndArchive(ctx, b2, "sandbox_stop", "")
	var ie *InterruptedError
	if !errors.As(err, &ie) {
		t.Fatalf("a box that is gone is interrupted, not still running: %v", err)
	}
}
