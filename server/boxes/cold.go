package boxes

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/parallel-preview/parallelpreview/server/placement"
)

// cold.go — cold snapshots. Like Vercel, Modal, Daytona and E2B, boxes have two kinds of snapshot,
// hot and cold, so a box can still be brought back long after it was frozen.
//
//   - Hot snapshot: memory + data disk saved by hostd at freeze; thaws in under a second and is kept until
//     the idle rule reaps the box (frozenRetention, 24 hours).
//   - Cold snapshot: when the idle rule reaps a frozen box, the reaper first has the host save the data disk's
//     changed blocks to S3 (cold/<box>/<frozen time>/, hostd coldsnap) and only then reaps it (archive): the box
//     becomes "archived" — status stays terminated (no machine, no runtime billed) and cold_uri points at the
//     cold snapshot. It is kept ColdRetention after archiving (7 days; counted from the last use if the box was
//     used after archiving) and billed at the artifact_storage rate (usage.Meter.MeterColdSnapshots).
//   - Opening restores it: whoever opens an archived box from wherever — any AI tool call (ready), the App or a
//     handoff link (WakeForPerson), the box URL in a browser (edge via /v1/internal/boxes/:id/wake),
//     sandbox_start {restore} — goes through restoreCold: cold-launch from the cold snapshot back into the same box
//     id and URLs, claim it once boxd reports in, then rerun the background commands that were running at freeze
//     (rerunBackground).
//   - Boxes someone stopped (sandbox_stop, App, API) take the same path: freeze, record stop_requested_at, and the
//     reaper archives without waiting for the idle rule (stop.go).
//   - Archiving does not cancel a handoff: it is cancelled only when the cold snapshot expires or the archived box
//     is stopped again.
//   - If no cold snapshot can be taken (only old hostd versions, no image recorded for the box, S3 errors beyond
//     coldSnapGiveUp), the box is reaped the plain way: the hot snapshot's export is kept for restoreWindow.
//   - Until one of the two is on S3, the parked copy on the host is the only one: the box stays frozen there and both
//     are tried again every round, for as long as an archive would have been kept (ColdRetention, reaper.reclaimFrozen).

const (
	// ColdRetention is how long a cold snapshot is kept: 7 days after archiving, the same for every account (ColdUntil).
	// Cold snapshots use standard storage (Glacier bills at least 90 days, which a 7-day retention can't use).
	// The MCP descriptions and docs quote this number.
	ColdRetention = 7 * 24 * time.Hour
	// coldSnapGiveUp: if a frozen box that is due for reaping still has no cold snapshot after this long, its hot
	// snapshot's export is as good, and it is reaped the plain way (the export is kept for restoreWindow).
	coldSnapGiveUp = 2 * time.Hour
	// coldRestoreWait: the longest a restore from a cold snapshot may take (download the diff, cold launch, boxd
	// reports in, claim); also the boot deadline the reaper gives a restoring box.
	coldRestoreWait = 10 * time.Minute
	// coldRestoringReason is the status_reason of a box being restored.
	coldRestoringReason = "restoring from its archived copy"
	// HostFeatureColdSnapshot: hostd can take cold snapshots and cold-launch from them (POST /v1/boxes/{id}/coldsnap,
	// create with cold).
	HostFeatureColdSnapshot = "coldSnapshot"
)

// ErrColdUnavailable: no cold snapshot can be taken of this box (no host's hostd supports it, or the box has no
// image recorded); the reaper reaps it the plain way.
var ErrColdUnavailable = errors.New("no host can take a cold snapshot of this box")

// Archived reports an archived box: reaped by the idle rule with its cold snapshot kept; opening it restores it.
func (b *Box) Archived() bool { return b.Status == StatusTerminated && b.ColdURI != "" }

// PublicStatus is the status the API, MCP and App see: an archived box is archived (terminated in the database);
// one someone stopped that is frozen awaiting archive is stopping (stop.go; older Apps understand it too); the
// rest is the stored status.
func PublicStatus(b *Box) string {
	switch {
	case b.Archived():
		return StatusArchived
	case stopRequested(b):
		return StatusStopping
	}
	return b.Status
}

// RestoringCold reports a box being restored from its cold snapshot (claimed, awaiting cold launch and claim).
// A box that is ready but still finishing up (rerunning background commands, deleting the snapshot) doesn't
// count: it is already usable.
func (b *Box) RestoringCold() bool {
	return b.ColdRestoreAt != nil && b.ColdURI != "" && b.Status == StatusClaimed
}

// ColdUntil is when an archived box's cold snapshot expires: ColdRetention after the later of archiving and last
// use; zero for a box that isn't archived. It counts from archiving because the idle rule reaps by last use
// (idleTimeoutMin can be up to 7 days too), so counting from last use could expire it the moment it is archived.
// A failed restore counts as a use (Store.ColdRestoreFailed) and restarts the clock. Same condition as
// Store.ListExpiredColds.
func ColdUntil(b *Box) time.Time {
	if !b.Archived() {
		return time.Time{}
	}
	since := lastUse(b)
	if b.ColdAt != nil && b.ColdAt.After(since) {
		since = *b.ColdAt
	}
	return since.Add(ColdRetention)
}

// coldPrefix is the cold snapshot location for this freeze: s3://<bucket>/cold/<box>/<frozen time>/ (every
// attempt for the same freeze uses the same prefix).
func coldPrefix(bucket string, b *Box) string {
	at := time.Now()
	if b.FrozenAt != nil {
		at = *b.FrozenAt
	}
	return "s3://" + bucket + "/cold/" + b.ID + "/" + at.UTC().Format("20060102T150405Z") + "/"
}

// ---- Placement: which host takes the snapshot, which host cold-launches ----

// ColdSnapStep runs one step of taking a cold snapshot (hostd works in the background; the reaper calls this each
// round) and returns the result and true when done. If the box is parked on a host that supports it, that host
// takes it; if not there (host gone, hostd doesn't know it) but exported, a capable host snapshots from the export;
// if the original host runs an old hostd, it first exports to S3 and a newer host takes over. Otherwise
// ErrColdUnavailable.
func (m *MicroVM) ColdSnapStep(ctx context.Context, b *Box, dest string) (placement.ColdSnapResult, bool, error) {
	h, herr := m.hostOf(ctx, b)
	local := herr == nil && h.State != HostGone
	if local && h.HasFeature(HostFeatureColdSnapshot) {
		res, done, err := m.client.ColdSnap(ctx, m.Target(h), b.ID, dest, "")
		if !(errors.Is(err, placement.ErrNotFound) && b.ParkedURI != "") {
			return res, done, err
		}
	}
	if b.ParkedURI == "" && (!local || !h.HasFeature(HostFeatureExportFrozen)) {
		return placement.ColdSnapResult{}, false, ErrColdUnavailable
	}
	// No host can take it (new AMI not rolled out yet): reap the plain way; exportedForRestore handles the export
	host, err := m.coldSnapHost(ctx, b)
	if err != nil {
		return placement.ColdSnapResult{}, false, err
	}
	if b.ParkedURI == "" {
		// The original host runs an old hostd and can't: export to S3 first, then a newer host snapshots the export
		exported, err := m.ExportStep(ctx, b)
		if err != nil || exported == "" {
			return placement.ColdSnapResult{}, false, err
		}
		fresh, err := m.store.Get(ctx, b.ID)
		if err != nil {
			return placement.ColdSnapResult{}, false, err
		}
		b.ParkedURI = fresh.ParkedURI
	}
	return m.client.ColdSnap(ctx, m.Target(host), b.ID, dest, b.ParkedURI)
}

// coldSnapHost picks a host to take a cold snapshot from an export: ready, fresh heartbeat, capable hostd, enough
// disk. The box id always picks the same host (hostd's work state lives there; switching hosts each round would
// restart each round); it changes only when the hosts change.
func (m *MicroVM) coldSnapHost(ctx context.Context, b *Box) (*Host, error) {
	return m.coldSnapHostExcept(ctx, b, "")
}

// coldSnapHostExcept is coldSnapHost excluding host except (during a rescue the original host has already
// failed, thaw_rescue.go).
func (m *MicroVM) coldSnapHostExcept(ctx context.Context, b *Box, except string) (*Host, error) {
	hosts, err := m.store.ListHosts(ctx)
	if err != nil {
		return nil, err
	}
	var ok []*Host
	for _, h := range hosts {
		if (except != "" && h.HostID == except) || h.State != HostReady || h.RetiringAt != nil || h.LastHeartbeatAt == nil || time.Since(*h.LastHeartbeatAt) > HostHeartbeatStale ||
			!h.HasFeature(HostFeatureColdSnapshot) || m.disk.Low(h) {
			continue
		}
		ok = append(ok, h)
	}
	if len(ok) == 0 {
		return nil, ErrColdUnavailable
	}
	sort.Slice(ok, func(i, j int) bool { return ok[i].HostID < ok[j].HostID })
	f := fnv.New32a()
	_, _ = f.Write([]byte(b.ID))
	return ok[int(f.Sum32()%uint32(len(ok)))], nil
}

// coldHostFeatures is what a host must support to restore this box from a cold snapshot: cold launch, plus what
// the box's egress needs (requiredHostFeatures).
func coldHostFeatures(b *Box) []string {
	return append(requiredHostFeatures(b.Egress), HostFeatureColdSnapshot)
}

// ProvisionCold cold-launches the same box from its cold snapshot on a ready host with room that supports cold
// launch (fullest first, like Provision); warm boxes may be evicted. Cold launch needs no golden snapshot, but the
// host needs the box's image (hostd pulls it first if missing).
func (m *MicroVM) ProvisionCold(ctx context.Context, b *Box) (PlacementRow, error) {
	hosts, err := m.store.ListPlaceableHosts(ctx, HostHeartbeatStale, b.Size, coldHostFeatures(b)...)
	if err != nil {
		return PlacementRow{}, err
	}
	currentHostsFirst(m.current(), hosts, placeableHost)
	roomierDisksFirst(m.disk, hosts, placeableHost)
	ud := m.userData(b)
	last := error(placement.ErrNoCapacity)
	for _, h := range hosts {
		if m.disk.Low(h.Host) {
			continue
		}
		evict := m.evictFor(ctx, h.HostID, h.FreeSlots(), b.Size.OrOne(), h.Warm, "made room to restore box "+b.ID)
		p, err := m.client.ProvisionCold(ctx, m.Target(h.Host), b.ID, b.ImageID, float64(b.Size.OrOne()), ud, b.ColdURI, evict)
		if errors.Is(err, placement.ErrNoCapacity) {
			continue
		}
		if hostFailed(err) {
			log.Printf("[boxes] box %s could not be restored on host %s (%v); trying another host", b.ID, h.HostID, err)
			last = fmt.Errorf("host %s: %w", h.HostID, err)
			continue
		}
		if err != nil {
			return PlacementRow{}, fmt.Errorf("host %s: %w", h.HostID, err)
		}
		logRestored("archived box", h.Host, b, p)
		return m.placedRow(h.Host, b, p), nil
	}
	return PlacementRow{}, last
}

// ---- Reaper: take the cold snapshot, archive ----

type coldOutcome int

const (
	coldPending     coldOutcome = iota // still in progress (or this round failed; retried next round)
	coldDone                           // taken; ready to archive
	coldUnavailable                    // nothing can take one right now: the export has to do
)

// coldStep is the reaper's step before reaping a frozen box: take the cold snapshot and record it once taken.
// The caller holds the thaw claim (Store.ClaimThaw).
func (s *Service) coldStep(ctx context.Context, b *Box) coldOutcome {
	if b.ColdURI != "" {
		return coldDone // taken last round; archiving didn't finish
	}
	fs, ok := s.artifacts.(frozenStore)
	if s.microvm == nil || !ok || b.PlacementKind != PlacementMicroVM || b.ImageID == "" {
		return coldUnavailable
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	res, done, err := s.microvm.ColdSnapStep(cctx, b, coldPrefix(fs.Bucket(), b))
	cancel()
	switch {
	case errors.Is(err, ErrColdUnavailable):
		return coldUnavailable
	case err != nil:
		log.Printf("[reaper] cold snapshot of %s: %v", b.ID, err)
		return coldPending
	case !done:
		return coldPending
	}
	if err := s.recordCold(ctx, b, res); err != nil {
		log.Printf("[reaper] box %s: %v", b.ID, err)
		return coldPending
	}
	log.Printf("[reaper] box %s: cold snapshot %s (%s stored, %s changed)", b.ID, res.URI, gib(res.StoredBytes), gib(res.DataBytes))
	return coldDone
}

// recordCold records a finished cold snapshot on its box. A box that is no longer frozen was stopped meanwhile and doesn't
// need it; on any other error it stays on S3, since the table may already point at it, and the next try records it.
func (s *Service) recordCold(ctx context.Context, b *Box, res placement.ColdSnapResult) error {
	if err := s.store.SetCold(ctx, b.ID, res.URI, res.StoredBytes); err != nil {
		if errors.Is(err, ErrNotFound) {
			s.dropColdPrefix(ctx, b.ID, res.URI)
		}
		return fmt.Errorf("record its cold snapshot: %w", err)
	}
	b.ColdURI, b.ColdBytes = res.URI, res.StoredBytes
	return nil
}

// archive reaps a frozen box for the idle rule (or because someone stopped it) and keeps its cold snapshot
// (reaper.reclaimFrozen): it releases the machine like Stop, deletes the hot snapshot's export (the cold snapshot
// replaces it), keeps the handoff, and a later open restores from the cold snapshot.
func (s *Service) archive(ctx context.Context, b *Box, reason string) error {
	if err := s.stop(ctx, b, "archived: "+reason, stopArchive); err != nil {
		return err
	}
	if err := s.store.MarkArchived(ctx, b.ID); err != nil {
		log.Printf("[boxes] box %s archived, but its archive time was not recorded: %v", b.ID, err)
	}
	return nil
}

// ---- Opening restores ----

// restoreCold brings an archived box back from its cold snapshot (same id, same URLs) and returns the ready box;
// every entry point that meets an archived box comes here. Only one restore of a box runs at a time:
// Store.ReviveCold lets just one call move it from terminated to claimed, and the others (on other control tasks
// too) wait for it. It finishes even if the caller disconnects: stopping halfway would leave the box stuck in
// claimed. It doesn't restore when credits run out (including staff boxes), a persistent folder was taken by another
// box, or the fixed IP cannot be attached. The start event in the activity log is recorded only once the box is ready
// (finishColdRestore): attempts that found no room or failed to boot and fell back to archived aren't starts
// (while a person waits in the App it calls every 15 seconds, and PersonWaker calls on their behalf, each landing here).
func (s *Service) restoreCold(ctx context.Context, b *Box) (*Box, error) {
	if b.RestoringCold() {
		return s.waitColdRestore(ctx, b.ID)
	}
	if s.microvm == nil {
		return nil, errors.New("microvm placement is not configured on this control plane")
	}
	gate, err := s.creditGate(ctx, b.TenantID, b.Employee, b.System)
	if err != nil {
		return nil, err
	}
	if !gate.Allowed {
		return nil, userErr(402, "box %s is archived; restoring it starts it again. %s", b.ID, NoCreditsMessage(gate))
	}
	if err := s.checkPersistFree(ctx, b.TenantID, b.Persist); err != nil {
		return nil, err
	}
	if b.Egress == EgressDedicated {
		if err := s.preparePinnedEgress(ctx, b); err != nil {
			return nil, err
		}
	}
	won, err := s.store.ReviveCold(ctx, b.ID, coldRestoringReason)
	if err != nil {
		return nil, err
	}
	if !won {
		return s.waitColdRestore(ctx, b.ID)
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), coldRestoreWait)
	defer cancel()
	log.Printf("[boxes] box %s: restoring from its archived copy %s", b.ID, b.ColdURI)
	fresh, err := s.store.Get(rctx, b.ID)
	if err != nil {
		return nil, err
	}
	row, err := s.microvm.ProvisionCold(rctx, fresh)
	if err != nil {
		s.coldRestoreFailed(rctx, fresh, "restore failed: "+err.Error())
		if errors.Is(err, placement.ErrNoCapacity) {
			return nil, s.wakeNoRoom(rctx, fresh, coldHostFeatures(fresh), "archived", "restore")
		}
		return nil, userErr(502, "box %s could not be restored from its archived copy: %v. The copy is kept until %s; any call on the box tries again.",
			b.ID, err, s.clock().Add(ColdRetention).UTC().Format(time.RFC3339))
	}
	if err := s.store.SetPlacement(rctx, b.ID, row); err != nil {
		s.coldRestoreFailed(rctx, fresh, "restore failed: "+err.Error())
		return nil, err
	}
	if placed, err := s.store.Get(rctx, b.ID); err == nil && placed.Reported() && placed.ReadyAt == nil {
		s.ClaimReported(placed)
	}
	ready, err := s.waitColdRestore(rctx, b.ID)
	if err != nil {
		return nil, err
	}
	s.finishColdRestore(rctx, ready, row)
	return s.store.Get(ctx, b.ID)
}

// coldMoveWait: when cold-launching from the data disk onto another host, how long one call waits for the cold
// snapshot; if not done yet it returns 503 and the next call keeps waiting (hostd always snapshots a given box id on
// the same host, where its work state stays).
const coldMoveWait = 10 * time.Minute

// coldMovePollEvery: how often hostd is polled while waiting for the cold snapshot.
var coldMovePollEvery = 3 * time.Second

// thawFromDisk restores a box whose frozen snapshot no host can resume (ErrNoHostForSnapshot: no host of the
// instance family that saved it has room and the host pool doesn't normally run that family — boxes frozen on the
// old type after a host type change end up here): take a cold snapshot and archive as the reaper does, then
// immediately cold-launch from it on any host. The data disk survives, in-memory processes don't; background
// commands running at freeze are rerun (finishColdRestore). If no cold snapshot can be taken, it returns no-room as before.
func (s *Service) thawFromDisk(ctx context.Context, b *Box, cause error) (*Box, error) {
	log.Printf("[boxes] box %s: %v; restarting it from its disk on another host", b.ID, cause)
	deadline := s.clock().Add(coldMoveWait)
	for {
		switch s.coldStep(ctx, b) {
		case coldDone:
			reason := "its memory snapshot only resumes on " + hostFamily(b.InstanceType) + " hosts and none can take it; restarting it from its disk"
			if err := s.archive(ctx, b, reason); err != nil {
				return nil, fmt.Errorf("thaw %s from its disk: %w", b.ID, err)
			}
			archived, err := s.store.Get(ctx, b.ID)
			if err != nil {
				return nil, err
			}
			return s.restoreCold(ctx, archived)
		case coldUnavailable:
			return nil, s.wakeNoRoom(ctx, b, requiredHostFeatures(b.Egress), "frozen", "resume")
		}
		if !s.clock().Before(deadline) {
			return nil, &ThawWaitError{Reason: WakeMoving, UserError: &UserError{Status: 503,
				Msg: fmt.Sprintf("box %s is being restarted from its disk on another kind of host; try again in %s", b.ID, CapacityRetryWait)}}
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("thaw %s from its disk: %w", b.ID, ctx.Err())
		case <-time.After(coldMovePollEvery):
		}
	}
}

// waitColdRestore waits for a restoring box to be ready (the restore may run in another request or control task);
// if it fell back to archived it returns an error and the next call tries again.
func (s *Service) waitColdRestore(ctx context.Context, id string) (*Box, error) {
	deadline := s.clock().Add(coldRestoreWait)
	for {
		b, err := s.store.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		switch {
		case b.Status == StatusReady || b.Status == StatusTakeover:
			return b, nil
		case b.Archived():
			return nil, userErr(502, "box %s could not be restored from its archived copy (%s); the copy is kept, so any call on the box tries again", id, b.StatusReason)
		case Final(b.Status):
			return nil, s.operable(b)
		case !s.clock().Before(deadline):
			return nil, userErr(504, "box %s is still being restored from its archived copy; call again in a minute", id)
		}
		select {
		case <-ctx.Done():
			return nil, userErr(504, "box %s is still being restored from its archived copy; call again in a minute", id)
		case <-time.After(time.Second):
		}
	}
}

// coldRestoreFailed tears down a half-restored box and puts it back to archived: the cold snapshot and handoff are
// kept, and the next open tries again.
func (s *Service) coldRestoreFailed(ctx context.Context, b *Box, reason string) {
	ctx = context.WithoutCancel(ctx)
	log.Printf("[boxes] box %s: %s; back to archived", b.ID, reason)
	if cur, err := s.store.Get(ctx, b.ID); err == nil && cur.PlacementRef != "" {
		if err := s.terminatePlacement(ctx, cur); err != nil {
			log.Printf("[boxes] terminate the half-restored %s: %v", b.ID, err)
		}
	}
	s.releaseEgress(ctx, b)
	if err := s.store.ColdRestoreFailed(ctx, b.ID, "archived: "+reason); err != nil {
		log.Printf("[boxes] put %s back to archived: %v", b.ID, err)
	}
}

// finishColdRestore finishes up once a restored box is ready: delete the cold snapshot (the box is live again; the
// next archive takes a new one), reattach persistent folders, reconnect the pinned egress, refresh the registry,
// and rerun background commands that were running at freeze. Each failure is only logged, so a restored box never
// counts as failed.
func (s *Service) finishColdRestore(ctx context.Context, b *Box, row PlacementRow) {
	if err := s.store.ColdRestored(ctx, b.ID); err != nil {
		log.Printf("[boxes] box %s restored: clear the restoring mark: %v", b.ID, err)
	}
	if err := s.store.ClearWait(ctx, b.ID); err != nil {
		log.Printf("[boxes] box %s restored: clear its wait: %v", b.ID, err)
	}
	for _, name := range b.Persist {
		if _, err := s.attachPersist(ctx, b, name); err != nil {
			log.Printf("[boxes] box %s restored, but its persistent folder %q could not be attached: %v", b.ID, name, err)
		}
	}
	if err := s.connectEgress(ctx, b); err != nil {
		log.Printf("[egress] box %s after restore: %v (retried on its next call)", b.ID, err)
	}
	if s.registryDue(b) {
		if err := s.refreshRegistry(ctx, b); err != nil {
			log.Printf("[boxes] registry refresh on %s after restore: %v", b.ID, err)
		}
	}
	since := s.clock()
	if b.ColdRestoreAt != nil {
		since = *b.ColdRestoreAt
	}
	rerun := s.rerunBackground(ctx, b, since)
	s.dropCold(ctx, b, "restored", "")
	summary := "restored from its archived copy"
	if len(rerun) > 0 {
		summary += "; restarted " + strings.Join(rerun, ", ")
	}
	s.recordNow(ctx, b, eventFields{Kind: EventStart, Summary: summary})
	log.Printf("[boxes] box %s %s (host %s)", b.ID, summary, row.Ref)
}

// boxd gives this end reason to jobs that were still running in a previous boot.
const rebootEnded = "the box restarted"

// endedByReboot reports a job that a restart of the box ended, no longer than 10 minutes before since.
func endedByReboot(p ProcStatus, since time.Time) bool {
	if !strings.HasPrefix(p.EndReason, rebootEnded) {
		return false
	}
	finished, err := time.Parse(time.RFC3339Nano, p.FinishedAt)
	return err == nil && !finished.Before(since.Add(-10*time.Minute))
}

// rerunRequest is the call that starts an ended background job again; false when the job cannot be started from what boxd lists.
// GET /procs only carries readyWhen. The log pattern may contain spaces, slashes and " or ".
func rerunRequest(p ProcStatus) (ExecRequest, bool) {
	if p.Foreground || p.Running || p.BgID == "" || p.Cmd == "" {
		return ExecRequest{}, false
	}
	// boxd may have masked secret values in the command. Don't rerun the mask as a shell wildcard.
	if strings.Contains(p.Cmd, "****") || (p.User != "" && p.User != "root" && p.User != "tester") {
		return ExecRequest{}, false
	}
	req := ExecRequest{Cmd: p.Cmd, Cwd: p.Cwd, User: p.User, Owner: p.Owner, Background: true, Note: p.Note}
	ready := p.ReadyWhen
	if port, ok := strings.CutPrefix(ready, "port "); ok {
		n, rest, _ := strings.Cut(port, " or ")
		if portNumber, err := strconv.Atoi(n); err == nil && portNumber > 0 && portNumber <= 65535 {
			req.ReadyPort = portNumber
		}
		ready = rest
	}
	if pattern, ok := strings.CutPrefix(ready, "log /"); ok && strings.HasSuffix(pattern, "/") {
		req.ReadyLog = strings.TrimSuffix(pattern, "/")
	}
	return req, true
}

// rerunBackground starts the background jobs again that the box's restart ended. It uses boxd's background job list, without logs. Reading the whole history through exec gets only
// the last 16 KiB, so a box with a longer history would miss earlier services.
func (s *Service) rerunBackground(ctx context.Context, b *Box, since time.Time) []string {
	ectx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	procs, _, err := s.boxd.Procs(ectx, b, b.BoxToken, -1)
	if err != nil {
		log.Printf("[boxes] box %s restored: list its background commands: %v", b.ID, err)
		return nil
	}
	restarted, _ := s.rerun(ectx, b, slices.DeleteFunc(procs, func(p ProcStatus) bool { return !endedByReboot(p, since) }), "restart after restoring from the archived copy")
	return restarted
}

// rerun starts these ended background jobs again, those started earlier first (later ones may depend on them), and names the ones it started and the ones it could not. note is for jobs that have none of their own.
func (s *Service) rerun(ctx context.Context, b *Box, ended []ProcStatus, note string) (restarted, not []string) {
	sort.SliceStable(ended, func(i, j int) bool { return ended[i].StartedAt < ended[j].StartedAt })
	for _, rec := range ended {
		label := jobLabel(rec)
		req, ok := rerunRequest(rec)
		if !ok {
			not = append(not, strconv.Quote(label))
			continue
		}
		if req.Note == "" {
			req.Note = note
		}
		started, err := s.boxd.Exec(ctx, b, b.BoxToken, req)
		if err == nil && started.BgID == "" {
			err = errors.New("boxd returned no background id")
		}
		if err != nil {
			log.Printf("[boxes] box %s: restart %q (%s): %v", b.ID, label, rec.BgID, err)
			not = append(not, strconv.Quote(label))
			continue
		}
		log.Printf("[boxes] box %s: restarted %q as %s (was %s)", b.ID, label, started.BgID, rec.BgID)
		restarted = append(restarted, fmt.Sprintf("%q (%s)", label, started.BgID))
	}
	return restarted, not
}

// jobLabel is what a background command is called on the timeline: its note, or the start of its command line.
func jobLabel(p ProcStatus) string {
	if p.Note != "" {
		return p.Note
	}
	return firstLine(p.Cmd, 60)
}

func firstLine(s string, max int) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

// ---- Deleting cold snapshots ----

// dropCold deletes the box's cold snapshot (the S3 copy and the stored record); when closeReviewsBy is set it also
// cancels its handoff waiting for review, recording who closed it (ReviewClosedByStop when an archived box is
// stopped again, ReviewClosedByPlatform when the snapshot expires: the box won't come back).
func (s *Service) dropCold(ctx context.Context, b *Box, why, closeReviewsBy string) {
	if b.ColdURI != "" {
		s.dropColdPrefix(ctx, b.ID, b.ColdURI)
	}
	if err := s.store.ClearCold(ctx, b.ID); err != nil {
		log.Printf("[boxes] clear the archived copy of %s: %v", b.ID, err)
	}
	if closeReviewsBy != "" {
		if err := s.store.CancelWaitingReviewsByBox(ctx, b.ID, closeReviewsBy, why); err != nil {
			log.Printf("[boxes] cancel reviews of %s: %v", b.ID, err)
		}
	}
	log.Printf("[boxes] box %s: archived copy dropped (%s)", b.ID, why)
}

// dropColdPrefix deletes one cold snapshot on S3: only this box's own cold/<box>/<frozen time>/; anything left is
// cleaned up by the bucket lifecycle.
func (s *Service) dropColdPrefix(ctx context.Context, boxID, uri string) {
	fs, ok := s.artifacts.(frozenStore)
	if !ok {
		return
	}
	prefix, ok := strings.CutPrefix(uri, "s3://"+fs.Bucket()+"/")
	if !ok || !strings.HasPrefix(prefix, "cold/"+boxID+"/") || !strings.HasSuffix(prefix, "/") || strings.Count(prefix, "/") != 3 {
		log.Printf("[boxes] not deleting unexpected cold snapshot %q of %s", uri, boxID)
		return
	}
	if err := fs.DeletePrefix(ctx, prefix); err != nil {
		log.Printf("[boxes] delete the cold snapshot of %s: %v", boxID, err)
	}
}

// discardArchived handles an archived box being stopped again (sandbox_stop, App stop, account deletion): the cold
// snapshot is deleted and the handoff cancelled; the box won't come back.
func (s *Service) discardArchived(ctx context.Context, b *Box, reason string) {
	s.recordNow(ctx, b, eventFields{Kind: EventStop, Summary: reason})
	s.dropCold(ctx, b, reason, ReviewClosedByStop)
}

// dropExpiredColds deletes cold snapshots unused for longer than ColdRetention (the reaper runs it every 10 minutes)
// and cancels their handoffs waiting for review.
func (s *Service) dropExpiredColds(ctx context.Context) {
	list, err := s.store.ListExpiredColds(ctx, ColdRetention, 100)
	if err != nil {
		log.Printf("[boxes] list expired archived copies: %v", err)
		return
	}
	for _, b := range list {
		reason := fmt.Sprintf("archived copy deleted: unused for %s", humanDuration(ColdRetention))
		s.recordNow(ctx, b, eventFields{Kind: EventStop, Summary: reason})
		s.dropCold(ctx, b, reason, ReviewClosedByPlatform)
	}
}
