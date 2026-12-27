package boxes

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// hostdisk_test.go — host disk space (hostdisk.go): a host short on disk does not start boxes, refill warm boxes or
// import; a 5xx from hostd moves on to another host; an exported box whose original host is short on disk is imported
// from S3 onto another host; the host pool does not count such a host's free slots as capacity; a host with a tight
// disk moves parked boxes to S3 (leaving ones being restored or running in a slot alone) and logs an ALERT when the disk
// is too low; a failed restore does not eat into the restore window.
// Needs a real Postgres (skipped when TEST_POSTGRES_URI is unset).

const testDiskGiB = int64(1) << 30

var testDiskLimits = HostDiskLimits{MinFree: 100 * testDiskGiB, OffloadFree: 180 * testDiskGiB, ReviewFree: 120 * testDiskGiB}

// setDisk makes the fake hostd's later heartbeats report this host's free disk in GiB and sends one heartbeat right away (used running slots, parked vms).
func (f *parkHostd) setDisk(t *testing.T, hostID string, freeGiB int64, used, parked int, vms []HostVMReport) {
	t.Helper()
	f.mu.Lock()
	f.diskFree[hostID] = freeGiB * testDiskGiB
	f.mu.Unlock()
	f.heartbeat(t, hostID, used, parked, vms)
}

// exportNow has the original host export the parked box (the fake hostd answers 202 the first time and finishes the second), and returns the recorded prefix.
func exportNow(t *testing.T, h *harness, b *Box) string {
	t.Helper()
	ctx := context.Background()
	for range 2 {
		cur, _ := h.store.Get(ctx, b.ID)
		if _, err := h.svc.microvm.ExportStep(ctx, cur); err != nil {
			t.Fatal(err)
		}
	}
	cur, _ := h.store.Get(ctx, b.ID)
	if cur.ParkedURI == "" {
		t.Fatalf("box %s should be exported", b.ID)
	}
	return cur.ParkedURI
}

// Limits: no reported disk or no limit set never blocks; ordering only moves tight-disk hosts to the back, the rest keep their order (fullest first).
func TestHostDiskLimits(t *testing.T) {
	free := func(g int64) *int64 { n := g * testDiskGiB; return &n }
	tight, unknown, low, roomy := &Host{HostID: "tight", DiskFreeBytes: free(150)}, &Host{HostID: "unknown"},
		&Host{HostID: "low", DiskFreeBytes: free(50)}, &Host{HostID: "roomy", DiskFreeBytes: free(300)}
	if testDiskLimits.Low(unknown) || testDiskLimits.Tight(unknown) || (HostDiskLimits{}).Low(low) || (HostDiskLimits{}).Tight(low) {
		t.Fatal("a host that reports no disk, or no limits set, is never low or tight")
	}
	if !testDiskLimits.Low(low) || !testDiskLimits.Tight(low) || testDiskLimits.Low(tight) || !testDiskLimits.Tight(tight) || testDiskLimits.Tight(roomy) {
		t.Fatal("low is below MinFree, tight is below OffloadFree")
	}
	hosts := []*Host{tight, unknown, low, roomy}
	roomierDisksFirst(testDiskLimits, hosts, func(h *Host) *Host { return h })
	var got []string
	for _, h := range hosts {
		got = append(got, h.HostID)
	}
	if strings.Join(got, ",") != "unknown,roomy,tight,low" {
		t.Fatalf("roomier disks first, the rest keep their order: %v", got)
	}
	if HostDiskLimitsGB(100, 180, 120) != testDiskLimits {
		t.Fatalf("GB settings: %+v", HostDiskLimitsGB(100, 180, 120))
	}
	under := &Host{HostID: "under", DiskFreeBytes: free(110)}
	if testDiskLimits.ReviewsGo(tight) || !testDiskLimits.ReviewsGo(under) || !testDiskLimits.ReviewsGo(low) || testDiskLimits.ReviewsGo(unknown) {
		t.Fatal("boxes waiting for review go only below ReviewFree")
	}
	if noReview := (HostDiskLimits{MinFree: 100 * testDiskGiB, OffloadFree: 180 * testDiskGiB}); !noReview.ReviewsGo(tight) || noReview.ReviewsGo(roomy) {
		t.Fatal("without ReviewFree, boxes waiting for review go with the rest once the disk is tight")
	}
}

// A host with less than MinFree disk gets no new boxes even when it sorts first; the disk space from heartbeats is stored
// on the hosts table, and a host that does not report it (older hostd) is not blocked.
func TestNewBoxesSkipAHostLowOnDiskAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	h.svc.microvm.WithDiskLimits(testDiskLimits)
	f.setDisk(t, "h1", 20, 0, 0, nil)
	f.setDisk(t, "h2", 300, 0, 0, nil)
	h1, _ := h.store.GetHost(ctx, "h1")
	if h1.DiskFreeBytes == nil || *h1.DiskFreeBytes != 20*testDiskGiB || h1.DiskTotalBytes == nil || *h1.DiskTotalBytes != 442*testDiskGiB {
		t.Fatalf("the heartbeat's disk goes into hosts: %v %v", h1.DiskFreeBytes, h1.DiskTotalBytes)
	}
	tenant, _ := seedTenant(t, h.pool, "tenant-disk1", PlanPro, 3401)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(b.PlacementRef, "h2/") || f.called("h1 POST /v1/boxes") != 0 {
		t.Fatalf("a host low on disk gets no new box: %s %v", b.PlacementRef, f.calls)
	}
	// Once the disk frees up, placement is normal again (h1 sorts first).
	f.setDisk(t, "h1", 300, 0, 0, nil)
	b2, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(b2.PlacementRef, "h") || f.called("h1 POST /v1/boxes")+f.called("h2 POST /v1/boxes") != 2 {
		t.Fatalf("second box: %s %v", b2.PlacementRef, f.calls)
	}
	// An older hostd reports no disk: unknown does not block.
	f.mu.Lock()
	delete(f.diskFree, "h1")
	f.mu.Unlock()
	f.heartbeat(t, "h1", 0, 0, nil)
	if h1, _ := h.store.GetHost(ctx, "h1"); h1.DiskFreeBytes != nil || testDiskLimits.Low(h1) {
		t.Fatalf("a host that does not report its disk is not low: %v", h1.DiskFreeBytes)
	}
}

// hostd returns 5xx when starting a box or importing from S3 (e.g. disk full before control sees it in a heartbeat):
// hostd has already cleared that slot, so the next host is tried.
func TestProvisionAndImportMoveOnWhenAHostFailsAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2", "h3")
	enospc := "open /var/lib/psbx/userdata/x.json: no space left on device"
	f.mu.Lock()
	f.hosts["h1"].fail500 = enospc
	f.mu.Unlock()
	tenant, _ := seedTenant(t, h.pool, "tenant-disk2", PlanPro, 3402)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatalf("one host failing must not fail the box: %v", err)
	}
	if !strings.HasPrefix(b.PlacementRef, "h2/") || f.called("h1 POST /v1/boxes") != 1 {
		t.Fatalf("h1 failed, the box goes to h2: %s %v", b.PlacementRef, f.calls)
	}
	// Freeze and export on h2, then retire h2: the box is imported from S3; h1 fails the import (disk full) so h3 gets it.
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	exportNow(t, h, b)
	h.sql(`UPDATE hosts SET state = 'gone' WHERE host_id = 'h2'`)
	frozen, _ := h.store.Get(ctx, b.ID)
	if err := h.svc.Wake(ctx, frozen); err != nil {
		t.Fatalf("a failed import on one host moves on to the next: %v", err)
	}
	moved, _ := h.store.Get(ctx, b.ID)
	if moved.Status != StatusReady || !strings.HasPrefix(moved.PlacementRef, "h3/") || f.called("h1 POST /v1/boxes/"+b.ID+"/thaw") != 1 {
		t.Fatalf("after the move: %s %s %v", moved.Status, moved.PlacementRef, f.calls)
	}
	// Every host fails: the last error is returned and the box stays frozen so it can be retried.
	if err := h.svc.Freeze(ctx, moved); err != nil {
		t.Fatal(err)
	}
	exportNow(t, h, moved)
	h.sql(`UPDATE hosts SET state = 'gone' WHERE host_id = 'h3'`)
	frozen, _ = h.store.Get(ctx, b.ID)
	if err := h.svc.Wake(ctx, frozen); err == nil || !strings.Contains(err.Error(), "no space left on device") {
		t.Fatalf("every host failed: %v", err)
	}
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("a box that could not be imported stays frozen: %s", st)
	}
}

// The original host is short on disk: an exported box is not tried there but imported from S3 onto another host and the
// original host's copy is dropped; a box never exported has only that copy, so the original host is still tried.
func TestExportedBoxOnALowDiskHostResumesFromS3AgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	h.svc.microvm.WithDiskLimits(testDiskLimits)
	tenant, _ := seedTenant(t, h.pool, "tenant-disk3", PlanPro, 3403)
	exported, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	only, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(exported.PlacementRef, "h1/") || !strings.HasPrefix(only.PlacementRef, "h1/") {
		t.Fatalf("both boxes start on h1: %s %s", exported.PlacementRef, only.PlacementRef)
	}
	for _, b := range []*Box{exported, only} {
		if err := h.svc.Freeze(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	exportNow(t, h, exported)
	f.setDisk(t, "h1", 0, 0, 2, []HostVMReport{{VMID: exported.ID, State: "frozen", Parked: true}, {VMID: only.ID, State: "frozen", Parked: true}})
	f.setDisk(t, "h2", 300, 0, 0, nil)

	frozen, _ := h.store.Get(ctx, exported.ID)
	if err := h.svc.Wake(ctx, frozen); err != nil {
		t.Fatal(err)
	}
	moved, _ := h.store.Get(ctx, exported.ID)
	if moved.Status != StatusReady || !strings.HasPrefix(moved.PlacementRef, "h2/") {
		t.Fatalf("an exported box on a full disk resumes on h2: %s %s", moved.Status, moved.PlacementRef)
	}
	if f.called("h1 POST /v1/boxes/"+exported.ID+"/thaw") != 0 || f.called("h1 DELETE /v1/boxes/"+exported.ID) != 1 {
		t.Fatalf("no thaw on the full host, its parked copy is dropped: %v", f.calls)
	}

	frozen, _ = h.store.Get(ctx, only.ID)
	if err := h.svc.Wake(ctx, frozen); err != nil {
		t.Fatal(err)
	}
	local, _ := h.store.Get(ctx, only.ID)
	if local.Status != StatusReady || !strings.HasPrefix(local.PlacementRef, "h1/") {
		t.Fatalf("a box never exported still thaws on its host: %s %s", local.Status, local.PlacementRef)
	}
}

// Warm boxes on a host with less than MinFree disk are not claimed; the box starts on another host.
func TestWarmBoxOnALowDiskHostIsNotClaimedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	h.svc.warm = WarmConfig{SizeOne: {Min: 1, Max: 1}}
	wp := NewWarmPool(h.svc, h.svc.warm, &WarmPlan{})
	warm := fillWarm(t, h, wp, 1)
	if warm[0].HostID != "h1" {
		t.Fatalf("the warm box starts on h1: %+v", warm[0])
	}
	h.svc.microvm.WithDiskLimits(testDiskLimits)
	f.setDisk(t, "h1", 20, 1, 0, []HostVMReport{{VMID: warm[0].ID, State: "running"}})
	f.setDisk(t, "h2", 300, 0, 0, nil)
	tenant, _ := seedTenant(t, h.pool, "tenant-disk5", PlanPro, 3405)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if b.ID == warm[0].ID || !strings.HasPrefix(b.PlacementRef, "h2/") {
		t.Fatalf("the warm box on the full host is not claimed: %s %s", b.ID, b.PlacementRef)
	}
}

// A host with a tight disk (less than OffloadFree): exported parked boxes have their local copy dropped, longest frozen
// first, at most two per round; boxes not yet exported are exported without waiting for after. Boxes being restored
// (someone else holds the thaw claim) or running in a slot are left alone; dropped boxes stay frozen and are imported
// from S3 when woken. An ALERT is logged only when the disk is too low, once every 15 minutes.
func TestFrozenExporterMovesParkedBoxesOffATightDiskAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	h.svc.microvm.WithDiskLimits(testDiskLimits)
	tenant, _ := seedTenant(t, h.pool, "tenant-disk6", PlanPro, 3406)
	var boxes []*Box
	for range 5 {
		b, err := h.svc.Start(ctx, tenant, StartRequest{})
		if err != nil {
			t.Fatal(err)
		}
		boxes = append(boxes, b)
	}
	oldest, claimed, third, unexported, running := boxes[0], boxes[1], boxes[2], boxes[3], boxes[4]
	for i, b := range boxes[:4] {
		if err := h.svc.Freeze(ctx, b); err != nil {
			t.Fatal(err)
		}
		h.sql(`UPDATE boxes SET frozen_at = now() - $2::interval WHERE id = $1`, b.ID, fmt.Sprintf("%d minutes", 240-i*60))
	}
	for _, b := range []*Box{oldest, claimed, third} {
		exportNow(t, h, b)
	}
	// running has an export location but runs in a slot (a race during freezing must not drop it either): the heartbeat says it is not parked.
	h.sql(`UPDATE boxes SET status = 'frozen', parked_uri = 's3://parallelsandbox-artifacts-dev/frozen/' || id || '/x/', frozen_at = now() - interval '9 hours' WHERE id = $1`, running.ID)
	parked := func(ids ...*Box) []HostVMReport {
		vms := []HostVMReport{{VMID: running.ID, State: "running"}}
		for _, b := range ids {
			vms = append(vms, HostVMReport{VMID: b.ID, State: "frozen", Parked: true})
		}
		return vms
	}
	f.setDisk(t, "h1", 150, 1, 4, parked(oldest, claimed, third, unexported))
	f.setDisk(t, "h2", 300, 0, 0, nil)
	if ok, err := h.store.ClaimThaw(ctx, claimed.ID, time.Minute); err != nil || !ok {
		t.Fatalf("claim a thaw: %v %v", ok, err)
	}

	var lines []string
	ex := NewFrozenExporter(h.svc, 24*time.Hour)
	ex.logf = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	now := time.Now()
	ex.now = func() time.Time { return now }
	ex.Once(ctx)
	if f.called("h1 DELETE /v1/boxes/"+oldest.ID) != 1 {
		t.Fatalf("the oldest exported parked box is dropped first: %v", f.calls)
	}
	for _, b := range []*Box{claimed, third, unexported, running} {
		if f.called("h1 DELETE /v1/boxes/"+b.ID) != 0 {
			t.Fatalf("box %s must stay this round (being thawed, over the per-round limit, not exported, or running): %v", b.ID, f.calls)
		}
	}
	if f.called("h1 POST /v1/boxes/"+unexported.ID+"/export") != 1 {
		t.Fatalf("a tight disk exports parked boxes without waiting for after: %v", f.calls)
	}
	if joined := strings.Join(lines, "\n"); !strings.Contains(joined, "dropped the parked copy of "+oldest.ID) || strings.Contains(joined, "ALERT") {
		t.Fatalf("log of the first round: %q", lines)
	}
	if cur, _ := h.store.Get(ctx, oldest.ID); cur.Status != StatusFrozen || cur.ParkedURI == "" {
		t.Fatalf("a dropped box stays frozen with its export: %s %q", cur.Status, cur.ParkedURI)
	}

	// Next round: the claim is released and the heartbeat says oldest is gone; claimed and third are dropped, and unexported finishes exporting.
	if err := h.store.ReleaseThaw(ctx, claimed.ID); err != nil {
		t.Fatal(err)
	}
	f.setDisk(t, "h1", 160, 1, 3, parked(claimed, third, unexported))
	ex.Once(ctx)
	if f.called("h1 DELETE /v1/boxes/"+claimed.ID) != 1 || f.called("h1 DELETE /v1/boxes/"+third.ID) != 1 || f.called("h1 DELETE /v1/boxes/"+running.ID) != 0 {
		t.Fatalf("second round: %v", f.calls)
	}
	if cur, _ := h.store.Get(ctx, unexported.ID); cur.ParkedURI == "" {
		t.Fatal("the export of the last parked box finishes")
	}

	// Waking a box whose local copy was dropped: the original host does not know it, so it is imported from S3.
	frozen, _ := h.store.Get(ctx, oldest.ID)
	if err := h.svc.Wake(ctx, frozen); err != nil {
		t.Fatal(err)
	}
	if cur, _ := h.store.Get(ctx, oldest.ID); cur.Status != StatusReady {
		t.Fatalf("a box whose parked copy was dropped resumes from S3: %s", cur.Status)
	}

	// Disk too low (less than MinFree): an ALERT is logged, not repeated within 15 minutes, and logged again if it drops again after recovering.
	lines = nil
	f.setDisk(t, "h1", 40, 1, 1, parked(unexported))
	ex.Once(ctx)
	ex.Once(ctx)
	if n := strings.Count(strings.Join(lines, "\n"), "[host-disk] ALERT host h1"); n != 1 {
		t.Fatalf("one ALERT per 15 minutes: %q", lines)
	}
	now = now.Add(hostDiskAlertEvery)
	ex.Once(ctx)
	if n := strings.Count(strings.Join(lines, "\n"), "[host-disk] ALERT host h1"); n != 2 {
		t.Fatalf("the ALERT repeats every 15 minutes while the disk stays low: %q", lines)
	}
}

// On a tight disk, boxes waiting for review go last, since dropping the parked copy of a waiting review makes the person
// opening it wait minutes for an S3 import. Below OffloadFree, boxes with no waiting review are dropped first and boxes
// waiting for review are kept however long they have been frozen; only below ReviewFree are they dropped, still after
// the others, longest frozen first.
func TestTightDiskDropsBoxesWaitingForReviewLastAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	h.svc.microvm.WithDiskLimits(testDiskLimits)
	tenant, _ := seedTenant(t, h.pool, "tenant-disk-review", PlanPro, 3407)
	var boxes []*Box
	for range 5 {
		b, err := h.svc.Start(ctx, tenant, StartRequest{})
		if err != nil {
			t.Fatal(err)
		}
		boxes = append(boxes, b)
	}
	reviewOld, plainOld, reviewNew, plainNew, plainLater := boxes[0], boxes[1], boxes[2], boxes[3], boxes[4]
	for i, b := range boxes {
		if err := h.svc.Freeze(ctx, b); err != nil {
			t.Fatal(err)
		}
		h.sql(`UPDATE boxes SET frozen_at = now() - $2::interval WHERE id = $1`, b.ID, fmt.Sprintf("%d minutes", 300-i*60))
		exportNow(t, h, b)
	}
	for _, b := range []*Box{reviewOld, reviewNew} {
		h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what) VALUES ($1, $2, $3, 'waiting', 'try it')`, "rv-"+b.ID, b.ID, tenant.TenantID)
	}
	// plainLater's review is already done: it does not count as waiting.
	h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what, closed_at) VALUES ($1, $2, $3, 'done', 'try it', now())`, "rv-"+plainLater.ID, plainLater.ID, tenant.TenantID)
	parked := func(ids ...*Box) []HostVMReport {
		var vms []HostVMReport
		for _, b := range ids {
			vms = append(vms, HostVMReport{VMID: b.ID, State: "frozen", Parked: true})
		}
		return vms
	}
	dropped := func(b *Box) int { return f.called("h1 DELETE /v1/boxes/" + b.ID) }

	var lines []string
	ex := NewFrozenExporter(h.svc, 24*time.Hour)
	ex.logf = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }

	// 150 GiB free (tight, not yet below ReviewFree): the two boxes with no waiting review are dropped; the oldest, reviewOld, is untouched.
	f.setDisk(t, "h1", 150, 0, 4, parked(reviewOld, plainOld, reviewNew, plainNew))
	ex.Once(ctx)
	if dropped(plainOld) != 1 || dropped(plainNew) != 1 || dropped(reviewOld) != 0 || dropped(reviewNew) != 0 {
		t.Fatalf("a tight disk drops the boxes nobody is waiting to review first: %v", f.calls)
	}
	// Only boxes waiting for review remain and the disk is still above ReviewFree: all are kept.
	f.setDisk(t, "h1", 140, 0, 2, parked(reviewOld, reviewNew))
	ex.Once(ctx)
	if dropped(reviewOld) != 0 || dropped(reviewNew) != 0 {
		t.Fatalf("boxes waiting for review stay parked above ReviewFree: %v", f.calls)
	}

	// Another reviewed box (plainLater) is parked and the disk drops to 110 GiB (below ReviewFree, above MinFree): plainLater
	// goes first, then reviewOld, the longest frozen.
	f.setDisk(t, "h1", 110, 0, 3, parked(reviewOld, reviewNew, plainLater))
	ex.Once(ctx)
	if dropped(plainLater) != 1 || dropped(reviewOld) != 1 || dropped(reviewNew) != 0 {
		t.Fatalf("below ReviewFree the rest still go first, then the box waiting longest since it froze: %v", f.calls)
	}
	logOf := func(b *Box) string {
		for _, l := range lines {
			if strings.Contains(l, "dropped the parked copy of "+b.ID) {
				return l
			}
		}
		return ""
	}
	if !strings.Contains(logOf(reviewOld), ", waiting for review, exported to") || logOf(plainLater) == "" || strings.Contains(logOf(plainLater), "waiting for review") {
		t.Fatalf("the log says when a box waiting for review was dropped: %q", lines)
	}

	// Opening a dropped box waiting for review: it is imported from S3 and wakes as usual.
	frozen, _ := h.store.Get(ctx, reviewOld.ID)
	if err := h.svc.Wake(ctx, frozen); err != nil {
		t.Fatal(err)
	}
	if cur, _ := h.store.Get(ctx, reviewOld.ID); cur.Status != StatusReady {
		t.Fatalf("a dropped box waiting for review resumes from S3: %s", cur.Status)
	}
}

// A failed restore import is the platform's fault: the deadline to get the box back is recomputed as restoreWindow from
// the moment of failure, so platform errors do not eat into it. If the original deadline is later (extended by hand) it
// is kept, and the metering watermark follows the end time so the extended period is not counted as runtime.
func TestFailedRestoreDoesNotEatTheRestoreWindowAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	h.svc.artifacts = &frozenExports{fakeArtifacts: &fakeArtifacts{}, hostd: f}
	tenant, _ := seedTenant(t, h.pool, "tenant-disk7", PlanPro, 3407)
	b, err := h.svc.Start(ctx, tenant, StartRequest{IdleTimeoutMin: 30})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	uri := exportNow(t, h, b)
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '40 minutes' WHERE id = $1`, b.ID)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusTerminated {
		t.Fatalf("reclaimed: %s", st)
	}
	// Reclaimed 20 hours ago: only 4 hours left. The host disk is full and the import fails.
	h.sql(`UPDATE boxes SET terminated_at = now() - interval '20 hours', metered_until = now() - interval '20 hours' WHERE id = $1`, b.ID)
	f.mu.Lock()
	f.hosts["h1"].fail500 = "no space left on device"
	f.mu.Unlock()
	before := time.Now()
	_, err = h.svc.Restore(ctx, tenant, b.ID)
	if err == nil || !strings.Contains(err.Error(), "could not be restored") {
		t.Fatalf("restore on a full disk: %v", err)
	}
	failed, _ := h.store.Get(ctx, b.ID)
	until, perr := time.Parse(time.RFC3339, h.svc.Status(ctx, failed).RestorableUntil)
	if perr != nil || failed.Status != StatusTerminated || failed.ParkedURI != uri || until.Before(before.Add(RestoreWindow).Add(-time.Second)) {
		t.Fatalf("a failed restore restarts the window from now: %s %q until=%v (%v)", failed.Status, failed.ParkedURI, until, perr)
	}
	if !strings.Contains(err.Error(), "kept until "+until.UTC().Format(time.RFC3339)) {
		t.Fatalf("the error tells the new deadline: %v", err)
	}
	var meteredBehind bool
	if err := h.pool.QueryRow(`SELECT metered_until < terminated_at FROM boxes WHERE id = $1`, b.ID).Scan(&meteredBehind); err != nil || meteredBehind {
		t.Fatalf("the meter must not count the stopped time: %v %v", meteredBehind, err)
	}

	// A box extended by hand to 5 days from now: a failure does not pull the deadline back, and the watermark follows it.
	h.sql(`UPDATE boxes SET terminated_at = now() + interval '5 days', metered_until = now() + interval '5 days' WHERE id = $1`, b.ID)
	extended, _ := h.store.Get(ctx, b.ID)
	want := h.svc.Status(ctx, extended).RestorableUntil
	if _, err := h.svc.Restore(ctx, tenant, b.ID); err == nil || !strings.Contains(err.Error(), "kept until "+want) {
		t.Fatalf("a failed restore keeps a later deadline: %v", err)
	}
	if cur, _ := h.store.Get(ctx, b.ID); h.svc.Status(ctx, cur).RestorableUntil != want {
		t.Fatalf("deadline after the second failure: %q want %q", h.svc.Status(ctx, cur).RestorableUntil, want)
	}
	if err := h.pool.QueryRow(`SELECT metered_until < terminated_at FROM boxes WHERE id = $1`, b.ID).Scan(&meteredBehind); err != nil || meteredBehind {
		t.Fatalf("the meter must not count an extended window as runtime: %v %v", meteredBehind, err)
	}

	// The disk frees up: the box can be restored.
	f.mu.Lock()
	f.hosts["h1"].fail500 = ""
	f.mu.Unlock()
	restored, err := h.svc.Restore(ctx, tenant, b.ID)
	if err != nil || restored.Status != StatusReady {
		t.Fatalf("restore after the disk is fixed: %+v %v", restored, err)
	}
}
