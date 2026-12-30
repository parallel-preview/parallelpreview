package boxes

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

// hostvms_test.go — reconciliation on host heartbeats: a freeze or resume that hostd finishes after the caller gave up is recorded by control as reported.
// Needs a real Postgres (skipped without TEST_POSTGRES_URI).

// heartbeatAt sends one host heartbeat assembled at `at` (hostd reports carry `at`; reconciliation uses it to tell newer reports from older ones).
func (f *parkHostd) heartbeatAt(t *testing.T, hostID string, at time.Time, vms []HostVMReport) string {
	t.Helper()
	rep := HostReportBody{HostID: hostID, InstanceID: "i-" + hostID, InstanceType: "r8id.4xlarge", AZ: "ap-northeast-1a", IP: "127.0.0.1",
		Features: []string{HostFeatureParkFrozen, HostFeatureExportFrozen}, VMs: vms, At: at.UTC().Format(time.RFC3339)}
	rep.Slots.Total = 5
	rep.Images = append(rep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1, 2, 4}})
	raw, _ := json.Marshal(rep)
	code, body := f.h.call(f.h.internal, "POST", "/v1/internal/hosts/"+hostID+"/heartbeat", f.h.signer.HostToken(hostID), raw, nil)
	if code != 200 {
		t.Fatalf("heartbeat %s: %d %s", hostID, code, body)
	}
	return body
}

// When a host stalls, control's freeze times out while the freeze queued in hostd completes after the host recovers: the box is parked but control still records it running.
// A heartbeat reporting it parked records it frozen: it is not judged interrupted because boxd is unreachable, and hostd does not treat it as unknown and drop the parked copy along with /work; the next operation resumes it as usual.
func TestBoxFrozenOnItsHostIsRecordedFrozen(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-hostvms1", PlanPro, 3611)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	delete(f.hosts["h1"].running, b.ID)
	f.hosts["h1"].parked[b.ID] = true
	f.mu.Unlock()
	parked := []HostVMReport{{VMID: b.ID, State: "frozen", Parked: true}}

	// A report older than control's last change to the box: ignored
	cur, _ := h.store.Get(ctx, b.ID)
	f.heartbeatAt(t, "h1", cur.UpdatedAt.Add(-2*time.Second), parked)
	if got, _ := h.store.Get(ctx, b.ID); got.Status != StatusReady {
		t.Fatalf("an older report must not change the box: %s", got.Status)
	}

	body := f.heartbeatAt(t, "h1", time.Now().Add(time.Second), parked)
	got, _ := h.store.Get(ctx, b.ID)
	if got.Status != StatusFrozen || got.StatusReason != hostFrozeReason || got.FrozenAt == nil {
		t.Fatalf("a box its host parked is recorded frozen: %s %q", got.Status, got.StatusReason)
	}
	if strings.Contains(body, b.ID) {
		t.Fatalf("a frozen box is not unknown to control, its host must keep the parked copy: %s", body)
	}
	woke, err := h.svc.Thaw(ctx, got)
	if err != nil || woke.Status != StatusReady {
		t.Fatalf("the next call resumes it from its parked copy: %v %v", woke, err)
	}
}

// Control is freezing the box itself (BeginFreeze holds it): a heartbeat reporting it parked does not race to record it; that freeze finishes the job.
func TestHostReportLeavesAFreezeInProgressAlone(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-hostvms2", PlanPro, 3612)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := h.store.BeginFreeze(ctx, b.ID, time.Time{}, freezingTTL, true); err != nil || !ok {
		t.Fatalf("begin freeze: %v %v", ok, err)
	}
	f.heartbeatAt(t, "h1", time.Now().Add(time.Second), []HostVMReport{{VMID: b.ID, State: "frozen", Parked: true}})
	if got, _ := h.store.Get(ctx, b.ID); got.Status != StatusReady || got.StatusReason == hostFrozeReason {
		t.Fatalf("a freeze control is doing records itself: %s %q", got.Status, got.StatusReason)
	}
}

// A resume queued in hostd completes after the caller gave up: the box runs on its host while control still records it frozen.
// A heartbeat reporting it running in a slot finishes it like a normal resume, with the endpoint moved to the new slot; otherwise cleanup would treat it as frozen and not exported, and reap the running VM along with it.
func TestBoxRunningOnItsHostWhileRecordedFrozenIsThawed(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-hostvms3", PlanPro, 3613)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	frozen, _ := h.store.Get(ctx, b.ID)
	f.mu.Lock()
	st := f.hosts["h1"]
	delete(st.parked, b.ID)
	slot := st.nextSlot
	st.nextSlot++
	st.running[b.ID] = slot
	f.mu.Unlock()
	running := []HostVMReport{{VMID: b.ID, State: "running", FirecrackerAlive: true}}

	f.heartbeatAt(t, "h1", frozen.UpdatedAt.Add(-2*time.Second), running)
	time.Sleep(200 * time.Millisecond)
	if got, _ := h.store.Get(ctx, b.ID); got.Status != StatusFrozen {
		t.Fatalf("an older report must not change the box: %s", got.Status)
	}

	f.heartbeatAt(t, "h1", time.Now().Add(time.Second), running)
	want := "h1/" + strconv.Itoa(slot)
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, _ := h.store.Get(ctx, b.ID)
		if got.Status == StatusReady && got.PlacementRef == want {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a box running on its host is recorded ready at its slot: %s %s (want %s)", got.Status, got.PlacementRef, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
