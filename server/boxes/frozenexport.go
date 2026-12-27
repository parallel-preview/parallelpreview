package boxes

import (
	"context"
	"log"
	"time"
)

// frozenexport.go — exporting parked frozen boxes to S3.
//
// A frozen box takes no slot (hostd's parkFrozen), but its snapshot and data disk remain on that host's disk: if the host is
// lost (spot reclaim) the box is lost with it, and the host cannot be retired. Once exported to S3, the box is unaffected by
// the host being retired or disappearing, and the next thaw imports it from S3 onto a host with a free slot.
// Exported are boxes frozen longer than after, and boxes on hosts that are draining, tight on disk (hostdisk.go), or have no
// running boxes left (the host can only be retired once exports finish); draining hosts first, tight-disk hosts next.
// Each hostd exports one box at a time and queues the rest; each round here calls every box due for export once (starting it
// if not running; when done, recording the prefix and deleting this box's earlier exports).
// Each round checks disks first (offloadDisk): tight hosts drop parked copies that were already exported, and hosts short on
// disk log an ALERT.

const (
	FrozenExportInterval = 30 * time.Second
	frozenExportBatch    = 20
)

type FrozenExporter struct {
	svc      *Service
	store    *Store
	microvm  *MicroVM
	after    time.Duration
	interval time.Duration
	watch    hostDiskWatch
	now      func() time.Time
	logf     func(format string, args ...any) // disk ALERTs and dropped local copies are logged here (replaced in tests)
}

// NewFrozenExporter: after is how long a box stays frozen before it is exported proactively; 0 means export only when the
// host is being retired or drained (a thaw whose original host has no free slot exports by itself in Thaw).
func NewFrozenExporter(svc *Service, after time.Duration) *FrozenExporter {
	if after <= 0 {
		after = 100 * 365 * 24 * time.Hour
	}
	return &FrozenExporter{svc: svc, store: svc.store, microvm: svc.microvm, after: after, interval: FrozenExportInterval, now: time.Now, logf: log.Printf}
}

func (e *FrozenExporter) Run(ctx context.Context) {
	t := time.NewTicker(e.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.Once(ctx)
		}
	}
}

func (e *FrozenExporter) Once(ctx context.Context) {
	e.offloadDisk(ctx)
	list, err := e.store.ListExportCandidates(ctx, e.after, e.microvm.diskLimits().OffloadFree, frozenExportBatch)
	if err != nil {
		log.Printf("[frozen] list export candidates: %v", err)
		return
	}
	for _, b := range list {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		uri, err := e.microvm.ExportStep(cctx, b)
		cancel()
		switch {
		case err != nil:
			log.Printf("[frozen] export %s (%s): %v", b.ID, b.PlacementRef, err)
		case uri != "":
			log.Printf("[frozen] box %s exported", b.ID)
			e.svc.dropFrozenExports(ctx, b.ID, uri)
		}
	}
}
