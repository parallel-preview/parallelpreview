package boxes

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// device_service.go — implements sandbox_device: provisions an emulator for a box, waits for deviced to boot it,
// then has boxd open a tunnel to it. Boxes have no /dev/kvm, so emulators can only run on a device host.

const (
	// deviced polls every few seconds and an Android emulator cold-boots in about 20s; three minutes leaves room for an iOS simulator's first boot.
	deviceReadyTimeout = 3 * time.Minute
	// A new iPhone means creating a macOS user and a simulator and booting it for the first time (one to four minutes); deviced itself waits up to 5 minutes for the boot.
	deviceReadyTimeoutIOS = 6 * time.Minute
	// Thawing: Android loads a snapshot, iOS boots the simulator (first-boot work is already done), so it is faster than a new device; allow up to the iOS boot limit.
	deviceThawTimeout = 5 * time.Minute
	// deviceAttachClaim: the longest a reattach claim is held (boot plus boxd attach); it expires on its own if the task finishing it dies midway.
	deviceAttachClaim  = deviceThawTimeout + time.Minute
	devicePollInterval = 2 * time.Second
	// Time from waking an idle-stopped device host until deviced reports in (typically ~13s: the disk is kept, so booting does not re-read the AMI); the margin covers occasional slow starts.
	deviceHostWakeTimeout = 6 * time.Minute
	// While a host is waking, re-check this often that the machine is actually starting (so hosts that were still stopping when woken, or were stopped midway, still come up).
	deviceHostWakeRecheck = 20 * time.Second
	// The box-side port falls in adb's emulator range (odd ports 5554-5584),
	// so `adb devices` in the box shows emulator-5554, exactly like a locally started emulator.
	deviceLocalPortBase = 5555
	maxDevicesPerBox    = 4
	// A build-only lease only creates a user on the Mac and enables SSH (no simulator), which takes a dozen seconds or so.
	buildLeaseReadyTimeout = 2 * time.Minute
	// buildLeaseIdleRelease: a build-only lease with no box connection for this long is released so the slot goes to the next build (from deviced's idleSec).
	// psbx-ios keeps its SSH master connection for 2 minutes after last use, so in practice this is about 12 minutes after the last use.
	buildLeaseIdleRelease = 10 * time.Minute
)

// deviceHostWakePoll: how often to retry the claim while waiting for a stopped device host to boot (shortened in tests).
var deviceHostWakePoll = 3 * time.Second

// buildSlotWait: how long attach waits when all build-only slots are in use before returning no device capacity; buildSlotPoll is the retry interval (both shortened in tests).
var (
	buildSlotWait = 3 * time.Minute
	buildSlotPoll = 5 * time.Second
)

var ErrTooManyDevices = fmt.Errorf("a box can have at most %d devices attached; release one with sandbox_device release first", maxDevicesPerBox)

// AttachDevice provisions a device for the box and connects it. It blocks the caller until the device is usable or the wait times out.
func (s *Service) AttachDevice(ctx context.Context, b *Box, platform, osVersion, model string) (*Device, error) {
	if !ValidPlatform(platform) {
		return nil, fmt.Errorf("platform must be android or ios")
	}
	if platform == "ios" && !s.iosDevicesEnabled {
		return nil, userErr(400, "iOS devices are not available yet; use platform \"android\"")
	}
	// Thaw before provisioning: a frozen box cannot connect a tunnel, so booting an emulator first would be wasted.
	if err := s.ready(ctx, b); err != nil {
		return nil, err
	}
	// Frozen devices still belong to this box: they come back with it, so they count toward the device limit and box-side ports.
	existing, err := s.store.ListOpenDevicesForBox(ctx, b.ID)
	if err != nil {
		return nil, err
	}
	if len(existing) >= maxDevicesPerBox {
		return nil, ErrTooManyDevices
	}

	priv, pub, err := newLeaseKey()
	if err != nil {
		return nil, err
	}
	d := &Device{
		ID: NewID(), TenantID: b.TenantID, BoxID: b.ID, Platform: platform,
		OSVersion: osVersion, Model: model, SSHPublicKey: pub, BoxPort: freeBoxPort(existing),
	}
	if err := s.store.ClaimDeviceSlot(ctx, d); err != nil {
		var asleep *deviceHostAsleepError
		if !errors.As(err, &asleep) || s.deviceHostPower == nil {
			return nil, err
		}
		// The host for this platform was stopped while unused: wake it and claim once it reports in.
		if err := s.claimAfterWake(ctx, d); err != nil {
			return nil, err
		}
	}

	timeout := deviceReadyTimeout
	if platform == PlatformIOS {
		timeout = deviceReadyTimeoutIOS
	}
	ready, err := s.waitDeviceReady(ctx, d.ID, timeout)
	if err != nil {
		// If it did not boot, give the slot back, otherwise it stays occupied.
		if rerr := s.store.MarkDeviceFailed(context.WithoutCancel(ctx), d.ID, err.Error()); rerr != nil && !errors.Is(rerr, ErrNotFound) {
			log.Printf("[devices] failed to release %s that did not boot: %v", d.ID, rerr)
		}
		return nil, err
	}
	// A host has one system image (Android) or a few runtimes (iOS): if the booted version is not the requested one, release it and return an error
	// rather than silently handing over another version (asking for Android 16 and getting 15 leaves newer WebView behaviour untested). Newer deviced rejects this before booting.
	if !osVersionMatches(platform, osVersion, ready.OSVersion) {
		msg := fmt.Sprintf("osVersion %s is not available: the %s device host has %s; attach without osVersion to use it",
			osVersion, platform, describeOSVersion(platform, ready.OSVersion))
		if rerr := s.store.MarkDeviceFailed(context.WithoutCancel(ctx), d.ID, msg); rerr != nil && !errors.Is(rerr, ErrNotFound) {
			log.Printf("[devices] failed to release %s with mismatched OS version: %v", d.ID, rerr)
		}
		return nil, userErr(400, "%s", msg)
	}
	return s.connectDevice(ctx, b, ready, priv)
}

// claimAfterWake wakes this platform's stopped device host and retries the claim every few seconds until it succeeds (attach progress shows "starting the device host").
func (s *Service) claimAfterWake(ctx context.Context, d *Device) error {
	start := time.Now()
	if progress, _ := ctx.Value(deviceProgressKey{}).(func(string, time.Duration)); progress != nil {
		progress("starting the device host", 0)
	}
	var lastCheck time.Time
	for {
		recheck := time.Since(lastCheck) >= deviceHostWakeRecheck
		if recheck {
			lastCheck = time.Now()
		}
		s.wakeDeviceHosts(ctx, d.Platform, "", recheck)
		err := s.store.ClaimDeviceSlot(ctx, d)
		if err == nil {
			log.Printf("[devices] %s waited %s for the device host to boot, then got %s", d.ID, time.Since(start).Round(time.Second), d.HostID)
			return nil
		}
		var asleep *deviceHostAsleepError
		if !errors.As(err, &asleep) {
			return err
		}
		if time.Since(start) > deviceHostWakeTimeout {
			return fmt.Errorf("%w: the %s device host was stopped while unused and did not come back within %s; try again later", ErrNoDeviceCapacity, d.Platform, deviceHostWakeTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(deviceHostWakePoll):
		}
	}
}

// AttachIOSBuild gives the box an iOS build-only lease: a dedicated macOS user on the Mac (isolated like an iPhone simulator lease).
// The box gets psbx-ios sync and xcodebuild, with no simulator and no simulator slot; concurrency is limited separately by the build slot count deviced reports.
// Not provisioned if the box has an iPhone simulator: psbx-ios can already build on that Mac. An existing ready lease is released and replaced:
// control keeps no private keys and another psbx-ios may have overwritten the old key in the box, so a new lease is the only sure way to connect.
// When all slots are in use it waits up to buildSlotWait (visible in attach progress) before returning no device capacity.
func (s *Service) AttachIOSBuild(ctx context.Context, b *Box) (*Device, error) {
	if !s.iosDevicesEnabled {
		return nil, userErr(400, "iOS devices are not available yet; use platform \"android\"")
	}
	if err := s.ready(ctx, b); err != nil {
		return nil, err
	}
	phones, err := s.store.ListOpenDevicesForBox(ctx, b.ID)
	if err != nil {
		return nil, err
	}
	for _, d := range phones {
		if d.Platform == PlatformIOS && d.Status != DeviceFrozen && d.Status != DeviceFreezing {
			return nil, userErr(409, "this box already has an iPhone simulator (%s): psbx-ios builds on its Mac already, no build-only lease needed", d.ID)
		}
	}
	leases, err := s.store.ListBuildLeasesForBox(ctx, b.ID, s.now())
	if err != nil {
		return nil, err
	}
	for _, d := range leases {
		switch d.Status {
		case DeviceStarting:
			return nil, userErr(409, "a build-only lease for this box is still being set up (%s); wait for that attach to return", d.ID)
		case DeviceReady:
			if err := s.ReleaseDeviceFor(ctx, b, d.ID); err != nil && !errors.Is(err, ErrNotFound) {
				return nil, err
			}
			log.Printf("[devices] box %s wants another build-only lease: replacing old %s", b.ID, d.ID)
		}
	}

	priv, pub, err := newLeaseKey()
	if err != nil {
		return nil, err
	}
	d := &Device{ID: NewID(), TenantID: b.TenantID, BoxID: b.ID, Kind: DeviceKindBuild, Platform: PlatformIOS, SSHPublicKey: pub}
	if err := s.claimBuildSlotWaiting(ctx, d); err != nil {
		return nil, err
	}
	ready, err := s.waitDeviceReady(ctx, d.ID, buildLeaseReadyTimeout)
	if err != nil {
		if rerr := s.store.MarkDeviceFailed(context.WithoutCancel(ctx), d.ID, err.Error()); rerr != nil && !errors.Is(rerr, ErrNotFound) {
			log.Printf("[devices] failed to release build-only lease %s that did not come up: %v", d.ID, rerr)
		}
		return nil, err
	}
	return s.connectDevice(ctx, b, ready, priv)
}

// claimBuildSlotWaiting claims a build-only slot; if all are in use it retries every buildSlotPoll for up to buildSlotWait.
// It returns immediately when no host takes this kind of lease or the host is offline.
func (s *Service) claimBuildSlotWaiting(ctx context.Context, d *Device) error {
	start := time.Now()
	progress, _ := ctx.Value(deviceProgressKey{}).(func(string, time.Duration))
	for {
		err := s.store.ClaimDeviceSlot(ctx, d)
		var full *errBuildSlotsFull
		if err == nil || !errors.As(err, &full) || time.Since(start) >= buildSlotWait {
			return err
		}
		if progress != nil {
			progress(fmt.Sprintf("waiting for a free iOS build slot (%d in use)", full.used), time.Since(start))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(buildSlotPoll):
		}
	}
}

// ReleaseIdleBuildLeases is called by the reap loop: build-only leases that deviced reports have had no box connection for buildLeaseIdleRelease are released, freeing the slot for the next build.
// Leases on frozen or stopped boxes are released too, without waking the box; if the box is awake, boxd removes the key. The work/ directory and build cache on the Mac are deleted with the lease user.
func (s *Service) ReleaseIdleBuildLeases(ctx context.Context) {
	leases, err := s.store.ListReadyBuildLeases(ctx)
	if err != nil {
		log.Printf("[devices] failed to list build-only leases: %v", err)
		return
	}
	if len(leases) == 0 {
		return
	}
	reports := s.DeviceReports(ctx, leases)
	for _, d := range leases {
		rd, ok := reports[d.ID]
		if !ok || rd.IdleSec == nil || time.Duration(*rd.IdleSec)*time.Second < buildLeaseIdleRelease {
			continue
		}
		if b, err := s.store.Get(ctx, d.BoxID); err == nil && (b.Status == StatusReady || b.Status == StatusTakeover) {
			dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			if err := s.boxd.DeviceDetach(dctx, b, b.BoxToken, d.ID); err != nil {
				log.Printf("[devices] box %s failed to detach build-only lease %s (releasing anyway): %v", b.ID, d.ID, err)
			}
			cancel()
		}
		if err := s.store.ReleaseDevice(ctx, d.ID); err != nil {
			if !errors.Is(err, ErrNotFound) {
				log.Printf("[devices] failed to release idle build-only lease %s: %v", d.ID, err)
			}
			continue
		}
		log.Printf("[devices] build-only lease %s (box %s) had no connection for %d seconds, released", d.ID, d.BoxID, *rd.IdleSec)
	}
}

// wakeDeviceHosts wakes this platform's stopped device hosts. With hostID (bringing back a phone frozen on that host) only that host is woken;
// without it (attach) only one is woken: a host already waking is waited for, otherwise the newest one, with hosts whose last start EC2 rejected (no capacity) last.
// The caller that wins stopped→waking asks EC2 to start the machine; the others wait for it to report in.
// On recheck, waking hosts are started again: StartHost is a no-op on a machine already starting, and this brings up hosts that were still stopping when woken.
// A start rejected by EC2 is recorded on the host (the host pool treats it as unable to start and launches a replacement) and attach moves on; rejected hosts are not retried within a minute.
func (s *Service) wakeDeviceHosts(ctx context.Context, platform, hostID string, recheck bool) {
	if s.deviceHostPower == nil {
		return
	}
	hosts, err := s.store.AsleepDeviceHosts(ctx, platform)
	if err != nil {
		log.Printf("[device-hosts] failed to list stopped %s hosts: %v", platform, err)
		return
	}
	for _, h := range wakeOrder(hosts, hostID) {
		if h.StartFailedAt != nil && s.now().Sub(*h.StartFailedAt) < deviceHostStartRetry {
			continue
		}
		switch h.State {
		case DeviceHostStopped:
			won, err := s.store.WakeDeviceHost(ctx, h.HostID)
			if err != nil {
				log.Printf("[device-hosts] failed to mark %s waking: %v", h.HostID, err)
				return
			}
			if !won {
				return // someone else woke it first; wait for it
			}
			log.Printf("[device-hosts] %s needed, starting %s", platform, h.HostID)
		case DeviceHostWaking:
			if !recheck {
				return
			}
		}
		err := s.deviceHostPower.StartHost(ctx, h.HostID)
		if errors.Is(err, ErrDeviceHostCannotStart) {
			if merr := s.store.MarkDeviceHostStartFailed(ctx, h.HostID); merr != nil {
				log.Printf("[device-hosts] failed to record rejected start of %s: %v", h.HostID, merr)
			}
			log.Printf("[device-hosts] %s cannot start; the host pool launches a replacement: %v", h.HostID, err)
			continue
		}
		if err != nil && !errors.Is(err, ErrDeviceHostStopping) {
			log.Printf("[device-hosts] failed to start %s (will retry): %v", h.HostID, err)
		}
		if err == nil && h.StartFailedAt != nil {
			// It started this time: no longer ranked last, and the host pool no longer treats it as unable to start
			if cerr := s.store.ClearDeviceHostStartFailed(ctx, h.HostID); cerr != nil {
				log.Printf("[device-hosts] failed to clear the rejected-start mark on %s: %v", h.HostID, cerr)
			}
		}
		return
	}
}

// deviceHostStartRetry: a host whose start EC2 rejected is not woken again within this long (attach calls every 20s and the reap loop every 30s).
const deviceHostStartRetry = time.Minute

// wakeOrder is the order wakeDeviceHosts tries hosts in. With hostID only that host is returned. For attach: a non-rejected host already waking comes first (just wait for it),
// then other non-rejected hosts, newest first, and finally rejected hosts, earliest rejection first.
func wakeOrder(hosts []*DeviceHost, hostID string) []*DeviceHost {
	if hostID != "" {
		for _, h := range hosts {
			if h.HostID == hostID {
				return []*DeviceHost{h}
			}
		}
		return nil
	}
	out := slices.Clone(hosts)
	rank := func(h *DeviceHost) int {
		switch {
		case h.StartFailedAt != nil:
			return 2
		case h.State == DeviceHostWaking:
			return 0
		}
		return 1
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if ra, rb := rank(a), rank(b); ra != rb {
			return ra < rb
		}
		if a.StartFailedAt != nil && b.StartFailedAt != nil {
			return a.StartFailedAt.Before(*b.StartFailedAt)
		}
		return a.CreatedAt.After(b.CreatedAt)
	})
	return out
}

// androidReleaseOfAPI maps API levels to Android release numbers (the major version of ro.build.version.release, which is what deviced reports).
var androidReleaseOfAPI = map[string]string{
	"28": "9", "29": "10", "30": "11", "31": "12", "32": "12", "33": "13", "34": "14", "35": "15", "36": "16",
}

// osVersionMatches reports whether the osVersion the agent asked for matches what booted. Android accepts an API level (35) or a release (15, 15.0);
// deviced reports the release. iOS accepts 26 or 26.5. Nothing requested or an unknown booted version always matches.
func osVersionMatches(platform, want, got string) bool {
	if want == "" || got == "" {
		return true
	}
	if platform == PlatformIOS {
		return got == want || strings.HasPrefix(got, want+".")
	}
	wantMajor, _, _ := strings.Cut(want, ".")
	gotMajor, _, _ := strings.Cut(got, ".")
	return wantMajor == gotMajor || androidReleaseOfAPI[want] == gotMajor
}

func describeOSVersion(platform, v string) string {
	if platform == PlatformIOS {
		return "iOS " + v
	}
	major, _, _ := strings.Cut(v, ".")
	for api, rel := range androidReleaseOfAPI {
		if rel == major && api != "32" { // 31 and 32 are both 12; report 31
			return "Android " + v + " (API " + api + ")"
		}
	}
	return "Android " + v
}

// freeBoxPort picks the lowest box-side port not used by this box's other devices (5555, 5557, ..., adb's emulator range).
// It cannot be derived from the device count: after a middle device is released, the next one would collide with the last one's port.
func freeBoxPort(existing []*Device) int {
	used := map[int]bool{}
	for i, d := range existing {
		p := d.BoxPort
		if p == 0 {
			p = deviceLocalPortBase + 2*i // rows without a recorded port used the count-based formula
		}
		used[p] = true
	}
	p := deviceLocalPortBase
	for used[p] {
		p += 2
	}
	return p
}

// connectDevice has boxd connect to a booted device (new or thawed) with this lease's private key, and records the serial adb sees in the box.
// If it cannot connect, the device is released: without a working tunnel the box cannot use it, and it would keep holding a billed slot.
func (s *Service) connectDevice(ctx context.Context, b *Box, ready *Device, priv string) (*Device, error) {
	host, err := s.store.GetDeviceHost(ctx, ready.HostID)
	if err != nil {
		return nil, err
	}
	sshUser, err := deviceSSHUser(ready, host)
	if err != nil {
		if rerr := s.store.MarkDeviceFailed(context.WithoutCancel(ctx), ready.ID, err.Error()); rerr != nil && !errors.Is(rerr, ErrNotFound) {
			log.Printf("[devices] failed to release %s: %v", ready.ID, rerr)
		}
		return nil, err
	}
	port := ready.BoxPort
	if port == 0 {
		port = deviceLocalPortBase
	}
	req := DeviceAttachRequest{
		DeviceID: ready.ID, Platform: ready.Platform, Host: host.Address, SSHUser: sshUser,
		SSHKey: priv, RemotePort: ready.DevicePort, LocalPort: port, Serial: ready.Serial,
	}
	att, err := s.boxd.DeviceAttach(ctx, b, b.BoxToken, req)
	if err != nil {
		if s.refreezeForSleepingBox(ctx, b, ready) {
			return nil, fmt.Errorf("the box froze while the device was coming up; the device froze again and is attached when the box thaws: %w", err)
		}
		if rerr := s.store.MarkDeviceFailed(context.WithoutCancel(ctx), ready.ID, "box could not connect: "+err.Error()); rerr != nil && !errors.Is(rerr, ErrNotFound) {
			log.Printf("[devices] failed to release %s that could not connect: %v", ready.ID, rerr)
		}
		return nil, fmt.Errorf("the box could not connect to the device: %w", err)
	}
	// The serial returned to the agent must be the one adb sees in the box; deviced reports the device host's, which does not exist in the box.
	// It is written back so sandbox_device list uses the same name as attach.
	if att.Serial != "" && att.Serial != ready.Serial {
		if err := s.store.SetDeviceSerial(ctx, ready.ID, att.Serial); err != nil {
			log.Printf("[devices] failed to update box-side serial of %s: %v", ready.ID, err)
		}
		ready.Serial = att.Serial
	}
	return ready, nil
}

// FreezeDevice freezes one phone attached to a box that is about to freeze: boxd first tears down the tunnel and screen (the tunnel breaks once frozen anyway,
// and thaw reconnects with a new key), then the device moves to freezing. On its next round deviced saves a snapshot (Android) or shuts down (iOS);
// when it reports frozen the slot is returned and billing stops. Until then the box does not freeze (ListDevicesForBox still shows the device).
func (s *Service) FreezeDevice(ctx context.Context, b *Box, d *Device) error {
	if err := s.boxd.DeviceDetach(ctx, b, b.BoxToken, d.ID); err != nil {
		log.Printf("[devices] before freezing %s, box %s failed to tear down the tunnel (freezing anyway; thaw detaches before reattaching): %v", d.ID, b.ID, err)
	}
	return s.store.MarkDeviceFreezing(ctx, d.ID)
}

// deviceThaw is a frozen phone that has claimed a slot on its original host and waits to come back, plus this thaw's lease private key (the public key is already with deviced).
type deviceThaw struct {
	device *Device
	priv   string
}

// claimFrozenDevices claims a slot on the original host for each frozen phone of the box, installs a new public key and moves it to thawing; deviced starts bringing it back on its next round.
// On thaw this runs before the box turns ready: the reap loop's retryFrozenDevices only looks at frozen phones on ready boxes, so claiming first keeps it out,
// and the two never boot the same phone while this call assumes the other finished and lets commands run before the phone is back.
// Phones whose original host has no free slot stay frozen (the reap loop retries later). iPhones that boot on demand (parkedOnDemand, see device_wake.go) are not started here.
func (s *Service) claimFrozenDevices(ctx context.Context, b *Box) []deviceThaw {
	frozen, err := s.store.ListFrozenDevicesForBox(ctx, b.ID)
	if err != nil {
		log.Printf("[devices] failed to list frozen devices of box %s: %v", b.ID, err)
		return nil
	}
	var out []deviceThaw
	for _, d := range frozen {
		if parkedOnDemand(b, d) {
			continue
		}
		c, err := s.claimFrozenDevice(ctx, b, d)
		if err != nil {
			// Host is starting: the reap loop's retryFrozenDevices brings the phone back once it reports in.
			// ErrNotFound: no longer frozen (claimed by someone else, or released).
			if !errors.Is(err, errDeviceHostStarting) && !errors.Is(err, ErrNotFound) {
				log.Printf("[devices] box %s: %s cannot come back this time: %v", b.ID, d.ID, err)
			}
			continue
		}
		out = append(out, c)
	}
	return out
}

// finishDeviceThaws waits for the claimed phones to come back (Android snapshot load and iOS boot take around half a minute each, waited in parallel), then has boxd attach each one.
// It returns only when all are attached (or released after failing): the caller gets a box with its phones back.
func (s *Service) finishDeviceThaws(ctx context.Context, b *Box, claims []deviceThaw) {
	var wg sync.WaitGroup
	for _, c := range claims {
		wg.Add(1)
		go func(c deviceThaw) {
			defer wg.Done()
			if err := s.finishDeviceThaw(ctx, b, c); err != nil {
				log.Printf("[devices] box %s: %s could not come back: %v", b.ID, c.device.ID, err)
			}
		}(c)
	}
	wg.Wait()
}

func (s *Service) finishDeviceThaw(ctx context.Context, b *Box, c deviceThaw) error {
	d := c.device
	// Attached, failed to come back, failed to connect or refrozen, all end here: the claim is released so WakeState stops counting the phone as coming back.
	defer func() {
		if err := s.store.ReleaseDeviceAttachClaim(context.WithoutCancel(ctx), d.ID); err != nil {
			log.Printf("[devices] failed to release reattach claim of %s: %v", d.ID, err)
		}
	}()
	ready, err := s.waitDeviceReady(ctx, d.ID, deviceThawTimeout)
	if err != nil {
		if rerr := s.store.MarkDeviceFailed(context.WithoutCancel(ctx), d.ID, err.Error()); rerr != nil && !errors.Is(rerr, ErrNotFound) {
			log.Printf("[devices] failed to release %s that could not come back: %v", d.ID, rerr)
		}
		return err
	}
	// The box froze while the phone was coming back: attaching would fail, so freeze the phone again; it comes back when the box wakes.
	if s.refreezeForSleepingBox(ctx, b, ready) {
		return fmt.Errorf("box %s froze while its phone was coming back; the phone froze again", b.ID)
	}
	// It was detached before freezing; if that failed, boxd still holds the old tunnel, so detach again before attaching.
	if err := s.boxd.DeviceDetach(ctx, b, b.BoxToken, d.ID); err == nil {
		log.Printf("[devices] box %s still had the old tunnel for %s; detached it to reconnect", b.ID, d.ID)
	}
	if _, err := s.connectDevice(ctx, b, ready, c.priv); err != nil {
		return err
	}
	// The screen shows the phone again: record it now rather than waiting for the next heartbeat (up to 30s). The app opens the screen once the phone is back, and "no screen" at that point would show an empty view.
	if err := s.store.SetScreenInUse(ctx, b.ID, true); err != nil {
		log.Printf("[devices] box %s failed to record screen in use after reattaching %s: %v", b.ID, d.ID, err)
	}
	log.Printf("[devices] box %s: %s is back from frozen", b.ID, d.ID)
	return nil
}

// refreezeForSleepingBox handles a phone that is up (new or thawed) while the box is no longer awake (frozen, freezing or stopped).
// Failing to connect then means the box is asleep, not that the phone is broken: kept frozen, it comes back when the box wakes, whereas releasing it would lose a handed-over phone.
// It asks deviced to freeze it again (freezing) and returns true; if the box is actually awake or the device is not ready (cannot freeze), it returns false and the caller proceeds as usual.
func (s *Service) refreezeForSleepingBox(ctx context.Context, b *Box, d *Device) bool {
	if d.BuildOnly() {
		return false // a build-only lease has nothing to freeze: release it on failure and attach again when needed
	}
	cur, err := s.store.Get(context.WithoutCancel(ctx), b.ID)
	if err != nil || cur.Status == StatusReady || cur.Status == StatusTakeover {
		return false
	}
	if Final(cur.Status) || cur.Status == StatusStopping {
		return false // the box ended: the phone is released as usual (ReleaseDevicesOfEndedBoxes)
	}
	host, err := s.store.GetDeviceHost(context.WithoutCancel(ctx), d.HostID)
	if err != nil || !host.Has(DeviceHostFeatureFreeze) {
		return false
	}
	if err := s.store.MarkDeviceFreezing(context.WithoutCancel(ctx), d.ID); err != nil {
		log.Printf("[devices] box %s is already %s; failed to refreeze %s: %v", b.ID, cur.Status, d.ID, err)
		return false
	}
	log.Printf("[devices] box %s: before %s came back the box went %s; refreezing %s, it comes back when the box wakes", b.ID, d.ID, cur.Status, d.ID)
	return true
}

// thawDevices brings back and attaches the frozen phones of a box that is ready: the reap loop's retry for phones that stayed frozen for lack of a slot, and a box whose own freeze was called off after its phones froze (awake).
func (s *Service) thawDevices(ctx context.Context, b *Box) {
	s.finishDeviceThaws(ctx, b, s.claimFrozenDevices(ctx, b))
}

// deviceSSHUser picks the user the box SSHes into the device host as: the one deviced reports first; if none (old deviced), Android falls back to the host's service account.
// iOS must use the per-lease user: falling back would share one account across all leases while xcodebuild build scripts run arbitrary code under it,
// so failing to connect is better than falling back.
func deviceSSHUser(d *Device, host *DeviceHost) (string, error) {
	if d.Platform == PlatformIOS {
		if d.SSHUser == "" || d.SSHUser == host.SSHUser {
			return "", fmt.Errorf("iOS device host %s did not report a per-lease user for %s; upgrade deviced (runs as a LaunchDaemon) before attaching iOS devices", host.HostID, d.ID)
		}
		return d.SSHUser, nil
	}
	if d.SSHUser != "" {
		return d.SSHUser, nil
	}
	return host.SSHUser, nil
}

// deviceProgressKey carries attach's progress callback (WithDeviceProgress): called each time deviced reaches a new step while booting.
type deviceProgressKey struct{}

// WithDeviceProgress makes AttachDevice in this ctx call fn at each new step (the stage deviced reports, e.g. booting the simulator);
// MCP sends it as progress: an iPhone's first boot takes minutes, and the agent can see which step it is on.
func WithDeviceProgress(ctx context.Context, fn func(stage string, waited time.Duration)) context.Context {
	return context.WithValue(ctx, deviceProgressKey{}, fn)
}

func (s *Service) waitDeviceReady(ctx context.Context, id string, timeout time.Duration) (*Device, error) {
	start := time.Now()
	deadline := start.Add(timeout)
	progress, _ := ctx.Value(deviceProgressKey{}).(func(string, time.Duration))
	stage := ""
	for {
		d, err := s.store.GetDevice(ctx, id)
		if err != nil {
			return nil, err
		}
		switch d.Status {
		case DeviceReady:
			return d, nil
		case DeviceFailed:
			return nil, fmt.Errorf("the device failed to boot: %s", d.FailReason)
		}
		if rd, ok := s.DeviceReports(ctx, []*Device{d})[d.ID]; ok && rd.Stage != "" && rd.Stage != stage {
			stage = rd.Stage
			if progress != nil {
				progress(stage, time.Since(start))
			}
		}
		if time.Now().After(deadline) {
			if stage != "" {
				return nil, fmt.Errorf("the device did not boot within %s (it was still %s)", timeout, stage)
			}
			return nil, fmt.Errorf("the device did not boot within %s", timeout)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(devicePollInterval):
		}
	}
}

// ReleaseDeviceFor releases one device of the box: boxd tears down the tunnel and scrcpy first, then the slot is returned in the database.
// On its next reconcile deviced sees the device is no longer in the live list and shuts down the emulator and revokes the public key itself.
func (s *Service) ReleaseDeviceFor(ctx context.Context, b *Box, deviceID string) error {
	d, err := s.store.GetDevice(ctx, deviceID)
	if err != nil {
		return err
	}
	if d.BoxID != b.ID || d.TenantID != b.TenantID {
		return ErrNotFound
	}
	// A frozen phone was already detached on the box side (before freezing): no need to thaw the box, let alone bring the phone back, to release it.
	if d.Status == DeviceFrozen {
		return s.store.ReleaseDevice(ctx, deviceID)
	}
	// A build-only lease is just a key on the box side: detach only if the box is awake; do not wake a frozen box for it.
	if d.BuildOnly() {
		if b.Status == StatusReady || b.Status == StatusTakeover {
			if err := s.boxd.DeviceDetach(ctx, b, b.BoxToken, deviceID); err != nil {
				log.Printf("[devices] box %s failed to detach build-only lease %s (releasing anyway): %v", b.ID, deviceID, err)
			}
		}
		return s.store.ReleaseDevice(ctx, deviceID)
	}
	// Devices must be releasable while the box is frozen: thaw it first so boxd cleans up the tunnel and scrcpy.
	if err := s.ready(ctx, b); err != nil {
		log.Printf("[devices] before releasing %s, failed to thaw box %s (releasing anyway): %v", deviceID, b.ID, err)
	}
	if err := s.boxd.DeviceDetach(ctx, b, b.BoxToken, deviceID); err != nil {
		log.Printf("[devices] box %s failed to detach %s (releasing anyway): %v", b.ID, deviceID, err)
	}
	return s.store.ReleaseDevice(ctx, deviceID)
}

// ReleaseDevicesForBox releases all devices of a box when it ends (frozen ones included).
func (s *Service) ReleaseDevicesForBox(ctx context.Context, boxID string) {
	devices, err := s.store.ListOpenDevicesForBox(ctx, boxID)
	if err != nil {
		log.Printf("[devices] failed to list devices of box %s: %v", boxID, err)
		return
	}
	for _, d := range devices {
		if err := s.store.ReleaseDevice(ctx, d.ID); err != nil && !errors.Is(err, ErrNotFound) {
			log.Printf("[devices] failed to release %s: %v", d.ID, err)
		}
	}
}

// ReleaseDevicesOfEndedBoxes is called by the reap loop: every device whose box has ended but which is still held is released.
// A box can end many ways (sandbox_stop, credits running out, spot reclaim, host loss, control restarting midway); if any of them
// misses releasing devices, the emulator keeps holding a device host slot and MeterDevices keeps billing the tenant.
func (s *Service) ReleaseDevicesOfEndedBoxes(ctx context.Context) {
	devices, err := s.store.ListDevicesOfEndedBoxes(ctx)
	if err != nil {
		log.Printf("[devices] failed to list devices of ended boxes: %v", err)
		return
	}
	for _, d := range devices {
		if err := s.store.ReleaseDevice(ctx, d.ID); err != nil && !errors.Is(err, ErrNotFound) {
			log.Printf("[devices] failed to release %s (box %s ended): %v", d.ID, d.BoxID, err)
			continue
		}
		log.Printf("[devices] box %s ended, released its device %s", d.BoxID, d.ID)
	}
}

// releaseEndedDevices releases devices still held on this tenant's ended boxes (after StopAllForTenant stops the boxes) and returns the failures.
// Devices of boxes still running are left alone: if a box failed to stop, its emulator is still in use.
func (s *Service) releaseEndedDevices(ctx context.Context, tenantID string) error {
	devices, err := s.store.ListDevicesOfEndedBoxesForTenant(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("list devices of %s: %w", tenantID, err)
	}
	var errs []error
	for _, d := range devices {
		if err := s.store.ReleaseDevice(ctx, d.ID); err != nil && !errors.Is(err, ErrNotFound) {
			log.Printf("[devices] failed to release %s (box %s ended): %v", d.ID, d.BoxID, err)
			errs = append(errs, fmt.Errorf("release device %s: %w", d.ID, err))
		}
	}
	return errors.Join(errs...)
}

// ListDevicesForBox returns this box's unreleased devices, frozen ones included, for sandbox_device list.
func (s *Service) ListDevicesForBox(ctx context.Context, boxID string) ([]*Device, error) {
	return s.store.ListOpenDevicesForBox(ctx, boxID)
}

// recentDeviceFailure is how long sandbox_device list keeps showing failed devices: long enough for the agent to see why one disappeared.
const recentDeviceFailure = time.Hour

// ListFailedDevicesForBox returns this box's recently failed devices (with FailReason) for sandbox_device list.
func (s *Service) ListFailedDevicesForBox(ctx context.Context, boxID string) ([]*Device, error) {
	return s.store.ListFailedDevicesForBox(ctx, boxID, s.now().Add(-recentDeviceFailure))
}

// ListBuildLeasesForBox returns this box's build-only leases, unreleased ones plus recently failed ones (with FailReason), for sandbox_device list.
func (s *Service) ListBuildLeasesForBox(ctx context.Context, boxID string) ([]*Device, error) {
	return s.store.ListBuildLeasesForBox(ctx, boxID, s.now().Add(-recentDeviceFailure))
}

// DeviceStatesForBox asks the box how its attached devices are doing (adb offline or not, tunnel up or not), keyed by device id.
// Only running boxes are asked: list must not wake a frozen box. If boxd lacks this feature or the box does not answer, it returns empty (list uses database state).
func (s *Service) DeviceStatesForBox(ctx context.Context, b *Box) map[string]BoxDeviceState {
	out := map[string]BoxDeviceState{}
	if (b.Status != StatusReady && b.Status != StatusTakeover) || !slices.Contains(b.BoxdFeatures, FeatureDeviceState) {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	states, err := s.boxd.DeviceStates(ctx, b, b.BoxToken)
	if err != nil {
		log.Printf("[devices] failed to get device states of box %s: %v", b.ID, err)
		return out
	}
	for _, st := range states {
		out[st.DeviceID] = st
	}
	return out
}

// ReconnectDeviceFor reconnects a running device of the box: the box reopens the tunnel, re-registers it with adb and reopens the screen,
// leaving the emulator on the device host alone (installed apps and sign-in state stay). For a broken tunnel or adb stuck offline; a crashed or hung emulator cannot be recovered this way.
func (s *Service) ReconnectDeviceFor(ctx context.Context, b *Box, deviceID string) (*Device, error) {
	d, err := s.store.GetDevice(ctx, deviceID)
	if err != nil {
		return nil, err
	}
	if d.BoxID != b.ID || d.TenantID != b.TenantID {
		return nil, ErrNotFound
	}
	switch d.Status {
	case DeviceReady:
	case DeviceFrozen, DeviceFreezing, DeviceThawing:
		return nil, userErr(409, "device %s is %s with the box; it is attached again when the box thaws", deviceID, d.Status)
	default:
		return nil, userErr(409, "device %s is %s, not ready; release it with sandbox_device release and attach a new one", deviceID, d.Status)
	}
	if err := s.ready(ctx, b); err != nil {
		return nil, err
	}
	if !slices.Contains(b.BoxdFeatures, FeatureDeviceState) {
		return nil, userErr(400, "this box's image cannot reconnect a device; release it with sandbox_device release and attach a new one")
	}
	att, err := s.boxd.DeviceReconnect(ctx, b, b.BoxToken, deviceID)
	if err != nil {
		return nil, fmt.Errorf("the box could not reconnect device %s (if the emulator itself crashed or hung, release it and attach a new one): %w", deviceID, err)
	}
	if att.Serial != "" && att.Serial != d.Serial {
		if err := s.store.SetDeviceSerial(ctx, d.ID, att.Serial); err != nil {
			log.Printf("[devices] failed to update box-side serial of %s: %v", d.ID, err)
		}
		d.Serial = att.Serial
	}
	log.Printf("[devices] box %s reconnected %s", b.ID, d.ID)
	return d, nil
}

// RestartDeviceFor restarts a running phone of the box: same device, same serial, installed apps and data kept (boxd's /device/restart).
// Android runs adb reboot, reconnects and waits for boot; iPhone shuts down and boots again (system settings such as appearance take effect on restart, and stuck system dialogs are cleared).
func (s *Service) RestartDeviceFor(ctx context.Context, b *Box, deviceID string) (*Device, error) {
	d, err := s.store.GetDevice(ctx, deviceID)
	if err != nil {
		return nil, err
	}
	if d.BoxID != b.ID || d.TenantID != b.TenantID {
		return nil, ErrNotFound
	}
	if d.BuildOnly() {
		return nil, userErr(400, "device %s is a build-only lease with no simulator: there is nothing to restart", deviceID)
	}
	switch d.Status {
	case DeviceReady:
	case DeviceFrozen, DeviceFreezing, DeviceThawing:
		return nil, userErr(409, "device %s is %s with the box; it is attached again when the box thaws", deviceID, d.Status)
	default:
		return nil, userErr(409, "device %s is %s, not ready; release it with sandbox_device release and attach a new one", deviceID, d.Status)
	}
	if err := s.ready(ctx, b); err != nil {
		return nil, err
	}
	if !slices.Contains(b.BoxdFeatures, FeatureDeviceRestart) {
		return nil, userErr(400, "this box's image cannot restart a device; release it with sandbox_device release and attach a new one")
	}
	att, err := s.boxd.DeviceRestart(ctx, b, b.BoxToken, deviceID)
	if err != nil {
		return nil, fmt.Errorf("the box could not restart device %s: %w", deviceID, err)
	}
	if att.Serial != "" && att.Serial != d.Serial {
		if err := s.store.SetDeviceSerial(ctx, d.ID, att.Serial); err != nil {
			log.Printf("[devices] failed to update box-side serial of %s: %v", d.ID, err)
		}
		d.Serial = att.Serial
	}
	log.Printf("[devices] box %s restarted %s", b.ID, d.ID)
	return d, nil
}

// ReportedDevice is one device as described in deviced's latest report: the step it reached, time per step, restarts in the same slot, and its host's egress IP.
type ReportedDevice struct {
	Status        string
	Stage         string
	Timings       []DeviceStageTime
	Restarts      int
	RestartedAt   string
	RestartReason string
	EgressIP      string
	// IdleSec: how long a build-only lease has had no box connection (reported by deviced); nil for phones and old deviced.
	IdleSec *int
}

// DeviceReports finds these devices in their hosts' latest reports, keyed by device id. Devices not found are omitted.
func (s *Service) DeviceReports(ctx context.Context, devices []*Device) map[string]ReportedDevice {
	out := map[string]ReportedDevice{}
	var hostIDs []string
	for _, d := range devices {
		if d.HostID != "" && !slices.Contains(hostIDs, d.HostID) {
			hostIDs = append(hostIDs, d.HostID)
		}
	}
	reports, err := s.store.DeviceHostReports(ctx, hostIDs)
	if err != nil {
		log.Printf("[devices] failed to read device host reports: %v", err)
		return out
	}
	for _, d := range devices {
		rep := reports[d.HostID]
		if rep == nil {
			continue
		}
		for _, rd := range rep.Devices {
			if rd.DeviceID == d.ID {
				out[d.ID] = ReportedDevice{Status: rd.Status, Stage: rd.Stage, Timings: rd.Timings, Restarts: rd.Restarts,
					RestartedAt: rd.RestartedAt, RestartReason: rd.RestartReason, EgressIP: rep.EgressIP, IdleSec: rd.IdleSec}
			}
		}
	}
	return out
}

// DeviceHostStatus is one platform's device host status for sandbox_device list: the agent learns whether it can get a phone before opening a box or building the app.
type DeviceHostStatus struct {
	Platform  string `json:"platform"`
	Online    bool   `json:"online"`
	FreeSlots int    `json:"freeSlots"`
	// LastHeartbeatAt is set only when offline: when a host last reported.
	LastHeartbeatAt *time.Time `json:"lastHeartbeatAt,omitempty"`
	// Stopped: hosts were stopped while unused (still counted online); the next attach boots one first (about 13s to report in, adding roughly 20s to attach).
	Stopped bool `json:"stopped,omitempty"`
	// OSVersions are the system versions online hosts can boot (attach's osVersion must be one of them); EgressIPs are those hosts' egress IPs,
	// where phone traffic exits, different from the box's egress. Empty when hosts have not reported them (old deviced).
	OSVersions []string `json:"osVersions,omitempty"`
	EgressIPs  []string `json:"egressIps,omitempty"`
	// TakesBuilds: an online host accepts iOS build-only leases; FreeBuildSlots is those hosts' free build slots (separate from the simulator slots in FreeSlots).
	TakesBuilds    bool `json:"takesBuilds,omitempty"`
	FreeBuildSlots int  `json:"freeBuildSlots,omitempty"`
}

// DeviceHostStatuses reports, for each available platform (Android, plus iOS when enabled), whether a device host is online and how many free slots there are.
func (s *Service) DeviceHostStatuses(ctx context.Context) ([]DeviceHostStatus, error) {
	hosts, err := s.store.ListDeviceHostsSeenSince(ctx, s.now().Add(-deviceHostWatchHorizon))
	if err != nil {
		return nil, err
	}
	platforms := []string{PlatformAndroid}
	if s.iosDevicesEnabled {
		platforms = append(platforms, PlatformIOS)
	}
	var ids []string
	for _, h := range hosts {
		if h.State == HostReady || h.State == DeviceHostStopped || h.State == DeviceHostWaking {
			ids = append(ids, h.HostID)
		}
	}
	reports, err := s.store.DeviceHostReports(ctx, ids)
	if err != nil {
		log.Printf("[devices] failed to read device host reports: %v", err)
		reports = nil
	}
	buildUsed, err := s.store.BuildLeasesPerHost(ctx)
	if err != nil {
		log.Printf("[devices] failed to count build-only leases: %v", err)
		buildUsed = nil
	}
	var out []DeviceHostStatus
	for _, p := range platforms {
		st := DeviceHostStatus{Platform: p}
		var last *time.Time
		ready, asleep := false, false
		for _, h := range hosts {
			if !h.Supports(p) {
				continue
			}
			switch h.State {
			case HostReady:
				ready = true
				st.FreeSlots += max(h.FreeSlots(), 0)
				if p == PlatformIOS && h.BuildSlotsTotal > 0 {
					st.TakesBuilds = true
					st.FreeBuildSlots += max(h.BuildSlotsTotal-buildUsed[h.HostID], 0)
				}
			case DeviceHostStopped, DeviceHostWaking:
				// Idle-stopped hosts can be woken: count them online with all slots free (frozen phones hold no slot). The egress IP changes on boot, so it is not reported.
				asleep = true
				st.FreeSlots += max(h.SlotsTotal, 0)
			}
			if rep := reports[h.HostID]; rep != nil {
				for _, v := range rep.OSVersions[p] {
					if !slices.Contains(st.OSVersions, v) {
						st.OSVersions = append(st.OSVersions, v)
					}
				}
				if h.State == HostReady && rep.EgressIP != "" && !slices.Contains(st.EgressIPs, rep.EgressIP) {
					st.EgressIPs = append(st.EgressIPs, rep.EgressIP)
				}
			}
			if h.LastHeartbeatAt != nil && (last == nil || h.LastHeartbeatAt.After(*last)) {
				last = h.LastHeartbeatAt
			}
		}
		st.Online = ready || asleep
		st.Stopped = asleep && !ready
		if !st.Online {
			st.LastHeartbeatAt = last
		}
		out = append(out, st)
	}
	return out, nil
}

// newLeaseKey generates this lease's ed25519 key: returns an OpenSSH private key and an authorized_keys public key.
func newLeaseKey() (privPEM, authorizedKey string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		return "", "", err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(block)), string(ssh.MarshalAuthorizedKey(sshPub)), nil
}
