package boxes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// device_build_test.go — checks iOS build-only leases against real Postgres (skipped without TEST_POSTGRES_URI):
// they are provisioned even when simulator slots are full, without touching phone slots; build slots are counted separately, and when
// full the claim waits a while before returning the reason; leases idle long enough are released.

// shortBuildWait shortens the wait for a build slot and restores it when the test ends.
func shortBuildWait(t *testing.T, wait time.Duration) {
	t.Helper()
	oldWait, oldPoll := buildSlotWait, buildSlotPoll
	buildSlotWait, buildSlotPoll = wait, 50*time.Millisecond
	t.Cleanup(func() { buildSlotWait, buildSlotPoll = oldWait, oldPoll })
}

// useBoxd makes the fake boxd act as this box: it accepts one box's token at a time, so switch before attaching a device to another box.
func (h *harness) useBoxd(b *Box) {
	h.boxd.mu.Lock()
	h.boxd.boxID = b.ID
	h.boxd.claim = &ClaimRequest{BoxID: b.ID, BoxToken: b.BoxToken, TenantID: b.TenantID}
	h.boxd.mu.Unlock()
}

// attachBuild provisions a build-only lease in the background, waits for control to request it (kind build), reports it ready with sshUser,
// and returns AttachIOSBuild's result. If AttachIOSBuild fails first (no slot, etc.) that error is returned.
func (f *fakeDeviced) attachBuild(ctx context.Context, b *Box, sshUser string) (*Device, string, error) {
	f.t.Helper()
	type result struct {
		d   *Device
		err error
	}
	done := make(chan result, 1)
	go func() {
		d, err := f.h.svc.AttachIOSBuild(ctx, b)
		done <- result{d, err}
	}()
	var id string
	for deadline := time.Now().Add(10 * time.Second); id == "" && time.Now().Before(deadline); {
		select {
		case r := <-done:
			return r.d, "", r.err
		default:
		}
		for _, w := range f.report() {
			if w.Kind == DeviceKindBuild {
				if w.Platform != PlatformIOS || w.OSVersion != "" || w.Model != "" {
					f.t.Fatalf("a build-only lease carries only iOS, no version or model: %+v", w)
				}
				id = w.DeviceID
			}
		}
		if id == "" {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if id == "" {
		f.t.Fatal("control never requested the build-only lease")
	}
	f.report(map[string]any{"deviceId": id, "status": "ready", "sshUser": sshUser, "idleSec": 0})
	r := <-done
	return r.d, id, r.err
}

func TestBuildLeaseIgnoresFullSimulatorSlotsAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pro, _ := seedTenant(t, h.pool, "tenant-build-lease", PlanPro, 3201)
	h.svc.iosDevicesEnabled = true
	shortBuildWait(t, 300*time.Millisecond)
	var boxes []*Box
	for i := 0; i < 3; i++ {
		h.spare()
		b, err := h.svc.Start(ctx, pro, StartRequest{})
		if err != nil {
			t.Fatal(err)
		}
		boxes = append(boxes, b)
	}
	recorder, builder, other := boxes[0], boxes[1], boxes[2]
	if err := h.store.InsertDeviceHost(ctx, "mac-1", DeviceHostMac); err != nil {
		t.Fatal(err)
	}
	dd := &fakeDeviced{t: t, h: h, hostID: "mac-1", slots: 2, buildSlots: 1}
	dd.report()

	// Two iPhone simulators fill both slots: there is none for a third.
	h.useBoxd(recorder)
	for i := 0; i < 2; i++ {
		if _, _, err := dd.attach(ctx, recorder, PlatformIOS, fmt.Sprintf("psbx%020x", i+1)); err != nil {
			t.Fatal(err)
		}
	}
	err := h.store.ClaimDeviceSlot(ctx, &Device{ID: NewID(), TenantID: pro.TenantID, BoxID: other.ID, Platform: PlatformIOS, SSHPublicKey: "ssh-ed25519 AAAA"})
	if !errors.Is(err, ErrNoDeviceCapacity) || !strings.Contains(err.Error(), "all 2 ios device slots are in use") {
		t.Fatalf("both simulator slots should be full: %v", err)
	}

	// A build-only lease is still provisioned: the box gets the lease user, no simulator serial, and phone slots are untouched.
	lease := "psbx" + strings.Repeat("b", 20)
	h.useBoxd(builder)
	d, id, err := dd.attachBuild(ctx, builder, lease)
	if err != nil {
		t.Fatal(err)
	}
	if !d.BuildOnly() || d.Status != DeviceReady || d.SSHUser != lease || d.Serial != "" || d.ID != id {
		t.Fatalf("should return a ready build-only lease: %+v", d)
	}
	h.boxd.mu.Lock()
	last := h.boxd.attaches[len(h.boxd.attaches)-1]
	h.boxd.mu.Unlock()
	if last.DeviceID != id || last.Platform != PlatformIOS || last.SSHUser != lease || last.Host != "203.0.113.7" || last.Serial != "" || last.SSHKey == "" {
		t.Fatalf("the box should get this lease's user and key (iOS, no serial): %+v", last)
	}
	if used := h.slotsUsed("mac-1"); used != 2 {
		t.Fatalf("a build-only lease holds no phone slot: slots_used=%d", used)
	}
	if phones, _ := h.store.ListDevicesForBox(ctx, builder.ID); len(phones) != 0 {
		t.Fatalf("phone lists exclude build-only leases (handoff, freezing and takeover concern phones): %+v", phones)
	}
	if leases, _ := h.svc.ListBuildLeasesForBox(ctx, builder.ID); len(leases) != 1 || leases[0].ID != id {
		t.Fatalf("build-only leases should be listed: %+v", leases)
	}
	sts, err := h.svc.DeviceHostStatuses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range sts {
		if st.Platform == PlatformIOS && (!st.TakesBuilds || st.FreeBuildSlots != 0 || st.FreeSlots != 0) {
			t.Fatalf("iOS host status should say it takes build-only leases, with no free build or simulator slots: %+v", st)
		}
	}

	// Build slots are counted separately: when full, wait, then return the reason.
	start := time.Now()
	_, err = h.svc.AttachIOSBuild(ctx, other)
	if !errors.Is(err, ErrNoDeviceCapacity) || !strings.Contains(err.Error(), "all 1 iOS build slots are in use") {
		t.Fatalf("full build slots should return the reason: %v", err)
	}
	if waited := time.Since(start); waited < 250*time.Millisecond {
		t.Fatalf("with full slots it should wait (buildSlotWait) before returning: %s", waited)
	}

	// A box with an iPhone simulator doesn't need a build-only lease: psbx-ios can already build on that Mac.
	_, err = h.svc.AttachIOSBuild(ctx, recorder)
	var ue *UserError
	if !errors.As(err, &ue) || ue.Status != http.StatusConflict || !strings.Contains(err.Error(), "already has an iPhone simulator") {
		t.Fatalf("a box with a simulator should be rejected: %v", err)
	}
	// A build-only lease has no simulator to restart.
	if _, err := h.svc.RestartDeviceFor(ctx, builder, id); err == nil || !strings.Contains(err.Error(), "nothing to restart") {
		t.Fatalf("a build-only lease can't restart: %v", err)
	}

	// After release the slot frees up and the next box gets it; phone slots stay at two.
	if err := h.svc.ReleaseDeviceFor(ctx, builder, id); err != nil {
		t.Fatal(err)
	}
	if got := h.device(id); got.Status != DeviceReleased {
		t.Fatalf("should be released: %s", got.Status)
	}
	h.useBoxd(other)
	if _, _, err := dd.attachBuild(ctx, other, "psbx"+strings.Repeat("c", 20)); err != nil {
		t.Fatalf("should be provisioned once the slot frees up: %v", err)
	}
	if used := h.slotsUsed("mac-1"); used != 2 {
		t.Fatalf("releasing a build-only lease must not touch phone slots: slots_used=%d", used)
	}
}

// The same box asks again: the old lease is released and replaced (control keeps no private key, so a new key is the only way to be sure the box can connect).
func TestBuildLeaseAttachAgainReplacesItAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pro, _ := seedTenant(t, h.pool, "tenant-build-again", PlanPro, 3202)
	h.svc.iosDevicesEnabled = true
	h.spare()
	b, err := h.svc.Start(ctx, pro, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.InsertDeviceHost(ctx, "mac-1", DeviceHostMac); err != nil {
		t.Fatal(err)
	}
	dd := &fakeDeviced{t: t, h: h, hostID: "mac-1", slots: 2, buildSlots: 1}
	dd.report()
	_, first, err := dd.attachBuild(ctx, b, "psbx"+strings.Repeat("d", 20))
	if err != nil {
		t.Fatal(err)
	}
	_, second, err := dd.attachBuild(ctx, b, "psbx"+strings.Repeat("e", 20))
	if err != nil {
		t.Fatalf("the same box asking again should get a replacement even with one slot: %v", err)
	}
	if first == second || h.device(first).Status != DeviceReleased || h.device(second).Status != DeviceReady {
		t.Fatalf("old should be released, new ready: %s %s / %s %s", first, h.device(first).Status, second, h.device(second).Status)
	}
	h.boxd.mu.Lock()
	detached := len(h.boxd.detaches) > 0 && h.boxd.detaches[len(h.boxd.detaches)-1] == first
	h.boxd.mu.Unlock()
	if !detached {
		t.Fatal("the box should be told to remove the old key")
	}
}

// Build-only leases deviced reports idle long enough (no box connected) are released by the reap loop; leases in use are left alone.
func TestIdleBuildLeaseIsReleasedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pro, _ := seedTenant(t, h.pool, "tenant-build-idle", PlanPro, 3203)
	h.svc.iosDevicesEnabled = true
	h.spare()
	b, err := h.svc.Start(ctx, pro, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.InsertDeviceHost(ctx, "mac-1", DeviceHostMac); err != nil {
		t.Fatal(err)
	}
	dd := &fakeDeviced{t: t, h: h, hostID: "mac-1", slots: 2, buildSlots: 1}
	dd.report()
	lease := "psbx" + strings.Repeat("f", 20)
	_, id, err := dd.attachBuild(ctx, b, lease)
	if err != nil {
		t.Fatal(err)
	}

	dd.report(map[string]any{"deviceId": id, "status": "ready", "sshUser": lease, "idleSec": int((buildLeaseIdleRelease - time.Minute).Seconds())})
	NewReaper(h.svc).Once(ctx)
	if got := h.device(id); got.Status != DeviceReady {
		t.Fatalf("must not release before idle long enough: %s", got.Status)
	}

	dd.report(map[string]any{"deviceId": id, "status": "ready", "sshUser": lease, "idleSec": int(buildLeaseIdleRelease.Seconds()) + 1})
	NewReaper(h.svc).Once(ctx)
	if got := h.device(id); got.Status != DeviceReleased {
		t.Fatalf("should be released once idle long enough: %s", got.Status)
	}
	h.boxd.mu.Lock()
	detached := len(h.boxd.detaches) == 1 && h.boxd.detaches[0] == id
	h.boxd.mu.Unlock()
	if !detached {
		t.Fatal("boxd should be told to remove the key while the box is awake")
	}
	dd.report()
	if _, ok := dd.devices[id]; ok {
		t.Fatal("deviced should get release on its next round")
	}
}

// When no build-only lease can be provisioned, the error says why: no host takes them, the host is offline, or all slots are full.
func TestNoBuildCapacitySaysWhyAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pro, _ := seedTenant(t, h.pool, "tenant-build-capacity", PlanPro, 3204)
	h.spare()
	b, err := h.svc.Start(ctx, pro, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	claim := func() error {
		return h.store.ClaimDeviceSlot(ctx, &Device{ID: NewID(), TenantID: pro.TenantID, BoxID: b.ID, Kind: DeviceKindBuild, SSHPublicKey: "ssh-ed25519 AAAA"})
	}
	expect := func(want string) {
		t.Helper()
		err := claim()
		if !errors.Is(err, ErrNoDeviceCapacity) || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %q: %v", want, err)
		}
	}

	expect("no iOS device host takes build-only leases")
	if err := h.store.InsertDeviceHost(ctx, "mac-1", DeviceHostMac); err != nil {
		t.Fatal(err)
	}
	dd := &fakeDeviced{t: t, h: h, hostID: "mac-1", slots: 2}
	dd.report()
	expect("no iOS device host takes build-only leases") // a deviced that doesn't report build slots

	dd.buildSlots = 1
	dd.report()
	if err := claim(); err != nil {
		t.Fatal(err)
	}
	var full *errBuildSlotsFull
	if err := claim(); !errors.As(err, &full) || !strings.Contains(err.Error(), "all 1 iOS build slots are in use") {
		t.Fatalf("full slots should return errBuildSlotsFull: %v", err)
	}
	if used := h.slotsUsed("mac-1"); used != 0 {
		t.Fatalf("a build-only lease holds no phone slot: slots_used=%d", used)
	}

	if _, err := h.store.MarkStaleDeviceHostsGone(ctx, 0); err != nil {
		t.Fatal(err)
	}
	expect("the iOS device host is offline")
}
