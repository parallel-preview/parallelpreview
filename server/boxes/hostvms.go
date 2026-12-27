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
// Each heartbeat reconciles both directions:
//   - Parked on the host but recorded as running (ready, takeover): record it frozen, the same as a freeze control did
//     itself (the export location is recorded, and an exported box is not interrupted if its host disappears).
//   - Running in a slot on the host but recorded as frozen: finish it as a normal thaw (Thaw; hostd answers "already
//     running"), reconnecting endpoints, phones and fixed egress as a thaw does.
//
// Boxes control touched after the report was assembled (report at not later than the box's updated_at: just frozen,
// just thawed, just received a call) are not reconciled against this report; the next heartbeat looks again. Boxes
// control is freezing (Freezing) or thawing (thaw claim) are also left alone; that path records the result when done.

import (
	"context"
	"log"
	"time"
)

// hostFrozeReason is the status_reason of a box that was already frozen and parked on its host and recorded frozen from a heartbeat (a spot rescue uses spotRescueReason).
const hostFrozeReason = "frozen on its host; the next call resumes it"

// hostThawWait: how long finishing the thaw of a box already running on its host may take (hostd answers "already running", so no import wait).
const hostThawWait = 2 * time.Minute

// ReconcileHostVMs reconciles the VMs the host reported this time (at is when hostd assembled the report) against
// control's records; spot means this host received a reclaim notice and is rescuing its boxes.
func (s *Service) ReconcileHostVMs(ctx context.Context, hostID string, at time.Time, spot bool, vms []HostVMReport) {
	if at.IsZero() || len(vms) == 0 {
		return
	}
	live, err := s.store.ListLiveOnHost(ctx, hostID)
	if err != nil {
		log.Printf("[boxes] boxes on host %s: %v", hostID, err)
		return
	}
	onHost := make(map[string]*Box, len(live))
	for _, b := range live {
		onHost[b.ID] = b
	}
	for _, vm := range vms {
		running := !vm.Parked && vm.State == "running" && vm.FirecrackerAlive
		b := onHost[vm.VMID]
		if b == nil || (!vm.Parked && !running) || !at.After(b.UpdatedAt) {
			continue
		}
		switch {
		case vm.Parked && (b.Status == StatusReady || b.Status == StatusTakeover) && !b.Freezing:
			reason := hostFrozeReason
			if spot {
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
}

// recordFrozenOnHost records as frozen a box that is already parked on its host while control still thinks it is running.
// An active takeover is ended first; attached phones are released (a thawed box may move to another host, which breaks
// the tunnel to the device host, so it must reconnect after the thaw); calls waiting on the box end immediately.
func (s *Service) recordFrozenOnHost(ctx context.Context, hostID string, b *Box, reason string) {
	if b.Status == StatusTakeover {
		if _, err := s.store.CancelOpenTakeoversByBox(ctx, b.ID); err != nil {
			log.Printf("[boxes] cancel takeovers of %s frozen on its host: %v", b.ID, err)
		}
		if _, err := s.store.Transition(ctx, b.ID, EvTakeoverClose, ""); err != nil {
			log.Printf("[boxes] close takeover of %s frozen on its host: %v", b.ID, err)
			return
		}
	}
	if _, err := s.store.Freeze(ctx, b.ID, reason, s.meterFrozen); err != nil {
		log.Printf("[boxes] record %s frozen on its host: %v", b.ID, err)
		return
	}
	s.ReleaseDevicesForBox(ctx, b.ID)
	s.cancelBoxCalls(b.ID)
	log.Printf("[boxes] box %s is frozen and parked on host %s; recorded it frozen (%s)", b.ID, hostID, reason)
}
