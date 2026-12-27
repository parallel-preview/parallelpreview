package boxes

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/parallel-preview/parallelpreview/server/placement"
)

// stop.go: when someone stops a box (sandbox_stop, the app's stop, DELETE /v1/boxes/:id), it is archived the same way idle rules reclaim one:
//   - Before stopping, check /work for things not pushed to git and not in a persistent folder (unsavedWork) and report them to whoever stopped it: they are gone once the archive expires.
//   - A running box is frozen first (takeover ended, phones released, persistent folders saved as on freeze) and stop_requested_at is recorded; a frozen box is just recorded.
//     The reaper's next round does not wait for idle rules and takes the idle reclaim path (reaper.reclaimFrozen): once the cold snapshot is taken it is archived and kept ColdRetention from the stop,
//     and any open brings back the same box. A waiting review is cancelled at stop, whoever stopped it (the person closing it in the app, the AI's sandbox_stop, an API key):
//     stopping means this version will not be checked. Boxes archived by idle rules were not stopped by anyone, so their review stays waiting (cold.go).
//   - A resident box (boxes.resident) cannot be stopped: it is a demo for one person after another, so the app's close and clear leave it alone and its
//     review keeps waiting. To stop it, turn resident off first (PUT /v1/boxes/:id/resident {"resident": false}).
//   - Stopping an archived box again deletes its cold snapshot (discardArchived).
//   - Boxes that cannot be archived (on EC2, or no host can take a cold snapshot) are reclaimed on the spot and everything is deleted.
//   - Boxes stopped by the hosted cli-worker (X-Psbx-Client: cubelv-cli-worker) are disposable: /work is not checked, nothing is archived, everything is deleted on the spot.
//   - Account deletion, the hosted version stopping an employee box, and internal boxes go through Stop: everything deleted, no cold snapshot; boxd shutting itself down goes through reclaim (the review is cancelled as platform).

// StopOutcome is StopAndArchive's result; MCP and REST report it to whoever stopped the box.
type StopOutcome struct {
	// Archived: the box is archived (frozen until the reaper takes a cold snapshot, or already archived); any open before KeptUntil brings back the same box. false means it was deleted on the spot.
	Archived  bool
	KeptUntil time.Time
	// Unsaved lists what was found in /work before stopping that is neither pushed to git nor in a persistent folder. A non-empty CheckNote means the check did not run or finish, and says why.
	Unsaved   []UnsavedWork
	CheckNote string
	// Discarded: an archived box was stopped and its cold snapshot deleted.
	Discarded bool
	// Disposable: a box stopped by the cli-worker, deleted on the spot and not archived.
	Disposable bool
	// Resident: a resident box, not stopped.
	Resident bool
}

// CLIWorkerClient is the X-Psbx-Client the hosted cli-worker sends on every request. The browser boxes and AI employee work boxes it opens are stopped when done
// and never opened again, so archiving them only costs S3 and spends the member's archive credits.
const CLIWorkerClient = "cubelv-cli-worker"

// discardsOnStop: boxes this client stops are deleted on the spot, not archived.
func discardsOnStop(client string) bool {
	return strings.HasPrefix(strings.TrimSpace(client), CLIWorkerClient)
}

// UnsavedWork is one item under /work not saved outside the box.
type UnsavedWork struct {
	Path string `json:"path"`
	Why  string `json:"why"`
}

// StopAndArchive stops a box and archives it along the idle rules' path (see the file header); returns how long it is kept and what was found unsaved outside the box before stopping.
// client is the name the stopping side reported (X-Psbx-Client); boxes the cli-worker stops are deleted on the spot.
func (s *Service) StopAndArchive(ctx context.Context, b *Box, reason, client string) (StopOutcome, error) {
	// Once stopping starts it finishes: whoever stopped it disconnecting (sandbox_stop or curl timeout, app closed) must not leave it half done. A freeze cancelled midway leaves the box on the host
	// Paused and unresponsive; 3 minutes later it is reclaimed as unreachable and /work goes with it. Each step has its own limit (40 seconds for the /work check, freezingTTL for freezing).
	ctx = context.WithoutCancel(ctx)
	var out StopOutcome
	if b.Archived() {
		s.discardArchived(ctx, b, reason)
		out.Discarded = true
		return out, nil
	}
	if b.Resident {
		out.Resident = true
		return out, nil
	}
	if discardsOnStop(client) {
		out.Disposable = true
		return out, s.Stop(ctx, b, reason)
	}
	running := (b.Status == StatusReady || b.Status == StatusTakeover) && b.Reported()
	switch {
	case running:
		out.Unsaved, out.CheckNote = s.unsavedWork(ctx, b)
	case b.Status == StatusFrozen:
		out.CheckNote = "The box was frozen, so /work was not checked for unsaved work."
	}
	if !(running || b.Status == StatusFrozen) || !s.canArchive(ctx, b) {
		return out, s.Stop(ctx, b, reason)
	}
	if running {
		if err := s.freezeToStop(ctx, b, reason, false); err != nil {
			log.Printf("[boxes] box %s: stop could not freeze it: %v", b.ID, err)
			return out, err
		}
		if at, ok := lostCopyAt(b); ok {
			out.CheckNote = "The box's machine was lost before this stop. What is archived is the last copy saved to S3, from " + at.Format(time.RFC3339) + "; what changed in the box after that is gone."
		}
	}
	if err := s.store.RequestStop(ctx, b.ID, reason); err != nil {
		if errors.Is(err, ErrNotFound) {
			return out, userErr(409, "box %s was used again while it was being stopped and is running; call sandbox_stop again to stop it", b.ID)
		}
		return out, err
	}
	s.recordNow(ctx, b, eventFields{Kind: EventStop, Summary: reason})
	if err := s.store.CancelWaitingReviewsByBox(ctx, b.ID, ReviewClosedByStop, reason); err != nil {
		log.Printf("[boxes] cancel reviews of %s: %v", b.ID, err)
	}
	log.Printf("[boxes] box %s stopped, archiving it: %s", b.ID, reason)
	out.Archived = true
	out.KeptUntil = s.clock().Add(ColdRetention)
	return out, nil
}

// stopRequested: a box someone stopped, frozen and waiting for the reaper to archive it. Only the stopping freeze counts: a later freeze (stop_requested_at before frozen_at) does not.
func stopRequested(b *Box) bool {
	return b.Status == StatusFrozen && b.StopRequestedAt != nil && (b.FrozenAt == nil || !b.StopRequestedAt.Before(*b.FrozenAt))
}

// canArchive: this box can be archived when stopped: on microVM, with an image recorded (the cold snapshot is diffed against the image's original data disk), somewhere to store cold snapshots,
// and a ready host that can take cold snapshots (if the box's own host cannot, ColdSnapStep exports first and hands it to that host).
func (s *Service) canArchive(ctx context.Context, b *Box) bool {
	if s.microvm == nil || b.PlacementKind != PlacementMicroVM || b.ImageID == "" {
		return false
	}
	if _, ok := s.artifacts.(frozenStore); !ok {
		return false
	}
	hosts, err := s.store.ListHosts(ctx)
	if err != nil {
		log.Printf("[boxes] box %s: list hosts before archiving it: %v", b.ID, err)
		return false
	}
	for _, h := range hosts {
		if h.State == HostReady && h.HasFeature(HostFeatureColdSnapshot) {
			return true
		}
	}
	return false
}

// freezeAttempts: how many times to wait and recheck when the box being stopped is halfway through a reaper freeze.
const freezeAttempts = 3

// freezeToStop freezes a running box that is being stopped: ends the takeover, releases phones (archived boxes keep no phones), and freezes as an idle freeze would
// (poster, persistent folders saved, billed up to the freeze). If it cannot freeze, it returns an error with the box still running: nothing deleted, stop again to retry.
// diskOnly is for a box whose memory is not worth keeping (archiveUnanswering).
func (s *Service) freezeToStop(ctx context.Context, b *Box, reason string, diskOnly bool) error {
	if b.Status == StatusTakeover {
		if _, err := s.store.CancelOpenTakeoversByBox(ctx, b.ID); err != nil {
			log.Printf("[boxes] cancel takeovers of %s before stopping it: %v", b.ID, err)
		}
		s.closeTakeoverOnBox(ctx, b.ID)
		fresh, err := s.store.Get(ctx, b.ID)
		if err != nil {
			return err
		}
		*b = *fresh
	}
	s.ReleaseDevicesForBox(ctx, b.ID)
	for range freezeAttempts {
		err := s.freeze(ctx, b, time.Time{}, reason, diskOnly)
		if err == nil {
			return nil
		}
		if errors.Is(err, placement.ErrNotFound) {
			// The host no longer has it, and the heartbeat reconcile has not got to it yet
			back, err := s.lostOnHost(ctx, b, vmGoneReason)
			if err != nil {
				return err
			}
			*b = *back
			if b.Status != StatusFrozen {
				return interruptedErr(b)
			}
			return nil
		}
		if !errors.Is(err, errFreezeSkipped) {
			return userErr(503, "box %s could not be archived (%v); it is still running and nothing was deleted. Call sandbox_stop again in a minute", b.ID, err)
		}
		// The reaper is freezing it: wait until frozen, then stop it as a frozen box
		fresh, werr := s.waitFreezing(ctx, b.ID)
		if werr != nil {
			return werr
		}
		*b = *fresh
		if b.Status == StatusFrozen {
			return nil
		}
		if b.Status != StatusReady {
			return userErr(409, "box %s is %s; it was not stopped", b.ID, b.Status)
		}
	}
	return userErr(503, "box %s is busy being frozen; it is still running and nothing was deleted. Call sandbox_stop again in a minute", b.ID)
}

// ---- check /work before stopping ----

// unsavedCheckCmd lists things under /work not saved outside the box, one per line (kind, path, numbers separated by tabs):
//
//	nogit    directory that is not a git repo and has no repo within four levels: file count (counts up to 100001)
//	noremote repo with no remote: commit count, uncommitted change count
//	unpushed repo with commits not on any remote or uncommitted changes: those two numbers
//	loose    number of files directly in /work
//
// Hidden entries, links into /persist, and full outputs left by sandbox_exec (*.full.log) do not count; each git and find gets at most 8 seconds.
const unsavedCheckCmd = `main() {
cd /work 2>/dev/null || return 0
g() { timeout 8 git -c safe.directory='*' -C "$@" 2>/dev/null; }
repo() {
  if [ -z "$(g "$1" remote)" ]; then
    printf 'noremote\t%s\t%s\t%s\n' "$1" "$(g "$1" rev-list --count --all)" "$(g "$1" status --porcelain | wc -l)"
    return
  fi
  ahead=$(g "$1" rev-list --count --branches --not --remotes); dirty=$(g "$1" status --porcelain | wc -l)
  if [ "${ahead:-0}" -gt 0 ] || [ "${dirty:-0}" -gt 0 ]; then printf 'unpushed\t%s\t%s\t%s\n' "$1" "${ahead:-0}" "$dirty"; fi
}
loose=0
for d in /work/*; do
  [ -e "$d" ] || continue
  case "$d" in *.full.log) continue ;; esac
  case "$(readlink -f "$d")" in /persist/*) continue ;; esac
  if [ -d "$d" ]; then
    if [ -e "$d/.git" ]; then repo "$d"; continue; fi
    nested=$(timeout 8 find "$d" -mindepth 1 -maxdepth 4 \( -name node_modules -o -name .cache \) -prune -o -name .git -prune -print 2>/dev/null | head -n 20)
    if [ -n "$nested" ]; then
      printf '%s\n' "$nested" | while IFS= read -r x; do repo "${x%/.git}"; done
    else
      printf 'nogit\t%s\t%s\n' "$d" "$(timeout 8 find "$d" -xdev -type f 2>/dev/null | head -n 100001 | wc -l)"
    fi
  else
    loose=$((loose + 1))
  fi
done
if [ "$loose" -gt 0 ]; then printf 'loose\t/work\t%s\n' "$loose"; fi
}
main | head -n 60`

// unsavedWork runs unsavedCheckCmd before stopping and returns what it found; if it could not check or finish, returns the reason (it never blocks the stop).
func (s *Service) unsavedWork(ctx context.Context, b *Box) ([]UnsavedWork, string) {
	ectx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	res, err := s.boxd.Exec(ectx, b, b.BoxToken, ExecRequest{Cmd: unsavedCheckCmd, ReadOnly: true, TimeoutSec: 30,
		Note: "check /work for work not pushed to git or kept in a persistent folder before stopping"})
	if err != nil {
		log.Printf("[boxes] box %s: check /work before stopping: %v", b.ID, err)
		return nil, "/work could not be checked for unsaved work (" + err.Error() + ")."
	}
	list := parseUnsaved(res.Stdout)
	if res.TimedOut {
		return list, "The check of /work timed out, so unsavedWork may be incomplete."
	}
	return list, ""
}

// Note is the part of the stop result told to the AI (returned by both MCP and REST): how long it is kept, how to bring it back, and what is gone when it expires.
func (o StopOutcome) Note(id string) string {
	var b strings.Builder
	if o.Discarded {
		return "Deleted: this box was archived, and its archived copy is now deleted for good."
	}
	if o.Resident {
		return fmt.Sprintf("Not stopped: this box is resident, a demo that stays available for the next person, and its review keeps waiting. "+
			"To stop it, turn that off first with PUT /v1/boxes/%s/resident {\"resident\": false}.", id)
	}
	if o.Archived {
		until := o.KeptUntil.UTC().Format(time.RFC3339)
		fmt.Fprintf(&b, "Stopped: the box is archived within a few minutes and its disk is kept until %s. A review still waiting for the person is closed. Until then any call on it, its URL "+
			"or sandbox_start {\"restore\": %q} brings this same box back with /work as it is now; programs that were running start again, "+
			"memory and attached phones are not kept. Stopping it again once it is archived deletes it for good.", until, id)
		if len(o.Unsaved) > 0 {
			fmt.Fprintf(&b, " unsavedWork is not pushed to a git remote or kept in a persistent folder: it comes back with the box until %s and is deleted after that. "+
				"To keep it longer, bring the box back and push it to a git repository, or copy it into a persistent folder "+
				"(POST /v1/boxes/%s/persist/<name> attaches one to the running box).", until, id)
		}
	} else if o.Disposable {
		b.WriteString("Stopped and deleted: boxes that the hosted cli-worker stops are not archived, so everything on it except its persistent folders is gone.")
	} else {
		b.WriteString("Stopped and deleted: this box could not be archived, so everything on it except its persistent folders is gone.")
		if len(o.Unsaved) > 0 {
			b.WriteString(" unsavedWork was not pushed to a git remote or kept in a persistent folder and was deleted with it.")
		}
	}
	if o.CheckNote != "" {
		b.WriteString(" " + o.CheckNote)
	}
	return b.String()
}

// parseUnsaved turns unsavedCheckCmd output into human-readable reasons; lines it cannot parse are skipped.
func parseUnsaved(out string) []UnsavedWork {
	var list []UnsavedWork
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(f) < 3 || !strings.HasPrefix(f[1], "/") {
			continue
		}
		num := func(i int) int {
			if i >= len(f) {
				return 0
			}
			n, _ := strconv.Atoi(strings.TrimSpace(f[i]))
			return n
		}
		var why string
		switch f[0] {
		case "nogit":
			if num(2) == 0 {
				continue
			}
			why = "not a git repository (" + countText(num(2), "file") + ")"
		case "noremote":
			why = "git repository with no remote (" + countText(num(2), "commit") + ")"
			if n := num(3); n > 0 {
				why += ", " + countText(n, "uncommitted change")
			}
		case "unpushed":
			var parts []string
			if n := num(2); n > 0 {
				parts = append(parts, countText(n, "commit")+" not on any remote")
			}
			if n := num(3); n > 0 {
				parts = append(parts, countText(n, "uncommitted change"))
			}
			if len(parts) == 0 {
				continue
			}
			why = strings.Join(parts, ", ")
		case "loose":
			if num(2) == 0 {
				continue
			}
			why = countText(num(2), "file") + " directly in /work"
		default:
			continue
		}
		list = append(list, UnsavedWork{Path: f[1], Why: why})
	}
	return list
}

// countText writes "1 file", "3 files"; a file count at unsavedCheckCmd's cap is written "100000+ files".
func countText(n int, unit string) string {
	switch {
	case n == 1:
		return "1 " + unit
	case n > 100000:
		return fmt.Sprintf("100000+ %ss", unit)
	}
	return fmt.Sprintf("%d %ss", n, unit)
}
