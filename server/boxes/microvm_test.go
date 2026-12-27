package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/placement"
	"github.com/parallel-preview/parallelpreview/server/usage"
)

func TestFrozenTransitions(t *testing.T) {
	cases := []struct {
		from string
		ev   Event
		want string
		ok   bool
	}{
		{StatusReady, EvFreeze, StatusFrozen, true},
		{StatusFrozen, EvThaw, StatusReady, true},
		{StatusFrozen, EvStop, StatusStopping, true},
		{StatusFrozen, EvInterrupt, StatusInterrupted, true},
		{StatusFrozen, EvTakeoverOpen, StatusFrozen, false},
		{StatusTakeover, EvFreeze, StatusTakeover, false},
		{StatusClaimed, EvFreeze, StatusClaimed, false},
	}
	for _, c := range cases {
		got, err := Next(c.from, c.ev)
		if (err == nil) != c.ok || got != c.want {
			t.Fatalf("%s + %s: got %s err=%v, want %s ok=%v", c.from, c.ev, got, err, c.want, c.ok)
		}
	}
	if !Active(StatusFrozen) || Operable(StatusFrozen) || Final(StatusFrozen) {
		t.Fatal("frozen is active, not operable, not final")
	}
}

// fakeHostd simulates the hostd of one microVM host: starting a box returns an endpoint pointing at the fake boxd, and it registers with control first like a real box.
type fakeHostd struct {
	mu       sync.Mutex
	h        *harness
	calls    []string
	provided int
	full     bool
	// freeze500: freezing returns HTTP 500 (e.g. the data disk is still being filled from S3 and is incomplete)
	freeze500 bool
}

func (f *fakeHostd) handler() http.Handler {
	mux := http.NewServeMux()
	auth := func(r *http.Request) bool {
		return r.Header.Get("Authorization") == "Bearer "+f.h.signer.HostToken("h1")
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, `{"error":"unauthorized"}`, 401)
			return
		}
		f.mu.Lock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST" && r.URL.Path == "/v1/boxes":
			var body struct {
				BoxID, ImageID, UserData string
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if f.full {
				w.WriteHeader(409)
				_, _ = w.Write([]byte(`{"error":"no_capacity"}`))
				return
			}
			f.mu.Lock()
			slot := f.provided
			f.provided++
			f.mu.Unlock()
			// The boxd in the box registers as soon as it is up (IP is the in-box address, instance-id is the vm-id); control does not have the endpoint yet.
			f.h.boxd.mu.Lock()
			f.h.boxd.boxID = body.BoxID
			f.h.boxd.state = "spare"
			f.h.boxd.claim = nil
			f.h.boxd.mu.Unlock()
			rep, _ := json.Marshal(Report{Identity: Identity{InstanceID: body.BoxID, PrivateIP: "172.16.0.2", AZ: "ap-northeast-1a", InstanceType: "microvm/r8id.4xlarge"}, BoxdVersion: "test", APIPort: 9095, ScenePort: 80})
			if code, out := f.h.call(f.h.internal, "POST", "/v1/internal/boxes/"+body.BoxID+"/report", f.h.signer.BootToken(body.BoxID), rep, nil); code != 200 {
				f.h.t.Errorf("boxd report from microvm: %d %s", code, out)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"slot": slot, "vmId": body.BoxID, "imageId": body.ImageID, "state": "ready",
				"endpoint": map[string]any{"ip": "127.0.0.1", "boxdPort": f.h.port, "scenePort": f.h.port},
			})
		case r.Method == "GET":
			_ = json.NewEncoder(w).Encode(map[string]any{"slot": 0, "state": "running", "firecrackerAlive": true})
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/freeze") && f.freezeFailing():
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"error":"freeze_failed"}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})
	return mux
}

func (f *fakeHostd) freezeFailing() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.freeze500
}

func TestSnapshotStartFreezeThawStop(t *testing.T) {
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
	if h.svc.microvm.HasCapacity(ctx, 1) {
		t.Fatal("a host that never reported must not count as capacity")
	}
	hostRep := HostReportBody{HostID: "h1", InstanceID: "i-host", InstanceType: "r8id.4xlarge", AZ: "ap-northeast-1a", IP: "127.0.0.1"}
	hostRep.Slots.Total, hostRep.Slots.Free = 5, 5
	hostRep.Images = append(hostRep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1, 2, 4}})
	raw, _ := json.Marshal(hostRep)
	if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/h1/report", "wrong", raw, nil); code != 401 {
		t.Fatalf("host report with a bad token: %d %s", code, body)
	}
	if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/h1/report", h.signer.HostToken("h1"), raw, nil); code != 200 {
		t.Fatalf("host report: %d %s", code, body)
	}
	if !h.svc.microvm.HasCapacity(ctx, 1) {
		t.Fatal("host with golden ready and free slots is capacity")
	}

	free, _ := seedTenant(t, h.pool, "tenant-mv", PlanFree, 2001)
	b, err := h.svc.Start(ctx, free, StartRequest{Services: []ServiceSpec{{Name: "api", Port: 3000}}})
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != StatusReady || b.StartedFrom != StartedFromSnapshot || b.PlacementKind != PlacementMicroVM || b.PlacementRef != "h1/0" ||
		b.PrivateIP != "127.0.0.1" || b.BoxdPort != h.port || b.RateKey != "microvm/r8id.4xlarge" || b.InstanceID != b.ID {
		t.Fatalf("snapshot box: %+v", b)
	}
	if h.boxd.claim == nil || h.boxd.claim.BoxToken != b.BoxToken {
		t.Fatal("box must be claimed through the placement endpoint")
	}
	view := h.svc.Status(ctx, b)
	if view.StartedFrom != "snapshot" || view.Placement != "microvm" {
		t.Fatalf("status view: %+v", view)
	}

	// A heartbeat carrying a VM control does not know → unknown lists only that one.
	hostRep.VMs = append(hostRep.VMs, HostVMReport{VMID: b.ID, State: "running"}, HostVMReport{VMID: "ghostvm", State: "running"})
	hostRep.Slots.Used, hostRep.Slots.Free = 1, 4
	raw, _ = json.Marshal(hostRep)
	code, body := h.call(h.internal, "POST", "/v1/internal/hosts/h1/heartbeat", h.signer.HostToken("h1"), raw, nil)
	if code != 200 || !strings.Contains(body, `"unknown":["ghostvm"]`) {
		t.Fatalf("heartbeat: %d %s", code, body)
	}

	// Freeze → frozen; exec thaws first, then runs.
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	frozen, _ := h.store.Get(ctx, b.ID)
	if frozen.Status != StatusFrozen || frozen.FrozenAt == nil {
		t.Fatalf("after freeze: %s %v", frozen.Status, frozen.FrozenAt)
	}
	if n, _ := h.store.CountActiveByTenant(ctx, free.TenantID); n != 1 {
		t.Fatalf("frozen box still counts toward the plan: %d", n)
	}
	res, err := h.svc.Exec(ctx, frozen, ExecRequest{Cmd: "echo hi"})
	if err != nil || res.Stdout != "ran: echo hi" {
		t.Fatalf("exec on frozen box: %+v %v", res, err)
	}
	thawed, _ := h.store.Get(ctx, b.ID)
	if thawed.Status != StatusReady || thawed.FrozenAt != nil || thawed.MeteredUntil == nil {
		t.Fatalf("after thaw: %s frozenAt=%v meteredUntil=%v", thawed.Status, thawed.FrozenAt, thawed.MeteredUntil)
	}

	if err := h.svc.Stop(ctx, thawed, "done"); err != nil {
		t.Fatal(err)
	}
	stopped, _ := h.store.Get(ctx, b.ID)
	if stopped.Status != StatusTerminated {
		t.Fatalf("after stop: %s", stopped.Status)
	}
	if len(h.ec2.terminated) != 0 {
		t.Fatalf("microvm stop must not touch EC2: %v", h.ec2.terminated)
	}
	joined := strings.Join(fh.calls, "\n")
	for _, want := range []string{"POST /v1/boxes", "POST /v1/boxes/" + b.ID + "/freeze", "POST /v1/boxes/" + b.ID + "/thaw", "DELETE /v1/boxes/" + b.ID} {
		if !strings.Contains(joined, want) {
			t.Fatalf("hostd calls missing %s: %s", want, joined)
		}
	}

	// No free slot on any host and no EC2 cold start to fall back to: 503, and the box row is marked final.
	fh.full = true
	h.svc.launcher = nil
	if _, err := h.svc.Start(ctx, free, StartRequest{}); err == nil || !strings.Contains(err.Error(), "no box capacity right now") {
		t.Fatalf("expected a capacity error, got %v", err)
	}
	if n, _ := h.store.CountActiveByTenant(ctx, free.TenantID); n != 0 {
		t.Fatalf("failed snapshot start must not leave an active box: %d", n)
	}
}

// The last stretch before freezing (watermark up to frozen_at) is metered in the same transaction as the freeze: a thaw
// moves the watermark straight to the moment of thawing, so a stretch not metered at freeze time would never be metered.
// Nothing is metered while frozen.
func TestFreezeMetersRuntimeUntilFrozen(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	fh := &fakeHostd{h: h}
	hostd := httptest.NewServer(fh.handler())
	t.Cleanup(hostd.Close)
	u, _ := url.Parse(hostd.URL)
	hostdPort, _ := strconv.Atoi(u.Port())
	h.svc.microvm = NewMicroVM(h.store, placement.NewHostdClient(), h.signer, "img1", hostdPort, "https://api.example.com")
	rates := usage.SeedRates
	meter := usage.NewMeter(h.pool, rates, nil, nil)
	h.svc.meterFrozen = meter.MeterUntilFrozen
	if err := h.store.InsertHost(ctx, "h1"); err != nil {
		t.Fatal(err)
	}
	hostRep := HostReportBody{HostID: "h1", InstanceID: "i-host", InstanceType: "r8id.4xlarge", AZ: "ap-northeast-1a", IP: "127.0.0.1"}
	hostRep.Slots.Total, hostRep.Slots.Free = 5, 5
	hostRep.Images = append(hostRep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1, 2}})
	raw, _ := json.Marshal(hostRep)
	if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/h1/report", h.signer.HostToken("h1"), raw, nil); code != 200 {
		t.Fatalf("host report: %d %s", code, body)
	}
	tenant, _ := seedTenant(t, h.pool, "tenant-freeze", PlanPro, 2101)
	tenant.Employee = true // checks the rates: only boxes started by staff accounts record credits
	b, err := h.svc.Start(ctx, tenant, StartRequest{Size: 2})
	if err != nil || b.Status != StatusReady || b.PlacementKind != PlacementMicroVM {
		t.Fatalf("start: %+v %v", b, err)
	}
	// It has been running a while and is metered up to 100 seconds ago (metering only counts whole minutes, so there is always an unmetered stretch at freeze time).
	if _, err := h.pool.Exec(`UPDATE boxes SET ready_at = now() - interval '10 minutes', metered_until = now() - interval '100 seconds' WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	before, _ := h.store.Get(ctx, b.ID)
	if err := h.svc.Freeze(ctx, before); err != nil {
		t.Fatal(err)
	}
	frozen, _ := h.store.Get(ctx, b.ID)
	if frozen.Status != StatusFrozen || frozen.FrozenAt == nil {
		t.Fatalf("after freeze: %s %v", frozen.Status, frozen.FrozenAt)
	}
	frozenAt := *frozen.FrozenAt
	type event struct {
		qty, cost, credits float64
		at                 time.Time
	}
	events := func() []event {
		t.Helper()
		rows, err := h.pool.Query(`SELECT quantity, cost_usd, credits, at FROM usage_events WHERE box_id = $1 AND kind = $2 ORDER BY at`, b.ID, usage.KindBoxRuntimeMicroVM)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []event
		for rows.Next() {
			var e event
			if err := rows.Scan(&e.qty, &e.cost, &e.credits, &e.at); err != nil {
				t.Fatal(err)
			}
			out = append(out, e)
		}
		return out
	}
	want, _ := usage.RuntimeMinutes(*before.MeteredUntil, frozenAt)
	got := events()
	if len(got) != 1 || math.Abs(got[0].qty-want) > 1e-6 || !got[0].at.Equal(frozenAt) {
		t.Fatalf("freezing must add one event for the %v minutes from the watermark to frozen_at (at is frozen_at): %+v", want, got)
	}
	cost, cr, _ := rates.Cost(ctx, usage.KindBoxRuntimeMicroVM, got[0].qty)
	if math.Abs(got[0].cost-2*cost) > 1e-8 || math.Abs(got[0].credits-2*cr) > 1e-4 {
		t.Fatalf("a 2-slot box costs double: cost=%v credits=%v, the rate table says %v %v", got[0].cost, got[0].credits, 2*cost, 2*cr)
	}
	if frozen.MeteredUntil == nil || !frozen.MeteredUntil.Equal(frozenAt) {
		t.Fatalf("the watermark must advance to frozen_at: %v %v", frozen.MeteredUntil, frozenAt)
	}
	if err := meter.MeterRuntime(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(events()); n != 1 {
		t.Fatalf("nothing is metered while frozen: %d events", n)
	}
	// Thaw: the watermark jumps to the moment of thawing and the frozen stretch is not metered.
	if _, err := h.svc.Exec(ctx, frozen, ExecRequest{Cmd: "true"}); err != nil {
		t.Fatal(err)
	}
	thawed, _ := h.store.Get(ctx, b.ID)
	if thawed.Status != StatusReady || thawed.MeteredUntil == nil || !thawed.MeteredUntil.After(frozenAt) {
		t.Fatalf("after a thaw the watermark must jump to the moment of thawing: %s %v", thawed.Status, thawed.MeteredUntil)
	}
}

// A frozen box that is stopped (sandbox_stop, credits run out) or interrupted: leaving the frozen state moves the
// watermark to that moment, as a thaw does, so the whole frozen stretch is never billed as runtime.
func TestStopOrInterruptFrozenBoxBillsNoFrozenTime(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	fh := &fakeHostd{h: h}
	hostd := httptest.NewServer(fh.handler())
	t.Cleanup(hostd.Close)
	u, _ := url.Parse(hostd.URL)
	hostdPort, _ := strconv.Atoi(u.Port())
	h.svc.microvm = NewMicroVM(h.store, placement.NewHostdClient(), h.signer, "img1", hostdPort, "https://api.example.com")
	meter := usage.NewMeter(h.pool, usage.SeedRates, nil, nil)
	h.svc.meterFrozen = meter.MeterUntilFrozen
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
	tenant, _ := seedTenant(t, h.pool, "tenant-frozen-end", PlanPro, 2102)
	// frozenFor starts a box, freezes it, then moves its freeze time and watermark back 30 minutes (frozen for half an hour).
	frozenFor := func() *Box {
		t.Helper()
		b, err := h.svc.Start(ctx, tenant, StartRequest{})
		if err != nil || b.Status != StatusReady {
			t.Fatalf("start: %+v %v", b, err)
		}
		if err := h.svc.Freeze(ctx, b); err != nil {
			t.Fatal(err)
		}
		if _, err := h.pool.Exec(`UPDATE boxes SET ready_at = now() - interval '40 minutes', frozen_at = now() - interval '30 minutes',
			metered_until = now() - interval '30 minutes' WHERE id = $1`, b.ID); err != nil {
			t.Fatal(err)
		}
		frozen, _ := h.store.Get(ctx, b.ID)
		if frozen.Status != StatusFrozen {
			t.Fatalf("freeze: %s", frozen.Status)
		}
		return frozen
	}
	// minutesAfter returns how many minutes this box was metered after its watermark (the moment it froze).
	minutesAfter := func(b *Box) float64 {
		t.Helper()
		var m float64
		if err := h.pool.QueryRow(`SELECT COALESCE(SUM(quantity), 0) FROM usage_events WHERE box_id = $1 AND kind = $2 AND at > $3`,
			b.ID, usage.KindBoxRuntimeMicroVM, *b.MeteredUntil).Scan(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	stopped := frozenFor()
	if err := h.svc.Stop(ctx, stopped, "no credits left"); err != nil {
		t.Fatal(err)
	}
	interrupted := frozenFor()
	if err := h.svc.MarkInterrupted(ctx, interrupted, "vm gone on host"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{stopped.ID, interrupted.ID} {
		if cur, _ := h.store.Get(ctx, id); !Final(cur.Status) {
			t.Fatalf("box %s should have ended: %s", id, cur.Status)
		}
	}
	if err := meter.MeterRuntime(ctx); err != nil {
		t.Fatal(err)
	}
	if m := minutesAfter(stopped); m > 5 {
		t.Fatalf("stopped while frozen, the 30 frozen minutes must not count as runtime: metered %v minutes", m)
	}
	if m := minutesAfter(interrupted); m > 5 {
		t.Fatalf("interrupted while frozen, the 30 frozen minutes must not count as runtime: metered %v minutes", m)
	}
}

// Regression test: stopping a box while its host is gone (hostd unreachable) leaves the box stuck in stopping, where it
// still counts against the tenant's quota and nothing else would ever reclaim it. The reaper must finish it.
func TestStoppingBoxWithDeadHostIsFinishedByReaper(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	fh := &fakeHostd{h: h}
	hostd := httptest.NewServer(fh.handler())
	u, _ := url.Parse(hostd.URL)
	hostdPort, _ := strconv.Atoi(u.Port())
	h.svc.microvm = NewMicroVM(h.store, placement.NewHostdClient(), h.signer, "img1", hostdPort, "https://api.example.com")

	if err := h.store.InsertHost(ctx, "h1"); err != nil {
		t.Fatal(err)
	}
	hostRep := HostReportBody{HostID: "h1", InstanceID: "i-host", InstanceType: "r8id.4xlarge", AZ: "ap-northeast-1a", IP: "127.0.0.1"}
	hostRep.Slots.Total, hostRep.Slots.Free = 5, 5
	hostRep.Images = append(hostRep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1, 2, 4}})
	raw, _ := json.Marshal(hostRep)
	if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/h1/report", h.signer.HostToken("h1"), raw, nil); code != 200 {
		t.Fatalf("host report: %d %s", code, body)
	}
	free, _ := seedTenant(t, h.pool, "tenant-stuck", PlanFree, 2001)
	b, err := h.svc.Start(ctx, free, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}

	hostd.Close() // the host is gone
	if err := h.svc.Stop(ctx, b, "done"); err == nil {
		t.Fatal("stopping a box whose host is unreachable should return an error")
	}
	stuck, _ := h.store.Get(ctx, b.ID)
	if stuck.Status != StatusStopping {
		t.Fatalf("a half-stopped box should be stopping, got %s", stuck.Status)
	}
	if n, _ := h.store.CountActiveByTenant(ctx, free.TenantID); n != 1 {
		t.Fatalf("the stuck box still counts against the quota: %d", n)
	}

	h.svc.now = func() time.Time { return time.Now().Add(stopDeadline + time.Minute) }
	NewReaper(h.svc).Once(ctx)
	done, _ := h.store.Get(ctx, b.ID)
	if done.Status != StatusTerminated {
		t.Fatalf("a box stuck in stopping for more than %s must be reclaimed, got %s", stopDeadline, done.Status)
	}
	if n, _ := h.store.CountActiveByTenant(ctx, free.TenantID); n != 0 {
		t.Fatalf("after reclaiming it must not count against the quota: %d", n)
	}
}

// Regression test: when a host does not report which box sizes it supports (as older hostd does), control must not
// place large boxes on it. The host would still start 2 vCPU + 8 GiB while the bill is multiplied by size, charging
// double for a single-size machine.
func TestHostWithoutReportedSizesOnlyTakesOneSlotBoxes(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	fh := &fakeHostd{h: h}
	hostd := httptest.NewServer(fh.handler())
	t.Cleanup(hostd.Close)
	u, _ := url.Parse(hostd.URL)
	hostdPort, _ := strconv.Atoi(u.Port())
	h.svc.microvm = NewMicroVM(h.store, placement.NewHostdClient(), h.signer, "img1", hostdPort, "https://api.example.com")

	if err := h.store.InsertHost(ctx, "h-old"); err != nil {
		t.Fatal(err)
	}
	old := HostReportBody{HostID: "h-old", InstanceID: "i-old", InstanceType: "r8id.metal-48xl", AZ: "ap-northeast-1a", IP: "10.0.0.9"}
	old.Slots.Total, old.Slots.Free = 100, 100
	old.Images = append(old.Images, HostImageReport{ImageID: h.svc.microvm.ImageID(), GoldenReady: true}) // no Sizes
	raw, _ := json.Marshal(old)
	if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/h-old/report", h.signer.HostToken("h-old"), raw, nil); code != 200 {
		t.Fatalf("host report: %d %s", code, body)
	}
	if !h.svc.microvm.HasCapacity(ctx, 1) {
		t.Fatal("a one-slot box should fit")
	}
	for _, size := range []Size{2, 4} {
		if h.svc.microvm.HasCapacity(ctx, size) {
			t.Fatalf("the host did not report supporting %v slots and must not count as having capacity", size)
		}
	}

	// Once the same host reports the sizes it supports, large boxes fit.
	old.Images[0].Sizes = []Size{1, 2}
	if raw, _ := json.Marshal(old.Images[0]); !strings.Contains(string(raw), `"goldenSizes"`) {
		t.Fatalf("the key sent must match hostd's ImageInfo.GoldenSizes: %s", raw)
	}
	raw, _ = json.Marshal(old)
	if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/h-old/report", h.signer.HostToken("h-old"), raw, nil); code != 200 {
		t.Fatalf("host report: %d %s", code, body)
	}
	for _, size := range []Size{1, 2} {
		if !h.svc.microvm.HasCapacity(ctx, size) {
			t.Fatalf("the host reported supporting %v slots and should fit them", size)
		}
	}
	if h.svc.microvm.HasCapacity(ctx, 4) {
		t.Fatal("the host did not report 4 slots and must not count as having capacity")
	}
}

// Automatic burst totals (burstSlotMs) follow the same rules as egress: resending the same value does not double count,
// a smaller value (counting from 0 again on a new host) is added from 0, and missing values or reports from another
// host are ignored; metering records the difference as box runtime (slot·minutes).
func TestMicroVMBurstFromHostReports(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	fh := &fakeHostd{h: h}
	hostd := httptest.NewServer(fh.handler())
	t.Cleanup(hostd.Close)
	u, _ := url.Parse(hostd.URL)
	hostdPort, _ := strconv.Atoi(u.Port())
	h.svc.microvm = NewMicroVM(h.store, placement.NewHostdClient(), h.signer, "img1", hostdPort, "https://api.example.com")
	for _, id := range []string{"h1", "h2"} {
		if err := h.store.InsertHost(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	report := func(hostID string, vms ...HostVMReport) {
		t.Helper()
		rep := HostReportBody{HostID: hostID, InstanceID: "i-" + hostID, InstanceType: "r8id.4xlarge", AZ: "ap-northeast-1a", IP: "127.0.0.1", VMs: vms}
		rep.Slots.Total, rep.Slots.Free = 5, 5
		rep.Images = append(rep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1}})
		raw, _ := json.Marshal(rep)
		if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/"+hostID+"/heartbeat", h.signer.HostToken(hostID), raw, nil); code != 200 {
			t.Fatalf("heartbeat from %s: %d %s", hostID, code, body)
		}
	}
	report("h1")
	free, _ := seedTenant(t, h.pool, "tenant-burst", PlanPro, 3002)
	b, err := h.svc.Start(ctx, free, StartRequest{})
	if err != nil || b.PlacementKind != PlacementMicroVM || !strings.HasPrefix(b.PlacementRef, "h1/") {
		t.Fatalf("microVM box: %+v %v", b, err)
	}
	expect := func(raw, total int64, why string) {
		t.Helper()
		var r, tot int64
		if err := h.pool.QueryRow(`SELECT burst_counter_raw, burst_slot_ms_total FROM boxes WHERE id = $1`, b.ID).Scan(&r, &tot); err != nil {
			t.Fatal(err)
		}
		if r != raw || tot != total {
			t.Fatalf("%s: raw/total should be %d/%d, got %d/%d", why, raw, total, r, tot)
		}
	}
	vm := func(slotMs *int64) HostVMReport {
		return HostVMReport{VMID: b.ID, State: "running", BurstSlotMs: slotMs}
	}
	n := func(v int64) *int64 { return &v }
	report("h1", vm(n(60000)))
	expect(60000, 60000, "the first report accumulates from 0")
	report("h1", vm(n(60000)))
	expect(60000, 60000, "the same value resent")
	report("h1", vm(n(90000)))
	expect(90000, 90000, "accumulates the difference")
	report("h1", vm(n(30000)))
	expect(30000, 120000, "counting from 0 again on a new host: adds the reported value, never subtracts")
	report("h1", vm(nil))
	expect(30000, 120000, "missing is not 0")
	report("h2", vm(n(999999)))
	expect(30000, 120000, "another host cannot report this box")

	meter := usage.NewMeter(h.pool, usage.SeedRates, nil, nil)
	for range 2 {
		if err := meter.MeterBurst(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var qty float64
	var count int
	if err := h.pool.QueryRow(`SELECT COALESCE(SUM(quantity), 0), COUNT(*) FROM usage_events WHERE box_id = $1 AND kind = 'box_runtime_microvm' AND quantity = 2`, b.ID).Scan(&qty, &count); err != nil {
		t.Fatal(err)
	}
	if count != 1 || qty != 2 {
		t.Fatalf("120000 slot·ms is recorded once as 2 slot·minutes of box runtime: %v events %v", count, qty)
	}
}

// networkOut is a fake CloudWatch: it records which machines it was asked about.
type networkOut struct {
	bytes map[string]int64
	asked []string
}

func (f *networkOut) NetworkOutBytes(_ context.Context, instanceID string, _, _ time.Time) (int64, error) {
	f.asked = append(f.asked, instanceID)
	return f.bytes[instanceID], nil
}

// A microVM box's egress comes from the counters in host heartbeats: resending the same value does not double count, a
// counter reset (smaller reported value) accumulates from 0 again, missing values or reports from another host are
// ignored, and a box not yet ready records only the raw value; the last amount reported before reclaiming is still
// counted. The sum of box_egress is exactly the bytes actually sent.
// EC2 boxes are unaffected: a host reporting their id changes nothing, and metering still asks CloudWatch.
func TestMicroVMEgressFromHostReports(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	fh := &fakeHostd{h: h}
	hostd := httptest.NewServer(fh.handler())
	t.Cleanup(hostd.Close)
	u, _ := url.Parse(hostd.URL)
	hostdPort, _ := strconv.Atoi(u.Port())
	h.svc.microvm = NewMicroVM(h.store, placement.NewHostdClient(), h.signer, "img1", hostdPort, "https://api.example.com")
	for _, id := range []string{"h1", "h2"} {
		if err := h.store.InsertHost(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	report := func(hostID string, vms ...HostVMReport) {
		t.Helper()
		rep := HostReportBody{HostID: hostID, InstanceID: "i-" + hostID, InstanceType: "r8id.4xlarge", AZ: "ap-northeast-1a", IP: "127.0.0.1", VMs: vms}
		rep.Slots.Total, rep.Slots.Free = 5, 5
		rep.Images = append(rep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1}})
		raw, _ := json.Marshal(rep)
		if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/"+hostID+"/heartbeat", h.signer.HostToken(hostID), raw, nil); code != 200 {
			t.Fatalf("heartbeat from %s: %d %s", hostID, code, body)
		}
	}
	report("h1")
	free, _ := seedTenant(t, h.pool, "tenant-egress", PlanPro, 3001)
	b, err := h.svc.Start(ctx, free, StartRequest{})
	if err != nil || b.PlacementKind != PlacementMicroVM || !strings.HasPrefix(b.PlacementRef, "h1/") {
		t.Fatalf("microVM box: %+v %v", b, err)
	}
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := h.pool.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// A microVM box still being claimed on the same host, and an EC2 box of the same tenant.
	mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, placement_kind, placement_ref, instance_id, scene_host, box_token, claimed_at)
		VALUES ('claimedbox01', $1, 'claimed', 'snapshot', 'spot', 'microvm', 'h1/1', 'claimedbox01', 'claimedbox01.box.test', 'tok-claimed', now())`, free.TenantID)
	mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, instance_id, scene_host, box_token, claimed_at, ready_at)
		VALUES ('ec2box000001', $1, 'ready', 'spare', 'spot', 'i-ec2', 'ec2box000001.box.test', 'tok-ec2', now(), now())`, free.TenantID)

	counter := func(id string) (raw, total int64) {
		t.Helper()
		if err := h.pool.QueryRow(`SELECT egress_counter_raw, egress_bytes_total FROM boxes WHERE id = $1`, id).Scan(&raw, &total); err != nil {
			t.Fatal(err)
		}
		return
	}
	expect := func(id string, raw, total int64, why string) {
		t.Helper()
		if r, tot := counter(id); r != raw || tot != total {
			t.Fatalf("%s: raw/total of %s should be %d/%d, got %d/%d", why, id, raw, total, r, tot)
		}
	}
	cw := &networkOut{bytes: map[string]int64{"i-ec2": 7000}}
	meter := usage.NewMeter(h.pool, usage.SeedRates, cw, nil)
	meterNow := func() {
		t.Helper()
		if err := meter.MeterEgress(ctx); err != nil {
			t.Fatal(err)
		}
	}
	egressEvents := func(id string) []float64 {
		t.Helper()
		rows, err := h.pool.Query(`SELECT quantity FROM usage_events WHERE box_id = $1 AND kind = 'box_egress' ORDER BY at`, id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := []float64{}
		for rows.Next() {
			var q float64
			if err := rows.Scan(&q); err != nil {
				t.Fatal(err)
			}
			out = append(out, q)
		}
		return out
	}
	n := func(v int64) *int64 { return &v }
	vm := func(id string, bytes *int64) HostVMReport {
		return HostVMReport{VMID: id, State: "running", EgressBytes: bytes}
	}

	report("h1", vm(b.ID, n(1000)))
	expect(b.ID, 1000, 1000, "the first report accumulates from 0")
	meterNow()
	report("h1", vm(b.ID, n(1000)))
	expect(b.ID, 1000, 1000, "the same value resent")
	meterNow()
	report("h1", vm(b.ID, n(1500)))
	expect(b.ID, 1500, 1500, "accumulates the difference")
	meterNow()
	report("h1", vm(b.ID, n(200)))
	expect(b.ID, 200, 1700, "counter reset: accumulates from 0 again, never subtracts")
	meterNow()
	report("h1", vm(b.ID, n(300)))
	expect(b.ID, 300, 1800, "keeps accumulating after the reset")
	report("h1", vm(b.ID, nil))
	expect(b.ID, 300, 1800, "missing egressBytes (older hostd or unreadable counter) is not 0")
	report("h1", vm(b.ID, n(-5)))
	expect(b.ID, 300, 1800, "negative values are rejected")
	report("h2", vm(b.ID, n(999999)))
	expect(b.ID, 300, 1800, "another host cannot report this box")

	report("h1", vm("claimedbox01", n(400)))
	expect("claimedbox01", 400, 0, "not ready yet: only the raw value is recorded")
	mustExec(`UPDATE boxes SET status = 'ready', ready_at = now() WHERE id = 'claimedbox01'`)
	report("h1", vm("claimedbox01", n(450)))
	expect("claimedbox01", 450, 50, "accumulates only after ready")

	report("h1", vm("ec2box000001", n(5555)))
	expect("ec2box000001", 0, 0, "EC2 boxes ignore host reports")

	// The last report before reclaiming adds 100 and reports after reclaiming are ignored; metering still adds that final 100.
	report("h1", vm(b.ID, n(400)))
	expect(b.ID, 400, 1900, "the last report before reclaiming")
	if err := h.svc.Stop(ctx, b, "done"); err != nil {
		t.Fatal(err)
	}
	report("h1", vm(b.ID, n(900)))
	expect(b.ID, 400, 1900, "reports after reclaiming are ignored")
	meterNow()
	meterNow()

	got := egressEvents(b.ID)
	sum := 0.0
	for _, q := range got {
		sum += q
	}
	// 1500 sent before the reset and 400 after: 1900 in total, not a byte missing or counted twice.
	if fmt.Sprint(got) != "[1000 500 200 200]" || sum != 1900 {
		t.Fatalf("box_egress of the microVM box: %v (sum %v)", got, sum)
	}
	if got := egressEvents("claimedbox01"); fmt.Sprint(got) != "[50]" {
		t.Fatalf("traffic while claimed is not metered: %v", got)
	}
	if got := egressEvents("ec2box000001"); fmt.Sprint(got) != "[7000]" {
		t.Fatalf("EC2 boxes still use CloudWatch: %v", got)
	}
	for _, id := range cw.asked {
		if id != "i-ec2" {
			t.Fatalf("only EC2 boxes ask CloudWatch: %v", cw.asked)
		}
	}
}

// Regression test: a device not released when its box ends keeps its emulator holding a slot on the device host, and
// MeterDevices keeps billing the tenant for it. sandbox_stop (Stop) and reclaimed machines (MarkInterrupted) must both
// release devices; the reaper releases devices of ended boxes.
func TestReaperReleasesDevicesOfEndedBoxes(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	free, _ := seedTenant(t, h.pool, "tenant-devleak", PlanFree, 2001)
	h.spare()
	b, err := h.svc.Start(ctx, free, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertDeviceHost(ctx, "dh-test", DeviceHostReportInput{Kind: DeviceHostMetal, Address: "10.0.0.9", SSHUser: "psbxdev", Platforms: []string{"android"}, SlotsTotal: 4}); err != nil {
		t.Fatal(err)
	}
	d := &Device{ID: "devleak0001", TenantID: free.TenantID, BoxID: b.ID, Platform: "android"}
	if err := h.store.ClaimDeviceSlot(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := h.store.MarkDeviceReady(ctx, d.ID, "emulator-6000", "15", "pixel_9", "", 6001); err != nil {
		t.Fatal(err)
	}

	if err := h.svc.Stop(ctx, b, "done"); err != nil {
		t.Fatal(err)
	}
	NewReaper(h.svc).Once(ctx)

	got, err := h.store.GetDevice(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != DeviceReleased || got.ReleasedAt == nil {
		t.Fatalf("the box stopped, its device should be released: status=%s releasedAt=%v", got.Status, got.ReleasedAt)
	}
	host, err := h.store.GetDeviceHost(ctx, "dh-test")
	if err != nil {
		t.Fatal(err)
	}
	if host.SlotsUsed != 0 {
		t.Fatalf("the slot must be returned: slots_used=%d", host.SlotsUsed)
	}
}

// With iOS switched off (SSM infra/ios_devices_enabled is not true), attach must return a clear error at once, without creating a lease, taking a slot, or making anyone wait for a timeout.
func TestAttachIOSWhenDisabled(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	free, _ := seedTenant(t, h.pool, "tenant-iosoff", PlanFree, 2001)
	h.spare()
	b, err := h.svc.Start(ctx, free, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.svc.AttachDevice(ctx, b, "ios", "", "")
	var ue *UserError
	if !errors.As(err, &ue) || ue.Status != 400 || !strings.Contains(ue.Error(), "not available yet") {
		t.Fatalf("with iOS off it must return 400 not available yet, got %v", err)
	}
	if list, _ := h.store.ListDevicesForBox(ctx, b.ID); len(list) != 0 {
		t.Fatalf("with iOS off no lease may be created: %d rows", len(list))
	}
}

// A box with a device attached (or being attached) never freezes however long it is idle. Otherwise a box can freeze
// during the 30 seconds attach waits for the emulator to boot, and control's following /device/attach to the frozen
// box times out. Once the device is released, the box freezes as usual.
func TestReaperDoesNotFreezeBoxWithDevice(t *testing.T) {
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
	hostRep.Images = append(hostRep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1, 2, 4}})
	raw, _ := json.Marshal(hostRep)
	if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/h1/report", h.signer.HostToken("h1"), raw, nil); code != 200 {
		t.Fatalf("host report: %d %s", code, body)
	}
	free, _ := seedTenant(t, h.pool, "tenant-freeze-device", PlanFree, 2001)
	b, err := h.svc.Start(ctx, free, StartRequest{})
	if err != nil || b.PlacementKind != PlacementMicroVM {
		t.Fatalf("microVM box: %v %+v", err, b)
	}
	h.svc.freezeAfter = time.Minute
	h.boxd.mu.Lock()
	h.boxd.idleSec = 3600
	h.boxd.mu.Unlock()
	if _, err := h.pool.Exec(`UPDATE boxes SET last_used_at = now() - interval '2 hours' WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	status := func() string {
		got, err := h.store.Get(ctx, b.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.Status
	}

	if err := h.store.UpsertDeviceHost(ctx, "dh-test", DeviceHostReportInput{Kind: DeviceHostMetal, Address: "10.0.0.9", SSHUser: "psbxdev", Platforms: []string{"android"}, SlotsTotal: 4}); err != nil {
		t.Fatal(err)
	}
	d := &Device{ID: "devfreeze0001", TenantID: free.TenantID, BoxID: b.ID, Platform: "android"}
	if err := h.store.ClaimDeviceSlot(ctx, d); err != nil {
		t.Fatal(err)
	}
	NewReaper(h.svc).Once(ctx)
	if st := status(); st != StatusReady {
		t.Fatalf("a box attaching a device must not freeze: %s", st)
	}
	if err := h.store.MarkDeviceReady(ctx, d.ID, "emulator-6000", "15", "pixel_9", "", 6001); err != nil {
		t.Fatal(err)
	}
	NewReaper(h.svc).Once(ctx)
	if st := status(); st != StatusReady {
		t.Fatalf("a box with a device attached must not freeze: %s", st)
	}
	if err := h.store.ReleaseDevice(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	NewReaper(h.svc).Once(ctx)
	if st := status(); st != StatusFrozen {
		t.Fatalf("an idle box freezes as usual once its device is released: %s", st)
	}
}

// A person presses "Wake": thaw and record one use. boxd's idle time keeps counting while only a person is looking, so
// if the reaper ignored control's last-use time it would freeze the box again on the next round.
func TestWakeThawsAndReaperWaitsAgainstPostgres(t *testing.T) {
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
	hostRep.Images = append(hostRep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1, 2, 4}})
	raw, _ := json.Marshal(hostRep)
	if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/h1/report", h.signer.HostToken("h1"), raw, nil); code != 200 {
		t.Fatalf("host report: %d %s", code, body)
	}
	free, key := seedTenant(t, h.pool, "tenant-wake", PlanFree, 2002)
	b, err := h.svc.Start(ctx, free, StartRequest{})
	if err != nil || b.PlacementKind != PlacementMicroVM {
		t.Fatalf("microVM box: %v %+v", err, b)
	}
	h.svc.freezeAfter = time.Minute
	h.boxd.mu.Lock()
	h.boxd.idleSec = 3600
	h.boxd.mu.Unlock()
	status := func() string {
		got, err := h.store.Get(ctx, b.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.Status
	}
	// Idle long enough: the AI has not used it for two hours and the person who pressed Wake in the app left long ago (it does not freeze while a person has it open; see person_wake_test.go).
	backdate := func() {
		if _, err := h.pool.Exec(`UPDATE boxes SET last_used_at = now() - interval '2 hours', person_seen_at = now() - interval '2 hours' WHERE id = $1`, b.ID); err != nil {
			t.Fatal(err)
		}
	}

	NewReaper(h.svc).Once(ctx)
	if st := status(); st != StatusReady {
		t.Fatalf("a box just used does not freeze: %s", st)
	}
	backdate()
	NewReaper(h.svc).Once(ctx)
	if st := status(); st != StatusFrozen {
		t.Fatalf("idle long enough, it must freeze: %s", st)
	}

	code, body := h.call(h.rest, "POST", "/v1/boxes/"+b.ID+"/wake", key, nil, nil)
	if code != 200 || !strings.Contains(body, `"status":"ready"`) {
		t.Fatalf("wake: %d %s", code, body)
	}
	if tk, err := h.store.GetOpenTakeoverByBox(ctx, b.ID); err == nil {
		t.Fatalf("wake must not open a takeover: %+v", tk)
	}
	NewReaper(h.svc).Once(ctx)
	if st := status(); st != StatusReady {
		t.Fatalf("a box just woken must not freeze again right away: %s", st)
	}
	backdate()
	NewReaper(h.svc).Once(ctx)
	if st := status(); st != StatusFrozen {
		t.Fatalf("idle long enough again after waking, it freezes as usual: %s", st)
	}
}

// The host heartbeat stopped (it goes through the public ALB, so an ALB problem or a stuck hostd causes this) but hostd
// or its boxes still answer directly inside the VPC: the host and its boxes are kept. Only when neither hostd nor the
// boxes answer is the host marked gone and its boxes interrupted.
func TestSilentHostIsKeptWhileItsHostdAnswers(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	fh := &fakeHostd{h: h}
	hostd := httptest.NewServer(fh.handler())
	u, _ := url.Parse(hostd.URL)
	hostdPort, _ := strconv.Atoi(u.Port())
	h.svc.microvm = NewMicroVM(h.store, placement.NewHostdClient(), h.signer, "img1", hostdPort, "https://api.example.com")
	if err := h.store.InsertHost(ctx, "h1"); err != nil {
		t.Fatal(err)
	}
	hostRep := HostReportBody{HostID: "h1", InstanceID: "i-host", InstanceType: "r8id.4xlarge", AZ: "ap-northeast-1a", IP: "127.0.0.1"}
	hostRep.Slots.Total, hostRep.Slots.Free = 5, 5
	hostRep.Images = append(hostRep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1, 2, 4}})
	raw, _ := json.Marshal(hostRep)
	if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/h1/report", h.signer.HostToken("h1"), raw, nil); code != 200 {
		t.Fatalf("host report: %d %s", code, body)
	}
	free, _ := seedTenant(t, h.pool, "tenant-silent-host", PlanFree, 2001)
	b, err := h.svc.Start(ctx, free, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}

	// No heartbeat for 10 minutes but hostd still answers: not marked gone, the box is untouched.
	h.svc.now = func() time.Time { return time.Now().Add(10 * time.Minute) }
	NewReaper(h.svc).checkHosts(ctx)
	host, err := h.store.GetHost(ctx, "h1")
	if err != nil || host.State == HostGone {
		t.Fatalf("a host whose hostd answers must not be marked gone: %v %+v", err, host)
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusReady {
		t.Fatalf("its box must stay ready, got %s", cur.Status)
	}

	// hostd is stuck and unreachable but its box still answers: the machine is still there, not marked gone, the box is untouched.
	hostd.Close()
	NewReaper(h.svc).checkHosts(ctx)
	host, _ = h.store.GetHost(ctx, "h1")
	if host.State == HostGone {
		t.Fatalf("a host whose boxes still answer must not be marked gone")
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusReady {
		t.Fatalf("a box that still answers must stay ready, got %s", cur.Status)
	}

	// Neither hostd nor the box answers: the host is really gone; it is marked gone and the box interrupted.
	h.boxdSrv.Close()
	NewReaper(h.svc).checkHosts(ctx)
	host, _ = h.store.GetHost(ctx, "h1")
	if host.State != HostGone {
		t.Fatalf("a silent host whose hostd and boxes do not answer is gone, got %s", host.State)
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusInterrupted || cur.StatusReason != "host gone" {
		t.Fatalf("its box must be interrupted, got %s (%s)", cur.Status, cur.StatusReason)
	}
}
