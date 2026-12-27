package boxes

// lost_box.go: how a box comes back when its VM is gone from its host.
//
// When a host runs out of memory the kernel kills one box's Firecracker, Firecracker can crash or hang by itself, and a whole
// host can disappear. A box is not just "running" or "gone":
//
//  1. Its data disk is still on the host (hostd parked it as diskOnly): the contents are those of the moment the VM ended, the
//     newest there is. It is recorded frozen and marked to be archived, and the reaper takes the cold snapshot; from then on
//     any call boots the same box from its data disk (keepDeadBox; archiveUnanswering ends the same way).
//  2. Nothing is left on the host, but S3 still has the export of an earlier freeze (kept after a thaw on another host, whose
//     data disk is read from it on demand): it is recorded frozen and pointed at that export. The next call resumes it from
//     there and is told which moment the box went back to (lostOnHost, Service.Thaw).
//  3. Neither: only then is it interrupted.
//
// All of it is found by reconciling host heartbeats (hostvms.go), and by the reaper for hosts without heartbeats (checkHosts, checkMicroVM).

import (
	"context"
	"fmt"
	"log"
	"path"
	"slices"
	"strings"
	"time"
)

const (
	// vmGoneReason: control has the box on a host, and the host says it is not there.
	vmGoneReason = "vm gone on host"
	// vmDiedReason: the VM is gone, its data disk is still on the host.
	vmDiedReason = "its VM died on its host; its disk is kept, and the next call boots it again from there with /work"
	// lostCopyReason is followed by the time of the export (RFC3339): a frozen box whose copy on the host is gone, pointed at an earlier export on S3 (lostCopyAt).
	lostCopyReason = "its VM and disk are gone from its host; the next call resumes it from its last copy saved to S3, from "
)

// exportFolderTime is the format of an export folder's name (frozen/<box>/<time>/, when hostd froze it).
const exportFolderTime = "20060102T150405Z"

// lostCopyAt: whether this frozen box goes back to an earlier export on S3 on its next thaw, and from when that export is.
func lostCopyAt(b *Box) (time.Time, bool) {
	rest, ok := strings.CutPrefix(b.StatusReason, lostCopyReason)
	if !ok || b.Status != StatusFrozen {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, rest)
	return at, err == nil
}

// lostCopyNotice tells the caller that the box is back, but as it was at that moment, and that this call did not run.
func lostCopyNotice(id string, at time.Time) error {
	return userErr(409, "box %s lost its machine (its VM and disk are gone from the host), so it was brought back from the last copy saved to S3, from %s. "+
		"/work is back as it was at that moment; everything after that is gone. "+
		"The box is ready again at the same id and URLs: this call did not run. Check /work, then send it again.", id, at.UTC().Format(time.RFC3339))
}

// keepDeadBox records as frozen and archives a box whose VM is gone while its data disk is still on the host; its handover stays.
func (s *Service) keepDeadBox(ctx context.Context, hostID string, b *Box) {
	if b.Status == StatusFrozen {
		if !s.canArchive(ctx, b) {
			return // already recorded; every heartbeat looks again
		}
	} else if !s.recordFrozenOnHost(ctx, hostID, b, vmDiedReason) {
		return
	}
	s.recordNow(ctx, b, eventFields{Kind: EventStop, Summary: vmDiedReason})
	log.Printf("[boxes] ALERT box %s: its VM died on host %s; keeping its disk", b.ID, hostID)
	s.archiveFromDisk(ctx, b, vmDiedReason)
}

// archiveFromDisk marks a frozen box that is to boot from its data disk for archiving; the reaper takes the cold snapshot.
// Without a host that can take one right now it stays frozen, and the next call saves it from its disk (rescueThaw).
func (s *Service) archiveFromDisk(ctx context.Context, b *Box, reason string) {
	if !s.canArchive(ctx, b) {
		return
	}
	if err := s.store.RequestStop(ctx, b.ID, reason); err != nil {
		log.Printf("[boxes] box %s: its disk is kept, but it was not marked to archive: %v", b.ID, err)
	}
}

// exportStore can find a box's earlier exports (S3Artifacts has all of it).
type exportStore interface {
	frozenStore
	savedWorkStore
}

// latestExport finds the newest complete frozen export of this box on S3 (meta.json is written last, so only a folder with it is
// complete); an empty string if there is none. If the /work saved before a spot reclaim is newer, it also returns none: that copy
// is what the person can fetch after the box is interrupted (savedWork).
func (s *Service) latestExport(ctx context.Context, b *Box) (string, time.Time, error) {
	es, ok := s.artifacts.(exportStore)
	if !ok || b.PlacementKind != PlacementMicroVM {
		return "", time.Time{}, nil
	}
	folders, err := es.ListFolders(ctx, "frozen/"+b.ID+"/")
	if err != nil {
		return "", time.Time{}, fmt.Errorf("list the copies of box %s on S3: %w", b.ID, err)
	}
	slices.Sort(folders)
	for _, folder := range slices.Backward(folders) {
		at, err := time.Parse(exportFolderTime, path.Base(folder))
		if err != nil {
			continue
		}
		_, complete, err := es.LatestUnder(ctx, folder+"meta.json")
		if err != nil {
			return "", time.Time{}, fmt.Errorf("check the copy %s of box %s: %w", folder, b.ID, err)
		}
		if !complete {
			continue
		}
		if work, ok := s.savedWork(ctx, b); ok && work.LastModified.After(at) {
			return "", time.Time{}, nil
		}
		return "s3://" + es.Bucket() + "/" + folder, at, nil
	}
	return "", time.Time{}, nil
}

// lostOnHost: the host no longer has this box (why says how that is known). With an earlier export on S3 it is recorded frozen and
// pointed at it; only without one is it interrupted. Returns the box as it is now.
// If S3 cannot be read, nothing changes and an error is returned for the next round to retry: an interrupted box does not come back.
func (s *Service) lostOnHost(ctx context.Context, b *Box, why string) (*Box, error) {
	ctx = context.WithoutCancel(ctx)
	uri, at := "", time.Time{}
	if b.Status == StatusReady || b.Status == StatusTakeover || b.Status == StatusFrozen {
		var err error
		if uri, at, err = s.latestExport(ctx, b); err != nil {
			return nil, err
		}
	}
	if uri == "" {
		if err := s.MarkInterrupted(ctx, b, why); err != nil {
			return nil, err
		}
		return s.store.Get(ctx, b.ID)
	}
	reason := lostCopyReason + at.UTC().Format(time.RFC3339)
	hostID, _, _ := strings.Cut(b.PlacementRef, "/")
	if b.Status != StatusFrozen && !s.recordFrozenOnHost(ctx, hostID, b, reason) {
		return nil, fmt.Errorf("box %s is gone from its host, but it could not be set back to its copy on S3", b.ID)
	}
	if err := s.store.SetLostExport(ctx, b.ID, uri, reason); err != nil {
		return nil, fmt.Errorf("set box %s back to its copy on S3: %w", b.ID, err)
	}
	s.recordNow(ctx, b, eventFields{Kind: EventStop, Summary: reason})
	log.Printf("[boxes] ALERT box %s: %s; set back to %s", b.ID, why, uri)
	return s.store.Get(ctx, b.ID)
}
