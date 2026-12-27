package boxes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/placement"
)

// useMicroVM makes this harness start microVM boxes: one fake host that has checked in with its base images ready (5 slots; the size-1, 2 and 4 base images are ready).
func useMicroVM(t *testing.T, h *harness) *fakeHostd {
	t.Helper()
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
	rep := HostReportBody{HostID: "h1", InstanceID: "i-host", InstanceType: "r8id.4xlarge", AZ: "ap-northeast-1a", IP: "127.0.0.1"}
	rep.Slots.Total, rep.Slots.Free = 5, 5
	rep.Images = append(rep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1, 2, 4}})
	raw, _ := json.Marshal(rep)
	if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/h1/report", h.signer.HostToken("h1"), raw, nil); code != 200 {
		t.Fatalf("host report: %d %s", code, body)
	}
	return fh
}

func (h *harness) boxState(id string) (status, reason string) {
	h.t.Helper()
	b, err := h.store.Get(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return b.Status, b.StatusReason
}

func (h *harness) sql(q string, args ...any) {
	h.t.Helper()
	if _, err := h.pool.Exec(q, args...); err != nil {
		h.t.Fatalf("%s: %v", q, err)
	}
}

// boxd does not run in a frozen box, so the idleTimeoutMin counted inside the box is never reached: the reaper loop computes it from the last use.
// Boxes without idleTimeoutMin are kept 24 hours, counted from the later of the last use and the freeze (a box frozen because credits ran out keeps its full promised grace period).
// Without this, frozen boxes would stay indefinitely and keep occupying host slots.
func TestFrozenBoxesAreReclaimedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	useMicroVM(t, h)
	tenant, _ := seedTenant(t, h.pool, "tenant-frozen-reclaim", PlanFree, 2101)
	start := func(idleMin int) *Box {
		b, err := h.svc.Start(ctx, tenant, StartRequest{IdleTimeoutMin: idleMin})
		if err != nil || b.PlacementKind != PlacementMicroVM {
			t.Fatalf("microVM box: %v %+v", err, b)
		}
		return b
	}
	withLimit, keepDefault, suspended := start(240), start(0), start(0)
	h.svc.freezeAfter, h.svc.frozenRetention = time.Minute, 24*time.Hour
	h.boxd.mu.Lock()
	h.boxd.idleSec = 3600
	h.boxd.mu.Unlock()
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '2 hours' WHERE tenant_id = $1`, tenant.TenantID)
	NewReaper(h.svc).Once(ctx)
	for _, b := range []*Box{withLimit, keepDefault, suspended} {
		if st, _ := h.boxState(b.ID); st != StatusFrozen {
			t.Fatalf("%s: idle boxes freeze first: %s", b.ID, st)
		}
	}

	// idleTimeoutMin 240: last used 5 hours ago → reclaimed; the other two without it remain
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '5 hours' WHERE id = $1`, withLimit.ID)
	NewReaper(h.svc).Once(ctx)
	if st, reason := h.boxState(withLimit.ID); st != StatusTerminated || !strings.Contains(reason, "over idleTimeoutMin 240") {
		t.Fatalf("frozen box over its idleTimeoutMin: %s %q", st, reason)
	}
	if st, _ := h.boxState(keepDefault.ID); st != StatusFrozen {
		t.Fatalf("a frozen box without idleTimeoutMin is kept for 24 hours: %s", st)
	}

	// Without it: last used 25 hours ago, frozen 25 hours ago → reclaimed. The credits-ran-out kind: unused for a long time but frozen only an hour ago → kept until 24 hours after the freeze
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '25 hours', frozen_at = now() - interval '25 hours' WHERE id = $1`, keepDefault.ID)
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '30 hours', frozen_at = now() - interval '1 hour' WHERE id = $1`, suspended.ID)
	NewReaper(h.svc).Once(ctx)
	if st, reason := h.boxState(keepDefault.ID); st != StatusTerminated || !strings.Contains(reason, "frozen boxes are kept 24 hours after their last use") {
		t.Fatalf("frozen box past the retention: %s %q", st, reason)
	}
	if st, _ := h.boxState(suspended.ID); st != StatusFrozen {
		t.Fatalf("a box frozen an hour ago is kept until 24 hours after freezing: %s", st)
	}

	// frozenRetention 0: boxes without idleTimeoutMin are kept indefinitely
	h.svc.frozenRetention = 0
	h.sql(`UPDATE boxes SET frozen_at = now() - interval '48 hours' WHERE id = $1`, suspended.ID)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(suspended.ID); st != StatusFrozen {
		t.Fatalf("retention off keeps frozen boxes: %s", st)
	}
}

// A box on EC2 cannot be frozen: without idleTimeoutMin it stops after an hour idle; nothing else changes.
// Otherwise an EC2 box (e.g. a cold start when no host had room) would keep billing for as long as it sits idle.
func TestIdleDedicatedBoxIsStoppedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-dedicated-idle", PlanFree, 2102)
	// Pool spares are the ones on EC2; there is only one fake boxd, so start one box at a time
	ec2Box := func(idleMin int) *Box {
		spare := h.spare()
		b, err := h.svc.Start(ctx, tenant, StartRequest{IdleTimeoutMin: idleMin})
		if err != nil || b.ID != spare.ID || b.Status != StatusReady || b.PlacementKind != PlacementEC2 {
			t.Fatalf("EC2 box: %v %+v", err, b)
		}
		return b
	}
	setIdle := func(sec int) {
		h.boxd.mu.Lock()
		h.boxd.idleSec = sec
		h.boxd.mu.Unlock()
	}
	h.svc.dedicatedIdleStop = time.Hour

	// With idleTimeoutMin set it is used instead of the hour: two hours unused is short of 180 minutes, so no stop; four hours stops it
	limited := ec2Box(180)
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '2 hours' WHERE id = $1`, limited.ID)
	setIdle(7200)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(limited.ID); st != StatusReady {
		t.Fatalf("idleTimeoutMin 180 replaces the one-hour rule: %s", st)
	}
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '4 hours' WHERE id = $1`, limited.ID)
	setIdle(4 * 3600)
	NewReaper(h.svc).Once(ctx)
	if st, reason := h.boxState(limited.ID); st != StatusTerminated || !strings.Contains(reason, "over idleTimeoutMin 180") {
		t.Fatalf("a dedicated box over its idleTimeoutMin: %s %q", st, reason)
	}

	idle := ec2Box(0)
	// Just used: no stop
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(idle.ID); st != StatusReady {
		t.Fatalf("recently used: %s", st)
	}
	// No control calls for two hours, but boxd just received a request (someone is using its URL): no stop
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '2 hours' WHERE id = $1`, idle.ID)
	setIdle(30)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(idle.ID); st != StatusReady {
		t.Fatalf("boxd still busy: %s", st)
	}
	// Idle on both sides for two hours: stop, with a clear reason
	setIdle(7200)
	NewReaper(h.svc).Once(ctx)
	if st, reason := h.boxState(idle.ID); st != StatusTerminated || !strings.Contains(reason, "on a dedicated machine, which cannot be frozen") {
		t.Fatalf("idle dedicated box: %s %q", st, reason)
	}
}

// A box with a device attached is not frozen (freezing would cut the tunnel), but the device bills per minute: with no calls and no taps on the screen for over 30 minutes the device is returned, and the box freezes as usual on the next round.
// Otherwise an idle box with an attached device would keep accruing device credits indefinitely.
func TestIdleDeviceIsReleasedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	useMicroVM(t, h)
	tenant, _ := seedTenant(t, h.pool, "tenant-device-idle", PlanFree, 2103)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.PlacementKind != PlacementMicroVM {
		t.Fatalf("microVM box: %v %+v", err, b)
	}
	h.svc.freezeAfter, h.svc.deviceIdleRelease = time.Minute, 30*time.Minute
	if err := h.store.UpsertDeviceHost(ctx, "dh-idle", DeviceHostReportInput{Kind: DeviceHostMetal, Address: "10.0.0.9", SSHUser: "psbxdev", Platforms: []string{"android"}, SlotsTotal: 4}); err != nil {
		t.Fatal(err)
	}
	d := &Device{ID: "devidle000001", TenantID: tenant.TenantID, BoxID: b.ID, Platform: "android"}
	if err := h.store.ClaimDeviceSlot(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := h.store.MarkDeviceReady(ctx, d.ID, "emulator-6000", "15", "pixel_9", "", 6001); err != nil {
		t.Fatal(err)
	}
	live := func() int {
		list, err := h.store.ListDevicesForBox(ctx, b.ID)
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '2 hours' WHERE id = $1`, b.ID)
	h.sql(`UPDATE devices SET ready_at = now() - interval '2 hours' WHERE id = $1`, d.ID)

	// The person is still tapping the phone screen (boxd's idleSec is small): no return, no freeze
	h.boxd.mu.Lock()
	h.boxd.idleSec = 120
	h.boxd.mu.Unlock()
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusReady || live() != 1 {
		t.Fatalf("someone is using the phone: %s devices=%d", st, live())
	}
	// Idle on both sides for two hours: return the device; the box freezes as usual on the next round
	h.boxd.mu.Lock()
	h.boxd.idleSec = 7200
	h.boxd.mu.Unlock()
	NewReaper(h.svc).Once(ctx)
	if live() != 0 {
		t.Fatalf("idle device should be released")
	}
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("after the device is released the idle box freezes: %s", st)
	}
}

// Waiting for review does not hold the phone and box awake (a box kept alive while waiting for review keeps costing money): after the handover the usual idle rules apply, an idle phone is returned
// and the box frozen; when the person later opens the review link, a frozen box is woken.
func TestPhoneWaitingForReviewIsNotHeldAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	useMicroVM(t, h)
	tenant, _ := seedTenant(t, h.pool, "tenant-device-review", PlanFree, 2105)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.PlacementKind != PlacementMicroVM {
		t.Fatalf("microVM box: %v %+v", err, b)
	}
	h.svc.freezeAfter, h.svc.deviceIdleRelease = time.Minute, 30*time.Minute
	if err := h.store.UpsertDeviceHost(ctx, "dh-review", DeviceHostReportInput{Kind: DeviceHostMetal, Address: "10.0.0.9", SSHUser: "psbxdev", Platforms: []string{"android"}, SlotsTotal: 4}); err != nil {
		t.Fatal(err)
	}
	d := &Device{ID: "devreview0001", TenantID: tenant.TenantID, BoxID: b.ID, Platform: "android"}
	if err := h.store.ClaimDeviceSlot(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := h.store.MarkDeviceReady(ctx, d.ID, "emulator-6000", "15", "pixel_9", "", 6001); err != nil {
		t.Fatal(err)
	}
	if r, err := h.svc.RequestReview(ctx, b, "番茄鐘可以倒數了，按開始試試", reviewBox); err != nil || !r.Screen {
		t.Fatalf("handover: %+v %v", r, err)
	}
	live := func() int {
		list, err := h.store.ListDevicesForBox(ctx, b.ID)
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '1 hour' WHERE id = $1`, b.ID)
	h.sql(`UPDATE devices SET ready_at = now() - interval '2 hours' WHERE id = $1`, d.ID)
	h.sql(`UPDATE reviews SET created_at = now() - interval '1 hour' WHERE box_id = $1`, b.ID)
	h.boxd.mu.Lock()
	h.boxd.idleSec = 3600
	h.boxd.mu.Unlock()

	NewReaper(h.svc).Once(ctx)
	if live() != 0 {
		t.Fatal("an idle phone waiting for review is returned once idle long enough")
	}
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("an idle box waiting for review freezes as usual: %s", st)
	}
	if rv, err := h.store.GetWaitingReviewByBox(ctx, b.ID); err != nil || rv.Status != ReviewWaiting {
		t.Fatalf("freezing does not cancel the pending review (opening it later wakes the box): %+v %v", rv, err)
	}
}

// A box on EC2 waiting for review is also stopped by the idle rules (it bills the whole time just the same).
func TestDedicatedBoxWaitingForReviewIsStoppedWhenIdle(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-dedicated-review", PlanFree, 2106)
	spare := h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.ID != spare.ID || b.PlacementKind != PlacementEC2 {
		t.Fatalf("dedicated box: %v %+v", err, b)
	}
	h.svc.dedicatedIdleStop = time.Hour
	h.boxd.mu.Lock()
	h.boxd.screenInUse = true
	h.boxd.mu.Unlock()
	if _, err := h.svc.RequestReview(ctx, b, "請測試畫面上的 App", reviewBox); err != nil {
		t.Fatal(err)
	}
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '2 hours' WHERE id = $1`, b.ID)
	h.sql(`UPDATE reviews SET created_at = now() - interval '1 hour' WHERE box_id = $1`, b.ID)
	h.boxd.mu.Lock()
	h.boxd.idleSec = 7200
	h.boxd.mu.Unlock()
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusTerminated {
		t.Fatalf("a box waiting for a review is stopped by the idle policy like any other: %s", st)
	}
}

// Background commands (dev server, long build) count as busy only within an hour of the last call, so a box running a server still freezes and stops;
// a foreground command (the call the agent is waiting on) always counts as busy.
func TestBackgroundCommandsCountAsBusyOnlyForAWhileAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	useMicroVM(t, h)
	tenant, _ := seedTenant(t, h.pool, "tenant-background-busy", PlanFree, 2104)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.PlacementKind != PlacementMicroVM {
		t.Fatalf("microVM box: %v %+v", err, b)
	}
	h.svc.freezeAfter, h.svc.backgroundBusy = 10*time.Minute, time.Hour
	set := func(running, foreground int, lastUse string) {
		h.boxd.mu.Lock()
		h.boxd.idleSec, h.boxd.procSummary = 3*3600, ProcSummary{Running: running, Total: running, Foreground: foreground}
		h.boxd.mu.Unlock()
		h.sql(`UPDATE boxes SET last_used_at = now() - $2::interval WHERE id = $1`, b.ID, lastUse)
	}

	// Background server running, last call 30 minutes ago: within the grace period, no freeze
	set(1, 0, "30 minutes")
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusReady {
		t.Fatalf("background command within the grace: %s", st)
	}
	// Foreground command running (the agent is waiting): no freeze even if the call was two hours ago
	set(0, 1, "2 hours")
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusReady {
		t.Fatalf("foreground command: %s", st)
	}
	// Background server running, no calls for two hours: past the grace period, freeze as usual (the program freezes with it and resumes on thaw)
	set(1, 0, "2 hours")
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("background command past the grace should not keep the box awake: %s", st)
	}
}

// A recording left running: like background commands, it counts as busy within backgroundBusy of the last call; after that the recording is stopped (not uploaded, the mp4 stays in the box) and the box freezes as usual.
func TestForgottenRecordingIsStoppedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	useMicroVM(t, h)
	tenant, _ := seedTenant(t, h.pool, "tenant-forgotten-recording", PlanFree, 2105)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.PlacementKind != PlacementMicroVM {
		t.Fatalf("microVM box: %v %+v", err, b)
	}
	h.svc.freezeAfter, h.svc.backgroundBusy = 10*time.Minute, time.Hour
	started := time.Now().Add(-3 * time.Hour)
	h.boxd.mu.Lock()
	h.boxd.idleSec, h.boxd.recordingAt = 3*3600, &started
	h.boxd.mu.Unlock()
	stops := func() []string {
		h.boxd.mu.Lock()
		defer h.boxd.mu.Unlock()
		return append([]string(nil), h.boxd.recordStops...)
	}

	// Last call 30 minutes ago: the recording is within the grace period, no stop, no freeze
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '30 minutes' WHERE id = $1`, b.ID)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusReady || len(stops()) != 0 {
		t.Fatalf("a recording within the grace keeps the box awake: %s, stops=%q", st, stops())
	}
	// No calls for two hours: treated as forgotten; stop the recording (no upload) and freeze as usual
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '2 hours' WHERE id = $1`, b.ID)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("a forgotten recording must not keep the box awake: %s", st)
	}
	if got := stops(); len(got) != 1 || got[0] != "" {
		t.Fatalf("the reaper stops the recording once and keeps the video in the box: %q", got)
	}
}

// A resident box (PUT /v1/boxes/:id/resident), e.g. a demo box for store reviewers: freezes when unused (no billing), but however long it stays frozen the idle rules never reclaim or archive it;
// opening or calling it wakes it; someone arriving through the share link cannot change it; once resident is turned off the idle rules reclaim it.
func TestResidentBoxFreezesButIsNeverReclaimedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	useMicroVM(t, h)
	tenant, key := seedTenant(t, h.pool, "tenant-resident-box", PlanFree, 2103)
	resident, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || resident.PlacementKind != PlacementMicroVM {
		t.Fatalf("microVM box: %v %+v", err, resident)
	}
	other, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	h.svc.freezeAfter, h.svc.frozenRetention = time.Minute, 24*time.Hour
	h.boxd.mu.Lock()
	h.boxd.idleSec = 3600
	h.boxd.mu.Unlock()
	setResident := func(body string) (int, string) {
		return h.call(h.rest, "PUT", "/v1/boxes/"+resident.ID+"/resident", key, []byte(body), nil)
	}
	if code, body := setResident(`{}`); code != 400 {
		t.Fatalf("resident takes true or false: %d %s", code, body)
	}
	if code, body := setResident(`{"resident":true}`); code != 200 || !strings.Contains(body, `"resident":true`) {
		t.Fatalf("turn resident on: %d %s", code, body)
	}
	if reviewAccessAllowed(http.MethodPut, "/v1/boxes/:id/resident") {
		t.Fatal("a person with the share link cannot make the box resident")
	}

	// Idle two hours: both freeze; the resident one has no stopsAt
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '2 hours' WHERE tenant_id = $1`, tenant.TenantID)
	NewReaper(h.svc).Once(ctx)
	for _, id := range []string{other.ID, resident.ID} {
		if st, _ := h.boxState(id); st != StatusFrozen {
			t.Fatalf("an idle box freezes, resident or not: %s %s", id, st)
		}
	}
	code, body := h.call(h.rest, "GET", "/v1/boxes/"+resident.ID, key, nil, nil)
	if code != 200 || !strings.Contains(body, `"resident":true`) || strings.Contains(body, `"stopsAt"`) {
		t.Fatalf("status says the box is resident and has no stopsAt: %d %s", code, body)
	}

	// Frozen 30 hours: the other box is reclaimed at 24 hours, the resident one stays frozen, neither reclaimed nor woken
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '30 hours', frozen_at = now() - interval '30 hours' WHERE tenant_id = $1`, tenant.TenantID)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(other.ID); st != StatusTerminated {
		t.Fatalf("a frozen box is reclaimed after 24 hours: %s", st)
	}
	if st, reason := h.boxState(resident.ID); st != StatusFrozen {
		t.Fatalf("a frozen resident box stays frozen, not reclaimed or woken: %s %q", st, reason)
	}

	// Opening it wakes it
	b, err := h.store.Get(ctx, resident.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Wake(ctx, b); err != nil {
		t.Fatal(err)
	}
	if st, _ := h.boxState(resident.ID); st != StatusReady {
		t.Fatalf("opening a frozen resident box wakes it: %s", st)
	}

	// Resident turned off: frozen long enough, reclaimed by the idle rules
	if code, body := setResident(`{"resident":false}`); code != 200 || strings.Contains(body, `"resident"`) {
		t.Fatalf("turn resident off: %d %s", code, body)
	}
	b, _ = h.store.Get(ctx, resident.ID)
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '30 hours', frozen_at = now() - interval '30 hours' WHERE id = $1`, resident.ID)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(resident.ID); st != StatusTerminated {
		t.Fatalf("a box that is no longer resident is reclaimed by the idle rules: %s", st)
	}
}

// A resident box's hand-over keeps waiting for the next person: after someone presses done checking, sends feedback, closes or clears it in the app, or the AI
// stops the box, it is still waiting and the box is still there; the pass and the feedback are still recorded. With resident off it behaves like any box.
func TestResidentBoxReviewKeepsWaitingAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	useMicroVM(t, h)
	tenant, key := seedTenant(t, h.pool, "tenant-resident-review", PlanFree, 2104)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	const reviewID = "rv-resident"
	h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what) VALUES ($1, $2, $3, 'waiting', 'try the dark theme')`, reviewID, b.ID, tenant.TenantID)
	path := "/v1/boxes/" + b.ID
	resident := func(on string) {
		t.Helper()
		if code, body := h.call(h.rest, http.MethodPut, path+"/resident", key, []byte(`{"resident":`+on+`}`), nil); code != http.StatusOK {
			t.Fatalf("resident %s: %d %s", on, code, body)
		}
	}
	wantReview := func(when, status string) {
		t.Helper()
		r, err := h.svc.GetReview(ctx, b, reviewID)
		if err != nil || r.Status != status || (r.ClosedAt == nil) != (status == ReviewWaiting) {
			t.Fatalf("%s: review should be %s: %v %+v", when, status, err, r)
		}
	}
	resident("true")

	if code, body := h.call(h.rest, http.MethodPost, path+"/review/done", key, []byte(`{}`), nil); code != http.StatusOK {
		t.Fatalf("done: %d %s", code, body)
	}
	wantReview("after Done", ReviewWaiting)

	for _, id := range []string{"resident-fb-1", "resident-fb-2"} {
		sendFeedback(t, h, path+"/reports", key, HumanReport{ID: id, ReviewID: reviewID, Text: "make the toggle bigger"}, nil)
		wantReview("after feedback "+id, ReviewWaiting)
	}
	got := strings.Join(reportIDs(listMessages(t, h, path+"/messages", key)), ",")
	if !strings.Contains(got, "resident-fb-1") || !strings.Contains(got, "resident-fb-2") {
		t.Fatalf("feedback on a resident box is still recorded: %s", got)
	}

	answerUnsavedCheck(h)
	if code, body := h.call(h.rest, http.MethodDelete, path, key, nil, nil); code != http.StatusOK || !strings.Contains(body, "Not stopped") || strings.Contains(body, "keptUntil") {
		t.Fatalf("closing a resident box leaves it alone: %d %s", code, body)
	}
	if st, reason := h.boxState(b.ID); st != StatusReady {
		t.Fatalf("a resident box is not stopped: %s %q", st, reason)
	}
	wantReview("after Close", ReviewWaiting)

	resident("false")
	if code, body := h.call(h.rest, http.MethodPost, path+"/review/done", key, []byte(`{}`), nil); code != http.StatusOK {
		t.Fatalf("done, no longer resident: %d %s", code, body)
	}
	wantReview("after Done, no longer resident", ReviewDone)
	if code, body := h.call(h.rest, http.MethodDelete, path, key, nil, nil); code != http.StatusOK || strings.Contains(body, "Not stopped") {
		t.Fatalf("a box that is no longer resident stops: %d %s", code, body)
	}
}
