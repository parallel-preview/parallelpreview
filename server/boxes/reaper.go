package boxes

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/parallel-preview/parallelpreview/server/placement"
)

// reaper.go reconciles every 30 seconds; the boxes table is the source of truth:
//   1. Expired takeovers are closed.
//   2. Boxes (spare or cold start) that have not reported 5 minutes after boot are retired; the spare pool refills.
//   3. Reported boxes with no heartbeat for 3 minutes: check EC2; if the machine is gone, or it is there but boxd does not answer, mark interrupted. Stopping boxes are not checked.
//      On microVM hosts such a box comes back from its data disk or its export on S3 instead (lost_box.go, archiveUnanswering).
//   4. Cold-started boxes that reported but whose claim has not succeeded are claimed again (control restarted midway).
//   5. Machines tagged psbx:box that are missing from the table or already final (orphans) are terminated; live boxes whose machine is gone are marked interrupted.
//   6. Boxes running longer than 10 hours get a fresh ECR token.
//   7. Boxes stuck in stopping for 5 minutes get their cleanup finished: if still answering their persistent folders are saved first, then the machine is reclaimed (even with the machine gone, the tenant's quota must be released).
//   8. Devices still held by boxes that have ended are reclaimed (otherwise the emulator keeps its slot and keeps billing the tenant).
//   8b. Fixed egress IPs still bound to ended boxes (interrupted, host gone) are unbound and their private IPs returned (egress.go).
//   9. Idle policy: microVM boxes idle for freezeAfter are frozen; frozen boxes are reclaimed per idleTimeoutMin (frozenRetention if unset):
//      take a cold snapshot first and archive once it is done (cold.go; kept ColdRetention after last use, restored on open); only if that fails, reclaim with the S3 export kept for restoreWindow (retention.go).
//      EC2 boxes, which cannot be frozen, stop after dedicatedIdleStop idle; boxes with devices release them after deviceIdleRelease idle.
//      Boxes held up only by requests on their URL still freeze (stop) urlBusy (dedicatedURLBusy on EC2) after the last call.
//      After a handover that awaits review, a microVM box nobody opens in the app freezes reviewFreezeAfter after the handover or last call,
//      and background commands, URL requests and recordings do not hold it (reviewFreezeAt).
//      Resident boxes are exempt from idle reclaiming: they still freeze when unused, are not archived while frozen, and wake on open or call like any frozen box.

const (
	ReaperInterval    = 30 * time.Second
	bootDeadline      = 5 * time.Minute
	heartbeatDeadline = 3 * time.Minute
	// If hostd misses a single stop, or the control stopping a box goes away midway, the box stays stuck in stopping: it still counts against the tenant's quota and nothing reclaims it.
	// Counted from the start of the stop (heartbeats and running calls of a stopping box do not bump updated_at); saving persistent folders on stop takes at most persistStopLimit, well within it.
	stopDeadline = 5 * time.Minute
	// Device hosts report every 3 seconds; 90 seconds of silence means dead.
	deviceHostHeartbeatDeadline = 90 * time.Second
	// If deviced has not finished freezing this long after being asked (an Android snapshot usually takes under a minute), treat it as unfreezable and release it so the box can freeze.
	deviceFreezingMax = 10 * time.Minute
	orphanGrace       = 3 * time.Minute
)

type Reaper struct {
	svc            *Service
	interval       time.Duration
	lastEventClean time.Time
	// thawing tracks which boxes have phones being brought back in the background (retryFrozenDevices); one run per box at a time.
	thawing sync.Map
	// freezeFails tracks, per box whose idle freeze keeps failing, how many failures in a row and until when not to retry (freezeFailed).
	freezeFails sync.Map
	// finishing records which boxes are being finished up in the background (finishStop), one run per box at a time.
	finishing sync.Map
	// unsaved tracks, per due box that has no copy on S3 long after it was due, when to try saving it next (unsavedRetryEvery).
	unsaved sync.Map
}

// freezeFailLimit: after this many idle-freeze failures in a row, pause freezeFailBackoff before retrying. A freeze timeout waits 4 minutes on hostd and a reaper round runs serially,
// so one unfreezable box pushes back every other box's freeze, cleanup and phone reclaim by 4 minutes each round.
const (
	freezeFailLimit   = 3
	freezeFailBackoff = time.Hour
)

// freezeFailure is how many times in a row a box's idle freeze failed, and when to retry next.
type freezeFailure struct {
	count int
	until time.Time
}

// freezeFailed records one idle-freeze failure; after freezeFailLimit in a row it logs an ALERT and retries after freezeFailBackoff (the box keeps running and holding its slots).
func (r *Reaper) freezeFailed(b *Box, err error, now time.Time) {
	f := freezeFailure{count: 1}
	if prev, ok := r.freezeFails.Load(b.ID); ok {
		f.count = prev.(freezeFailure).count + 1
	}
	log.Printf("[reaper] freeze %s: %v", b.ID, err)
	if f.count >= freezeFailLimit {
		f.until = now.Add(freezeFailBackoff)
		log.Printf("[reaper] ALERT box %s could not be frozen %d times in a row; it keeps running and holds %s slots on its host, trying again in %s",
			b.ID, f.count, b.Size.OrOne(), humanDuration(freezeFailBackoff))
	}
	r.freezeFails.Store(b.ID, f)
}

// freezeBackingOff: this box failed to freeze repeatedly and freezeFailBackoff has not passed yet.
func (r *Reaper) freezeBackingOff(id string, now time.Time) bool {
	f, ok := r.freezeFails.Load(id)
	return ok && now.Before(f.(freezeFailure).until)
}

func NewReaper(svc *Service) *Reaper {
	return &Reaper{svc: svc, interval: ReaperInterval}
}

func (r *Reaper) Run(ctx context.Context) {
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.Once(ctx)
		}
	}
}

func (r *Reaper) Once(ctx context.Context) {
	s := r.svc
	s.ExpireTakeovers(ctx)
	s.ReturnViewerGoneTakeovers(ctx)
	r.cleanEvents(ctx)
	if ids, err := s.store.MarkStaleDeviceHostsGone(ctx, deviceHostHeartbeatDeadline); err != nil {
		log.Printf("[reaper] reclaim device hosts with lost heartbeat: %v", err)
	} else if len(ids) > 0 {
		log.Printf("[reaper] device host disconnected, released %d devices: %v", len(ids), ids)
	}
	live, err := s.store.ListLive(ctx)
	if err != nil {
		log.Printf("[reaper] list live: %v", err)
		return
	}
	now := s.now()
	var withInstance, onMicroVM []*Box
	byInstance := map[string]*Box{}
	for _, b := range live {
		switch {
		case b.RestoringCold() && b.ReadyAt == nil && now.Sub(*b.ColdRestoreAt) > coldRestoreWait+time.Minute:
			// Restore from a cold snapshot got halfway (control restarted, host did not answer): fall back to archived, keeping the cold snapshot and review; the next open retries.
			// The boot deadline below must not apply: it counts from box creation, so an archived box would be retired as a boot timeout as soon as it is restored.
			s.coldRestoreFailed(ctx, b, fmt.Sprintf("restore did not finish within %s", humanDuration(coldRestoreWait)))
			continue
		case b.RestoringCold():
		case !b.Reported() && now.Sub(b.CreatedAt) > bootDeadline:
			log.Printf("[reaper] box %s (%s) never reported within %s, retiring", b.ID, b.Status, bootDeadline)
			s.retire(ctx, b, "boot timeout: boxd never reported")
			continue
		case b.Status == StatusStopping && now.Sub(b.UpdatedAt) > stopDeadline:
			// until it is reclaimed its machine still counts as in use (byInstance), or the machine saving the folders would be closed below as an orphan
			r.finishStop(ctx, b)
		case b.Status == StatusClaimed && b.Reported() && b.ReadyAt == nil:
			s.ClaimReported(b)
		}
		if b.PlacementKind == PlacementMicroVM {
			onMicroVM = append(onMicroVM, b)
			continue
		}
		if b.InstanceID != "" {
			withInstance = append(withInstance, b)
			byInstance[b.InstanceID] = b
		}
	}
	if s.launcher != nil {
		r.checkStale(ctx, withInstance, now)
		r.reapOrphans(ctx, byInstance)
		r.checkDedicated(ctx, withInstance)
	}
	if s.microvm != nil {
		r.checkMicroVM(ctx, onMicroVM, now)
		r.retryFrozenDevices(ctx, onMicroVM)
		r.checkHosts(ctx)
	}
	s.RefreshRegistryLogins(ctx, live)
	s.ReleaseDevicesOfEndedBoxes(ctx)
	s.ReleaseIdleBuildLeases(ctx)
	s.ParkUnusedPhones(ctx)
	s.WakeWantedDevices(ctx)
	s.SweepEgress(ctx)
	if ids, err := s.store.FailStuckDevices(ctx, deviceFreezingMax, deviceThawTimeout+2*time.Minute); err != nil {
		log.Printf("[reaper] release stuck phones: %v", err)
	} else if len(ids) > 0 {
		log.Printf("[reaper] released %d phones that could not freeze or come back: %v", len(ids), ids)
	}
}

// finishStop reclaims a box stuck in stopping in the background: its persistent folders are saved first, at most persistStopLimit; the reaper goes one box at a time and other boxes must not wait on it.
func (r *Reaper) finishStop(ctx context.Context, b *Box) {
	if _, busy := r.finishing.LoadOrStore(b.ID, true); busy {
		return
	}
	log.Printf("[reaper] box %s stuck in stopping for over %s, finishing cleanup", b.ID, stopDeadline)
	go func() {
		defer r.finishing.Delete(b.ID)
		r.svc.FinishStop(ctx, b)
	}()
}

// checkMicroVM: for boxes with a lost heartbeat, ask hostd whether the slot is still there; freeze ready boxes that are idle long enough, not taken over and not recording. Stopping boxes are reclaimed by whoever stops them; Once finishes those taking too long.
// now is when list was read: heartbeats and last use are as of then; comparing with the current time, a slow round would make every later box look like it long missed its heartbeat.
func (r *Reaper) checkMicroVM(ctx context.Context, list []*Box, now time.Time) {
	s := r.svc
	for _, b := range list {
		if b.Status == StatusFrozen {
			r.reclaimFrozen(ctx, b)
			continue
		}
		if !b.Reported() || b.Status == StatusStopping {
			continue
		}
		if now.Sub(b.UpdatedAt) > heartbeatDeadline {
			dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, err := s.microvm.Describe(dctx, b)
			cancel()
			switch {
			case errors.Is(err, placement.ErrNotFound):
				if _, err := s.lostOnHost(ctx, b, vmGoneReason); err != nil {
					log.Printf("[reaper] box %s is gone from its host: %v", b.ID, err)
				}
			case err != nil:
				log.Printf("[reaper] describe %s on host: %v", b.ID, err)
			default:
				hctx, hcancel := context.WithTimeout(ctx, 5*time.Second)
				_, herr := s.boxd.Health(hctx, b, s.signer.BootToken(b.ID))
				hcancel()
				switch {
				case herr == nil:
					_ = s.store.Heartbeat(ctx, b.ID)
				case r.freezeHolds(ctx, b):
					// Freezing or just frozen: wait for the freeze to finish (or the hold to expire) and look again next round.
				default:
					r.archiveUnanswering(ctx, b)
				}
			}
			continue
		}
		if s.freezeAfter <= 0 || b.Status != StatusReady {
			continue
		}
		// Nobody opened it after a handover (afterReview): freeze reviewFreezeAfter after the handover or last call; background commands, URL requests and recordings do not count.
		// Everything else that holds a box (person in the app, takeover, foreground command, link, phone freezing first) still applies.
		// Boxes last used less than reviewFreezeAfter ago need no review lookup (most boxes in use are skipped here).
		afterReview := false
		if s.reviewFreezeAfter > 0 && now.Sub(lastUse(b)) >= s.reviewFreezeAfter {
			if at, ok := s.reviewFreezeAt(ctx, b); ok && !now.Before(at) {
				afterReview = true
			}
		}
		idleFor := s.freezeAfter
		if afterReview {
			idleFor = s.reviewFreezeAfter
		}
		if !afterReview && b.LastUsedAt != nil && now.Sub(*b.LastUsedAt) < s.freezeAfter {
			continue
		}
		// The person has it open in the app (box page, handover, using it, watching the screen; the app checks in every minute): it is in use, so neither the box nor its phone freezes.
		if personSeen(b, now) {
			continue
		}
		// The person just opened the app and this box awaiting review was woken ahead (wake_ahead.go): no freeze, and no phone freeze, within wakeAheadFor so they do not wait on tapping in; if they don't, it freezes again as usual.
		if wokenAhead(b, now) {
			continue
		}
		hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		h, err := s.boxd.Health(hctx, b, b.BoxToken)
		cancel()
		if err != nil || h.Takeover.Active {
			continue
		}
		// A small idleSec means boxd just got a request, most likely through the box URL (an open tab, polling, a webhook). That counts as activity only within
		// urlBusy after the last call or wake (see urlActivityCounts); after that it freezes as usual, and the edge wakes it when someone next opens the page.
		if !afterReview && h.IdleSec < int(s.freezeAfter.Seconds()) && urlActivityCounts(now, b, s.urlBusy) {
			continue
		}
		// A running command means not idle: idleSec only measures how long since anyone called the box, and a long build
		// makes no calls while it runs. Freezing then would interrupt half-done work. Background commands count only up to backgroundBusy (see busyWithCommands);
		// after a handover only foreground commands count (the call the agent is waiting on).
		if h.Procs.Foreground > 0 || (!afterReview && r.busyWithCommands(b, h)) {
			continue
		}
		// Other boxes are connected through a link (F1): freezing would drop those connections and their programs would see this box as broken.
		if h.ServedLinks > 0 {
			continue
		}
		if _, err := s.store.GetOpenTakeoverByBox(ctx, b.ID); err == nil {
			continue
		}
		// Recording is checked before phones: if a recording holds the box, the phone need not freeze. It stops forgotten recordings, so it comes after the other holds.
		if r.recordingHolds(ctx, b, h, afterReview) {
			continue
		}
		// Boxes with a phone (or one starting, freezing or coming back) do not freeze yet: freezing cuts the tunnel to the device host,
		// boxd gets no requests while control waits for the emulator to boot so idle time keeps counting, and /device/attach would then hit a frozen box and time out.
		// The phone freezes first (deviced snapshots or shuts down, frees the slot, stops billing); once it is frozen the box freezes as usual next round.
		// Phones on older deviced that cannot freeze are still released after deviceIdleRelease idle.
		if devs, err := s.store.ListDevicesForBox(ctx, b.ID); err != nil || len(devs) > 0 {
			if err == nil {
				r.parkIdleDevices(ctx, b, h, devs)
			}
			continue
		}
		if r.freezeBackingOff(b.ID, now) {
			continue
		}
		// The list may be minutes old: another box's folders were being saved earlier this round. Someone may have opened this box in the app since.
		if cur, err := s.store.Get(ctx, b.ID); err != nil || personSeen(cur, s.now()) || wokenAhead(cur, s.now()) {
			continue
		}
		// Freeze only if no call came in after the list was read: calls arriving meanwhile (asking boxd, checking takeovers and phones) get to use the box.
		switch err := s.freezeIdle(ctx, b, now.Add(-idleFor)); {
		case err == nil:
			r.freezeFails.Delete(b.ID)
		case !errors.Is(err, errFreezeSkipped):
			r.freezeFailed(b, err, now)
		}
	}
}

// freezeHolds: a box with a lost heartbeat whose boxd does not answer is being frozen (stop or idle freeze holding the lock), or froze and changed status after this round read the list.
// While freezing, the VM is paused to snapshot so boxd cannot answer; marking it interrupted then would reclaim a box that froze fine and could be restored. If unreadable, don't mark this round.
func (r *Reaper) freezeHolds(ctx context.Context, b *Box) bool {
	if freezing, err := r.svc.store.Freezing(ctx, b.ID); err != nil || freezing {
		return true
	}
	cur, err := r.svc.store.Get(ctx, b.ID)
	return err != nil || cur.Status != b.Status
}

// lastUse is when the box was last used: a tool call or a person pressing wake (last_used_at), else when it became ready or was created.
func lastUse(b *Box) time.Time {
	switch {
	case b.LastUsedAt != nil:
		return *b.LastUsedAt
	case b.ReadyAt != nil:
		return *b.ReadyAt
	}
	return b.CreatedAt
}

// reviewFreezeAt: when a microVM box has a handover awaiting review (at most one per box), the time to freeze it if nobody opens it: the later of the handover and last use,
// plus reviewFreezeAfter. ok is false when there is no waiting handover or the rule is off.
// Why: the web service used for a handover runs in the background, and background commands kept a box awake for an hour after the last call; in practice boxes
// stayed awake long after handover until the AI called sandbox_stop, while few were ever looked at in the app after handover.
// Freezing does not leave anyone waiting: opening the handover link makes the app call POST /v1/boxes/:id/wake (wakeBox), and an AI tool call thaws it first (ready).
func (s *Service) reviewFreezeAt(ctx context.Context, b *Box) (time.Time, bool) {
	if s.reviewFreezeAfter <= 0 || b.PlacementKind != PlacementMicroVM {
		return time.Time{}, false
	}
	r, err := s.store.GetWaitingReviewByBox(ctx, b.ID)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			log.Printf("[reaper] waiting review of %s: %v", b.ID, err)
		}
		return time.Time{}, false
	}
	from := lastUse(b)
	if r.CreatedAt.After(from) {
		from = r.CreatedAt
	}
	return from.Add(s.reviewFreezeAfter), true
}

// humanDuration renders idle-rule durations in plain words (stop reasons go into events and statusReason, read by agents and people).
func humanDuration(d time.Duration) string {
	if d >= 48*time.Hour && d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%d days", int(d/(24*time.Hour)))
	}
	if d >= time.Hour && d%time.Hour == 0 {
		if d == time.Hour {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", int(d/time.Hour))
	}
	return fmt.Sprintf("%d minutes", int(d/time.Minute))
}

// reclaimFrozen: a frozen box's VM is stopped, so boxd's own idleTimeoutMin never fires; it is computed here from the last use.
// Without idleTimeoutMin a box is kept at most frozenRetention (from last use or freeze, whichever is later); a working box frozen because credits ran out is kept
// at most creditsFrozenRetention from the freeze.
// Frozen boxes hold host slots; left alone, full hosts would push new boxes onto EC2, which cannot freeze and bills until someone stops it.
// The due time is the same as sandbox_status stopsAt (Service.idleStopAt). Boxes awaiting review are reclaimed too (waiting for review must not hold a box
// and keep billing): with a cold snapshot it is archived and the handover stays awaiting review, restored when the review link is opened; otherwise it is reclaimed and the handover voided.
// Before reclaiming, make sure an export exists on S3: within restoreWindow, sandbox_start { restore } brings the box back from it.
//
// Until one of the two is on S3, the parked copy on the host is all there is of the box: it stays there and both are tried again every round, after coldSnapGiveUp every unsavedRetryEvery.
// Only when that has failed for ColdRetention, as long as an archive would have been kept, is the box reclaimed without a copy.
//
// It holds the thaw claim, as a call that brings the box back does (Service.Thaw): both save /work to the same place and then give up the parked copy, so they take turns.
func (r *Reaper) reclaimFrozen(ctx context.Context, b *Box) {
	s := r.svc
	if at, ok := s.idleStopAt(b); !ok || s.now().Before(at) || (s.now().Sub(at) >= coldSnapGiveUp && r.unsavedBackingOff(b.ID, s.now())) {
		return
	}
	if claimed, err := s.store.ClaimThaw(ctx, b.ID, reclaimClaimTTL); err != nil || !claimed {
		if err != nil {
			log.Printf("[reaper] claim frozen %s to reclaim it: %v", b.ID, err)
		}
		return // being woken: the next round looks again
	}
	defer func() {
		if err := s.store.ReleaseThaw(context.WithoutCancel(ctx), b.ID); err != nil {
			log.Printf("[reaper] release the claim of %s: %v", b.ID, err)
		}
	}()
	b, err := s.store.Get(ctx, b.ID)
	if err != nil {
		log.Printf("[reaper] read frozen box before reclaiming it: %v", err)
		return
	}
	now := s.now()
	at, ok := s.idleStopAt(b)
	if b.Status != StatusFrozen || !ok || now.Before(at) {
		return // used since the list was read
	}
	var reason string
	if stopRequested(b) {
		// Stopped by someone (stop.go): the reason is that stop (who, which conversation, which key).
		reason = b.StatusReason
	} else if idleAt, idle := s.idleRuleStopAt(b); creditsFrozen(b) && (!idle || !idleAt.Before(at)) {
		reason = fmt.Sprintf("frozen because credits ran out during a task and not woken within %s of freezing", humanDuration(creditsFrozenRetention))
		if !b.Employee {
			reason = fmt.Sprintf("frozen because the account's credits ran out and not woken within %s of freezing", humanDuration(creditsFrozenRetention))
		}
	} else if b.IdleTimeoutMin > 0 {
		reason = fmt.Sprintf("unused for %s, over idleTimeoutMin %d", now.Sub(lastUse(b)).Round(time.Minute), b.IdleTimeoutMin)
	} else {
		reason = fmt.Sprintf("frozen and unused for %s; frozen boxes are kept %s after their last use", now.Sub(lastUse(b)).Round(time.Minute), humanDuration(s.frozenRetention))
	}
	overdue := now.Sub(at)
	switch s.coldStep(ctx, b) {
	case coldDone:
		if err := s.archive(ctx, b, reason); err != nil {
			log.Printf("[reaper] archive frozen %s: %v", b.ID, err)
		}
		return
	case coldPending:
		if overdue < coldSnapGiveUp {
			return
		}
	}
	if !r.exportedForRestore(ctx, b) {
		if overdue < ColdRetention {
			if overdue >= coldSnapGiveUp {
				r.unsaved.Store(b.ID, now.Add(unsavedRetryEvery))
				log.Printf("[reaper] ALERT frozen %s has been due for %s and could be neither archived nor exported; its copy stays at %s until %s, trying again in %s",
					b.ID, humanDuration(overdue.Round(time.Minute)), b.PlacementRef, at.Add(ColdRetention).UTC().Format(time.RFC3339), humanDuration(unsavedRetryEvery))
			}
			return
		}
		log.Printf("[reaper] ALERT frozen %s could not be saved in the %s since it was due; reclaiming it without a copy", b.ID, humanDuration(ColdRetention))
	}
	if err := s.stopIdle(ctx, b, reason); err != nil {
		log.Printf("[reaper] reclaim frozen %s: %v", b.ID, err)
	}
}

const (
	// reclaimClaimTTL: how long reclaimFrozen holds the thaw claim if control dies in between (a cold snapshot step and an export step take at most 30 seconds each;
	// after that the box is stopping, and nothing can thaw it).
	reclaimClaimTTL = 3 * time.Minute
	// unsavedRetryEvery: how often a box that still has no copy on S3 coldSnapGiveUp after it was due is tried again. Each try reads its whole disk, which every round would keep its host busy;
	// a snapshot started by one try is picked up by the next.
	unsavedRetryEvery = time.Hour
)

// unsavedBackingOff: this box could not be saved for long, and unsavedRetryEvery has not passed since the last try.
func (r *Reaper) unsavedBackingOff(id string, now time.Time) bool {
	until, ok := r.unsaved.Load(id)
	return ok && now.Before(until.(time.Time))
}

// exportedForRestore reports whether nothing would be lost by reclaiming this frozen box: its export is on S3, or there is nothing to export (host gone, box no longer on the host,
// a host too old to export). Otherwise it asks the host to export (in the background) and answers false.
func (r *Reaper) exportedForRestore(ctx context.Context, b *Box) bool {
	s := r.svc
	if b.ParkedURI != "" || s.microvm == nil {
		return true
	}
	h, err := s.microvm.hostOf(ctx, b)
	if err != nil {
		log.Printf("[reaper] find the host of frozen %s: %v", b.ID, err)
		return errors.Is(err, ErrNotFound)
	}
	if h.State == HostGone || !h.HasFeature(HostFeatureExportFrozen) {
		return true
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	uri, err := s.microvm.ExportStep(cctx, b)
	cancel()
	switch {
	case errors.Is(err, placement.ErrNotFound) || errors.Is(err, placement.ErrNotParked):
		return true // the host has no parked copy of this box, so there is nothing to keep
	case err != nil:
		log.Printf("[reaper] export frozen %s before reclaiming it: %v", b.ID, err)
		return false
	}
	return uri != ""
}

// parkIdleDevices: the box is idle enough to freeze, so first freeze its ready phones (where the device host's deviced supports it); unfreezable ones are released after enough idle time.
// Phones awaiting review are treated the same (waiting for review must not hold phone and box and keep billing); frozen ones wake when the person opens them later.
func (r *Reaper) parkIdleDevices(ctx context.Context, b *Box, h Health, devs []*Device) {
	s := r.svc
	var keep []*Device
	for _, d := range devs {
		if d.Status != DeviceReady {
			continue // still starting, freezing or coming back; wait for it to finish
		}
		host, err := s.store.GetDeviceHost(ctx, d.HostID)
		if err != nil || !host.Has(DeviceHostFeatureFreeze) {
			keep = append(keep, d)
			continue
		}
		// No cover shot here: a boxd screenshot resets its idle seconds, so the next reaper round would see the URL as still in use and the box would run another 20 minutes after the phone froze.
		if err := s.FreezeDevice(ctx, b, d); err != nil && !errors.Is(err, ErrNotFound) {
			log.Printf("[reaper] freeze device %s of %s: %v", d.ID, b.ID, err)
			continue
		}
		log.Printf("[reaper] box %s idle: freezing its %s device %s before the box", b.ID, d.Platform, d.ID)
	}
	if len(keep) > 0 {
		r.releaseIdleDevices(ctx, b, h, keep)
	}
}

// retryFrozenDevices: if a phone's original host had no room when the box resumed, the phone stays frozen; while the box is still in use, retry bringing it back each round.
// Bringing it back waits for deviced to load the snapshot or boot (up to deviceThawTimeout), which must not block the reaper loop; one run per box at a time.
func (r *Reaper) retryFrozenDevices(ctx context.Context, list []*Box) {
	s := r.svc
	for _, b := range list {
		now := s.now()
		seen := personSeen(b, now) || wokenAhead(b, now)
		if b.Status != StatusReady || (now.Sub(lastUse(b)) >= s.freezeAfter && !seen) {
			continue // a box nobody uses is about to freeze, so bringing the phone back would just freeze it again; boxes open in the app or woken ahead still get theirs back
		}
		frozen, err := s.store.ListFrozenDevicesForBox(ctx, b.ID)
		if err != nil {
			continue
		}
		// iPhones parked until wanted are not brought back here: WakeWantedDevices starts them in order when wanted (device_wake.go).
		frozen = slices.DeleteFunc(frozen, func(d *Device) bool { return parkedOnDemand(b, d) })
		if !thawWanted(b, frozen, seen) {
			continue
		}
		if _, busy := r.thawing.LoadOrStore(b.ID, true); busy {
			continue
		}
		go func(b *Box) {
			defer r.thawing.Delete(b.ID)
			tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deviceThawTimeout+time.Minute)
			defer cancel()
			// The list was read at the start of this round: reread it, and if the box froze (or stopped) meanwhile, leave the phone frozen until the box wakes.
			cur, err := s.store.Get(tctx, b.ID)
			if err != nil || cur.Status != StatusReady {
				return
			}
			s.thawDevices(tctx, cur)
		}(b)
	}
}

// thawWanted: whether frozen phones should come back now. Only those whose box was used again after they froze (the original host had no room on resume),
// or when the person has the box open in the app. Phones the reaper froze ahead of the box (parkIdleDevices) with no use since stay frozen;
// otherwise a box that freezes reviewFreezeAfter after handover (shorter than freezeAfter) would look in use and its phone would come back right after freezing.
func thawWanted(b *Box, frozen []*Device, seen bool) bool {
	if len(frozen) == 0 {
		return false
	}
	if seen {
		return true
	}
	used := lastUse(b)
	for _, d := range frozen {
		if d.FrozenAt == nil || used.After(*d.FrozenAt) {
			return true
		}
	}
	return false
}

// releaseIdleDevices: boxes with devices do not freeze (see checkMicroVM), but devices bill by the minute. With no tool call and nobody touching the screen
// (boxd's idleSec resets on screen and phone taps) for over deviceIdleRelease, ready devices are released; ones still booting are left alone.
// Phone apps awaiting review are released too (waiting for review does not hold the phone).
func (r *Reaper) releaseIdleDevices(ctx context.Context, b *Box, h Health, devs []*Device) {
	s := r.svc
	limit := s.deviceIdleRelease
	if limit <= 0 || h.IdleSec < int(limit.Seconds()) || s.now().Sub(lastUse(b)) < limit {
		return
	}
	for _, d := range devs {
		if d.Status != DeviceReady || (d.ReadyAt != nil && s.now().Sub(*d.ReadyAt) < limit) {
			continue
		}
		if err := s.ReleaseDeviceFor(ctx, b, d.ID); err != nil && !errors.Is(err, ErrNotFound) {
			log.Printf("[reaper] release idle device %s of %s: %v", d.ID, b.ID, err)
			continue
		}
		log.Printf("[reaper] box %s idle %s: released its %s device %s", b.ID, humanDuration(limit), d.Platform, d.ID)
	}
}

// busyWithCommands: a running foreground command means the agent is waiting on that call, so always busy. Background commands (dev server, API, long build) count as busy only
// within backgroundBusy after the last call: servers run forever, and without a cap a box running one would never freeze or stop and would bill indefinitely.
// Freezing keeps programs as they are, and they continue when the next call thaws the box. backgroundBusy 0 means background commands always count as busy.
func (r *Reaper) busyWithCommands(b *Box, h Health) bool {
	if h.Procs.Foreground > 0 {
		return true
	}
	if h.Procs.Running == 0 {
		return false
	}
	return r.svc.backgroundBusy <= 0 || r.svc.now().Sub(lastUse(b)) < r.svc.backgroundBusy
}

// recordingHolds: like background commands, a recording counts as busy only within backgroundBusy after the last call or wake. boxd recordings have no length limit,
// so one the agent forgot to stop would keep the box from ever freezing or stopping. Past the grace period it is treated as forgotten: stop it (no upload URL; the mp4 stays in the box at
// /work/.sbx/rec, available after thaw) and return false so this round freezes or stops as usual; if it cannot be stopped, still count as busy. backgroundBusy 0 means recordings always count as busy.
// afterReview (nobody opened it after handover, see reviewFreezeAt) gets no grace and stops the recording right away.
func (r *Reaper) recordingHolds(ctx context.Context, b *Box, h Health, afterReview bool) bool {
	if !h.Recording.Active {
		return false
	}
	s := r.svc
	if !afterReview && (s.backgroundBusy <= 0 || s.now().Sub(lastUse(b)) < s.backgroundBusy) {
		return true
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	res, err := s.boxd.Record(rctx, b, b.BoxToken, RecordRequest{Action: "stop"})
	cancel()
	if err != nil {
		log.Printf("[reaper] box %s: stop the recording left running %s after the last call: %v", b.ID, humanDuration(s.now().Sub(lastUse(b))), err)
		return true
	}
	log.Printf("[reaper] box %s: recording left running %s after the last call; stopped it, kept at /work/%s", b.ID, humanDuration(s.now().Sub(lastUse(b))), res.File)
	s.recordNow(ctx, b, eventFields{Kind: EventShot, Summary: "recording stopped", Detail: fmt.Sprintf("no tool call for %s; the video is at /work/%s", humanDuration(s.now().Sub(lastUse(b))), res.File)})
	return false
}

// urlActivityCounts: boxd's idleSec counts as activity only within limit after the last call or wake (lastUse); 0 means always.
// An open tab polls every few seconds, so counting it forever would keep the box from ever freezing or stopping; past the cap, URL requests alone no longer hold the box.
// The other holds (takeover, recording, link, running commands, devices) still apply.
func urlActivityCounts(now time.Time, b *Box, limit time.Duration) bool {
	return limit <= 0 || now.Sub(lastUse(b)) < limit
}

// checkDedicated: EC2 boxes have no microVM snapshot and cannot freeze; left alone they bill by the minute while idle until someone stops them.
// They stop after idleTimeoutMin idle (dedicatedIdleStop if unset). boxd in the box also tracks idleTimeoutMin, but it always counts background commands as busy,
// so a box running a server never gets there; hence it is computed here too. Same checks as freezing: no calls, no requests to boxd (counted only within dedicatedURLBusy
// after the last call), no takeover, no recording, no busy commands (busyWithCommands), no boxes linked in. Attached devices idle long enough are released first.
func (r *Reaper) checkDedicated(ctx context.Context, list []*Box) {
	s := r.svc
	now := s.now()
	for _, b := range list {
		if b.Status != StatusReady || b.TenantID == "" || !b.Reported() || personSeen(b, now) || b.Resident {
			continue
		}
		idle := now.Sub(lastUse(b))
		limit, why := s.dedicatedIdleStop, "on a dedicated machine, which cannot be frozen; set idleTimeoutMin to choose another limit"
		if b.IdleTimeoutMin > 0 {
			limit, why = time.Duration(b.IdleTimeoutMin)*time.Minute, fmt.Sprintf("over idleTimeoutMin %d", b.IdleTimeoutMin)
		}
		stopping := limit > 0 && idle >= limit
		releasing := s.deviceIdleRelease > 0 && idle >= s.deviceIdleRelease
		if !stopping && !releasing {
			continue
		}
		hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		h, err := s.boxd.Health(hctx, b, b.BoxToken)
		cancel()
		if err != nil || h.Takeover.Active || r.busyWithCommands(b, h) || h.ServedLinks > 0 {
			continue
		}
		if _, err := s.store.GetOpenTakeoverByBox(ctx, b.ID); err == nil {
			continue
		}
		// Awaiting review does not hold the box or its devices: release devices and stop the box per the usual idle rules (otherwise it keeps billing).
		if devs, err := s.store.ListDevicesForBox(ctx, b.ID); err == nil && len(devs) > 0 {
			r.releaseIdleDevices(ctx, b, h, devs)
		}
		if !stopping || (h.IdleSec < int(limit.Seconds()) && urlActivityCounts(now, b, s.dedicatedURLBusy)) || r.recordingHolds(ctx, b, h, false) {
			continue
		}
		reason := fmt.Sprintf("idle for %s %s", idle.Round(time.Minute), why)
		if err := s.reclaim(ctx, b, reason); err != nil {
			log.Printf("[reaper] stop idle dedicated box %s: %v", b.ID, err)
		}
	}
}

// checkHosts: hosts whose heartbeat has been gone too long and whose machine cannot be reached are marked gone; their boxes go back to their exports on S3, and those without one are interrupted (lostOnHost).
// Machines marked gone are terminated by the host pool as unclaimed (reapOrphans), taking the boxes' /work with them, so gone is only for machines that are really gone.
func (r *Reaper) checkHosts(ctx context.Context) {
	s := r.svc
	hosts, err := s.store.ListHosts(ctx)
	if err != nil {
		log.Printf("[reaper] list hosts: %v", err)
		return
	}
	now := s.now()
	for _, h := range hosts {
		gone := (h.LastHeartbeatAt != nil && now.Sub(*h.LastHeartbeatAt) > HostGoneAfter) ||
			(h.LastHeartbeatAt == nil && now.Sub(h.CreatedAt) > 15*time.Minute)
		if !gone {
			continue
		}
		boxesOnHost, err := s.store.ListLiveOnHost(ctx, h.HostID)
		if err != nil {
			log.Printf("[reaper] boxes on host %s: %v", h.HostID, err)
			continue
		}
		// Heartbeats come through the public ALB (hostd's CONTROL_URL): an ALB or control problem, or a stuck hostd, stops them
		// while the machine and its boxes are fine. So before marking gone, ask the machine directly inside the VPC (machineAnswers): if hostd or any box answers,
		// keep the host and boxes and wait for the heartbeat to return (a stale heartbeat already stops new placements); only if nothing answers is the machine really gone.
		if h.LastHeartbeatAt != nil {
			if who := r.machineAnswers(ctx, h, boxesOnHost); who != "" {
				log.Printf("[reaper] ALERT host %s: no heartbeat for %s, but %s answers directly; keeping it and its boxes",
					h.HostID, now.Sub(*h.LastHeartbeatAt).Round(time.Second), who)
				continue
			}
		}
		log.Printf("[reaper] host %s silent and neither its hostd nor any of its %d boxes answer, marking gone", h.HostID, len(boxesOnHost))
		if err := s.store.SetHostState(ctx, h.HostID, HostGone); err != nil {
			log.Printf("[reaper] host %s gone: %v", h.HostID, err)
			continue
		}
		for _, b := range boxesOnHost {
			if b.SafeElsewhere() {
				// Frozen and exported to S3: the next resume imports it from S3 onto another host, so it is not interrupted.
				log.Printf("[reaper] box %s on gone host %s stays frozen (exported to %s)", b.ID, h.HostID, b.ParkedURI)
				continue
			}
			if _, err := s.lostOnHost(ctx, b, "host gone"); err != nil {
				log.Printf("[reaper] box %s on gone host %s: %v", b.ID, h.HostID, err)
			}
		}
	}
}

// archiveUnanswering: the VM is still on the host and Firecracker is alive, but boxd has not answered for heartbeatDeadline (memory exhausted in the box,
// boxd killed and the like). Its memory is not worth coming back to, so it is treated like a box whose VM died (lost_box.go): the host keeps its data disk, it is
// marked to archive, and any later call boots the same box from that disk with /work intact, rerunning the background commands; the handover stays.
// While nothing can take a cold snapshot, the memory is frozen along with it, since that is then its only way back.
// If the host cannot park it, nothing is thrown away: the VM stays where it is and the next round tries again.
func (r *Reaper) archiveUnanswering(ctx context.Context, b *Box) {
	s := r.svc
	reason := "boxd unreachable for " + heartbeatDeadline.String()
	if err := s.freezeToStop(ctx, b, reason, s.canArchive(ctx, b)); err != nil {
		log.Printf("[reaper] ALERT box %s: %s, and its host could not set it aside yet; it stays there with /work and the next round tries again: %v", b.ID, reason, err)
		return
	}
	if _, ok := lostCopyAt(b); ok {
		return // it was already gone from its host and now points at its export
	}
	s.archiveFromDisk(ctx, b, reason)
	s.recordNow(ctx, b, eventFields{Kind: EventStop, Summary: reason + "; set aside with /work, the next call boots it again from its disk"})
	log.Printf("[reaper] ALERT box %s: %s; set aside with /work, the next call boots it again from its disk", b.ID, reason)
}

// machineAnswerWait: how long to wait when asking a host directly (hostd and its boxes in parallel).
const machineAnswerWait = 10 * time.Second

// machineAnswers asks the host's hostd and every box's boxd in parallel inside the VPC and returns the first to give an HTTP response ("its hostd", "box <id>"),
// or "" if none does. Any boxd status code counts: a response means the machine is still there. Parked frozen boxes have no running boxd and are skipped.
func (r *Reaper) machineAnswers(ctx context.Context, h *Host, boxes []*Box) string {
	s := r.svc
	actx, cancel := context.WithTimeout(ctx, machineAnswerWait)
	defer cancel()
	answers := make(chan string, len(boxes)+1)
	asked := 1
	go func() {
		if s.microvm.HostAnswers(actx, h) {
			answers <- "its hostd"
			return
		}
		answers <- ""
	}()
	for _, b := range boxes {
		if b.Status == StatusFrozen || b.PrivateIP == "" {
			continue
		}
		asked++
		go func(b *Box) {
			_, err := s.boxd.Health(actx, b, b.BoxToken)
			var be *BoxdError
			if err == nil || errors.As(err, &be) {
				answers <- "box " + b.ID
				return
			}
			answers <- ""
		}(b)
	}
	for ; asked > 0; asked-- {
		select {
		case who := <-answers:
			if who != "" {
				return who
			}
		case <-actx.Done():
			return ""
		}
	}
	return ""
}

// checkStale checks machine state and boxd health for boxes without a heartbeat for 3 minutes; stopping boxes are not checked, and now is when boxes was read (both as in checkMicroVM).
func (r *Reaper) checkStale(ctx context.Context, boxes []*Box, now time.Time) {
	s := r.svc
	var stale []*Box
	var ids []string
	for _, b := range boxes {
		if b.Reported() && b.Status != StatusStopping && now.Sub(b.UpdatedAt) > heartbeatDeadline {
			stale = append(stale, b)
			ids = append(ids, b.InstanceID)
		}
	}
	if len(stale) == 0 {
		return
	}
	infos, err := s.launcher.Describe(ctx, ids)
	if err != nil {
		log.Printf("[reaper] describe stale instances: %v", err)
		return
	}
	for _, b := range stale {
		info, ok := infos[b.InstanceID]
		switch {
		case !ok || info.State == "terminated" || info.State == "shutting-down" || info.State == "stopped" || info.State == "stopping":
			reason := "instance gone (" + info.State + ")"
			if info.SpotInterrupted() {
				reason = "spot interruption: " + info.StateReason
			}
			_ = s.MarkInterrupted(ctx, b, reason)
		default:
			hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, err := s.boxd.Health(hctx, b, s.signer.BootToken(b.ID))
			cancel()
			if err != nil {
				_ = s.MarkInterrupted(ctx, b, "boxd unreachable for "+heartbeatDeadline.String())
			} else {
				_ = s.store.Heartbeat(ctx, b.ID)
			}
		}
	}
}

// reapOrphans terminates tagged machines the table does not know, and marks live boxes whose machine is gone as interrupted.
func (r *Reaper) reapOrphans(ctx context.Context, byInstance map[string]*Box) {
	s := r.svc
	infos, err := s.launcher.ListTagged(ctx)
	if err != nil {
		log.Printf("[reaper] list tagged instances: %v", err)
		return
	}
	seen := map[string]bool{}
	now := s.now()
	for _, info := range infos {
		seen[info.InstanceID] = true
		if _, live := byInstance[info.InstanceID]; live {
			continue
		}
		if now.Sub(info.LaunchTime) < orphanGrace {
			continue
		}
		b, err := s.store.Get(ctx, info.BoxID)
		if err == nil && !Final(b.Status) && b.InstanceID == "" {
			continue
		}
		log.Printf("[reaper] orphan instance %s (box %s, state %s), terminating", info.InstanceID, info.BoxID, info.State)
		if err := s.launcher.Terminate(ctx, info.InstanceID); err != nil {
			log.Printf("[reaper] terminate orphan %s: %v", info.InstanceID, err)
		}
	}
	for id, b := range byInstance {
		if seen[id] || now.Sub(b.CreatedAt) < orphanGrace {
			continue
		}
		_ = s.MarkInterrupted(ctx, b, "instance no longer exists")
	}
}

// cleanEvents drops expired activity records; every 10 minutes is enough (the reaper runs every 30 seconds).
func (r *Reaper) cleanEvents(ctx context.Context) {
	now := r.svc.now()
	if !r.lastEventClean.IsZero() && now.Sub(r.lastEventClean) < 10*time.Minute {
		return
	}
	r.lastEventClean = now
	r.svc.dropExpiredRestores(ctx)
	r.svc.dropExpiredColds(ctx)
	n, keys, err := r.svc.store.DeleteOldBoxMessages(ctx, now.Add(-eventRetention))
	if err != nil {
		log.Printf("[reaper] clean messages: %v", err)
	} else if n > 0 {
		log.Printf("[reaper] dropped %d old messages (%d attached images)", n, len(keys))
	}
	for _, key := range keys {
		if err := r.svc.artifacts.Delete(ctx, key); err != nil {
			log.Printf("[reaper] delete message image %s: %v", key, err)
		}
	}
	n, keys, err = r.svc.store.DeleteOldBoxEvents(ctx, now)
	if err != nil {
		log.Printf("[reaper] clean activity records: %v", err)
	} else if n > 0 || len(keys) > 0 {
		log.Printf("[reaper] dropped %d activity records (without screenshots over %s, with screenshots over %s), deleted %d screenshots and recordings", n, eventRetention, mediaRetention, len(keys))
	}
	for _, key := range keys {
		if err := r.svc.artifacts.Delete(ctx, key); err != nil {
			log.Printf("[reaper] delete step image %s: %v", key, err)
		}
	}
	r.svc.SweepAITestShots(ctx, now)
	if n, err := r.svc.store.DeleteOldAgents(ctx, now.Add(-eventRetention)); err != nil {
		log.Printf("[reaper] clean agent heartbeats: %v", err)
	} else if n > 0 {
		log.Printf("[reaper] dropped %d agents with no heartbeat for over %s", n, eventRetention)
	}
}
