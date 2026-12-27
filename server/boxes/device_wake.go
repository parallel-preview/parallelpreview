package boxes

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"
)

// device_wake.go — iPhone simulators boot only when used.
//
// A simulator runs only while in use: even with the box awake, it is frozen after 10 minutes unused (devicePark), the same path as
// freezing phones with the box (shut down, apps and data kept on the Mac, no slot held, not billed). It comes back only when needed:
//   - the agent in the box runs psbx-ios (boxd calls POST /v1/internal/boxes/:id/devices/:deviceId/wake; psbx-ios waits for the boot);
//   - someone opens the box's screen (screen forwarding, not read-only viewing), or the agent takes a screenshot or recording of the box (screenPhone).
// Waking the box (agent call, app opening it, pre-waking for review, URL, link) does not start the iPhone: claimFrozenDevices skips it.
// "In use" is recorded as used_at: boxd decides whether psbx-ios is running or just ran, someone has the screen open, or a recording is running, and its heartbeat carries each phone's idle seconds;
// control records the agent's screenshots and recordings of the box (screenPhone).
//
// Only boxes whose boxd has FeatureIOSPark work this way: on older images psbx-ios breaks once boxd gets a detach and cannot wait for a boot,
// so those phones freeze and thaw with the box. Android does the same: adb is used directly in the box, with no entry point that could wait for the emulator to boot.

// FeatureIOSPark: this boxd's psbx-ios asks control to bring back a frozen iPhone and waits for it before running; its heartbeat also reports each phone's idle seconds.
const FeatureIOSPark = "ios-park"

const (
	// devicePark: an iPhone simulator unused this long is frozen while the box stays awake.
	devicePark = 10 * time.Minute
	// deviceWantTTL: a want mark not fulfilled within this long is dropped (psbx-ios waits up to 10 minutes, screen forwarding deviceThawTimeout plus a minute).
	deviceWantTTL = 15 * time.Minute
)

// WakesOnDemand reports whether this phone, when frozen, stays frozen as the box thaws and boots only when needed (see the file header).
func WakesOnDemand(b *Box, d *Device) bool {
	return d.Platform == PlatformIOS && !d.BuildOnly() && slices.Contains(b.BoxdFeatures, FeatureIOSPark)
}

// parkedOnDemand reports a frozen phone that boots on demand and has not been asked for yet.
func parkedOnDemand(b *Box, d *Device) bool {
	return d.Status == DeviceFrozen && d.WantedAt == nil && WakesOnDemand(b, d)
}

// DeviceWake is the reply when boxd asks for a phone: State is ready (attached), waking (coming back), queued (all slots in use, waiting in order)
// or gone (released or failed, not coming back).
type DeviceWake struct {
	State   string `json:"state"`
	Ahead   int    `json:"ahead,omitempty"`
	Message string `json:"message,omitempty"`
}

const (
	DeviceWakeReady  = "ready"
	DeviceWakeWaking = "waking"
	DeviceWakeQueued = "queued"
	DeviceWakeGone   = "gone"
)

// WantDevice is the box asking for this phone (psbx-ios found a frozen iPhone): if frozen, it is marked wanted and queued phones are woken; returns the current state.
// boxd asks every few seconds and gets waking or queued until the phone is attached.
func (s *Service) WantDevice(ctx context.Context, b *Box, deviceID string) (DeviceWake, error) {
	d, err := s.store.GetDevice(ctx, deviceID)
	if errors.Is(err, ErrNotFound) || (err == nil && d.BoxID != b.ID) {
		return DeviceWake{State: DeviceWakeGone, Message: "this box has no such device; attach one with sandbox_device"}, nil
	}
	if err != nil {
		return DeviceWake{}, err
	}
	switch d.Status {
	case DeviceReady:
		return DeviceWake{State: DeviceWakeReady}, nil
	case DeviceStarting, DeviceThawing:
		return DeviceWake{State: DeviceWakeWaking}, nil
	case DeviceFreezing, DeviceFrozen:
	default:
		msg := "the device was released; attach a new one with sandbox_device"
		if d.Status == DeviceFailed && d.FailReason != "" {
			msg = "the device stopped working (" + d.FailReason + "); attach a new one with sandbox_device"
		}
		return DeviceWake{State: DeviceWakeGone, Message: msg}, nil
	}
	if err := s.store.MarkDeviceWanted(ctx, d.ID); err != nil && !errors.Is(err, ErrNotFound) {
		return DeviceWake{}, err
	}
	// Claiming a slot is just a database step, so do it here: the returned state can then tell booting apart from queued because all slots are in use.
	s.WakeWantedDevices(ctx)
	cur, err := s.store.GetDevice(ctx, d.ID)
	if err != nil {
		return DeviceWake{}, err
	}
	if cur.Status != DeviceFrozen && cur.Status != DeviceFreezing {
		return DeviceWake{State: DeviceWakeWaking}, nil
	}
	ahead, err := s.store.WantedAhead(ctx, d.ID)
	if err != nil {
		return DeviceWake{}, err
	}
	return DeviceWake{State: DeviceWakeQueued, Ahead: ahead, Message: "every iPhone simulator slot is in use; it boots as soon as one frees up"}, nil
}

// screenPhone is called before the agent screenshots or records the box's screen, which is the iPhone's screen: a running phone counts as used from now (so for an agent that
// only looks at it through sandbox_shot, the phone is not frozen and the app does not restart); a frozen on-demand phone is woken and waited for, up to deviceThawTimeout plus a minute;
// if no slot frees up it carries on and captures the box's current screen. Returns immediately when there is no such phone.
func (s *Service) screenPhone(ctx context.Context, b *Box) {
	if !slices.Contains(b.BoxdFeatures, FeatureIOSPark) {
		return
	}
	if err := s.store.NoteBoxPhonesUsed(ctx, b.ID); err != nil {
		log.Printf("[devices] box %s screen capture: failed to mark phones used: %v", b.ID, err)
	}
	if !s.wantScreenPhone(ctx, b) {
		return
	}
	deadline := time.Now().Add(deviceThawTimeout + time.Minute)
	for time.Now().Before(deadline) {
		p, err := s.WakeProgress(ctx, b.ID)
		if err != nil || p.Phase != WakePhasePhone {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wakeProgressEvery):
		}
	}
}

// wantScreenPhone marks the box's frozen on-demand iPhones as wanted and wakes queued phones; returns true if there was such a phone.
func (s *Service) wantScreenPhone(ctx context.Context, b *Box) bool {
	if !slices.Contains(b.BoxdFeatures, FeatureIOSPark) {
		return false
	}
	n, err := s.store.MarkBoxPhonesWanted(ctx, b.ID)
	if err != nil {
		log.Printf("[devices] box %s screen view: failed to mark phones wanted: %v", b.ID, err)
		return false
	}
	if n == 0 {
		return false
	}
	s.kickWantedDevices()
	return true
}

// wantReviewPhones: when a box opened by a person (or pre-woken by the app) has a handoff waiting for review on the phone screen, its frozen on-demand iPhones are marked wanted
// and come back with the box, so the handoff opens on a running phone; web handoffs do not start it.
func (s *Service) wantReviewPhones(ctx context.Context, b *Box) {
	if !slices.Contains(b.BoxdFeatures, FeatureIOSPark) {
		return
	}
	r, err := s.store.GetWaitingReviewByBox(ctx, b.ID)
	if err != nil || !r.Screen {
		return
	}
	s.wantScreenPhone(ctx, b)
}

// kickWantedDevices boots queued phones in the background (each reap round also runs this).
func (s *Service) kickWantedDevices() {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), deviceThawTimeout+2*time.Minute)
		defer cancel()
		s.WakeWantedDevices(ctx)
	}()
}

// WakeWantedDevices brings frozen phones back in the order they were wanted: claims a slot on the original host (ClaimDeviceThaw), waits for deviced, has boxd attach.
// When a host has no free slot, that host stops there: later phones do not jump the queue but wait for earlier ones. Phones of boxes not awake are skipped (claimFrozenDevices picks them up on wake),
// and stale want marks are dropped (deviceWantTTL).
func (s *Service) WakeWantedDevices(ctx context.Context) {
	if !s.wantMu.TryLock() {
		return
	}
	defer s.wantMu.Unlock()
	if n, err := s.store.DropStaleWants(ctx, deviceWantTTL); err != nil {
		log.Printf("[devices] drop stale want marks: %v", err)
	} else if n > 0 {
		log.Printf("[devices] dropped want marks of %d phones not booted within %s", n, deviceWantTTL)
	}
	wanted, err := s.store.ListWantedDevices(ctx)
	if err != nil {
		log.Printf("[devices] list wanted phones: %v", err)
		return
	}
	full := map[string]bool{}
	for _, d := range wanted {
		if full[d.HostID] {
			continue
		}
		b, err := s.store.Get(ctx, d.BoxID)
		if err != nil || (b.Status != StatusReady && b.Status != StatusTakeover) {
			continue
		}
		claim, err := s.claimFrozenDevice(ctx, b, d)
		if err != nil {
			if errors.Is(err, ErrNoDeviceCapacity) {
				full[d.HostID] = true
			}
			continue
		}
		go func(b *Box, c deviceThaw) {
			tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deviceThawTimeout+time.Minute)
			defer cancel()
			if err := s.finishDeviceThaw(tctx, b, c); err != nil {
				log.Printf("[devices] box %s: wanted %s could not come back: %v", b.ID, c.device.ID, err)
				return
			}
			log.Printf("[devices] box %s: wanted %s is back and attached", b.ID, c.device.ID)
		}(b, claim)
	}
}

// ParkUnusedPhones freezes iPhones on awake boxes that have been unused for devicePark; the boxes stay awake.
func (s *Service) ParkUnusedPhones(ctx context.Context) {
	list, err := s.store.ListUnusedPhones(ctx, devicePark)
	if err != nil {
		log.Printf("[devices] list unused phones: %v", err)
		return
	}
	for _, d := range list {
		b, err := s.store.Get(ctx, d.BoxID)
		if err != nil || (b.Status != StatusReady && b.Status != StatusTakeover) || !WakesOnDemand(b, d) {
			continue
		}
		host, err := s.store.GetDeviceHost(ctx, d.HostID)
		if err != nil || !host.Has(DeviceHostFeatureFreeze) {
			continue
		}
		if err := s.FreezeDevice(ctx, b, d); err != nil {
			if !errors.Is(err, ErrNotFound) {
				log.Printf("[devices] box %s: freeze unused %s: %v", b.ID, d.ID, err)
			}
			continue
		}
		log.Printf("[devices] box %s: %s unused for %s, frozen (box stays awake)", b.ID, d.ID, devicePark)
	}
}

// NoteDeviceUse records each phone's idle seconds from the boxd heartbeat (only this box's phones).
func (s *Service) NoteDeviceUse(ctx context.Context, b *Box, uses []DeviceUse) {
	for _, u := range uses {
		if u.ID == "" || u.IdleSec < 0 {
			continue
		}
		if err := s.store.NoteDeviceUse(ctx, b.ID, u.ID, u.IdleSec); err != nil {
			log.Printf("[devices] box %s: record %s idle %d seconds: %v", b.ID, u.ID, u.IdleSec, err)
		}
	}
}

// errDeviceHostStarting: the host holding the frozen phone was idle-stopped and has been asked to start (claim once it reports in).
var errDeviceHostStarting = fmt.Errorf("%w: the device host holding it is starting", ErrNoDeviceCapacity)

// claimFrozenDevice claims a slot on the original host for one frozen phone, installs a new public key and moves it to thawing (see claimFrozenDevices).
// If the original host was idle-stopped it is started (only that host: the snapshot is only on its disk) and errDeviceHostStarting is returned.
func (s *Service) claimFrozenDevice(ctx context.Context, b *Box, d *Device) (deviceThaw, error) {
	priv, pub, err := newLeaseKey()
	if err != nil {
		return deviceThaw{}, fmt.Errorf("lease key for %s: %w", d.ID, err)
	}
	if err := s.store.ClaimDeviceThaw(ctx, d.ID, pub); err != nil {
		var asleep *deviceHostAsleepError
		if errors.As(err, &asleep) {
			s.wakeDeviceHosts(ctx, d.Platform, d.HostID, true)
			log.Printf("[devices] box %s: %s is on stopped host %s; starting the host before bringing it back", b.ID, d.ID, d.HostID)
			return deviceThaw{}, errDeviceHostStarting
		}
		return deviceThaw{}, err
	}
	return deviceThaw{device: d, priv: priv}, nil
}
