package boxes

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/usage"
)

// device_wake_test.go — checks against a real Postgres that iPhone simulators boot only when used (skipped without TEST_POSTGRES_URI):
// with the box awake, an iPhone unused for 10 minutes is frozen; waking the box does not start it; when wanted, phones claim slots in order and come back; older boxd images keep following the box.

// parkHarness starts a microVM box whose boxd has FeatureIOSPark, with one iPhone attached (the device host supports freezing and has slots slots).
func parkHarness(t *testing.T, name string, ghID int64, slots int) (*harness, *Box, *fakeDeviced, *Device) {
	t.Helper()
	h := newHarness(t)
	ctx := context.Background()
	useMicroVM(t, h)
	h.svc.iosDevicesEnabled = true
	tenant, _ := seedTenant(t, h.pool, name, PlanPro, ghID)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.PlacementKind != PlacementMicroVM {
		t.Fatalf("microVM box: %v %+v", err, b)
	}
	h.svc.freezeAfter, h.svc.deviceIdleRelease = time.Minute, 30*time.Minute
	meter := usage.NewMeter(h.pool, usage.SeedRates, nil, nil)
	h.svc.meterFrozen, h.svc.meterFrozenDevice = meter.MeterUntilFrozen, meter.MeterDeviceUntilFrozen
	if err := h.store.InsertDeviceHost(ctx, "dh-park", DeviceHostMetal); err != nil {
		t.Fatal(err)
	}
	dd := &fakeDeviced{t: t, h: h, hostID: "dh-park", features: []string{DeviceHostFeatureFreeze}, slots: slots}
	dd.report()
	b = h.parkingBoxd(b)
	d, _, err := dd.attach(ctx, b, PlatformIOS, "psbx"+b.ID[:8])
	if err != nil {
		t.Fatal(err)
	}
	return h, b, dd, d
}

// parkingBoxd makes this box's boxd report FeatureIOSPark (newer image) and returns the reloaded box.
func (h *harness) parkingBoxd(b *Box) *Box {
	h.t.Helper()
	h.sql(`UPDATE boxes SET boxd_features = array_append(boxd_features, $2) WHERE id = $1`, b.ID, FeatureIOSPark)
	cur, err := h.store.Get(context.Background(), b.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	return cur
}

// iosReady is deviced reporting this iPhone ready (newly booted or thawed).
func iosReady(d *Device, sshUser string) map[string]any {
	return map[string]any{"deviceId": d.ID, "status": "ready", "serial": "SERIAL-" + d.ID, "osVersion": "26.5", "model": "iPhone 17 Pro", "port": 0, "sshUser": sshUser}
}

// parkIPhone leaves this iPhone unused for 11 minutes, lets one reap step freeze it, and has deviced report frozen.
func parkIPhone(t *testing.T, h *harness, dd *fakeDeviced, d *Device) {
	t.Helper()
	ctx := context.Background()
	h.sql(`UPDATE devices SET used_at = now() - interval '11 minutes' WHERE id = $1`, d.ID)
	h.svc.ParkUnusedPhones(ctx)
	if got := h.device(d.ID); got.Status != DeviceFreezing {
		t.Fatalf("an iPhone unused for 10 minutes must be frozen: %s", got.Status)
	}
	dd.report(iosReady(d, h.device(d.ID).SSHUser))
	found := false
	for _, id := range dd.last.Freeze {
		found = found || id == d.ID
	}
	if !found {
		t.Fatalf("deviced must receive freeze: %+v", dd.last.Freeze)
	}
	dd.report(map[string]any{"deviceId": d.ID, "status": "frozen"})
	if got := h.device(d.ID); got.Status != DeviceFrozen {
		t.Fatalf("must turn frozen after deviced reports frozen: %s", got.Status)
	}
}

// thawIPhoneWith acts as deviced in the background: waits for control to ask for this iPhone's thaw, then reports it ready with sshUser.
func thawIPhoneWith(t *testing.T, dd *fakeDeviced, d *Device, sshUser string) <-chan bool {
	t.Helper()
	done := make(chan bool, 1)
	go func() {
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			dd.report(map[string]any{"deviceId": d.ID, "status": "frozen"})
			for _, w := range dd.last.Thaw {
				if w.DeviceID == d.ID {
					dd.report(iosReady(d, sshUser))
					done <- true
					return
				}
			}
		}
		done <- false
	}()
	return done
}

// waitDeviceStatus waits for this phone to reach status (thaw and attach happen in the background).
func (h *harness) waitDeviceStatus(id, status string) *Device {
	h.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if d := h.device(id); d.Status == status {
			return d
		}
	}
	h.t.Fatalf("phone %s never reached %s: %s", id, status, h.device(id).Status)
	return nil
}

// wantDevice is boxd calling POST /v1/internal/boxes/:id/devices/:deviceId/wake for psbx-ios.
func (h *harness) wantDevice(b *Box, deviceID string) DeviceWake {
	h.t.Helper()
	code, out := h.call(h.internal, "POST", "/v1/internal/boxes/"+b.ID+"/devices/"+deviceID+"/wake", h.signer.BootToken(b.ID), nil, nil)
	if code != 200 {
		h.t.Fatalf("wake device: %d %s", code, out)
	}
	var w DeviceWake
	if err := json.Unmarshal([]byte(out), &w); err != nil {
		h.t.Fatal(err)
	}
	return w
}

func TestUnusedIPhoneParksWhileItsBoxStaysAwakeAgainstPostgres(t *testing.T) {
	h, b, dd, d := parkHarness(t, "tenant-ios-park", 3301, 2)
	ctx := context.Background()
	if h.device(d.ID).UsedAt == nil {
		t.Fatal("a booted iPhone counts as used from the moment it is ready")
	}
	// just used (heartbeat reports 0s idle): not frozen
	h.sql(`UPDATE devices SET used_at = now() - interval '2 hours' WHERE id = $1`, d.ID)
	h.svc.NoteDeviceUse(ctx, b, []DeviceUse{{ID: d.ID, IdleSec: 0}})
	h.svc.ParkUnusedPhones(ctx)
	if got := h.device(d.ID); got.Status != DeviceReady {
		t.Fatalf("a just-used iPhone must not be frozen: %s", got.Status)
	}
	// a late heartbeat reporting old idleness must not move the last use earlier
	h.svc.NoteDeviceUse(ctx, b, []DeviceUse{{ID: d.ID, IdleSec: 7200}})
	if got := h.device(d.ID); got.UsedAt == nil || time.Since(*got.UsedAt) > time.Minute {
		t.Fatalf("the last use only moves forward: %v", got.UsedAt)
	}

	// an iPhone on an older boxd image (without FeatureIOSPark) is not frozen on its own while the box is awake
	old, err := h.svc.Start(ctx, Principal{TenantID: b.TenantID, Plan: PlanPro}, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	h.useBoxd(old)
	od, _, err := dd.attach(ctx, old, PlatformIOS, "psbx"+old.ID[:8])
	if err != nil {
		t.Fatal(err)
	}
	h.sql(`UPDATE devices SET used_at = now() - interval '2 hours' WHERE id = $1`, od.ID)

	h.useBoxd(b)
	parkIPhone(t, h, dd, d)
	if got := h.device(od.ID); got.Status != DeviceReady {
		t.Fatalf("older-image box is awake, its iPhone stays running: %s", got.Status)
	}
	if st, _ := h.boxState(b.ID); st != StatusReady {
		t.Fatalf("the iPhone is frozen, the box stays awake: %s", st)
	}
	if used := h.slotsUsed("dh-park"); used != 1 {
		t.Fatalf("a frozen iPhone returns its slot (only the older box's phone remains): %d", used)
	}
	h.boxd.mu.Lock()
	detached := len(h.boxd.detaches) == 1 && h.boxd.detaches[0] == d.ID
	h.boxd.mu.Unlock()
	if !detached {
		t.Fatal("boxd must detach before freezing so psbx-ios switches to waiting for the boot")
	}
	p, err := h.svc.WakeProgress(ctx, b.ID)
	if err != nil || !p.Awake() {
		t.Fatalf("a frozen iPhone nobody wants does not count as a phone coming back: %v %+v", err, p)
	}
}

func TestParkedIPhoneStaysOffWhenTheBoxWakesAgainstPostgres(t *testing.T) {
	h, b, dd, d := parkHarness(t, "tenant-ios-park-thaw", 3302, 2)
	ctx := context.Background()
	parkIPhone(t, h, dd, d)
	h.idle(b)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("an idle box freezes as usual: %s", st)
	}
	cur, _ := h.store.Get(ctx, b.ID)
	if err := h.svc.ready(ctx, cur); err != nil {
		t.Fatal(err)
	}
	dd.report(map[string]any{"deviceId": d.ID, "status": "frozen"})
	if len(dd.last.Thaw) != 0 {
		t.Fatalf("waking the box does not start an iPhone nobody wants: %+v", dd.last.Thaw)
	}
	if got := h.device(d.ID); got.Status != DeviceFrozen {
		t.Fatalf("the iPhone stays frozen: %s", got.Status)
	}
	p, err := h.svc.WakeProgress(ctx, b.ID)
	if err != nil || !p.Awake() {
		t.Fatalf("an awake box counts as fully awake without waiting for an iPhone nobody wants: %v %+v", err, p)
	}
	// the reap retry does not start it either (box just used, person watching)
	h.sql(`UPDATE boxes SET last_used_at = now(), person_seen_at = now() WHERE id = $1`, b.ID)
	NewReaper(h.svc).Once(ctx)
	time.Sleep(300 * time.Millisecond)
	if got := h.device(d.ID); got.Status != DeviceFrozen {
		t.Fatalf("the reap retry does not start an iPhone nobody wants: %s", got.Status)
	}
}

func TestWantedIPhonesComeBackInOrderAgainstPostgres(t *testing.T) {
	h, a, dd, ad := parkHarness(t, "tenant-ios-park-queue", 3303, 1)
	ctx := context.Background()
	aUser := h.device(ad.ID).SSHUser
	parkIPhone(t, h, dd, ad)

	start := func() *Box {
		x, err := h.svc.Start(ctx, Principal{TenantID: a.TenantID, Plan: PlanPro}, StartRequest{})
		if err != nil {
			t.Fatal(err)
		}
		h.useBoxd(x)
		return h.parkingBoxd(x)
	}
	c := start()
	cd, _, err := dd.attach(ctx, c, PlatformIOS, "psbx"+c.ID[:8])
	if err != nil {
		t.Fatal(err)
	}
	cUser := h.device(cd.ID).SSHUser
	parkIPhone(t, h, dd, cd)
	busy := start()
	bd, _, err := dd.attach(ctx, busy, PlatformIOS, "psbx"+busy.ID[:8])
	if err != nil {
		t.Fatal(err)
	}

	// the only slot is taken: the first wanted is first in line, the later one second
	h.useBoxd(a)
	if w := h.wantDevice(a, ad.ID); w.State != DeviceWakeQueued || w.Ahead != 0 {
		t.Fatalf("queued when all slots are in use: %+v", w)
	}
	h.useBoxd(c)
	if w := h.wantDevice(c, cd.ID); w.State != DeviceWakeQueued || w.Ahead != 1 {
		t.Fatalf("the later want queues behind the earlier one: %+v", w)
	}
	p, err := h.svc.WakeProgress(ctx, a.ID)
	if err != nil || p.Phase != WakePhasePhone {
		t.Fatalf("a frozen iPhone someone wants counts as a phone coming back: %v %+v", err, p)
	}

	// a slot frees up: the first wanted phone comes back and attaches, the later one stays queued
	if err := h.svc.ReleaseDeviceFor(ctx, busy, bd.ID); err != nil {
		t.Fatal(err)
	}
	h.useBoxd(a)
	back := thawIPhoneWith(t, dd, ad, aUser)
	NewReaper(h.svc).Once(ctx)
	if !<-back {
		t.Fatal("the first wanted phone must come back once a slot frees up")
	}
	got := h.waitDeviceStatus(ad.ID, DeviceReady)
	if got.WantedAt != nil || got.UsedAt == nil || time.Since(*got.UsedAt) > time.Minute {
		t.Fatalf("coming back clears the want mark and counts as used from now: wanted=%v used=%v", got.WantedAt, got.UsedAt)
	}
	if w := h.wantDevice(a, ad.ID); w.State != DeviceWakeReady {
		t.Fatalf("boxd gets ready once the phone is up: %+v", w)
	}
	if got := h.device(cd.ID); got.Status != DeviceFrozen || got.WantedAt == nil {
		t.Fatalf("the later want does not jump the queue: %s %v", got.Status, got.WantedAt)
	}

	// the first phone is released after use; the later one gets its turn
	if err := h.svc.ReleaseDeviceFor(ctx, a, ad.ID); err != nil {
		t.Fatal(err)
	}
	h.useBoxd(c)
	back = thawIPhoneWith(t, dd, cd, cUser)
	NewReaper(h.svc).Once(ctx)
	if !<-back {
		t.Fatal("the later phone must get its turn")
	}
	h.waitDeviceStatus(cd.ID, DeviceReady)

	// a released phone: boxd gets gone, so psbx-ios stops waiting
	if w := h.wantDevice(a, ad.ID); w.State != DeviceWakeGone {
		t.Fatalf("a released phone returns gone: %+v", w)
	}
	if w := h.wantDevice(a, "no-such-device"); w.State != DeviceWakeGone {
		t.Fatalf("an unknown phone returns gone: %+v", w)
	}
}

func TestOpeningTheScreenWakesAParkedIPhoneAgainstPostgres(t *testing.T) {
	h, b, dd, d := parkHarness(t, "tenant-ios-park-screen", 3304, 2)
	ctx := context.Background()
	user := h.device(d.ID).SSHUser
	if h.svc.wantScreenPhone(ctx, b) {
		t.Fatal("a running iPhone needs no waking")
	}
	parkIPhone(t, h, dd, d)
	// boxd takes a moment to attach a freshly booted phone: between deviced reporting ready and the attach, the box's screen is not the phone yet
	gate := make(chan struct{})
	h.boxd.mu.Lock()
	h.boxd.attachGate = gate
	h.boxd.mu.Unlock()
	back := thawIPhoneWith(t, dd, d, user)
	done := make(chan struct{})
	go func() {
		h.svc.screenPhone(ctx, b)
		close(done)
	}()
	if !<-back {
		t.Fatal("someone wants the screen, so the frozen iPhone must come back")
	}
	h.waitDeviceStatus(d.ID, DeviceReady)
	select {
	case <-done:
		t.Fatal("must not proceed after deviced reports ready but before boxd attaches: the capture would be an empty desktop")
	case <-time.After(2*wakeProgressEvery + time.Second):
	}
	close(gate)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("stops waiting once the iPhone is attached")
	}
	h.boxd.mu.Lock()
	attached := h.boxd.attached[d.ID]
	h.boxd.mu.Unlock()
	if !attached {
		t.Fatal("the iPhone must be attached to the box when it proceeds")
	}
	if p, err := h.svc.WakeProgress(ctx, b.ID); err != nil || !p.Awake() {
		t.Fatalf("the reattach claim must be released once attached: %+v %v", p, err)
	}
}

// An agent that only looks at the iPhone through sandbox_shot is using it too: a box screenshot counts as use, so the phone is not frozen and the app does not restart.
func TestScreenShotKeepsTheIPhoneInUseAgainstPostgres(t *testing.T) {
	h, b, _, d := parkHarness(t, "tenant-ios-park-shot", 3306, 2)
	ctx := context.Background()
	h.sql(`UPDATE devices SET used_at = now() - interval '11 minutes' WHERE id = $1`, d.ID)
	if _, err := h.svc.ShotWith(ctx, b, ShotRequest{Target: "screen"}); err != nil {
		t.Fatal(err)
	}
	if got := h.device(d.ID); got.UsedAt == nil || time.Since(*got.UsedAt) > time.Minute {
		t.Fatalf("a box screenshot counts as using that iPhone: %v", got.UsedAt)
	}
	h.svc.ParkUnusedPhones(ctx)
	if got := h.device(d.ID); got.Status != DeviceReady {
		t.Fatalf("an iPhone just captured must not be frozen: %s", got.Status)
	}
}

// deviceWantTTL: a want mark left unfulfilled too long is dropped, so the phone does not boot long after psbx-ios gave up.
func TestStaleWantsAreDroppedAgainstPostgres(t *testing.T) {
	h, b, dd, d := parkHarness(t, "tenant-ios-park-stale", 3305, 1)
	ctx := context.Background()
	parkIPhone(t, h, dd, d)
	h.sql(`UPDATE devices SET wanted_at = now() - interval '20 minutes' WHERE id = $1`, d.ID)
	h.svc.WakeWantedDevices(ctx)
	if got := h.device(d.ID); got.Status != DeviceFrozen || got.WantedAt != nil {
		t.Fatalf("a stale want mark is dropped and the phone not booted: %s %v", got.Status, got.WantedAt)
	}
	_ = b
}
