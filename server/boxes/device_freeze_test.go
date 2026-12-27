package boxes

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/usage"
)

// device_freeze_test.go — checks against real Postgres that phones freeze with their box (skipped without TEST_POSTGRES_URI):
// when an idle box is due to freeze its phones freeze first (slot freed, billing stops), and only then the box; when the box resumes the
// phone is brought back on its original host and reattached to the same port with a new key.

// freezeHarness starts a microVM box with one Android phone attached, on a device host whose deviced can freeze (features include freeze).
func freezeHarness(t *testing.T, name string, ghID int64, slots int) (*harness, *Box, *fakeDeviced, *Device) {
	t.Helper()
	h := newHarness(t)
	ctx := context.Background()
	useMicroVM(t, h)
	tenant, _ := seedTenant(t, h.pool, name, PlanPro, ghID)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.PlacementKind != PlacementMicroVM {
		t.Fatalf("microVM box: %v %+v", err, b)
	}
	h.svc.freezeAfter, h.svc.deviceIdleRelease = time.Minute, 30*time.Minute
	meter := usage.NewMeter(h.pool, usage.SeedRates, nil, nil)
	h.svc.meterFrozen, h.svc.meterFrozenDevice = meter.MeterUntilFrozen, meter.MeterDeviceUntilFrozen
	if err := h.store.InsertDeviceHost(ctx, "dh-freeze", DeviceHostMetal); err != nil {
		t.Fatal(err)
	}
	dd := &fakeDeviced{t: t, h: h, hostID: "dh-freeze", features: []string{DeviceHostFeatureFreeze}, slots: slots}
	dd.report()
	d, _, err := dd.attach(ctx, b, PlatformAndroid, "psbxdev")
	if err != nil {
		t.Fatal(err)
	}
	return h, b, dd, d
}

// idle makes both the box and boxd idle for two hours.
func (h *harness) idle(b *Box) {
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '2 hours' WHERE id = $1`, b.ID)
	h.boxd.mu.Lock()
	h.boxd.idleSec = 7200
	h.boxd.mu.Unlock()
}

func (h *harness) device(id string) *Device {
	h.t.Helper()
	d, err := h.store.GetDevice(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return d
}

func (h *harness) slotsUsed(hostID string) int {
	h.t.Helper()
	host, err := h.store.GetDeviceHost(context.Background(), hostID)
	if err != nil {
		h.t.Fatal(err)
	}
	return host.SlotsUsed
}

// freezeDevice runs a full freeze: the reaper asks to freeze → deviced picks up freeze → reports frozen.
func freezeDevice(t *testing.T, h *harness, b *Box, dd *fakeDeviced, d *Device) {
	t.Helper()
	ctx := context.Background()
	h.idle(b)
	NewReaper(h.svc).Once(ctx)
	if got := h.device(d.ID); got.Status != DeviceFreezing {
		t.Fatalf("an idle box should freeze its phone first: %s", got.Status)
	}
	if st, _ := h.boxState(b.ID); st != StatusReady {
		t.Fatalf("the box must not freeze before its phone is frozen: %s", st)
	}
	dd.report(map[string]any{"deviceId": d.ID, "status": "ready", "serial": "emulator-6000", "port": 6001, "sshUser": "psbxdev"})
	if len(dd.last.Freeze) != 1 || dd.last.Freeze[0] != d.ID {
		t.Fatalf("deviced should get freeze: %+v", dd.last.Freeze)
	}
	dd.report(map[string]any{"deviceId": d.ID, "status": "frozen"})
	if got := h.device(d.ID); got.Status != DeviceFrozen || got.FrozenAt == nil {
		t.Fatalf("should be frozen after deviced reports frozen: %s %v", got.Status, got.FrozenAt)
	}
}

// thawWith plays deviced in the background: waits for control to request a thaw, reports ready on port, and returns the thaw's public key.
func thawWith(t *testing.T, dd *fakeDeviced, id string, port int) <-chan string {
	t.Helper()
	keys := make(chan string, 1)
	go func() {
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			dd.report(map[string]any{"deviceId": id, "status": "frozen"})
			for _, w := range dd.last.Thaw {
				if w.DeviceID == id {
					dd.report(map[string]any{"deviceId": id, "status": "ready", "serial": "emulator-6010", "port": port, "sshUser": "psbxdev"})
					keys <- w.PublicKey
					return
				}
			}
		}
		close(keys)
	}()
	return keys
}

func TestDeviceFreezesAndThawsWithItsBoxAgainstPostgres(t *testing.T) {
	h, b, dd, d := freezeHarness(t, "tenant-device-freeze", 3101, 4)
	ctx := context.Background()
	if d.BoxPort != deviceLocalPortBase || h.slotsUsed("dh-freeze") != 1 {
		t.Fatalf("first phone should be on 5555 and hold one slot: port=%d used=%d", d.BoxPort, h.slotsUsed("dh-freeze"))
	}
	h.boxd.mu.Lock()
	firstKey := h.boxd.attaches[0].SSHKey
	h.boxd.mu.Unlock()
	h.sql(`UPDATE devices SET ready_at = now() - interval '2 hours' WHERE id = $1`, d.ID)

	freezeDevice(t, h, b, dd, d)
	h.boxd.mu.Lock()
	detached := len(h.boxd.detaches) == 1 && h.boxd.detaches[0] == d.ID
	h.boxd.mu.Unlock()
	if !detached {
		t.Fatalf("boxd should be told to tear down the tunnel and screen before freezing")
	}
	if used := h.slotsUsed("dh-freeze"); used != 0 {
		t.Fatalf("a frozen phone should return its slot: slots_used=%d", used)
	}
	frozen := h.device(d.ID)
	if frozen.MeteredUntil == nil || !frozen.MeteredUntil.Equal(*frozen.FrozenAt) {
		t.Fatalf("metering should advance to frozen_at when frozen: metered=%v frozen=%v", frozen.MeteredUntil, frozen.FrozenAt)
	}
	var minutes float64
	if err := h.pool.QueryRow(`SELECT COALESCE(sum(quantity), 0) FROM usage_events WHERE box_id = $1 AND kind = 'device_runtime_android'`, b.ID).Scan(&minutes); err != nil {
		t.Fatal(err)
	}
	if minutes < 119 {
		t.Fatalf("the two hours before freezing should be billed: %.1f minutes", minutes)
	}

	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("the box should freeze as usual once its phone is frozen: %s", st)
	}

	// The next call resumes the box: the phone comes back on its original host and reattaches to the same port with a new key
	keys := thawWith(t, dd, d.ID, 6003)
	cur, err := h.store.Get(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.ready(ctx, cur); err != nil {
		t.Fatal(err)
	}
	newKey, ok := <-keys
	if !ok || newKey == "" {
		t.Fatalf("deviced never got the thaw request")
	}
	got := h.device(d.ID)
	if got.Status != DeviceReady || got.DevicePort != 6003 || got.FrozenAt != nil {
		t.Fatalf("thawed phone should be ready on the new port: %s port=%d frozen=%v", got.Status, got.DevicePort, got.FrozenAt)
	}
	if got.MeteredUntil == nil || got.MeteredUntil.Before(*frozen.FrozenAt) || time.Since(*got.MeteredUntil) > time.Minute {
		t.Fatalf("frozen time is not billed: metering should jump to the thaw: %v", got.MeteredUntil)
	}
	h.boxd.mu.Lock()
	last := h.boxd.attaches[len(h.boxd.attaches)-1]
	n := len(h.boxd.attaches)
	h.boxd.mu.Unlock()
	if n != 2 || last.DeviceID != d.ID || last.LocalPort != deviceLocalPortBase || last.RemotePort != 6003 || last.SSHKey == firstKey || newKey == d.SSHPublicKey {
		t.Fatalf("should reattach to the same box-side port with a new key: n=%d %+v", n, last)
	}
	if used := h.slotsUsed("dh-freeze"); used != 1 {
		t.Fatalf("a thawed phone should hold a slot again: slots_used=%d", used)
	}
}

// The original host has no free slot when the box resumes: the box resumes anyway and the phone stays frozen; the reap loop brings it back once a slot frees up.
func TestFrozenDeviceWaitsForASlotAgainstPostgres(t *testing.T) {
	h, b, dd, d := freezeHarness(t, "tenant-device-noslot", 3103, 1)
	ctx := context.Background()
	freezeDevice(t, h, b, dd, d)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("box should be frozen: %s", st)
	}
	// The only slot is taken by another box's phone
	other, err := h.svc.Start(ctx, Principal{TenantID: b.TenantID, Plan: PlanPro}, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	o, _, err := dd.attach(ctx, other, PlatformAndroid, "psbxdev")
	if err != nil {
		t.Fatal(err)
	}

	cur, _ := h.store.Get(ctx, b.ID)
	if err := h.svc.ready(ctx, cur); err != nil {
		t.Fatalf("a phone that can't be thawed must not block the box from resuming: %v", err)
	}
	if got := h.device(d.ID); got.Status != DeviceFrozen {
		t.Fatalf("with no free slot it should stay frozen: %s", got.Status)
	}
	list, err := h.svc.ListDevicesForBox(ctx, b.ID)
	if err != nil || len(list) != 1 || list[0].Status != DeviceFrozen {
		t.Fatalf("sandbox_device list should show the frozen phone: %v %+v", err, list)
	}

	// The other box releases its phone and the slot frees up: the reap loop (box recently used) thaws it in the background
	if err := h.svc.ReleaseDeviceFor(ctx, other, o.ID); err != nil {
		t.Fatal(err)
	}
	keys := thawWith(t, dd, d.ID, 6005)
	h.sql(`UPDATE boxes SET last_used_at = now() WHERE id = $1`, b.ID)
	NewReaper(h.svc).Once(ctx)
	if k, ok := <-keys; !ok || k == "" {
		t.Fatalf("should thaw once a slot frees up")
	}
	for deadline := time.Now().Add(10 * time.Second); h.device(d.ID).Status != DeviceReady && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
	}
	if got := h.device(d.ID); got.Status != DeviceReady {
		t.Fatalf("retry should bring it back: %s", got.Status)
	}
}

// Releasing a frozen phone: the box need not thaw for it, the slot was already returned and must not be decremented again, and frozen time is not billed.
func TestReleasingAFrozenDeviceKeepsTheBoxFrozenAgainstPostgres(t *testing.T) {
	h, b, dd, d := freezeHarness(t, "tenant-device-release-frozen", 3105, 4)
	ctx := context.Background()
	freezeDevice(t, h, b, dd, d)
	NewReaper(h.svc).Once(ctx)
	cur, _ := h.store.Get(ctx, b.ID)
	if cur.Status != StatusFrozen {
		t.Fatalf("box should be frozen: %s", cur.Status)
	}
	h.sql(`UPDATE devices SET frozen_at = now() - interval '3 hours', metered_until = now() - interval '3 hours' WHERE id = $1`, d.ID)
	if err := h.svc.ReleaseDeviceFor(ctx, cur, d.ID); err != nil {
		t.Fatal(err)
	}
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("releasing a frozen phone must not thaw the box: %s", st)
	}
	got := h.device(d.ID)
	if got.Status != DeviceReleased || got.MeteredUntil == nil || got.ReleasedAt == nil || !got.MeteredUntil.Equal(*got.ReleasedAt) {
		t.Fatalf("released while frozen: metering jumps to the release, the three frozen hours are not billed: %s metered=%v released=%v", got.Status, got.MeteredUntil, got.ReleasedAt)
	}
	if used := h.slotsUsed("dh-freeze"); used != 0 {
		t.Fatalf("the slot was returned when frozen and must not be decremented again: slots_used=%d", used)
	}
	dd.report()
	if _, still := dd.devices[d.ID]; still {
		t.Fatalf("deviced should be told to discard the snapshot")
	}
}

// deviced restarted or the host was replaced, so the snapshot is gone: the frozen device is marked failed and is not thawed when the box resumes.
func TestFrozenDeviceMissingFromReportIsFailedAgainstPostgres(t *testing.T) {
	h, b, dd, d := freezeHarness(t, "tenant-device-frozen-gone", 3107, 4)
	freezeDevice(t, h, b, dd, d)
	dd.restart()
	dd.report()
	if got := h.device(d.ID); got.Status != DeviceFailed {
		t.Fatalf("a frozen device deviced no longer reports should be failed: %s", got.Status)
	}
	if used := h.slotsUsed("dh-freeze"); used != 0 {
		t.Fatalf("slots_used=%d", used)
	}
}

// deviced never finishes a requested freeze (it doesn't know freeze, or died midway): after the timeout the phone is failed so the box can freeze.
func TestStuckFreezingDeviceIsFailedAgainstPostgres(t *testing.T) {
	h, b, _, d := freezeHarness(t, "tenant-device-stuck", 3109, 4)
	ctx := context.Background()
	h.idle(b)
	NewReaper(h.svc).Once(ctx)
	if got := h.device(d.ID); got.Status != DeviceFreezing {
		t.Fatalf("%s", got.Status)
	}
	h.sql(`UPDATE devices SET updated_at = now() - interval '11 minutes' WHERE id = $1`, d.ID)
	NewReaper(h.svc).Once(ctx)
	if got := h.device(d.ID); got.Status != DeviceFailed {
		t.Fatalf("a phone that can't freeze should be failed: %s", got.Status)
	}
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("the box should freeze as usual afterwards: %s", st)
	}
}

// A second phone attached after the first was released: the box-side port must be an unused one, not derived from the count, which could collide with the last phone.
func TestFreeBoxPortSkipsPortsInUse(t *testing.T) {
	got := freeBoxPort([]*Device{{BoxPort: 5557}})
	if got != 5555 {
		t.Fatalf("5555 is free: %d", got)
	}
	got = freeBoxPort([]*Device{{BoxPort: 5555}, {BoxPort: 5559}})
	if got != 5557 {
		t.Fatalf("5557 is free: %d", got)
	}
}

// On resume, all frozen phones are claimed before the box turns ready: the reap loop's retry (which only looks at frozen phones on ready boxes)
// can't grab one, so the two never thaw the same phone and this call never proceeds assuming the other side finished. Both phones thaw
// together and are attached when ready() returns. Otherwise a command could run before a phone thawed by the reap loop was reattached.
func TestThawClaimsEveryPhoneBeforeTheBoxIsReadyAgainstPostgres(t *testing.T) {
	h, b, dd, d1 := freezeHarness(t, "tenant-device-two-phones", 3111, 4)
	ctx := context.Background()
	h.svc.iosDevicesEnabled = true
	d2, _, err := dd.attach(ctx, b, PlatformIOS, "psbx"+strings.Repeat("0", 20))
	if err != nil {
		t.Fatal(err)
	}
	h.idle(b)
	NewReaper(h.svc).Once(ctx)
	for _, d := range []*Device{d1, d2} {
		dd.report(map[string]any{"deviceId": d.ID, "status": "ready", "serial": "S-" + d.ID, "port": 6001, "sshUser": "psbx" + strings.Repeat("0", 20)})
	}
	dd.report(map[string]any{"deviceId": d1.ID, "status": "frozen"}, map[string]any{"deviceId": d2.ID, "status": "frozen"})
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("box should be frozen: %s", st)
	}
	h.boxd.mu.Lock()
	before := len(h.boxd.attaches)
	h.boxd.mu.Unlock()

	// Fake deviced: reports both ready only after both got thaw, while continually checking that no phone is still frozen when the box is ready
	stop, done := make(chan struct{}), make(chan struct{})
	problems := make(chan string, 1)
	go func() {
		defer close(done)
		thawed := false
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
			if st, _ := h.boxState(b.ID); st == StatusReady {
				if frozen, _ := h.store.ListFrozenDevicesForBox(ctx, b.ID); len(frozen) > 0 && !thawed {
					select {
					case problems <- "box is ready while a phone is still frozen and up for grabs":
					default:
					}
				}
			}
			if thawed {
				continue
			}
			dd.report(map[string]any{"deviceId": d1.ID, "status": "frozen"}, map[string]any{"deviceId": d2.ID, "status": "frozen"})
			if len(dd.last.Thaw) == 2 {
				dd.report(map[string]any{"deviceId": d1.ID, "status": "ready", "serial": "emulator-6010", "port": 6011, "sshUser": "psbxdev"},
					map[string]any{"deviceId": d2.ID, "status": "ready", "serial": "S-" + d2.ID, "sshUser": "psbx" + strings.Repeat("0", 20)})
				thawed = true
			}
		}
	}()
	cur, _ := h.store.Get(ctx, b.ID)
	start := time.Now()
	err = h.svc.ready(ctx, cur)
	took := time.Since(start)
	// Wait until the fake deviced has really stopped: it may be mid-query, or select may pick the timer for one more round;
	// if the test ends first and the schema is dropped, it fails with relation "boxes" does not exist
	close(stop)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-problems:
		t.Fatal(p)
	default:
	}
	for _, d := range []*Device{d1, d2} {
		if got := h.device(d.ID); got.Status != DeviceReady {
			t.Fatalf("%s should be thawed when ready() returns: %s", d.Platform, got.Status)
		}
	}
	h.boxd.mu.Lock()
	after := len(h.boxd.attaches)
	h.boxd.mu.Unlock()
	if after-before != 2 {
		t.Fatalf("both phones should be attached when ready() returns: %d", after-before)
	}
	// Both wait in parallel: about one devicePollInterval, not two
	if took > 3*devicePollInterval+2*time.Second {
		t.Fatalf("both should thaw together, not one after the other: %s", took)
	}
}
