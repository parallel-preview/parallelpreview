package boxes

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

// unanswering_box_test.go: the VM is still on its host, but nothing in it answers (memory exhausted in the box), or its Firecracker hangs and
// cannot even save a snapshot. Whatever happens to the freeze, /work stays and the same box comes back.
// Needs a real Postgres (skipped when TEST_POSTGRES_URI is unset).

// stopsAnswering returns the copy of b the reaper reads once its boxd has not answered for long: no heartbeat for 10 minutes, its port refuses.
func stopsAnswering(t *testing.T, h *harness, id string) *Box {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	b, err := h.store.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	b.UpdatedAt = time.Now().Add(-10 * time.Minute)
	b.BoxdPort = port
	return b
}

// Its host keeps only the data disk, so a call that arrives before the reaper archived it boots the box from that disk. Resuming the memory
// would bring back the same VM that does not answer, over and over.
func TestCallOnAnUnansweringBoxBootsItFromItsDisk(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1")
	fastRescue(t)
	f.mu.Lock()
	f.features["h1"] = append(f.features["h1"], HostFeatureParkDead)
	f.mu.Unlock()
	tenant, _ := seedTenant(t, h.pool, "tenant-unanswering1", PlanPro, 3721)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	NewReaper(h.svc).checkMicroVM(ctx, []*Box{stopsAnswering(t, h, b.ID)}, time.Now())
	set, _ := h.store.Get(ctx, b.ID)
	if set.Status != StatusFrozen || !stopRequested(set) {
		t.Fatalf("it is set aside to archive: %s %q", set.Status, set.StatusReason)
	}
	f.mu.Lock()
	diskOnly := f.hosts["h1"].diskOnly[b.ID]
	f.mu.Unlock()
	if !diskOnly {
		t.Fatal("its host keeps its data disk, not the memory of a VM that does not answer")
	}
	_, err = h.svc.Exec(WithToolCall(ctx), set, ExecRequest{Cmd: "echo first"})
	wantConflict(t, err, "/work", "send it again")
	wantRuns(t, h, b.ID)
}

// The host cannot set it aside this time (the freeze fails, or takes longer than control waits): the VM and /work stay where they are, the
// handover keeps waiting, and a later round finishes.
func TestUnansweringBoxThatCannotBeFrozenIsNotThrownAway(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-unanswering2", PlanPro, 3722)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what) VALUES ($1, $2, $3, 'waiting', 'try it')`, "rv-"+b.ID, b.ID, tenant.TenantID)
	f.mu.Lock()
	f.hosts["h1"].freeze500 = "vmctl freeze: the host is busy"
	f.mu.Unlock()
	r := NewReaper(h.svc)
	for range 2 {
		r.checkMicroVM(ctx, []*Box{stopsAnswering(t, h, b.ID)}, time.Now())
		got, _ := h.store.Get(ctx, b.ID)
		if got.Status != StatusReady {
			t.Fatalf("it stays where it is: %s %q", got.Status, got.StatusReason)
		}
	}
	f.mu.Lock()
	_, running := f.hosts["h1"].running[b.ID]
	f.hosts["h1"].freeze500 = ""
	f.mu.Unlock()
	if !running || f.called("DELETE /v1/boxes/"+b.ID) != 0 {
		t.Fatalf("its VM is still on the host: %v", f.calls)
	}
	r.checkMicroVM(ctx, []*Box{stopsAnswering(t, h, b.ID)}, time.Now())
	r.Once(ctx)
	r.Once(ctx)
	got, _ := h.store.Get(ctx, b.ID)
	if !got.Archived() {
		t.Fatalf("the round that could set it aside archives it: %s %q", got.Status, got.StatusReason)
	}
	if st := reviewStatus(t, h, "rv-"+b.ID); st != "waiting" {
		t.Fatalf("its handover keeps waiting: %s", st)
	}
	wantRuns(t, h, b.ID)
}

// Control gives up waiting while the host is still ending the hung VM, and the host finishes afterwards: the next heartbeat says only the disk is
// left, and the next call brings back the same box.
func TestUnansweringBoxSetAsideAfterControlGaveUp(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1")
	fastRescue(t)
	tenant, _ := seedTenant(t, h.pool, "tenant-unanswering5", PlanPro, 3725)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.hosts["h1"].freeze500 = "context deadline exceeded"
	f.mu.Unlock()
	NewReaper(h.svc).checkMicroVM(ctx, []*Box{stopsAnswering(t, h, b.ID)}, time.Now())
	if got, _ := h.store.Get(ctx, b.ID); got.Status != StatusReady {
		t.Fatalf("nothing is decided while the host is still at it: %s %q", got.Status, got.StatusReason)
	}
	f.parkDead("h1", b.ID)
	f.reportVMs(t, "h1", []HostVMReport{{VMID: b.ID, State: "frozen", Parked: true, DiskOnly: true}})
	set := waitStatus(t, h.store, b.ID, StatusFrozen)
	if !stopRequested(set) {
		t.Fatalf("it is set aside to archive: %q", set.StatusReason)
	}
	_, err = h.svc.Exec(WithToolCall(ctx), set, ExecRequest{Cmd: "echo first"})
	wantConflict(t, err, "/work", "send it again")
	wantRuns(t, h, b.ID)
}

// An ordinary idle freeze meets a Firecracker that hangs: the host ends it and keeps the data disk. The next heartbeat says so, the box is
// archived from that disk, and the next call brings back the same box.
func TestIdleFreezeOfAHungVMKeepsItsDisk(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1")
	fastRescue(t)
	tenant, _ := seedTenant(t, h.pool, "tenant-unanswering3", PlanPro, 3723)
	for _, archived := range []bool{false, true} {
		b, err := h.svc.Start(ctx, tenant, StartRequest{})
		if err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		f.hosts["h1"].stuck[b.ID] = true
		f.mu.Unlock()
		if err := h.svc.Freeze(ctx, b); err != nil {
			t.Fatal(err)
		}
		frozen, _ := h.store.Get(ctx, b.ID)
		if !archived {
			// Woken before any heartbeat: rescued from the disk on the spot
			_, err = h.svc.Exec(WithToolCall(ctx), frozen, ExecRequest{Cmd: "echo first"})
			wantConflict(t, err, "its VM is gone", "/work", "send it again")
			wantRuns(t, h, b.ID)
			continue
		}
		f.reportVMs(t, "h1", []HostVMReport{{VMID: b.ID, State: "frozen", Parked: true, DiskOnly: true}})
		r := NewReaper(h.svc)
		r.Once(ctx)
		r.Once(ctx)
		if got, _ := h.store.Get(ctx, b.ID); !got.Archived() {
			t.Fatalf("archived from its disk: %s %q", got.Status, got.StatusReason)
		}
		wantRuns(t, h, b.ID)
	}
}

// S3 cannot be read. While the disk is on its host, the box stays there and comes back from it later; once the host no longer has it, whether an earlier export is left
// cannot be told, so nothing is decided either: the box is not interrupted until S3 has answered.
func TestDeadBoxIsNotDecidedOnWhileS3CannotBeRead(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, fe := coldHosts(t, h, "h1")
	fastRescue(t)
	tenant, _ := seedTenant(t, h.pool, "tenant-unanswering4", PlanPro, 3724)
	onH1 := func(id string) []HostVMReport {
		return []HostVMReport{{VMID: id, State: "frozen", Parked: true, DiskOnly: true}}
	}

	b := deadBox(t, h, f, tenant)
	f.mu.Lock()
	f.features["h1"] = nil // no host can take a cold snapshot right now
	f.mu.Unlock()
	f.reportVMs(t, "h1", onH1(b.ID))
	h.svc.artifacts = unreadableExports{fe}
	wantNotSavedYet(t, h, f, "h1", b.ID)
	h.svc.artifacts = fe
	f.mu.Lock()
	f.features["h1"] = []string{HostFeatureColdSnapshot, HostFeatureParkDead}
	f.mu.Unlock()
	f.reportVMs(t, "h1", onH1(b.ID))
	cur, _ := h.store.Get(ctx, b.ID)
	_, err := h.svc.Exec(WithToolCall(ctx), cur, ExecRequest{Cmd: "echo second"})
	wantConflict(t, err, "/work", "send it again")
	wantRuns(t, h, b.ID)

	gone := deadBox(t, h, f, tenant)
	f.loseVM("h1", gone.ID)
	h.svc.artifacts = unreadableExports{fe}
	if _, err := h.svc.Exec(WithToolCall(ctx), gone, ExecRequest{Cmd: "echo first"}); err == nil || !strings.Contains(err.Error(), "S3 is down") {
		t.Fatalf("the call fails and says why: %v", err)
	}
	if got, _ := h.store.Get(ctx, gone.ID); got.Status != StatusFrozen {
		t.Fatalf("not decided yet: %s %q", got.Status, got.StatusReason)
	}
	h.svc.artifacts = fe
	if _, err := h.svc.Exec(WithToolCall(ctx), gone, ExecRequest{Cmd: "echo second"}); err == nil {
		t.Fatal("nothing is left of the box")
	}
	if got, _ := h.store.Get(ctx, gone.ID); got.Status != StatusInterrupted {
		t.Fatalf("nothing on the host and nothing on S3: %s %q", got.Status, got.StatusReason)
	}
}

// unreadableExports is an artifacts store whose list of exports cannot be read.
type unreadableExports struct{ *frozenExports }

func (unreadableExports) ListFolders(context.Context, string) ([]string, error) {
	return nil, errors.New("S3 is down")
}
