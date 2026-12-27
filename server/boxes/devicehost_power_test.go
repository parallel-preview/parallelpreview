package boxes

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// devicehost_power_test.go — checks against real Postgres that device hosts stop while idle and start again when needed (skipped without TEST_POSTGRES_URI).

// fakeDevicePower records starts and stops; StartHost returns startErrFor[hostID], else startErr (nil means the start succeeded).
type fakeDevicePower struct {
	mu          sync.Mutex
	starts      []string
	stops       []string
	startErr    error
	startErrFor map[string]error
	stopErr     error
}

func (f *fakeDevicePower) StartHost(_ context.Context, hostID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, hostID)
	if err, ok := f.startErrFor[hostID]; ok {
		return err
	}
	return f.startErr
}

func (f *fakeDevicePower) StopHost(_ context.Context, instanceID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops = append(f.stops, instanceID)
	return f.stopErr
}

func (f *fakeDevicePower) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.starts), len(f.stops)
}

func (h *harness) deviceHostState(hostID string) string {
	h.t.Helper()
	host, err := h.store.GetDeviceHost(context.Background(), hostID)
	if err != nil {
		h.t.Fatal(err)
	}
	return host.State
}

// After the device host pool (hosted version) stops an idle host: heartbeats during shutdown must not flip it back to ready, the reaper doesn't
// mark it gone, and list still counts it online; the next attach starts it, and after check-in a phone is provisioned as usual.
func TestStoppedDeviceHostStaysStoppedAndAttachWakesItAgainstPostgres(t *testing.T) {
	old := deviceHostWakePoll
	deviceHostWakePoll = 100 * time.Millisecond
	defer func() { deviceHostWakePoll = old }()

	h := newHarness(t)
	ctx := context.Background()
	pro, _ := seedTenant(t, h.pool, "tenant-device-power", PlanPro, 3201)
	h.spare()
	b, err := h.svc.Start(ctx, pro, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.InsertDeviceHost(ctx, "dh-power", DeviceHostMetal); err != nil {
		t.Fatal(err)
	}
	dd := &fakeDeviced{t: t, h: h, hostID: "dh-power", slots: 2}
	dd.report()

	// Idle stop: it can be marked stopped only with no slot-holding phones and no phone activity within quiet
	if slept, err := h.store.SleepDeviceHost(ctx, "dh-power", 15*time.Minute); err != nil || !slept || h.deviceHostState("dh-power") != DeviceHostStopped {
		t.Fatalf("an idle host should be markable stopped: %v %v %s", slept, err, h.deviceHostState("dh-power"))
	}

	// deviced's last heartbeat during shutdown: still stopped; the reaper doesn't mark it gone when heartbeats stop
	dd.report()
	if _, err := h.store.MarkStaleDeviceHostsGone(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if st := h.deviceHostState("dh-power"); st != DeviceHostStopped {
		t.Fatalf("a stopping host must not turn ready or gone: %s", st)
	}
	st, err := h.svc.DeviceHostStatuses(ctx)
	if err != nil || len(st) == 0 || !st[0].Online || !st[0].Stopped || st[0].FreeSlots != 2 {
		t.Fatalf("a stopped host counts as online in list, with free slots, marked stopped: %+v %v", st, err)
	}

	// A control without idle stop (no DeviceHostPower): return the error as is instead of waiting
	err = h.store.ClaimDeviceSlot(ctx, &Device{ID: NewID(), TenantID: pro.TenantID, BoxID: b.ID, Platform: PlatformAndroid, SSHPublicKey: "ssh-ed25519 AAAA"})
	if !errors.Is(err, ErrNoDeviceCapacity) || !strings.Contains(err.Error(), "stopped while unused") {
		t.Fatalf("when a stopped host can't provision, the error should say it is stopped and starting: %v", err)
	}

	// Someone attaches: start it (once), deviced checks in and it turns ready, provisioned as usual
	fp := &fakeDevicePower{}
	h.svc.deviceHostPower = fp
	d, _, err := dd.attach(ctx, b, PlatformAndroid, "psbxdev")
	if err != nil || d == nil || d.Status != DeviceReady {
		t.Fatalf("attach should wait for the host to start and then provision: %+v %v", d, err)
	}
	if starts, _ := fp.counts(); starts < 1 || fp.starts[0] != "dh-power" {
		t.Fatalf("dh-power should be started: %v", fp.starts)
	}
	if st := h.deviceHostState("dh-power"); st != HostReady {
		t.Fatalf("should turn ready after check-in: %s", st)
	}

	// A phone in use, or one just released (activity within quiet), prevents marking it stopped
	if slept, err := h.store.SleepDeviceHost(ctx, "dh-power", 15*time.Minute); err != nil || slept {
		t.Fatalf("must not stop with a phone in use: %v %v", slept, err)
	}
	if err := h.svc.ReleaseDeviceFor(ctx, b, d.ID); err != nil {
		t.Fatal(err)
	}
	if slept, err := h.store.SleepDeviceHost(ctx, "dh-power", 15*time.Minute); err != nil || slept || h.deviceHostState("dh-power") != HostReady {
		t.Fatalf("a host with recent phone activity should wait out quiet before stopping: %v %v %s", slept, err, h.deviceHostState("dh-power"))
	}
}

// The phone's host is stopped when the box resumes: the box resumes anyway and the host is started; after it checks in the reap loop thaws the phone.
func TestFrozenDeviceOnAStoppedHostWakesItAgainstPostgres(t *testing.T) {
	h, b, dd, d := freezeHarness(t, "tenant-device-wake-thaw", 3203, 4)
	ctx := context.Background()
	freezeDevice(t, h, b, dd, d)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("box should be frozen: %s", st)
	}
	h.sql(`UPDATE device_hosts SET state = 'stopped' WHERE host_id = 'dh-freeze'`)
	fp := &fakeDevicePower{}
	h.svc.deviceHostPower = fp

	cur, _ := h.store.Get(ctx, b.ID)
	if err := h.svc.ready(ctx, cur); err != nil {
		t.Fatalf("a stopped host must not block the box from resuming: %v", err)
	}
	if got := h.device(d.ID); got.Status != DeviceFrozen {
		t.Fatalf("the phone stays frozen until the host is up: %s", got.Status)
	}
	if starts, _ := fp.counts(); starts != 1 || h.deviceHostState("dh-freeze") != DeviceHostWaking {
		t.Fatalf("the phone's host should be started: starts=%d state=%s", starts, h.deviceHostState("dh-freeze"))
	}

	// deviced starts and checks in (thawWith reports every round) → ready; the reap loop (box recently used) thaws the phone
	keys := thawWith(t, dd, d.ID, 6007)
	for deadline := time.Now().Add(5 * time.Second); h.deviceHostState("dh-freeze") != HostReady && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	h.sql(`UPDATE boxes SET last_used_at = now() WHERE id = $1`, b.ID)
	NewReaper(h.svc).Once(ctx)
	if k, ok := <-keys; !ok || k == "" {
		t.Fatalf("the phone should be thawed once the host is up")
	}
	for deadline := time.Now().Add(10 * time.Second); h.device(d.ID).Status != DeviceReady && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
	}
	if got := h.device(d.ID); got.Status != DeviceReady {
		t.Fatalf("the phone should be thawed: %s", got.Status)
	}
}
