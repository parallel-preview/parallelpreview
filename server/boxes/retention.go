package boxes

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/parallel-preview/parallelpreview/server/brand"
)

// retention.go — when the idle rules permanently stop a box, and whether it can be brought back afterward.
//   - StopsAt: the stopsAt returned by sandbox_status and sandbox_list, computed the same way as the reaper
//     (reaper.reclaimFrozen, checkDedicated); every MCP tool result carries a warning within the last 30 minutes
//     (ExpiringSoon), so an agent is not surprised to find /work gone when it comes back.
//   - Boxes waiting for review freeze and stop under the idle rules like any other, phones included (waiting for review
//     does not keep a box running, which would keep costing money); when the person later opens the review link a frozen
//     box wakes and a stopped one gets the edge's "already ended" page.
//   - For a frozen box stopped by the idle rules, its S3 export is kept for restoreWindow: sandbox_start { restore } brings the same box back (Restore).
//   - The stop reason records who stopped it (StopSource): the conversation holding the box learns on its next call that it was not the one that stopped it, and who did.

// restoreWindow is how long the S3 export of a frozen box stopped by the idle rules is kept; within it sandbox_start { restore } can bring the box back.
const restoreWindow = 24 * time.Hour

// RestoreWindow is the number the MCP descriptions quote.
const RestoreWindow = restoreWindow

// clock is s.now; it is unset when tests call operable on a bare &Service{}.
func (s *Service) clock() time.Time {
	if s.now == nil {
		return time.Now()
	}
	return s.now()
}

// idleStopAt is the earliest time the idle rules permanently stop the box (if nobody uses it again); ok false means the idle rules never stop it.
// Same as the reaper: frozen boxes use idleTimeoutMin, or frozenRetention if unset (from last use or freeze, whichever is later);
// a working box frozen for credits is kept at most creditsFrozenRetention from the freeze; a running microVM box must freeze first
// (at the earliest freezeAfter after last use), so at least until then; EC2 boxes use idleTimeoutMin or dedicatedIdleStop.
// A box someone stopped that is frozen awaiting archive (stop.go) uses the moment it was stopped, even if resident.
func (s *Service) idleStopAt(b *Box) (time.Time, bool) {
	if stopRequested(b) {
		return *b.StopRequestedAt, true
	}
	if b.Resident {
		return time.Time{}, false
	}
	at, ok := s.idleRuleStopAt(b)
	// A working box frozen because credits ran out: kept at most creditsFrozenRetention from the freeze, or earlier if the idle rules stop it sooner
	if creditsFrozen(b) {
		if bound := b.FrozenAt.Add(creditsFrozenRetention); !ok || bound.Before(at) {
			return bound, true
		}
	}
	return at, ok
}

// idleRuleStopAt is the part of idleStopAt computed from the idle rules alone.
// A box woken ahead when the person opened the app (wake_ahead.go) and not used since counts from the freeze before that wake
// (KeptFrozenAt), not from re-freezing: waking ahead does not postpone reclaiming.
func (s *Service) idleRuleStopAt(b *Box) (time.Time, bool) {
	last := lastUse(b)
	limit := time.Duration(b.IdleTimeoutMin) * time.Minute
	frozenSince := b.FrozenAt
	if b.KeptFrozenAt != nil {
		frozenSince = b.KeptFrozenAt
	}
	switch {
	case b.PlacementKind == PlacementMicroVM && b.Status == StatusFrozen:
		if limit > 0 {
			return last.Add(limit), true
		}
		if s.frozenRetention <= 0 {
			return time.Time{}, false
		}
		since := last
		if frozenSince != nil && frozenSince.After(since) {
			since = *frozenSince
		}
		return since.Add(s.frozenRetention), true
	case b.PlacementKind == PlacementMicroVM && (b.Status == StatusReady || b.Status == StatusTakeover) && b.KeptFrozenAt != nil:
		// Woken ahead and still awake: it re-freezes no earlier than woken_ahead_until, then stops at its original time (or at re-freeze if that has passed)
		refreeze := last.Add(s.freezeAfter)
		if b.WokenAheadUntil != nil {
			refreeze = later(refreeze, *b.WokenAheadUntil)
		}
		if limit > 0 {
			return later(last.Add(limit), refreeze), true
		}
		if s.frozenRetention <= 0 {
			return time.Time{}, false
		}
		return later(later(last, *b.KeptFrozenAt).Add(s.frozenRetention), refreeze), true
	case b.PlacementKind == PlacementMicroVM && (b.Status == StatusReady || b.Status == StatusTakeover):
		if s.freezeAfter <= 0 {
			return time.Time{}, false
		}
		frozenAt := last.Add(s.freezeAfter)
		// Brought back from archive by waking all boxes (review_wake.go): freezes only after its wait-for-the-person time
		if b.WokenAheadUntil != nil {
			frozenAt = later(frozenAt, *b.WokenAheadUntil)
		}
		if limit > 0 {
			return later(last.Add(limit), frozenAt), true
		}
		if s.frozenRetention <= 0 {
			return time.Time{}, false
		}
		return frozenAt.Add(s.frozenRetention), true
	case b.PlacementKind != PlacementMicroVM && (b.Status == StatusReady || b.Status == StatusTakeover) && b.TenantID != "":
		if limit <= 0 {
			limit = s.dedicatedIdleStop
		}
		if limit <= 0 {
			return time.Time{}, false
		}
		return last.Add(limit), true
	}
	return time.Time{}, false
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// StopsAt is when the idle rules permanently stop the box (stopsAt in sandbox_status and sandbox_list); zero means they never do.
func (s *Service) StopsAt(b *Box) time.Time {
	at, ok := s.idleStopAt(b)
	if !ok {
		return time.Time{}
	}
	return at
}

// restorableUntil is how long a box stopped by the idle rules can still be brought back; zero if it cannot. Archived boxes
// (cold snapshot, cold.go) last ColdRetention after last use and come back automatically when opened; stopped boxes without
// a cold snapshot but with a frozen export kept on S3 need sandbox_start { restore }.
// Only boxes stopped by stopIdle keep parked_uri after ending (Stop clears it when deleting the export; dropExpiredRestores clears it on expiry).
func (s *Service) restorableUntil(b *Box) time.Time {
	if b.Archived() {
		return ColdUntil(b)
	}
	if b.Status != StatusTerminated || b.ParkedURI == "" || b.TerminatedAt == nil || b.PlacementKind != PlacementMicroVM {
		return time.Time{}
	}
	until := b.TerminatedAt.Add(restoreWindow)
	if !s.clock().Before(until) {
		return time.Time{}
	}
	return until
}

// terminatedHint is the tail of the error for operating on an ended box: how to bring it back if possible, otherwise how to start again (restartHint).
func (s *Service) terminatedHint(b *Box) string {
	until := s.restorableUntil(b)
	if until.IsZero() {
		return restartHint(b)
	}
	hint := fmt.Sprintf("Its frozen copy is kept until %s: sandbox_start {\"restore\": %q, \"goal\": \"<its goal>\"} brings this same box back as it froze, "+
		"with /work, its running programs, its id and its URLs; attached phones are not kept.", until.UTC().Format(time.RFC3339), b.ID)
	if b.LastUsedAt != nil {
		hint += fmt.Sprintf(" It was last used at %s.", b.LastUsedAt.UTC().Format(time.RFC3339))
	}
	return hint
}

// ExpiringBox is a box the idle rules will soon stop permanently (MCP appends a warning to tool results).
type ExpiringBox struct {
	ID      string
	Name    string
	StopsAt time.Time
	// Restorable: can be brought back within restoreWindow after stopping (the frozen export is kept; microVM boxes only).
	Restorable bool
}

// ExpiringSoon returns the boxes last used by this conversation (agentID) or named by this call (boxID) that the idle rules
// will stop permanently within the given duration. Only those two: teammates' boxes in the account are not this conversation's concern.
func (s *Service) ExpiringSoon(ctx context.Context, tenantID, agentID, boxID string, within time.Duration) ([]ExpiringBox, error) {
	if tenantID == "" || (agentID == "" && boxID == "") {
		return nil, nil
	}
	list, err := s.store.ListLiveForAgent(ctx, tenantID, agentID, boxID)
	if err != nil {
		return nil, err
	}
	now := s.clock()
	var out []ExpiringBox
	for _, b := range list {
		at, ok := s.idleStopAt(b)
		// No warning for boxes someone stopped: the stop already said how long they stay archived
		if !ok || at.Sub(now) > within || stopRequested(b) {
			continue
		}
		out = append(out, ExpiringBox{ID: b.ID, Name: b.Name, StopsAt: at, Restorable: b.PlacementKind == PlacementMicroVM})
	}
	return out, nil
}

// Restore is sandbox_start { restore }: brings back a box stopped by the idle rules whose export is still kept (restorableUntil),
// with the same id and URLs and /work and running programs as they were at the freeze. It passes the new-box credit gate,
// sets the row back to frozen (Store.Revive), then thaws it like any frozen box (the original host already dropped its
// parked copy, so it is imported from S3 onto a host with a free slot).
// No free host or not enough credits: the box stays frozen and the next operation thaws it (like any frozen box). Import
// failure: back to terminated with the export kept so it can be retried; the restore deadline is recomputed from the failure
// (a platform error does not eat into it; a later original deadline is kept).
func (s *Service) Restore(ctx context.Context, p Principal, id string) (*Box, error) {
	b, err := s.store.GetOwned(ctx, p.TenantID, strings.TrimSpace(id))
	if err != nil {
		return nil, err
	}
	// Archived (cold snapshot): brought back from the cold snapshot like any call that opens it
	if b.Archived() || b.RestoringCold() {
		return s.restoreCold(ctx, b)
	}
	if Active(b.Status) {
		return nil, userErr(409, "box %s is %s, not stopped: use it directly (a frozen box thaws on the next call), no restore needed", b.ID, b.Status)
	}
	if s.microvm == nil || s.restorableUntil(b).IsZero() {
		return nil, userErr(409, "box %s cannot be restored: no frozen copy of it is kept (only a box the idle rules stopped keeps one, for %s after it stopped). %s",
			b.ID, humanDuration(restoreWindow), restartHint(b))
	}
	gate, err := s.creditGate(ctx, p.TenantID, b.Employee, b.System)
	if err != nil {
		return nil, err
	}
	if !gate.Allowed {
		return nil, userErr(402, "%s", NoCreditsMessage(gate))
	}
	// Make sure the fixed IP is on the gateway first; persistent folders were released when the box stopped, so check they are still free before restoring (not if another box took them)
	if b.Egress == EgressDedicated {
		if err := s.preparePinnedEgress(ctx, b); err != nil {
			return nil, err
		}
	}
	if err := s.checkPersistFree(ctx, p.TenantID, b.Persist); err != nil {
		return nil, err
	}
	if err := s.store.Revive(ctx, p.TenantID, b.ID, "restored with sandbox_start", restoreWindow); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, userErr(409, "box %s cannot be restored any more: its frozen copy has just expired or another call is restoring it. %s", b.ID, restartHint(b))
		}
		return nil, err
	}
	s.recordNow(ctx, b, eventFields{Kind: EventStart, Summary: "restore " + b.ID})
	log.Printf("[boxes] box %s restored from its frozen export (tenant %s)", b.ID, p.TenantID)
	frozen, err := s.store.Get(ctx, b.ID)
	if err != nil {
		return nil, err
	}
	if err := s.Wake(ctx, frozen); err != nil {
		var ue *UserError
		if errors.As(err, &ue) && (ue.Status == 503 || ue.Status == 402) {
			return nil, userErr(ue.Status, "box %s is restored but still frozen: %s Any later call on it (sandbox_exec and the like) wakes it.", b.ID, ue.Msg)
		}
		// An import failure is the platform's fault (host disk full, host broken): back to terminated, export kept. stopIdle
		// records the end time as now so the restore deadline is recomputed from this moment, keeping the original if it is
		// later (manually extended). Otherwise a long platform outage would use up the window and the export would expire.
		bg := context.WithoutCancel(ctx)
		until := s.restorableUntil(b)
		cur, gerr := s.store.Get(bg, b.ID)
		if gerr == nil && cur.Status == StatusFrozen {
			if serr := s.stopIdle(bg, cur, "restore failed: "+err.Error()); serr != nil {
				log.Printf("[boxes] put %s back to stopped after a failed restore: %v", b.ID, serr)
			} else if terr := s.store.KeepTerminatedAtLeast(bg, b.ID, *b.TerminatedAt); terr != nil {
				log.Printf("[boxes] keep the restore window of %s: %v", b.ID, terr)
			} else if stopped, rerr := s.store.Get(bg, b.ID); rerr == nil {
				until = s.restorableUntil(stopped)
			}
		}
		return nil, userErr(502, "box %s could not be restored: %v. Its frozen copy is still kept until %s, so sandbox_start with restore can try again; or start a new box: %s",
			b.ID, err, until.UTC().Format(time.RFC3339), restartHint(b))
	}
	restored, err := s.store.Get(ctx, b.ID)
	if err != nil {
		return nil, err
	}
	// Reattach persistent folders: replace the copy frozen in the box with the saved one (saved before freezing, or a newer one if another box saved it since)
	for _, name := range restored.Persist {
		if _, err := s.attachPersist(ctx, restored, name); err != nil {
			return nil, userErr(502, "box %s is restored, but its persistent folder %q could not be attached again: %v", b.ID, name, err)
		}
	}
	return restored, nil
}

// EnvironmentName is the name of the box's environment (for the environment returned by restore); empty if none or not found.
func (s *Service) EnvironmentName(ctx context.Context, b *Box) string {
	if b.EnvironmentID == "" || s.environments == nil {
		return ""
	}
	return s.environments.Name(ctx, b.TenantID, b.EnvironmentID)
}

// StopSource says who stopped the box, appended to the stop reason (visible in statusReason and the app's steps): which agent,
// which conversation, which API key. The conversation holding the box then gets "box … is terminated (sandbox_stop by codex …)"
// on its next call and knows it was not the one that stopped it, and whom to ask.
func (s *Service) StopSource(ctx context.Context, p Principal, client string) string {
	var who []string
	if client = strings.TrimSpace(client); client != "" {
		who = append(who, "by "+cleanBoxName(client))
	}
	if agent := AgentIDFrom(ctx); agent != "" {
		if len(agent) > 8 {
			agent = agent[:8]
		}
		who = append(who, "in conversation "+agent)
	}
	switch {
	case p.KeyID == "":
		who = append(who, "with a signed-in account session (the "+brand.Name+" app or a member token), not an API key")
	default:
		name, err := s.store.KeyName(ctx, p.TenantID, p.KeyID)
		if err != nil || strings.TrimSpace(name) == "" {
			who = append(who, "with API key "+p.KeyID)
		} else {
			who = append(who, fmt.Sprintf("with API key %q", cleanBoxName(name)))
		}
	}
	return strings.Join(who, " ")
}

// dropExpiredRestores deletes exports past restoreWindow (the copy kept for Restore when the idle rules stopped a box) and clears them from the table.
func (s *Service) dropExpiredRestores(ctx context.Context) {
	list, err := s.store.ListExpiredRestores(ctx, restoreWindow, 100)
	if err != nil {
		log.Printf("[boxes] list expired frozen exports: %v", err)
		return
	}
	for _, b := range list {
		s.dropFrozenExports(ctx, b.ID, "")
		if err := s.store.ClearParkedURI(ctx, b.ID); err != nil {
			log.Printf("[boxes] clear the frozen export of %s: %v", b.ID, err)
			continue
		}
		log.Printf("[boxes] box %s: its frozen export is past the %s restore window, deleted", b.ID, humanDuration(restoreWindow))
	}
}
