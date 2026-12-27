package boxes

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// devicehost_replace_test.go — checks device hosts that cannot start or went silent against real Postgres: which host is woken, start
// refusals, and hosts marked gone (skipped without TEST_POSTGRES_URI).

// replaceHarness starts a box (phones must belong to a box) and n Android device hosts that have checked in.
func replaceHarness(t *testing.T, name string, ghID int64, hostIDs ...string) (*harness, *Box) {
	t.Helper()
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, name, PlanPro, ghID)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range hostIDs {
		if err := h.store.InsertDeviceHost(ctx, id, DeviceHostMetal); err != nil {
			t.Fatal(err)
		}
		reportAndroid(t, h.store, id)
	}
	return h, b
}

// frozenDeviceOn puts a frozen phone (no slot) on hostID.
func frozenDeviceOn(h *harness, b *Box, hostID string) string {
	id := NewID()
	h.sql(`INSERT INTO devices (id, tenant_id, box_id, host_id, platform, status, frozen_at) VALUES ($1, $2, $3, $4, 'android', 'frozen', now())`,
		id, b.TenantID, b.ID, hostID)
	return id
}

// Waking: attach wakes one host, with previously refused ones last; a refusal is recorded and the next host is tried; thawing a frozen phone
// wakes only the host holding it. Check-in clears the refusal mark; a host that still can't start after 15 minutes with no other online fires the offline alert.
func TestWakeDeviceHostsPicksOneAndSkipsHostsThatCannotStartAgainstPostgres(t *testing.T) {
	h, _ := replaceHarness(t, "tenant-device-host-wake", 3303, "dh-a", "dh-b")
	ctx := context.Background()
	h.sql(`UPDATE device_hosts SET state = 'stopped'`)
	h.sql(`UPDATE device_hosts SET start_failed_at = now() - interval '5 minutes' WHERE host_id = 'dh-a'`)
	fp := &fakeDevicePower{}
	h.svc.deviceHostPower = fp

	h.svc.wakeDeviceHosts(ctx, PlatformAndroid, "", true)
	if strings.Join(fp.starts, ",") != "dh-b" || h.deviceHostState("dh-b") != DeviceHostWaking || h.deviceHostState("dh-a") != DeviceHostStopped {
		t.Fatalf("attach should wake only the host never refused: starts=%v a=%s b=%s", fp.starts, h.deviceHostState("dh-a"), h.deviceHostState("dh-b"))
	}

	// dh-b is refused too: record it and try dh-a (its refusal is over a minute old, so retry)
	h.sql(`UPDATE device_hosts SET state = 'stopped' WHERE host_id = 'dh-b'`)
	fp.starts = nil
	fp.startErrFor = map[string]error{"dh-b": fmt.Errorf("%w: no capacity", ErrDeviceHostCannotStart)}
	h.svc.wakeDeviceHosts(ctx, PlatformAndroid, "", true)
	if strings.Join(fp.starts, ",") != "dh-b,dh-a" {
		t.Fatalf("a refusal should move on to the next host: %v", fp.starts)
	}
	if host, _ := h.store.GetDeviceHost(ctx, "dh-b"); host.StartFailedAt == nil {
		t.Fatal("a refusal should be recorded on the host so the host pool launches a replacement")
	}
	if host, _ := h.store.GetDeviceHost(ctx, "dh-a"); host.StartFailedAt != nil {
		t.Fatal("a host that started this time should have its refusal mark cleared")
	}

	// A host refused within the last minute isn't retried; thawing a frozen phone wakes only its host
	fp.starts = nil
	h.sql(`UPDATE device_hosts SET state = 'stopped'`)
	h.svc.wakeDeviceHosts(ctx, PlatformAndroid, "dh-b", true)
	if len(fp.starts) != 0 {
		t.Fatalf("a host refused within the last minute must not be retried: %v", fp.starts)
	}
	h.sql(`UPDATE device_hosts SET start_failed_at = now() - interval '2 minutes' WHERE host_id = 'dh-b'`)
	h.svc.wakeDeviceHosts(ctx, PlatformAndroid, "dh-b", true)
	if strings.Join(fp.starts, ",") != "dh-b" {
		t.Fatalf("thawing a frozen phone should wake only its host: %v", fp.starts)
	}

	// Started and checked in: mark cleared
	h.sql(`UPDATE device_hosts SET state = 'waking' WHERE host_id = 'dh-b'`)
	reportAndroid(t, h.store, "dh-b")
	if host, _ := h.store.GetDeviceHost(ctx, "dh-b"); host.State != HostReady || host.StartFailedAt != nil {
		t.Fatalf("after check-in it should be ready with the refusal mark cleared: %+v", host)
	}

	// Offline alert: dh-a stopped and refused for 20 minutes, dh-b gone → no Android host online, so it fires
	h.sql(`UPDATE device_hosts SET state = 'gone', last_heartbeat_at = now() - interval '30 minutes' WHERE host_id = 'dh-b'`)
	h.sql(`UPDATE device_hosts SET state = 'stopped', start_failed_at = now() - interval '20 minutes', last_heartbeat_at = now() - interval '40 minutes' WHERE host_id = 'dh-a'`)
	var lines []string
	w := NewDeviceHostWatch(h.store, false)
	w.logf = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	if err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "ALERT no android device host") {
		t.Fatalf("should fire after 15 minutes unable to start with no other host online: %q", lines)
	}
	// A recent refusal (host pool is replacing it) still counts as online; no alert
	lines = nil
	h.sql(`UPDATE device_hosts SET start_failed_at = now() - interval '3 minutes' WHERE host_id = 'dh-a'`)
	w2 := NewDeviceHostWatch(h.store, false)
	w2.logf = w.logf
	if err := w2.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 0 {
		t.Fatalf("a recently refused host still counts as online: %q", lines)
	}
}

// reportAndroid makes this Android device host check in once (with no features).
func reportAndroid(t *testing.T, store *Store, hostID string) {
	t.Helper()
	if err := store.UpsertDeviceHost(context.Background(), hostID, DeviceHostReportInput{
		Kind: DeviceHostMetal, Address: "10.61.31.200", SSHUser: "psbxdev", Platforms: []string{PlatformAndroid}, SlotsTotal: 2, Report: map[string]any{},
	}); err != nil {
		t.Fatal(err)
	}
}

// A pool host whose machine stopped on its own goes like any other: once its heartbeats are past the deadline the reaper marks it gone and
// fails its phones, frozen ones too (launching a replacement is the hosted version's device host pool's job).
func TestReaperMarksSilentPoolDeviceHostGoneAgainstPostgres(t *testing.T) {
	h, b := replaceHarness(t, "tenant-device-host-down", 3305, "dh-down")
	ctx := context.Background()
	h.sql(`UPDATE device_hosts SET last_heartbeat_at = now() - interval '2 minutes' WHERE host_id = 'dh-down'`)
	dev := frozenDeviceOn(h, b, "dh-down")
	ids, err := h.store.MarkStaleDeviceHostsGone(ctx, deviceHostHeartbeatDeadline)
	if err != nil || len(ids) != 1 || ids[0] != dev || h.deviceHostState("dh-down") != HostGone {
		t.Fatalf("a host silent past the deadline should be gone and its phones failed: %v %v %s", ids, err, h.deviceHostState("dh-down"))
	}
}
