package boxes

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/parallel-preview/parallelpreview/server/placement"
)

// thaw_rescue.go — rescue for a frozen box that cannot be woken.
//
// A frozen box's parked copy can fail to resume on its host (e.g. vmctl thaw never gets the Firecracker API socket and hostd returns 500). Leaving the box frozen would make
// every call hit the same error while sandbox_start {restore} says a frozen box is not stopped and should be used directly, so the two would block each other and /work could not be recovered.
//
// A failed resume on the original host is first exported and resumed on another host (MicroVM.Thaw, with in-memory state intact); only when no other host can resume it either does it come here:
//  1. Take a cold snapshot of /work from the parked copy (or its export; if the original host cannot, take it from the export on another host);
//  2. Archive, then cold-boot back into the same box (same id, same URLs, the same path as cold.go), rerunning the background commands that were running when it froze;
//  3. Tell the agent plainly: /work is back, but in-memory state and half-run programs from the moment of freezing are gone, and the command must be sent again.
// The parked copy is dropped only once /work is saved elsewhere. While it cannot be (the host errors or restarts, no host can take a cold snapshot right now, S3 fails), the box stays
// frozen where it is and is marked to be archived, so the reaper keeps trying; the caller is told that /work is still there, to call again, and how to give it up. Only when the host
// says it has no copy of the box is it treated as lost (lostOnHost: the export of an earlier freeze, or interrupted without one).
//
// Boxes with only their data disk left on the host (diskOnly) come here too: there is no memory to resume, and hostd answers 5xx to both a thaw and an export.

var (
	// thawRescueSnapMax: the longest the rescue waits for the cold snapshot (the caller is waiting; boxes with a lot of changes in /work usually take tens of seconds to minutes)
	thawRescueSnapMax = 10 * time.Minute
	// thawRescuePollEvery: the cold snapshot is taken in the background on hostd; poll this often for completion
	thawRescuePollEvery = 3 * time.Second
	// thawRescueHostFailures: after this many consecutive errors from the snapshotting host, switch route (take it from the export on another host if there is one) or answer the caller that it is not saved yet
	thawRescueHostFailures = 3
)

// thawBrokenError: the box's parked copy on its original host cannot be resumed (hostd 5xx, e.g. vmctl thaw never gets the Firecracker API socket),
// and moving to another host failed too (export or import also 5xx). Only this goes to rescueThaw: the original copy is broken and retrying gives the same result.
// A failure that leaves only the S3 export with a failed import (e.g. a full host disk) does not count: the S3 copy is fine, so the box stays frozen and the next wake retries (hostdisk_test, retention_test).
type thawBrokenError struct {
	host    string
	inPlace error // error resuming on the original host
	err     error // last error when moving to another host
}

func (e *thawBrokenError) Error() string {
	return fmt.Sprintf("host %s: %v; on another host: %v", e.host, e.inPlace, e.err)
}

func (e *thawBrokenError) Unwrap() error { return e.err }

// rescueThaw is Service.Thaw's last step when neither the original host nor another host can resume the box (cause is a hostd 5xx). The caller holds the thaw claim (ClaimThaw).
// It returns an error even when the box is recovered (boxBackError): the agent's command did not run, and it must know the box came back from a reboot, not from its pre-freeze state.
func (s *Service) rescueThaw(ctx context.Context, b *Box, cause error) (*Box, error) {
	// Stopping halfway would leave the box half-snapshotted or half-archived: finish even if the caller disconnects
	ctx = context.WithoutCancel(ctx)
	why := firstLine(cause.Error(), 200)
	log.Printf("[boxes] box %s could not resume from its frozen state (%s); saving /work from the frozen copy and starting the box again", b.ID, why)
	s.recordNow(ctx, b, eventFields{Kind: EventStop, Summary: "could not resume from its frozen state: " + why})

	if err := s.rescueColdSnap(ctx, b); errors.Is(err, ErrFrozenCopyLost) {
		back, lerr := s.lostOnHost(ctx, b, fmt.Sprintf("it could not resume from its frozen state (%s), and its host no longer has its files, so the files in /work are lost", why))
		if lerr != nil {
			return nil, fmt.Errorf("box %s could not resume from its frozen state (%s): %w", b.ID, why, lerr)
		}
		if at, ok := lostCopyAt(back); ok {
			return nil, userErr(409, "box %s could not resume from its frozen state (%s), and its host no longer has its files. "+
				"The last copy of the box saved to S3, from %s, is still there: the next call on the box resumes it from that copy. This call did not run.", b.ID, why, at.Format(time.RFC3339))
		}
		return nil, interruptedErr(back)
	} else if err != nil {
		log.Printf("[boxes] ALERT box %s could not resume (%s) and /work could not be saved yet; its copy stays on its host: %v", b.ID, why, err)
		s.archiveFromDisk(ctx, b, "could not resume from its frozen state; /work is kept on its host until it is saved")
		return nil, &ThawWaitError{Reason: WakeMoving, UserError: &UserError{Status: 503, Msg: fmt.Sprintf("box %s could not resume from its frozen state (%s), and its /work could not be saved yet to start it again (%v). "+
			"Nothing was deleted: /work is still on its host, and saving it is tried again in the background and on every call. This call did not run; send it again in a minute. "+
			"If you do not need /work, sandbox_stop this box and start a new one.", b.ID, why, err)}}
	}

	if err := s.archive(ctx, b, "could not resume from its frozen state ("+why+"); /work was saved"); err != nil {
		return nil, fmt.Errorf("box %s could not resume from its frozen state (%s); its /work was saved, but setting the box aside to start it again failed: %w", b.ID, why, err)
	}
	cur, err := s.store.Get(ctx, b.ID)
	if err != nil {
		return nil, err
	}
	if _, err := s.restoreCold(ctx, cur); err != nil {
		// Archived: the cold snapshot is kept (ColdRetention) and any later call retries from it (restoreCold's error already says so)
		var ue *UserError
		if errors.As(err, &ue) {
			return nil, userErr(ue.Status, "box %s could not resume from its frozen state (%s). Its /work was saved; starting the box again from that copy failed: %s", b.ID, why, ue.Msg)
		}
		return nil, fmt.Errorf("box %s could not resume from its frozen state (%s). Its /work was saved; starting the box again from that copy failed (any call on the box tries again): %w", b.ID, why, err)
	}
	log.Printf("[boxes] box %s started again from the /work it had when it froze", b.ID)
	return nil, boxBack("box %s could not resume from its frozen state (%s), so it was started again from a copy of its /work taken from the frozen box. "+
		"Files under /work are back as they were when it last ran; what was only in memory (running programs, unsaved progress, files outside /work) is gone. "+
		"Background commands that were running were started again from the beginning (sandbox_procs lists them). "+
		"The box is ready again at the same id and URLs: this call did not run, send it again.", b.ID, why)
}

// boxBackError: the call did not run, but the box is ready again. A person who only wanted it awake has what they asked for (WakeForPerson).
type boxBackError struct{ *UserError }

func (e *boxBackError) Unwrap() error { return e.UserError }

func boxBack(format string, args ...any) error {
	return &boxBackError{&UserError{Status: 409, Msg: fmt.Sprintf(format, args...)}}
}

// rescueColdSnap takes a cold snapshot of /work from the frozen box and records it on the box. It first takes it from the parked copy on the original host (MicroVM.ColdSnapStep);
// if the original host keeps returning 5xx (full disk, broken hostd) and the box was exported, it takes it from the export on another host.
// ErrFrozenCopyLost means there is nothing left to save: the host has no copy of the box and it was never exported. Any other error only means it is not saved yet.
func (s *Service) rescueColdSnap(ctx context.Context, b *Box) error {
	if b.ColdURI != "" {
		return nil // just taken by the reaper, not yet archived
	}
	fs, ok := s.artifacts.(frozenStore)
	if s.microvm == nil || !ok || b.PlacementKind != PlacementMicroVM || b.ImageID == "" {
		return ErrColdUnavailable
	}
	dest := coldPrefix(fs.Bucket(), b)
	deadline := time.Now().Add(thawRescueSnapMax)
	fromExport, failures := false, 0
	var except string
	if h, err := s.microvm.hostOf(ctx, b); err == nil {
		except = h.HostID
	}
	for {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		var res placement.ColdSnapResult
		var done bool
		var err error
		if fromExport {
			res, done, err = s.microvm.coldSnapFromExportStep(cctx, b, dest, except)
		} else {
			res, done, err = s.microvm.ColdSnapStep(cctx, b, dest)
		}
		cancel()
		switch {
		case errors.Is(err, ErrColdUnavailable):
			return err
		case errors.Is(err, placement.ErrNotFound) && b.ParkedURI == "":
			return fmt.Errorf("%w: %w", ErrFrozenCopyLost, err)
		case err != nil:
			log.Printf("[boxes] box %s: cold snapshot for the rescue: %v", b.ID, err)
			if failures++; failures >= thawRescueHostFailures {
				if fromExport || b.ParkedURI == "" {
					return err
				}
				log.Printf("[boxes] box %s: its host keeps failing; taking the cold snapshot from its export on another host", b.ID)
				fromExport, failures = true, 0
				continue
			}
		case done:
			if err := s.recordCold(ctx, b, res); err != nil {
				return err
			}
			log.Printf("[boxes] box %s: /work saved to %s (%s stored) after a failed resume", b.ID, res.URI, gib(res.StoredBytes))
			return nil
		default:
			failures = 0
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("still being saved after %s", humanDuration(thawRescueSnapMax))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(thawRescuePollEvery):
		}
	}
}

// coldSnapFromExportStep takes one step of a cold snapshot from the export on S3, avoiding the except host (the original host is broken). Returns ErrColdUnavailable without an export.
func (m *MicroVM) coldSnapFromExportStep(ctx context.Context, b *Box, dest, except string) (placement.ColdSnapResult, bool, error) {
	if b.ParkedURI == "" {
		return placement.ColdSnapResult{}, false, ErrColdUnavailable
	}
	host, err := m.coldSnapHostExcept(ctx, b, except)
	if err != nil {
		return placement.ColdSnapResult{}, false, err
	}
	return m.client.ColdSnap(ctx, m.Target(host), b.ID, dest, b.ParkedURI)
}
