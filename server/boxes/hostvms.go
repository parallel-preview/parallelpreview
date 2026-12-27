package boxes

// hostvms.go — what a box looks like on its host is whatever hostd reports: control reconciles against it on every host heartbeat.
//
// hostd finishes state-changing actions (freeze, thaw) even after the caller gives up (stopping halfway would leave the
// box stuck in Paused or between two hosts). When a host stalls, control times out and treats the action as not done,
// yet the action is still queued in hostd and completes once the host recovers. Without reconciliation, boxes that are
// actually frozen and parked stay recorded as running; control cannot reach their boxd, marks them interrupted, and
// hostd's next heartbeat treats the parked copy as unknown and discards it together with /work. Likewise a box brought
// back by a queued thaw is still recorded as frozen and not exported, and reclaiming it also tears down the running VM.
// A spot rescue (hostd freezing boxes itself to free slots) is the same situation.
//
// Each heartbeat reconciles four things:
//   - Parked on the host but recorded as running (ready, takeover): record it frozen, the same as a freeze control did
//     itself (the export location is recorded, and an exported box is not interrupted if its host disappears).
//   - Running in a slot on the host but recorded as frozen: finish it as a normal thaw (Thaw; hostd answers "already
//     running"), reconnecting endpoints, phones and fixed egress as a thaw does.
//   - Its VM is gone from the host but its data disk is not (still holding its slot, or already parked with only its
//     disk): record it frozen and archive it from that disk (keepDeadBox).
//   - Recorded on this host but missing from the report: ask the host once on the spot; if it really is not there, bring
//     it back from its export on S3, and only without one mark it interrupted (lostOnHost).
//
// Boxes control touched after the report was assembled (report at not later than the box's updated_at: just frozen,
// just thawed, just received a call) are not reconciled against this report; the next heartbeat looks again. Boxes
// control is freezing (Freezing) or thawing (thaw claim) are also left alone; that path records the result when done.

import (
	"context"
	"errors"
	"log"
	"slices"
	"time"

	"github.com/parallel-preview/parallelpreview/server/placement"
)

// hostFrozeReason is the status_reason of a box that was already frozen and parked on its host and recorded frozen from a heartbeat (a spot rescue uses spotRescueReason).
const hostFrozeReason = "frozen on its host; the next call resumes it"

// hostThawWait: how long finishing the thaw of a box already running on its host may take (hostd answers "already running", so no import wait).
const hostThawWait = 2 * time.Minute

// ReconcileHostVMs reconciles what the host reported this time (at is when hostd assembled the report) against control's
// records; a report with Spot is from a host that received a reclaim notice and is rescuing its boxes.
func (s *Service) ReconcileHostVMs(ctx context.Context, hostID string, at time.Time, rep HostReportBody) {
	if at.IsZero() {
		return
	}
	parksDead := slices.Contains(rep.Features, HostFeatureParkDead)
	live, err := s.store.ListLiveOnHost(ctx, hostID)
	if err != nil {
		log.Printf("[boxes] boxes on host %s: %v", hostID, err)
		return
	}
	onHost := make(map[string]*Box, len(live))
	for _, b := range live {
		onHost[b.ID] = b
	}
	for _, vm := range rep.VMs {
		running := !vm.Parked && vm.State == "running" && vm.FirecrackerAlive
		// A hostd without parkDead removes the whole dead box a little later: leave that to "missing from the report" below
		dead := vm.DiskOnly || (parksDead && !vm.Parked && vm.State == "running" && !vm.FirecrackerAlive)
		b := onHost[vm.VMID]
		delete(onHost, vm.VMID)
		if b == nil || (!vm.Parked && !running && !dead) || !at.After(b.UpdatedAt) {
			continue
		}
		switch {
		case dead:
			if b.Status == StatusFrozen {
				if _, thawing, _, err := s.store.WakeState(ctx, b.ID); err != nil || thawing || stopRequested(b) || b.ColdURI != "" {
					continue
				}
			} else if (b.Status != StatusReady && b.Status != StatusTakeover) || b.Freezing {
				continue
			}
			s.keepDeadBox(ctx, hostID, b)
		case vm.Parked && (b.Status == StatusReady || b.Status == StatusTakeover) && !b.Freezing:
			reason := hostFrozeReason
			if rep.Spot != nil {
				reason = spotRescueReason
			}
			s.recordFrozenOnHost(ctx, hostID, b, reason)
		case running && b.Status == StatusFrozen:
			if _, thawing, _, err := s.store.WakeState(ctx, b.ID); err != nil || thawing {
				continue
			}
			log.Printf("[boxes] box %s runs on host %s but is recorded frozen (a thaw finished after its caller left); finishing the thaw", b.ID, hostID)
			go func(b *Box) {
				tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hostThawWait)
				defer cancel()
				if _, err := s.Thaw(tctx, b); err != nil {
					log.Printf("[boxes] box %s: finish the thaw its host already did: %v", b.ID, err)
				}
			}(b)
		}
	}
	for _, b := range onHost {
		if at.After(b.UpdatedAt) && onlyOnHost(b) {
			go s.checkMissing(context.WithoutCancel(ctx), hostID, b)
		}
	}
}

// onlyOnHost: as recorded, this box should be on its host, and nowhere else holds its current state (a frozen box that was
// exported or has a cold snapshot does not depend on the host).
func onlyOnHost(b *Box) bool {
	switch b.Status {
	case StatusReady, StatusTakeover:
		return !b.Freezing
	case StatusFrozen:
		return b.ParkedURI == "" && b.ColdURI == ""
	}
	return false
}

// checkMissing: b is recorded on this host but this report does not have it. Ask the host directly once, and only when it really
// is not there and control still records the same thing, treat it as gone.
func (s *Service) checkMissing(ctx context.Context, hostID string, b *Box) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if _, err := s.microvm.Describe(ctx, b); !errors.Is(err, placement.ErrNotFound) {
		return
	}
	cur, err := s.store.Get(ctx, b.ID)
	if err != nil || cur.Status != b.Status || cur.PlacementRef != b.PlacementRef || !onlyOnHost(cur) {
		return
	}
	if _, thawing, _, err := s.store.WakeState(ctx, b.ID); err != nil || thawing {
		return
	}
	if _, err := s.lostOnHost(ctx, cur, vmGoneReason); err != nil {
		log.Printf("[boxes] box %s is gone from host %s: %v (checked again on its next heartbeat)", b.ID, hostID, err)
	}
}

// recordFrozenOnHost records as frozen a box that no longer runs on its host while control still thinks it does (it was
// parked, its VM died, or it is gone altogether), and reports whether it was recorded.
// An active takeover is ended first; attached phones are released (a thawed box may move to another host, which breaks
// the tunnel to the device host, so it must reconnect after the thaw); calls waiting on the box end immediately.
func (s *Service) recordFrozenOnHost(ctx context.Context, hostID string, b *Box, reason string) bool {
	if b.Status == StatusTakeover {
		if _, err := s.store.CancelOpenTakeoversByBox(ctx, b.ID); err != nil {
			log.Printf("[boxes] cancel takeovers of %s frozen on its host: %v", b.ID, err)
		}
		if _, err := s.store.Transition(ctx, b.ID, EvTakeoverClose, ""); err != nil {
			log.Printf("[boxes] close takeover of %s frozen on its host: %v", b.ID, err)
			return false
		}
	}
	if _, err := s.store.Freeze(ctx, b.ID, reason, s.meterFrozen); err != nil {
		log.Printf("[boxes] record %s frozen on its host: %v", b.ID, err)
		return false
	}
	s.ReleaseDevicesForBox(ctx, b.ID)
	s.cancelBoxCalls(b.ID)
	log.Printf("[boxes] box %s no longer runs on host %s; recorded it frozen (%s)", b.ID, hostID, reason)
	return true
}
