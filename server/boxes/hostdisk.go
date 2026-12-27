package boxes

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
)

// hostdisk.go — space on the host NVMe ($PSBX_ROOT, /var/lib/psbx).
//
// A frozen box takes no slot once parked, but still takes host disk (memory snapshot + data disk); slot counts alone do not show that.
// When parked boxes fill a host's disk, every new box, warm-pool refill, S3 import and in-place thaw sent there fails with HTTP 500
// "no space left on device": boxes cannot be resumed, while the restore window of boxes reaped by idle rules keeps running.
// hostd heartbeats report disk.freeBytes, and control acts on it:
//   - a host below MinFree gets no new boxes, warm boxes or imports, and its free slots do not count toward pool capacity (missing space adds a host);
//     resuming a box that was exported imports it from S3 to another host; one never exported still tries its own host (that is its only copy).
//   - on a host below OffloadFree, parked frozen boxes are exported to S3 first and the local copy of exported ones is dropped (longest frozen first); the next resume imports from S3.
//     Boxes awaiting review (with a waiting handoff) go last and are dropped only below ReviewFree: a person opening a handoff wants to try it right away,
//     and an in-place thaw takes seconds while an S3 import downloads the whole box (a 77 GB box takes minutes).
//   - below MinFree it logs "[host-disk] ALERT", which a CloudWatch metric filter turns into an alert.

// HostDiskLimits says what to do at how many free bytes on a host disk; the zero value disables everything (not configured, tests). Hosts that do not report space (older hostd) are left alone too.
type HostDiskLimits struct {
	// MinFree: below this, nothing more is placed on the host (new boxes, warm boxes, imports), and resuming in place goes through S3 first.
	MinFree int64
	// OffloadFree: below this, parked frozen boxes are sent to S3 and their local copy dropped. Larger than MinFree, so space is freed before placement is blocked.
	OffloadFree int64
	// ReviewFree: below this, parked boxes awaiting review are sent away too. Between MinFree and OffloadFree: when everything else is gone and the disk keeps filling,
	// boxes awaiting review go before placement is blocked; 0 sets no separate threshold (they follow OffloadFree with the other parked boxes, just last).
	ReviewFree int64
}

// HostDiskLimitsGB builds the thresholds from the configured GB values (HOST_DISK_MIN_FREE_GB, HOST_DISK_OFFLOAD_FREE_GB, HOST_DISK_REVIEW_FREE_GB).
func HostDiskLimitsGB(minFreeGB, offloadFreeGB, reviewFreeGB int) HostDiskLimits {
	return HostDiskLimits{MinFree: int64(minFreeGB) << 30, OffloadFree: int64(offloadFreeGB) << 30, ReviewFree: int64(reviewFreeGB) << 30}
}

// Low: this host's disk is below MinFree; nothing more is placed on it.
func (l HostDiskLimits) Low(h *Host) bool {
	return l.MinFree > 0 && h.DiskFreeBytes != nil && *h.DiskFreeBytes < l.MinFree
}

// Tight: this host's disk is below OffloadFree; parked frozen boxes must make room.
func (l HostDiskLimits) Tight(h *Host) bool {
	return l.OffloadFree > 0 && h.DiskFreeBytes != nil && *h.DiskFreeBytes < l.OffloadFree
}

// ReviewsGo: this host's disk is tight enough that parked boxes awaiting review must make room too (below ReviewFree; without ReviewFree, same as Tight).
func (l HostDiskLimits) ReviewsGo(h *Host) bool {
	if l.ReviewFree <= 0 {
		return l.Tight(h)
	}
	return h.DiskFreeBytes != nil && *h.DiskFreeBytes < l.ReviewFree
}

func gib(n int64) string { return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30)) }

// diskLimits are this placement layer's disk thresholds; the zero value (nothing checked) without microVM placement.
func (m *MicroVM) diskLimits() HostDiskLimits {
	if m == nil {
		return HostDiskLimits{}
	}
	return m.disk
}

// diskOffloadPerRound: the most local copies dropped per host per round (FrozenExportInterval). The next heartbeat (15 seconds) shows how much space was freed,
// and the next round decides whether to drop more, so a host's parked boxes are not all sent away at once (resuming from S3 downloads, which is slower than in place).
const diskOffloadPerRound = 2

// hostDiskAlertEvery: how often ALERT is logged again while a host's disk stays short (the alert looks for this line within the last two 30-minute periods).
const hostDiskAlertEvery = 15 * time.Minute

// offloadClaimTTL: how long the thaw claim is held while dropping a local copy (the hostd DELETE waits at most 2 minutes). Shorter than the resume's thawClaimTTL:
// if control dies in between, a user's resume can take over after at most this long.
const offloadClaimTTL = 3 * time.Minute

// roomierDisksFirst moves hosts with tight disks (Tight) to the back and keeps the rest in the original order (fullest first): a tight host is sending its parked boxes away,
// so new boxes and S3 imports go elsewhere first; otherwise a box just sent away would be imported back to the same host when woken.
func roomierDisksFirst[T any](l HostDiskLimits, hosts []T, host func(T) *Host) {
	slices.SortStableFunc(hosts, func(a, b T) int {
		ta, tb := l.Tight(host(a)), l.Tight(host(b))
		switch {
		case ta == tb:
			return 0
		case tb:
			return -1
		default:
			return 1
		}
	})
}

// hostDiskWatch records when ALERT was last logged for each host (FrozenExporter runs on one leader; used only inside Once).
type hostDiskWatch struct {
	mu      sync.Mutex
	alerted map[string]time.Time
}

func (w *hostDiskWatch) due(hostID string, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.alerted == nil {
		w.alerted = map[string]time.Time{}
	}
	if last, ok := w.alerted[hostID]; ok && now.Sub(last) < hostDiskAlertEvery {
		return false
	}
	w.alerted[hostID] = now
	return true
}

func (w *hostDiskWatch) clear(hostID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.alerted, hostID)
}

// offloadDisk is FrozenExporter's per-round disk check: tight hosts drop exported parked copies, and hosts short on disk log ALERT.
// Parked boxes not yet exported are queued for export in the same round by ListExportCandidates (boxes on tight hosts do not wait for `after`).
func (e *FrozenExporter) offloadDisk(ctx context.Context) {
	limits := e.microvm.diskLimits()
	if limits.OffloadFree <= 0 && limits.MinFree <= 0 {
		return
	}
	hosts, err := e.store.ListHosts(ctx)
	if err != nil {
		e.logf("[host-disk] list hosts: %v", err)
		return
	}
	now := e.now()
	for _, h := range hosts {
		if h.State == HostGone || h.DiskFreeBytes == nil {
			continue
		}
		if limits.Low(h) {
			if e.watch.due(h.HostID, now) {
				e.logf("[host-disk] ALERT host %s (%s) has %s free on its NVMe, below %s: no new boxes, warm boxes or imports go there and exported boxes resume from S3 on other hosts; parked boxes are being moved to S3",
					h.HostID, h.InstanceID, gib(*h.DiskFreeBytes), gib(limits.MinFree))
			}
		} else {
			e.watch.clear(h.HostID)
		}
		if limits.Tight(h) {
			e.offloadHost(ctx, h)
		}
	}
}

// offloadHost drops exported parked copies on this host, at most diskOffloadPerRound per round: boxes with no waiting handoff first, longest frozen first;
// boxes awaiting review are dropped only below ReviewFree (ReviewsGo), also longest frozen first.
// It competes with resumes for the same thaw claim (ClaimThaw): after claiming it rereads the box and drops only if it is still frozen, still exported and still on this host, so a resuming box is never dropped;
// it picks only boxes the host's latest heartbeat still reports parked (ListOffloadable) and never touches one running in a slot. A dropped box stays frozen:
// on the next resume its original host returns box_not_found and Thaw imports it from S3 to a host with a free slot (as when a host is retired).
func (e *FrozenExporter) offloadHost(ctx context.Context, h *Host) {
	reviews := e.microvm.diskLimits().ReviewsGo(h)
	list, err := e.store.ListOffloadable(ctx, h.HostID, reviews, diskOffloadPerRound)
	if err != nil {
		e.logf("[host-disk] list parked boxes to move off %s: %v", h.HostID, err)
		return
	}
	for _, b := range list {
		claimed, err := e.store.ClaimThaw(ctx, b.ID, offloadClaimTTL)
		if err != nil || !claimed {
			continue
		}
		func() {
			defer func() {
				if err := e.store.ReleaseThaw(context.WithoutCancel(ctx), b.ID); err != nil {
					e.logf("[host-disk] release thaw claim of %s: %v", b.ID, err)
				}
			}()
			cur, err := e.store.Get(ctx, b.ID)
			if err != nil || cur.Status != StatusFrozen || cur.ParkedURI == "" || cur.PlacementRef != b.PlacementRef {
				return
			}
			cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			if err := e.microvm.client.Terminate(cctx, e.microvm.Target(h), b.ID); err != nil {
				e.logf("[host-disk] drop the parked copy of %s on host %s: %v", b.ID, h.HostID, err)
				return
			}
			waiting := ""
			if reviews {
				if _, err := e.store.GetWaitingReviewByBox(ctx, b.ID); err == nil {
					waiting = ", waiting for review"
				}
			}
			e.logf("[host-disk] host %s has %s free: dropped the parked copy of %s (frozen since %s%s, exported to %s); it resumes from S3",
				h.HostID, gib(*h.DiskFreeBytes), b.ID, fmtTime(b.FrozenAt), waiting, cur.ParkedURI)
		}()
	}
}
