package boxes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"
)

// device_health_test.go — phone and device host health: a mismatched OS version is an error, list reports adb offline and reconnect works,
// failed phones carry a reason, and an offline device host shows in list and the alert log (database tests are skipped without TEST_POSTGRES_URI).

func TestOSVersionMatches(t *testing.T) {
	for _, c := range []struct {
		platform, want, got string
		ok                  bool
	}{
		{PlatformAndroid, "", "15", true},
		{PlatformAndroid, "35", "15", true},
		{PlatformAndroid, "15", "15", true},
		{PlatformAndroid, "15.0", "15", true},
		{PlatformAndroid, "36", "15", false},
		{PlatformAndroid, "16", "15", false},
		{PlatformAndroid, "36", "", true}, // an unknown launched version is not rejected
		{PlatformIOS, "26", "26.5", true},
		{PlatformIOS, "26.5", "26.5", true},
		{PlatformIOS, "2", "26.5", false},
		{PlatformIOS, "18", "26.5", false},
	} {
		if got := osVersionMatches(c.platform, c.want, c.got); got != c.ok {
			t.Errorf("%s want %q got %q: %v, want %v", c.platform, c.want, c.got, got, c.ok)
		}
	}
	if d := describeOSVersion(PlatformAndroid, "15"); d != "Android 15 (API 35)" {
		t.Errorf("describe: %q", d)
	}
}

// Asked for Android 36 but got Android 15 (a deviced that doesn't check): fail that phone, return an error naming the available version, and don't attach it.
func TestAttachRejectsAnotherOSVersion(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pro, _ := seedTenant(t, h.pool, "tenant-devver", PlanPro, 3101)
	h.spare()
	b, err := h.svc.Start(ctx, pro, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.InsertDeviceHost(ctx, "metal-1", DeviceHostMetal); err != nil {
		t.Fatal(err)
	}
	dd := &fakeDeviced{t: t, h: h, hostID: "metal-1"}
	dd.report()
	done := make(chan error, 1)
	go func() {
		_, err := h.svc.AttachDevice(ctx, b, PlatformAndroid, "36", "")
		done <- err
	}()
	var id string
	for deadline := time.Now().Add(10 * time.Second); id == "" && time.Now().Before(deadline); {
		for _, w := range dd.report() {
			if w.OSVersion != "36" {
				t.Fatalf("the requested version should be passed to deviced: %+v", w)
			}
			id = w.DeviceID
		}
		time.Sleep(50 * time.Millisecond)
	}
	if id == "" {
		t.Fatal("control never requested a launch")
	}
	dd.report(map[string]any{"deviceId": id, "status": "ready", "serial": "emulator-6000", "osVersion": "15", "model": "pixel_9", "port": 6001, "sshUser": "m1"})
	err = <-done
	var ue *UserError
	if !errors.As(err, &ue) || !strings.Contains(err.Error(), "osVersion 36 is not available") || !strings.Contains(err.Error(), "Android 15 (API 35)") {
		t.Fatalf("a version mismatch should return an error naming the available version: %v", err)
	}
	if d, _ := h.store.GetDevice(ctx, id); d.Status != DeviceFailed {
		t.Fatalf("the mismatched phone should be failed: %s", d.Status)
	}
	h.boxd.mu.Lock()
	n := len(h.boxd.attaches)
	h.boxd.mu.Unlock()
	if n != 0 {
		t.Fatal("the mismatched phone must not be attached to the box")
	}
}

// list: reports adb offline inside the box as is; reconnect makes the box reattach without touching the emulator; failed ones carry a reason; host status is included.
func TestDeviceListShowsOfflineAndReconnect(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pro, _ := seedTenant(t, h.pool, "tenant-devoff", PlanPro, 3102)
	h.spare()
	b, err := h.svc.Start(ctx, pro, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.InsertDeviceHost(ctx, "metal-1", DeviceHostMetal); err != nil {
		t.Fatal(err)
	}
	dd := &fakeDeviced{t: t, h: h, hostID: "metal-1"}
	dd.report()
	_, id, err := dd.attach(ctx, b, PlatformAndroid, "m1")
	if err != nil {
		t.Fatal(err)
	}
	b, _ = h.store.Get(ctx, b.ID)

	// A boxd without device-state: the box isn't asked, and reconnect is not possible.
	if got := h.svc.DeviceStatesForBox(ctx, b); len(got) != 0 {
		t.Fatalf("a boxd without device-state should not be asked: %v", got)
	}
	if _, err := h.svc.ReconnectDeviceFor(ctx, b, id); err == nil || !strings.Contains(err.Error(), "cannot reconnect") {
		t.Fatalf("a boxd without device-state should say it cannot reconnect: %v", err)
	}

	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_features = $2 WHERE id = $1`, b.ID, pq.Array([]string{FeatureDeviceState})); err != nil {
		t.Fatal(err)
	}
	b, _ = h.store.Get(ctx, b.ID)
	h.boxd.mu.Lock()
	h.boxd.adbOffline = map[string]bool{id: true}
	h.boxd.mu.Unlock()
	if st := h.svc.DeviceStatesForBox(ctx, b)[id]; st.ADB != "offline" {
		t.Fatalf("offline as reported by the box: %+v", st)
	}
	d, err := h.svc.ReconnectDeviceFor(ctx, b, id)
	if err != nil || d.Serial != "emulator-5554" {
		t.Fatalf("reconnect: %+v %v", d, err)
	}
	if st := h.svc.DeviceStatesForBox(ctx, b)[id]; st.ADB != "device" {
		t.Fatalf("should be device once reconnected: %+v", st)
	}
	if stored, _ := h.store.GetDevice(ctx, id); stored.Status != DeviceReady || stored.Serial != "emulator-5554" {
		t.Fatalf("reconnect leaves the device alone and records the serial the box returned: %+v", stored)
	}

	// Another box's device can't be touched.
	other, _ := seedTenant(t, h.pool, "tenant-devoff-2", PlanPro, 3103)
	h.spare()
	ob, err := h.svc.Start(ctx, other, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.ReconnectDeviceFor(ctx, ob, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("someone else's device: %v", err)
	}

	// The emulator crashed (deviced reports failed): list no longer treats it as open, but recent failures are listed with a reason.
	dd.report(map[string]any{"deviceId": id, "status": "failed", "reason": "the Android emulator exited unexpectedly"})
	if open, _ := h.svc.ListDevicesForBox(ctx, b.ID); len(open) != 0 {
		t.Fatalf("a failed phone should not be in the open list: %d", len(open))
	}
	failed, err := h.svc.ListFailedDevicesForBox(ctx, b.ID)
	if err != nil || len(failed) != 1 || !strings.Contains(failed[0].FailReason, "exited unexpectedly") {
		t.Fatalf("recent failures should carry a reason: %+v %v", failed, err)
	}
	if _, err := h.svc.ReconnectDeviceFor(ctx, b, id); err == nil || !strings.Contains(err.Error(), "attach a new one") {
		t.Fatalf("a failed phone can't reconnect; the error should say to attach a new one: %v", err)
	}
}

// Host status: online hosts report free slots; when all are offline, the last heartbeat is given.
func TestDeviceHostStatuses(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.svc.iosDevicesEnabled = true
	if err := h.store.InsertDeviceHost(ctx, "metal-1", DeviceHostMetal); err != nil {
		t.Fatal(err)
	}
	if err := h.store.InsertDeviceHost(ctx, "mac-1", DeviceHostMac); err != nil {
		t.Fatal(err)
	}
	setHost(t, h, "metal-1", "android", "ready", 4, 1, time.Now())
	lastMac := time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Second)
	setHost(t, h, "mac-1", "ios", "gone", 2, 0, lastMac)
	got, err := h.svc.DeviceHostStatuses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Platform != PlatformAndroid || !got[0].Online || got[0].FreeSlots != 3 || got[0].LastHeartbeatAt != nil {
		t.Fatalf("Android online with 3 slots: %+v", got)
	}
	if got[1].Platform != PlatformIOS || got[1].Online || got[1].LastHeartbeatAt == nil || !got[1].LastHeartbeatAt.Equal(lastMac) {
		t.Fatalf("offline iOS should include the last heartbeat: %+v", got[1])
	}
}

func setHost(t *testing.T, h *harness, id, platforms, state string, total, used int, hb time.Time) {
	t.Helper()
	if _, err := h.pool.Exec(`UPDATE device_hosts SET platforms = $2, state = $3, slots_total = $4, slots_used = $5, last_heartbeat_at = $6 WHERE host_id = $1`,
		id, platforms, state, total, used, hb); err != nil {
		t.Fatal(err)
	}
}

// A device host silent for over 15 minutes logs an ALERT: one kind when no host of the platform is online; another when a long-lived host (Mac)
// is down while others of the platform are online; hosts launched by the host pool (dh-) are replaced by the pool and get no alert of their own.
// Each alert is written once an hour, and one line when it clears.
func TestDeviceHostWatchAlerts(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for _, c := range []struct{ id, kind string }{{"mac-1", DeviceHostMac}, {"mac-2", DeviceHostMac}, {"dh-old", DeviceHostMetal}, {"dh-new", DeviceHostMetal}} {
		if err := h.store.InsertDeviceHost(ctx, c.id, c.kind); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	setHost(t, h, "mac-1", "ios", "gone", 2, 0, now.Add(-20*time.Minute))
	setHost(t, h, "mac-2", "ios", "gone", 2, 0, now.Add(-30*time.Minute))
	setHost(t, h, "dh-old", "android", "gone", 4, 0, now.Add(-2*time.Hour)) // a reclaimed spot host the pool already replaced
	setHost(t, h, "dh-new", "android", "ready", 4, 0, now)

	var lines []string
	w := NewDeviceHostWatch(h.store, true)
	w.now = func() time.Time { return now }
	w.logf = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	if err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "[device-hosts] ALERT no ios device host has reported for 20m") || !strings.Contains(lines[0], "mac-1,mac-2") {
		t.Fatalf("iOS fully offline should give one alert; the Android pool host gives none: %q", lines)
	}

	// Time moves on; live hosts keep checking in.
	tick := func(d time.Duration) {
		lines = nil
		now = now.Add(d)
		setHost(t, h, "mac-2", "ios", "ready", 2, 0, now)
		setHost(t, h, "dh-new", "android", "ready", 4, 0, now)
	}
	// The same alert isn't repeated within an hour; once mac-2 is back, the platform alert clears and mac-1's own alert replaces it.
	tick(10 * time.Minute)
	if err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "ALERT device host mac-1 (mac, ios) has not reported for 30m") || !strings.Contains(joined, "recovered: platform:ios") {
		t.Fatalf("a single long-lived host offline should alert and the platform alert should clear: %q", lines)
	}
	tick(5 * time.Minute)
	if err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 0 {
		t.Fatalf("the same alert must not repeat within an hour: %q", lines)
	}
	tick(time.Hour)
	if err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "ALERT device host mac-1") {
		t.Fatalf("an uncleared alert should be written again every hour: %q", lines)
	}
	// A control without iOS enabled ignores iOS hosts.
	lines = nil
	off := NewDeviceHostWatch(h.store, false)
	off.now = func() time.Time { return now }
	off.logf = w.logf
	if err := off.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 0 {
		t.Fatalf("no alert when iOS is not enabled: %q", lines)
	}
}

// restart: a boxd without restart support can't restart; one with it makes the box restart and records the serial the box returns. While deviced reports
// restarting the database still says ready (billed as usual); restart count, host OS versions and egress IP (check-in source address, private ones excluded) come from the host's report.
func TestDeviceRestartAndHostReports(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pro, _ := seedTenant(t, h.pool, "tenant-devrestart", PlanPro, 3104)
	h.spare()
	b, err := h.svc.Start(ctx, pro, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.InsertDeviceHost(ctx, "metal-1", DeviceHostMetal); err != nil {
		t.Fatal(err)
	}
	dd := &fakeDeviced{t: t, h: h, hostID: "metal-1",
		extra:   map[string]any{"osVersions": map[string][]string{"android": {"15 (API 35)"}, "ios": {"18.6", "26.5"}}},
		headers: map[string]string{"X-Forwarded-For": "10.0.0.9, 203.0.113.50"}}
	dd.report()
	_, id, err := dd.attach(ctx, b, PlatformAndroid, "m1")
	if err != nil {
		t.Fatal(err)
	}
	b, _ = h.store.Get(ctx, b.ID)
	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_features = $2 WHERE id = $1`, b.ID, pq.Array([]string{FeatureDeviceState})); err != nil {
		t.Fatal(err)
	}
	b, _ = h.store.Get(ctx, b.ID)
	if _, err := h.svc.RestartDeviceFor(ctx, b, id); err == nil || !strings.Contains(err.Error(), "cannot restart") {
		t.Fatalf("a boxd without restart support should say it cannot restart: %v", err)
	}
	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_features = $2 WHERE id = $1`, b.ID, pq.Array([]string{FeatureDeviceState, FeatureDeviceRestart})); err != nil {
		t.Fatal(err)
	}
	b, _ = h.store.Get(ctx, b.ID)
	d, err := h.svc.RestartDeviceFor(ctx, b, id)
	h.boxd.mu.Lock()
	restarts := append([]string(nil), h.boxd.restarts...)
	h.boxd.mu.Unlock()
	if err != nil || d.Serial != "emulator-5554" || len(restarts) != 1 || restarts[0] != id {
		t.Fatalf("restart should make the box restart and record the serial it returns: %+v %v %v", d, err, restarts)
	}

	// The emulator crashed and deviced restarts it in the same slot: the database stays ready; list sees restarting and the count from the host report.
	dd.report(map[string]any{"deviceId": id, "status": "restarting", "serial": "emulator-6000", "port": 6001,
		"restarts": 1, "restartedAt": "2026-10-06T01:02:03Z", "restartReason": "exited unexpectedly"})
	if stored, _ := h.store.GetDevice(ctx, id); stored.Status != DeviceReady {
		t.Fatalf("a restarting phone stays ready (billed, not failed): %s", stored.Status)
	}
	rd, ok := h.svc.DeviceReports(ctx, []*Device{d})[id]
	if !ok || rd.Status != DeviceRestarting || rd.Restarts != 1 || rd.RestartReason != "exited unexpectedly" || rd.EgressIP != "203.0.113.50" {
		t.Fatalf("the host report should include restarts and egress IP: %+v %v", rd, ok)
	}
	hosts, err := h.svc.DeviceHostStatuses(ctx)
	if err != nil || len(hosts) != 1 || strings.Join(hosts[0].OSVersions, ",") != "15 (API 35)" || strings.Join(hosts[0].EgressIPs, ",") != "203.0.113.50" {
		t.Fatalf("host status should include this platform's versions and egress IP: %+v %v", hosts, err)
	}
	for ip, want := range map[string]string{"10.1.2.3": "", "127.0.0.1": "", "fd00::1": "", "203.0.113.50": "203.0.113.50", "garbage": ""} {
		if got := publicIP(ip); got != want {
			t.Errorf("publicIP(%q) = %q, want %q", ip, got, want)
		}
	}
}
