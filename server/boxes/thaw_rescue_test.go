package boxes

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// thaw_rescue_test.go — a frozen box that cannot be woken (for example the original host's vmctl thaw never gets the Firecracker API socket and hostd returns 500):
// first resume it on another host; if no other host can resume it either, take /work from the parked copy and cold-boot it back into the same box;
// if that cannot be taken, mark it interrupted. It must never stay stuck in frozen.
// Needs a real Postgres (skipped when TEST_POSTGRES_URI is unset).

const socketErr = "vmctl thaw: timed out waiting for the Firecracker API socket"

func fastRescue(t *testing.T) {
	t.Helper()
	old := thawRescuePollEvery
	thawRescuePollEvery = 10 * time.Millisecond
	t.Cleanup(func() { thawRescuePollEvery = old })
}

func frozenOn(t *testing.T, h *harness, tenant Principal, host string) *Box {
	t.Helper()
	ctx := context.Background()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(b.PlacementRef, host+"/") {
		t.Fatalf("box should start on %s: %s", host, b.PlacementRef)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	cur, _ := h.store.Get(ctx, b.ID)
	return cur
}

// The original host fails to resume but another is fine: export, resume on another host (in-memory state intact), drop the original host's copy; the wake returns no error.
func TestFrozenBoxMovesWhenItsHostFailsToThaw(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	fastRescue(t)
	tenant, _ := seedTenant(t, h.pool, "tenant-rescue1", PlanPro, 3401)
	b := frozenOn(t, h, tenant, "h1")
	f.mu.Lock()
	f.hosts["h1"].thaw500 = socketErr
	f.mu.Unlock()
	if err := h.svc.Wake(ctx, b); err != nil {
		t.Fatalf("a box whose host fails to thaw it must move to another host: %v", err)
	}
	moved, _ := h.store.Get(ctx, b.ID)
	if moved.Status != StatusReady || !strings.HasPrefix(moved.PlacementRef, "h2/") || moved.ParkedURI != "" {
		t.Fatalf("after move: status=%s ref=%s parked=%q", moved.Status, moved.PlacementRef, moved.ParkedURI)
	}
	if f.called("h1 POST /v1/boxes/"+b.ID+"/export") == 0 || f.called("h1 DELETE /v1/boxes/"+b.ID) != 1 {
		t.Fatalf("export from h1, then drop the parked copy there: %v", f.calls)
	}
}

// Neither the original host nor any other can resume it: take a cold snapshot of /work from the parked copy, archive it, and cold-boot it back
// into the same box (same id); the error says plainly that /work came back, in-memory state is lost and commands must be run again; afterwards
// the box is ready, not frozen.
func TestFrozenBoxThatNoHostCanThawRestartsFromItsWork(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1", "h2")
	fastRescue(t)
	tenant, _ := seedTenant(t, h.pool, "tenant-rescue2", PlanPro, 3402)
	b := frozenOn(t, h, tenant, "h1")
	f.mu.Lock()
	f.hosts["h1"].thaw500, f.hosts["h2"].thaw500 = socketErr, socketErr
	f.mu.Unlock()
	err := h.svc.Wake(ctx, b)
	if err == nil || !strings.Contains(err.Error(), "/work") || !strings.Contains(err.Error(), "send it again") ||
		!strings.Contains(err.Error(), "Firecracker API socket") {
		t.Fatalf("the caller is told what happened and to run the command again: %v", err)
	}
	var ue *UserError
	if !errors.As(err, &ue) || ue.Status != 409 {
		t.Fatalf("a plain-language 409: %#v", err)
	}
	got, _ := h.store.Get(ctx, b.ID)
	if got.Status != StatusReady || got.ID != b.ID || got.ColdURI != "" || got.TerminatedAt != nil {
		t.Fatalf("the box is back from its /work: status=%s reason=%q cold=%q (calls %v)", got.Status, got.StatusReason, got.ColdURI, f.calls)
	}
	if f.called("h1 POST /v1/boxes/"+b.ID+"/coldsnap") != 2 {
		t.Fatalf("/work is taken from the parked copy on its own host: %v", f.calls)
	}
	// The next command runs as usual
	res, err := h.svc.Exec(WithToolCall(ctx), got, ExecRequest{Cmd: "echo back"})
	if err != nil || res.Stdout != "ran: echo back" {
		t.Fatalf("the box runs commands again: %+v %v", res, err)
	}
}

// Cannot resume, and /work cannot be taken right now either (no host can cold-snapshot): what is on the host is the only copy, so nothing is deleted, the handover keeps waiting,
// and the caller is told that /work is still there and how to go on. Once a host can resume it again, so does the next call.
func TestFrozenBoxThatCannotBeSavedYetStaysOnItsHost(t *testing.T) {
	h := newHarness(t)
	f := setupParkHosts(t, h, "h1", "h2")
	fastRescue(t)
	tenant, _ := seedTenant(t, h.pool, "tenant-rescue3", PlanPro, 3403)
	b := frozenOn(t, h, tenant, "h1")
	h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what) VALUES ($1, $2, $3, 'waiting', 'try it')`, "rv-"+b.ID, b.ID, tenant.TenantID)
	f.mu.Lock()
	f.hosts["h1"].thaw500, f.hosts["h2"].thaw500 = socketErr, socketErr
	f.mu.Unlock()
	wantNotSavedYet(t, h, f, "h1", b.ID)
	f.mu.Lock()
	f.hosts["h1"].thaw500, f.hosts["h2"].thaw500 = "", ""
	f.mu.Unlock()
	wantRuns(t, h, b.ID)
}

// wantNotSavedYet: a call on this frozen box, which can neither resume nor be saved, answers a 503 that says so and leaves the box, its files on host and its handover as they were.
func wantNotSavedYet(t *testing.T, h *harness, f *parkHostd, host, id string) {
	t.Helper()
	ctx := context.Background()
	b, _ := h.store.Get(ctx, id)
	_, err := h.svc.Exec(WithToolCall(ctx), b, ExecRequest{Cmd: "echo first"})
	var we *ThawWaitError
	if !errors.As(err, &we) || we.Status != 503 {
		t.Fatalf("want a 503 to try again later: %v", err)
	}
	for _, text := range []string{"Nothing was deleted", "/work is still on its host", "send it again", "sandbox_stop"} {
		if !strings.Contains(we.Msg, text) {
			t.Fatalf("the caller should be told %q: %s", text, we.Msg)
		}
	}
	wantKept(t, h, f, host, id)
}

func wantKept(t *testing.T, h *harness, f *parkHostd, host, id string) {
	t.Helper()
	ctx := context.Background()
	if got, _ := h.store.Get(ctx, id); got.Status != StatusFrozen {
		t.Fatalf("the box stays frozen: %s %q", got.Status, got.StatusReason)
	}
	if n := f.called(host + " DELETE /v1/boxes/" + id); n != 0 {
		t.Fatalf("its files on %s are the only copy and were deleted: %v", host, f.calls)
	}
	if rv, err := h.store.GetWaitingReviewByBox(ctx, id); err != nil || rv == nil {
		t.Fatalf("its review keeps waiting: %v", err)
	}
}
