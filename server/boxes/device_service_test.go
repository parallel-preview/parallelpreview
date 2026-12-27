package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// device_service_test.go — checks against a real Postgres the SSH user a box gets when a device is provisioned (skipped without TEST_POSTGRES_URI):
// iOS always uses the per-lease user deviced reports, and refuses to connect if none is reported or it is the host's service account; Android falls back to the host's service account.

// fakeDeviced speaks deviced's pull protocol: report, get back the list to boot, report that device ready.
// Like the real deviced, it reports all devices it holds every time, and stops reporting the ones control told it to release.
type fakeDeviced struct {
	t       *testing.T
	h       *harness
	hostID  string
	devices map[string]map[string]any
	// features are the capabilities deviced reports (freezing needs "freeze"); slots is the reported slot count, 0 meaning 4; buildSlots is the build-only lease slot count.
	features   []string
	slots      int
	buildSlots int
	// extra is merged into the top level of the report (osVersions and such); headers are extra HTTP headers sent with the report (X-Forwarded-For).
	extra   map[string]any
	headers map[string]string
	// last is the freeze and thaw lists control returned for the latest report.
	last struct {
		Freeze []string         `json:"freeze"`
		Thaw   []DeviceThawWork `json:"thaw"`
	}
}

// report records the given devices as held (newer wins for the same device), then reports everything held.
func (f *fakeDeviced) report(devices ...map[string]any) []DeviceWork {
	f.t.Helper()
	if f.devices == nil {
		f.devices = map[string]map[string]any{}
	}
	for _, d := range devices {
		f.devices[d["deviceId"].(string)] = d
	}
	all := []map[string]any{}
	for _, d := range f.devices {
		all = append(all, d)
	}
	slots := f.slots
	if slots == 0 {
		slots = 4
	}
	body := map[string]any{
		"kind": "mac", "address": "203.0.113.7", "sshUser": "m1", "platforms": []string{"android", "ios"},
		"slots": map[string]int{"total": slots, "build": f.buildSlots}, "features": f.features, "devices": all,
	}
	for k, v := range f.extra {
		body[k] = v
	}
	raw, _ := json.Marshal(body)
	code, out := f.h.call(f.h.internal, "POST", "/v1/internal/device-hosts/"+f.hostID+"/report", f.h.signer.HostToken(f.hostID), raw, f.headers)
	if code != 200 {
		f.t.Fatalf("deviced report: %d %s", code, out)
	}
	var reply struct {
		Start   []DeviceWork `json:"start"`
		Release []string     `json:"release"`
	}
	if err := json.Unmarshal([]byte(out), &reply); err != nil {
		f.t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &f.last); err != nil {
		f.t.Fatal(err)
	}
	for _, id := range reply.Release {
		delete(f.devices, id)
	}
	return reply.Start
}

// restart is a deviced restart: it released every lease on shutdown and holds nothing.
func (f *fakeDeviced) restart() { f.devices = map[string]map[string]any{} }

// attach provisions a device in the background, waits for control to ask for the boot, reports it ready with sshUser, and returns AttachDevice's result.
func (f *fakeDeviced) attach(ctx context.Context, b *Box, platform, sshUser string) (*Device, string, error) {
	f.t.Helper()
	type result struct {
		d   *Device
		err error
	}
	done := make(chan result, 1)
	go func() {
		d, err := f.h.svc.AttachDevice(ctx, b, platform, "", "")
		done <- result{d, err}
	}()
	var id string
	for deadline := time.Now().Add(10 * time.Second); id == "" && time.Now().Before(deadline); {
		for _, w := range f.report() {
			if w.Platform == platform {
				id = w.DeviceID
			}
		}
		if id == "" {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if id == "" {
		f.t.Fatalf("control never asked to boot %s", platform)
	}
	port := 0
	if platform == PlatformAndroid {
		port = 6001
	}
	f.report(map[string]any{"deviceId": id, "status": "ready", "serial": "SERIAL-" + id, "osVersion": "26.5", "model": "iPhone 17 Pro", "port": port, "sshUser": sshUser})
	r := <-done
	return r.d, id, r.err
}

func TestDeviceAttachUsesTheReportedSSHUser(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pro, _ := seedTenant(t, h.pool, "tenant-devices", PlanPro, 3001)
	h.svc.iosDevicesEnabled = true // this test exercises the iOS path
	h.spare()
	b, err := h.svc.Start(ctx, pro, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.InsertDeviceHost(ctx, "mac-1", DeviceHostMac); err != nil {
		t.Fatal(err)
	}
	dd := &fakeDeviced{t: t, h: h, hostID: "mac-1"}
	dd.report()

	lastAttach := func() DeviceAttachRequest {
		h.boxd.mu.Lock()
		defer h.boxd.mu.Unlock()
		if len(h.boxd.attaches) == 0 {
			t.Fatal("the box did not receive the attach")
		}
		return h.boxd.attaches[len(h.boxd.attaches)-1]
	}
	attachCount := func() int {
		h.boxd.mu.Lock()
		defer h.boxd.mu.Unlock()
		return len(h.boxd.attaches)
	}

	// iOS: the box gets this lease's dedicated user, and the database records it.
	lease := "psbx0123456789abcdef0123"
	d, id, err := dd.attach(ctx, b, PlatformIOS, lease)
	if err != nil {
		t.Fatal(err)
	}
	if got := lastAttach(); got.SSHUser != lease || got.Host != "203.0.113.7" || got.DeviceID != id {
		t.Fatalf("iOS must connect as the lease user: %+v", got)
	}
	if stored, _ := h.store.GetDevice(ctx, id); stored.SSHUser != lease || d.SSHUser != lease {
		t.Fatalf("devices.ssh_user must record the lease user: %q / %q", stored.SSHUser, d.SSHUser)
	}

	// iOS: if an old deviced reports no user, or reports the host's service account, there is no fallback to the shared account: refuse and give the slot back.
	for _, bad := range []string{"", "m1"} {
		before := attachCount()
		_, id, err := dd.attach(ctx, b, PlatformIOS, bad)
		if err == nil || !strings.Contains(err.Error(), "per-lease user") {
			t.Fatalf("iOS reported user %q should be rejected: %v", bad, err)
		}
		if attachCount() != before {
			t.Fatal("the box must not be told to connect a rejected device")
		}
		if stored, _ := h.store.GetDevice(ctx, id); stored.Status != DeviceFailed {
			t.Fatalf("a rejected device must be marked failed and its slot returned: %s", stored.Status)
		}
	}

	// Android: with an old deviced that reports no user, use the host's service account; otherwise use whatever is reported.
	if _, _, err := dd.attach(ctx, b, PlatformAndroid, ""); err != nil {
		t.Fatal(err)
	}
	if got := lastAttach(); got.SSHUser != "m1" || got.RemotePort != 6001 {
		t.Fatalf("Android without a reported user must use the host service account: %+v", got)
	}
	if _, _, err := dd.attach(ctx, b, PlatformAndroid, "m1"); err != nil {
		t.Fatal(err)
	}
	if got := lastAttach(); got.SSHUser != "m1" {
		t.Fatalf("Android must use the reported user: %+v", got)
	}

	host, _ := h.store.GetDeviceHost(ctx, "mac-1")
	if host.SlotsUsed != 3 {
		t.Fatalf("the three attached devices hold slots, the two rejected ones are returned: slots_used=%d", host.SlotsUsed)
	}
}

// The user name ends up in the ssh command inside the box: the database rejects bad characters and a leading -.
func TestDeviceSSHUserColumnRejectsShellCharacters(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pro, _ := seedTenant(t, h.pool, "tenant-devcheck", PlanPro, 3002)
	h.spare()
	b, err := h.svc.Start(ctx, pro, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.InsertDeviceHost(ctx, "mac-2", DeviceHostMac); err != nil {
		t.Fatal(err)
	}
	(&fakeDeviced{t: t, h: h, hostID: "mac-2"}).report()
	for i, bad := range []string{"psbx;id", "a b", "-oProxyCommand", "psbx$(id)", "x\ny", strings.Repeat("a", 65)} {
		d := &Device{ID: NewID(), TenantID: pro.TenantID, BoxID: b.ID, Platform: PlatformIOS, SSHPublicKey: "ssh-ed25519 AAAA"}
		if err := h.store.ClaimDeviceSlot(ctx, d); err != nil {
			t.Fatal(err)
		}
		if err := h.store.MarkDeviceReady(ctx, d.ID, "S", "26.5", "iPhone", bad, 0); err == nil {
			t.Fatalf("#%d %q should be rejected by the database", i, bad)
		}
		if err := h.store.MarkDeviceFailed(ctx, d.ID, "test"); err != nil {
			t.Fatal(err)
		}
	}
	d := &Device{ID: NewID(), TenantID: pro.TenantID, BoxID: b.ID, Platform: PlatformIOS, SSHPublicKey: "ssh-ed25519 AAAA"}
	if err := h.store.ClaimDeviceSlot(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := h.store.MarkDeviceReady(ctx, d.ID, "S", "26.5", "iPhone", "psbx0123456789abcdef0123", 0); err != nil {
		t.Fatalf("a lease user name must be accepted: %v", err)
	}
}

// After deviced or its host restarts, the emulator is gone: control must not keep it ready and keep billing.
func TestReadyDeviceMissingFromReportIsFailed(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pro, _ := seedTenant(t, h.pool, "tenant-device-gone", PlanPro, 3001)
	h.spare()
	b, err := h.svc.Start(ctx, pro, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.InsertDeviceHost(ctx, "mac-1", DeviceHostMac); err != nil {
		t.Fatal(err)
	}
	dd := &fakeDeviced{t: t, h: h, hostID: "mac-1"}
	dd.report()
	_, id, err := dd.attach(ctx, b, PlatformAndroid, "m1")
	if err != nil {
		t.Fatal(err)
	}
	ready := map[string]any{"deviceId": id, "status": "ready", "serial": "SERIAL-" + id, "port": 6001, "sshUser": "m1"}
	dd.report(ready)
	if d, _ := h.store.GetDevice(ctx, id); d.Status != DeviceReady {
		t.Fatalf("a device still being reported must stay ready: %s", d.Status)
	}

	dd.restart()
	dd.report()
	d, _ := h.store.GetDevice(ctx, id)
	if d.Status != DeviceFailed || !strings.Contains(d.FailReason, "no longer has this device") {
		t.Fatalf("a ready device deviced no longer reports must be marked failed: %s %q", d.Status, d.FailReason)
	}
	if host, _ := h.store.GetDeviceHost(ctx, "mac-1"); host.SlotsUsed != 0 {
		t.Fatalf("the slot must be returned: slots_used=%d", host.SlotsUsed)
	}
}

// When no device can be provisioned the error says why: no host for the platform, host offline, or all slots full.
func TestNoDeviceCapacitySaysWhy(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pro, _ := seedTenant(t, h.pool, "tenant-device-capacity", PlanPro, 3003)
	h.spare()
	b, err := h.svc.Start(ctx, pro, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	claim := func() error {
		return h.store.ClaimDeviceSlot(ctx, &Device{ID: NewID(), TenantID: pro.TenantID, BoxID: b.ID, Platform: PlatformAndroid, SSHPublicKey: "ssh-ed25519 AAAA"})
	}
	expect := func(want string) {
		t.Helper()
		err := claim()
		if !errors.Is(err, ErrNoDeviceCapacity) || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %q: %v", want, err)
		}
	}

	expect("no device host serves android")

	if err := h.store.InsertDeviceHost(ctx, "mac-3", DeviceHostMac); err != nil {
		t.Fatal(err)
	}
	(&fakeDeviced{t: t, h: h, hostID: "mac-3"}).report()
	for i := 0; i < 4; i++ {
		if err := claim(); err != nil {
			t.Fatal(err)
		}
	}
	expect("all 4 android device slots are in use")

	if _, err := h.store.MarkStaleDeviceHostsGone(ctx, 0); err != nil {
		t.Fatal(err)
	}
	expect("the android device host is offline (last heartbeat 20")
}
