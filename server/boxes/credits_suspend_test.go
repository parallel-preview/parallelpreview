package boxes

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/placement"
)

// When the account service says this task can't continue, the box must not be thrown away along with /work: boxes that can freeze are frozen (recorded as frozen for credits) and can't be thawed until credits are added.
// Only boxes opened during a task run by the embedding app (employee boxes) are affected; boxes opened for direct use are free and keep running.
func TestCreditsExhaustedFreezesTheBoxInsteadOfDestroyingItAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	fh := &fakeHostd{h: h}
	hostd := httptest.NewServer(fh.handler())
	t.Cleanup(hostd.Close)
	u, _ := url.Parse(hostd.URL)
	hostdPort, _ := strconv.Atoi(u.Port())
	h.svc.microvm = NewMicroVM(h.store, placement.NewHostdClient(), h.signer, "img1", hostdPort, "https://api.example.com")
	if err := h.store.InsertHost(ctx, "h1"); err != nil {
		t.Fatal(err)
	}
	hostRep := HostReportBody{HostID: "h1", InstanceID: "i-host", InstanceType: "r8id.4xlarge", AZ: "ap-northeast-1a", IP: "127.0.0.1"}
	hostRep.Slots.Total, hostRep.Slots.Free = 5, 5
	hostRep.Images = append(hostRep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1}})
	raw, _ := json.Marshal(hostRep)
	if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/h1/report", h.signer.HostToken("h1"), raw, nil); code != 200 {
		t.Fatalf("host report: %d %s", code, body)
	}
	tenant, _ := seedTenant(t, h.pool, "tenant-broke", PlanPro, 2109)
	human, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || human.Status != StatusReady {
		t.Fatalf("start human box: %+v %v", human, err)
	}
	tenant.Employee = true
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.Status != StatusReady {
		t.Fatalf("start: %+v %v", b, err)
	}

	if err := h.svc.SuspendChargedBoxes(ctx, tenant.TenantID, "credits exhausted", false); err != nil {
		t.Fatalf("suspend: %v", err)
	}
	after, err := h.store.Get(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != StatusFrozen || after.StatusReason != CreditsFrozenReason {
		t.Fatalf("after credits ran out = %s (%s), want frozen for credits (so /work is kept)", after.Status, after.StatusReason)
	}
	if got, _ := h.store.Get(ctx, human.ID); got.Status != StatusReady {
		t.Fatalf("boxes a person opens are free, credits running out must not touch them: %s", got.Status)
	}

	// No thawing without credits, otherwise it would run for free; the box stays frozen.
	h.svc.canStartBox = func(context.Context, string, bool) (CreditGate, error) { return CreditGate{}, nil }
	if _, err := h.svc.Exec(ctx, after, ExecRequest{Cmd: "echo hi"}); err == nil || !strings.Contains(err.Error(), "INSUFFICIENT_CREDITS") {
		t.Fatalf("thawing without credits must be refused, got %v", err)
	}
	stillFrozen, _ := h.store.Get(ctx, b.ID)
	if stillFrozen.Status != StatusFrozen {
		t.Fatalf("after refusal = %s, want it to stay frozen", stillFrozen.Status)
	}

	// After credits are added it thaws and runs.
	h.svc.canStartBox = func(context.Context, string, bool) (CreditGate, error) { return CreditGate{Allowed: true}, nil }
	res, err := h.svc.Exec(ctx, stillFrozen, ExecRequest{Cmd: "echo hi"})
	if err != nil || res.Stdout != "ran: echo hi" {
		t.Fatalf("exec after adding credits: %+v %v", res, err)
	}
}

// A box that can't freeze (EC2, or under takeover) keeps running instead of stopping when the account service refuses: if it still refuses at the next settlement it tries to freeze again,
// and once frozen the box is kept for 24 hours from the freeze (ParallelPreview doesn't run its own grace period from when credits hit zero).
func TestCreditsExhaustedKeepsAnUnfreezableBoxRunningAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.spare()
	tenant, _ := seedTenant(t, h.pool, "tenant-broke-ec2", PlanPro, 2110)
	tenant.Employee = true
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.Status != StatusReady {
		t.Fatalf("start: %+v %v", b, err)
	}

	if err := h.svc.SuspendChargedBoxes(ctx, tenant.TenantID, "credits exhausted", false); err != nil {
		t.Fatalf("suspend: %v", err)
	}
	after, err := h.store.Get(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != StatusReady {
		t.Fatalf("EC2 box after credits ran out = %s, want it to keep running since it can't freeze", after.Status)
	}
	if len(h.ec2.terminated) != 0 {
		t.Fatalf("running out of credits must not terminate machines, terminated %v", h.ec2.terminated)
	}
}

// TestCreditsFrozenWorkBoxKept24HoursFromFreezeAgainstPostgres: a box from a task run by the embedding app, frozen because the account service says credits ran out,
// is kept for 24 hours from the moment it froze (not from when credits hit zero), even if its own idleTimeoutMin is longer; starting a new box or thawing is refused with that time.
// After 24 hours the reaper reaps it, and it can be restored like a box reaped for idleness. Boxes frozen for idleness follow their own idleTimeoutMin, unaffected.
func TestCreditsFrozenWorkBoxKept24HoursFromFreezeAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	setupParkHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-over-floor", PlanPro, 2111)
	tenant.Employee = true
	work, err := h.svc.Start(ctx, tenant, StartRequest{IdleTimeoutMin: 2880, Name: "work"})
	if err != nil {
		t.Fatal(err)
	}
	idle, err := h.svc.Start(ctx, tenant, StartRequest{IdleTimeoutMin: 2880, Name: "idle"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, idle); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.SuspendChargedBoxes(ctx, tenant.TenantID, "credits exhausted", false); err != nil {
		t.Fatal(err)
	}
	frozen, _ := h.store.Get(ctx, work.ID)
	if frozen.Status != StatusFrozen || frozen.StatusReason != CreditsFrozenReason || frozen.FrozenAt == nil {
		t.Fatalf("frozen and recorded as for credits when the account service refuses: %s %q", frozen.Status, frozen.StatusReason)
	}
	kept := frozen.FrozenAt.Add(24 * time.Hour)
	if at := h.svc.StopsAt(frozen); !at.Equal(kept) {
		t.Fatalf("a box frozen for credits is kept 24 hours from the freeze (even with idleTimeoutMin 2880): %v, want %v", at, kept)
	}
	idleFrozen, _ := h.store.Get(ctx, idle.ID)
	if at := h.svc.StopsAt(idleFrozen); !at.After(kept.Add(23 * time.Hour)) {
		t.Fatalf("a box frozen for idleness follows its own idleTimeoutMin (48 hours): %v", at)
	}

	// The account service refuses: thawing and starting new boxes are refused, quoting the account service's message and how long boxes are kept
	const said = "INSUFFICIENT_CREDITS: 餘額已跌破下限，當前餘額: -500.00"
	h.svc.canStartBox = func(context.Context, string, bool) (CreditGate, error) { return CreditGate{Message: said}, nil }
	_, err = h.svc.Exec(ctx, frozen, ExecRequest{Cmd: "echo hi"})
	if err == nil || !strings.Contains(err.Error(), said) || !strings.Contains(err.Error(), kept.UTC().Format(time.RFC3339)) {
		t.Fatalf("refused thaw must quote the account service and the retention deadline: %v", err)
	}
	if _, err := h.svc.Start(ctx, tenant, StartRequest{}); err == nil || !strings.Contains(err.Error(), kept.UTC().Format(time.RFC3339)) {
		t.Fatalf("refused start must also state the retention deadline: %v", err)
	}

	// Frozen for a full 24 hours: reaped (exported first, reaped on the next round) with credits as the reason; the box frozen for idleness stays
	h.sql(`UPDATE boxes SET frozen_at = now() - interval '24 hours 1 minute', last_used_at = now() - interval '24 hours 1 minute' WHERE id = $1`, work.ID)
	r := NewReaper(h.svc)
	r.Once(ctx)
	r.Once(ctx)
	st, reason := h.boxState(work.ID)
	if st != StatusTerminated || !strings.Contains(reason, "credits ran out") {
		t.Fatalf("frozen for 24 hours must be reaped: %s %q", st, reason)
	}
	if st, _ := h.boxState(idle.ID); st != StatusFrozen {
		t.Fatalf("a box frozen for idleness is unaffected: %s", st)
	}
}

// Once direct use is charged (direct is true): when the account service refuses, direct-use boxes freeze along with employee boxes;
// boxes opened by system work done on a member's behalf (Principal.System) stay free, keep running, and the credit gate isn't asked.
func TestCreditsExhaustedFreezesDirectUseBoxesOnceChargedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	fh := &fakeHostd{h: h}
	hostd := httptest.NewServer(fh.handler())
	t.Cleanup(hostd.Close)
	u, _ := url.Parse(hostd.URL)
	hostdPort, _ := strconv.Atoi(u.Port())
	h.svc.microvm = NewMicroVM(h.store, placement.NewHostdClient(), h.signer, "img1", hostdPort, "https://api.example.com")
	if err := h.store.InsertHost(ctx, "h1"); err != nil {
		t.Fatal(err)
	}
	hostRep := HostReportBody{HostID: "h1", InstanceID: "i-host", InstanceType: "r8id.4xlarge", AZ: "ap-northeast-1a", IP: "127.0.0.1"}
	hostRep.Slots.Total, hostRep.Slots.Free = 5, 5
	hostRep.Images = append(hostRep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1}})
	raw, _ := json.Marshal(hostRep)
	if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/h1/report", h.signer.HostToken("h1"), raw, nil); code != 200 {
		t.Fatalf("host report: %d %s", code, body)
	}
	tenant, _ := seedTenant(t, h.pool, "tenant-direct-broke", PlanPro, 2112)
	direct, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || direct.Status != StatusReady {
		t.Fatalf("start direct box: %+v %v", direct, err)
	}
	systemP := tenant
	systemP.System = true
	system, err := h.svc.Start(ctx, systemP, StartRequest{})
	if err != nil || system.Status != StatusReady || !system.System || system.Employee {
		t.Fatalf("start system box: %+v %v", system, err)
	}
	if got, _ := h.store.Get(ctx, system.ID); !got.System {
		t.Fatal("a box opened by system work must be recorded as system_work")
	}

	if err := h.svc.SuspendChargedBoxes(ctx, tenant.TenantID, "credits exhausted", true); err != nil {
		t.Fatalf("suspend: %v", err)
	}
	if got, _ := h.store.Get(ctx, direct.ID); got.Status != StatusFrozen || got.StatusReason != CreditsFrozenReason {
		t.Fatalf("once charged, a direct-use box must freeze when credits run out: %s %q", got.Status, got.StatusReason)
	}
	if got, _ := h.store.Get(ctx, system.ID); got.Status != StatusReady {
		t.Fatalf("system work boxes stay free and keep running: %s", got.Status)
	}

	// The credit gate refuses: direct use can't start, system work still starts (the gate isn't asked)
	h.svc.canStartBox = func(context.Context, string, bool) (CreditGate, error) {
		return CreditGate{Message: "INSUFFICIENT_CREDITS: none"}, nil
	}
	if _, err := h.svc.Start(ctx, tenant, StartRequest{}); err == nil || !strings.Contains(err.Error(), "INSUFFICIENT_CREDITS") {
		t.Fatalf("starting a direct-use box without credits must be refused: %v", err)
	}
	if b, err := h.svc.Start(ctx, systemP, StartRequest{}); err != nil || b.Status != StatusReady {
		t.Fatalf("system work doesn't ask the credit gate: %+v %v", b, err)
	}
}
