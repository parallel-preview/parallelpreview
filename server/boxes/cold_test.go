package boxes

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// cold_test.go — cold snapshots (cold.go): before the idle rule reaps a frozen box it takes a cold snapshot, then
// archives it, keeping the handoff; opening it from anywhere afterwards (an AI tool call, the App or a handoff link,
// sandbox_start {restore}) cold-launches the same box from the snapshot and reruns background commands; only a
// manual stop or 7 days unused deletes it and cancels the handoff.
// Needs a real Postgres (skipped when TEST_POSTGRES_URI is unset).

// coldHosts starts fake hosts that support cold snapshots (features gain coldSnapshot; a second heartbeat records it).
func coldHosts(t *testing.T, h *harness, hostIDs ...string) (*parkHostd, *frozenExports) {
	t.Helper()
	f := setupParkHosts(t, h, hostIDs...)
	for _, id := range hostIDs {
		f.mu.Lock()
		f.features[id] = append(f.features[id], HostFeatureColdSnapshot)
		f.mu.Unlock()
		f.heartbeat(t, id, 0, 0, nil)
	}
	fe := &frozenExports{fakeArtifacts: &fakeArtifacts{}, hostd: f}
	h.svc.artifacts = fe
	return f, fe
}

// archiveBox starts a box, freezes it, hands it over, ages it past the idle rule, and runs two reaper rounds (the
// first while the cold snapshot is in progress, the second archives it).
func archiveBox(t *testing.T, h *harness, f *parkHostd, tenant Principal, name string) *Box {
	t.Helper()
	return archiveStarted(t, h, f, tenant, StartRequest{IdleTimeoutMin: 30, Name: name})
}

func archiveStarted(t *testing.T, h *harness, f *parkHostd, tenant Principal, req StartRequest) *Box {
	t.Helper()
	ctx := context.Background()
	b, err := h.svc.Start(ctx, tenant, req)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what) VALUES ($1, $2, $3, 'waiting', 'try it')`, "rv-"+b.ID, b.ID, tenant.TenantID)
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '40 minutes' WHERE id = $1`, b.ID)
	r := NewReaper(h.svc)
	r.Once(ctx)
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusFrozen || cur.ColdURI != "" {
		t.Fatalf("while the cold snapshot is being taken the box stays frozen: %s cold=%q", cur.Status, cur.ColdURI)
	}
	r.Once(ctx)
	cur, err := h.store.Get(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !cur.Archived() {
		t.Fatalf("snapshot done and due: archived: %s %q cold=%q (calls %v)", cur.Status, cur.StatusReason, cur.ColdURI, f.calls)
	}
	return cur
}

func reviewStatus(t *testing.T, h *harness, id string) string {
	t.Helper()
	var st string
	if err := h.pool.QueryRow(`SELECT status FROM reviews WHERE id = $1`, id).Scan(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

// Archiving: the box is reaped only once the cold snapshot is taken; no hot export is kept and the host's copy is
// dropped; the handoff stays waiting for review; sandbox_status and sandbox_list show archived and the expiry.
// Any later AI tool call first restores the same box (same id, same URLs) from the snapshot, reruns background
// commands running at freeze, and deletes the snapshot.
func TestArchivedBoxRestoresOnAnyCallAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, fe := coldHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-cold", PlanPro, 3301)
	bindMember(t, h, tenant.TenantID)
	b := archiveBox(t, h, f, tenant, "cold me")

	if n := f.called("h1 POST /v1/boxes/" + b.ID + "/coldsnap"); n != 2 {
		t.Fatalf("the reaper drives the cold snapshot on the box's own host: %d (%v)", n, f.calls)
	}
	if f.called("h1 POST /v1/boxes/"+b.ID+"/export") != 0 || b.ParkedURI != "" {
		t.Fatalf("a cold snapshot replaces the hot export: parked=%q calls=%v", b.ParkedURI, f.calls)
	}
	if f.called("h1 DELETE /v1/boxes/"+b.ID) != 1 {
		t.Fatalf("the parked copy on the host is dropped: %v", f.calls)
	}
	if !strings.HasPrefix(b.ColdURI, "s3://parallelsandbox-artifacts-dev/cold/"+b.ID+"/") || b.ColdBytes != 1<<30 || b.ColdAt == nil {
		t.Fatalf("archived box records its cold snapshot: %q %d %v", b.ColdURI, b.ColdBytes, b.ColdAt)
	}
	if !strings.HasPrefix(b.StatusReason, "archived: unused for") {
		t.Fatalf("status reason: %q", b.StatusReason)
	}
	if st := reviewStatus(t, h, "rv-"+b.ID); st != ReviewWaiting {
		t.Fatalf("archiving keeps the waiting review: %s", st)
	}
	waiting, err := h.svc.WaitingForPerson(ctx, b.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	if len(waiting.Items) != 1 || waiting.Items[0].BoxID != b.ID || waiting.Items[0].Waiting != WaitingReview || waiting.Items[0].BoxStatus != StatusArchived {
		t.Fatalf("the archived box stays waiting for the person: %+v", waiting.Items)
	}
	view := h.svc.Status(ctx, b)
	until := ColdUntil(b)
	if view.Status != StatusArchived || view.Archived == nil || view.RestorableUntil != until.UTC().Format(time.RFC3339) || view.StopsAt != "" {
		t.Fatalf("status of an archived box: %+v archived=%+v", view.Status, view.Archived)
	}
	if d := time.Until(until); d < 6*24*time.Hour || d > 7*24*time.Hour {
		t.Fatalf("kept 7 days after its last use: %v", d)
	}
	list, err := h.svc.ListBoxes(ctx, tenant.TenantID, false)
	if err != nil || len(list.Boxes) != 1 || list.Boxes[0].Status != StatusArchived || list.Boxes[0].RestorableUntil == "" {
		t.Fatalf("sandbox_list shows the archived box without all: %+v %v", list, err)
	}

	// A dev server running at freeze: after the cold launch boxd reads back the record, ended with "the box restarted" (end time is this boot)
	h.boxd.mu.Lock()
	now := time.Now().UTC()
	h.boxd.procs["bg-dev"] = ProcStatus{BgID: "bg-dev", Note: "dev server", Cmd: "npm run dev", Cwd: "/work/app", ReadyWhen: "port 5173", EndReason: rebootEnded, FinishedAt: now.Format(time.RFC3339)}
	h.boxd.procs["bg-build"] = ProcStatus{BgID: "bg-build", Cmd: "make", FinishedAt: now.Format(time.RFC3339)}
	h.boxd.procs["bg-older"] = ProcStatus{BgID: "bg-older", Cmd: "old server", EndReason: rebootEnded, FinishedAt: now.Add(-48 * time.Hour).Format(time.RFC3339)}
	h.boxd.mu.Unlock()

	res, err := h.svc.Exec(WithToolCall(ctx), b, ExecRequest{Cmd: "echo back"})
	if err != nil || res.Stdout != "ran: echo back" {
		t.Fatalf("a tool call on an archived box restores it and runs: %+v %v", res, err)
	}
	restored, _ := h.store.Get(ctx, b.ID)
	if restored.Status != StatusReady || restored.ID != b.ID || restored.SceneKey != b.SceneKey || restored.ColdURI != "" || restored.ColdRestoreAt != nil ||
		restored.TerminatedAt != nil || !strings.HasPrefix(restored.PlacementRef, "h1/") {
		t.Fatalf("restored box: %+v", restored)
	}
	if f.called("h1 POST /v1/boxes") != 2 {
		t.Fatalf("cold boot through POST /v1/boxes with cold: %v", f.calls)
	}
	var reran []ExecRequest
	h.boxd.mu.Lock()
	for _, e := range h.boxd.execs {
		if e.Background {
			reran = append(reran, e)
		}
	}
	h.boxd.mu.Unlock()
	if len(reran) != 1 || reran[0].Cmd != "npm run dev" || reran[0].Cwd != "/work/app" || reran[0].ReadyPort != 5173 || reran[0].Note != "dev server" {
		t.Fatalf("only the background command running at freeze time is restarted: %+v", reran)
	}
	if got := fe.deletedPrefixes(); len(got) != 1 || !strings.HasPrefix(got[0], "cold/"+b.ID+"/") {
		t.Fatalf("the cold snapshot is deleted once the box runs again: %v", got)
	}
	if st := reviewStatus(t, h, "rv-"+b.ID); st != ReviewWaiting {
		t.Fatalf("the review survives the restore: %s", st)
	}
}

// An archived box's handoff stays waiting for review (sandbox_waiting); the listed link is a sign-in-free review
// page like a fresh handoff, and it opens.
func TestArchivedBoxWaitingReviewHasShareLinkAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-cold-waiting-link", PlanPro, 3303)
	bindMember(t, h, tenant.TenantID)
	b := archiveBox(t, h, f, tenant, "archived with a review")
	list, err := h.svc.WaitingForPerson(ctx, tenant.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].BoxID != b.ID || list.Items[0].BoxStatus != StatusArchived {
		t.Fatalf("the archived box's review stays waiting: %+v", list.Items)
	}
	link := shortTarget(t, list.Items[0].URL)
	if !strings.Contains(link, "/review/"+b.ID+"/rv-"+b.ID+"#") {
		t.Fatalf("the archived box's waiting review has no share link: %q", link)
	}
	token := link[strings.Index(link, "#")+1:]
	if _, rev, err := h.svc.AuthorizeReviewAccessToken(ctx, b.ID, token); err != nil || rev.ID != "rv-"+b.ID {
		t.Fatalf("the listed link of an archived box does not open: %v", err)
	}
}

// Opening from the App or a handoff link (WakeForPerson) and sandbox_start {restore} take the same path; several
// simultaneous opens restore it once.
func TestArchivedBoxRestoresForPersonAndRestoreAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-cold-person", PlanPro, 3302)
	b := archiveBox(t, h, f, tenant, "open me")
	access := h.svc.signer.MintReviewAccessToken(b.ID, "rv-"+b.ID, time.Now().Add(time.Hour))
	if _, _, err := h.svc.AuthorizeReviewAccessToken(ctx, b.ID, access); err != nil {
		t.Fatalf("a review link of an archived box still opens: %v", err)
	}
	done := make(chan error, 3)
	for range 3 {
		go func() {
			_, err := h.svc.WakeForPerson(ctx, b, true)
			done <- err
		}()
	}
	for range 3 {
		if err := <-done; err != nil {
			t.Fatalf("opening an archived box: %v", err)
		}
	}
	if n := f.called("h1 POST /v1/boxes"); n != 2 {
		t.Fatalf("three people opening it at once restore it once: %d (%v)", n, f.calls)
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusReady {
		t.Fatalf("after opening: %s", cur.Status)
	}

	// Archive again, this time restored with sandbox_start {restore}
	b2 := archiveBox(t, h, f, tenant, "restore me")
	restored, err := h.svc.Restore(ctx, tenant, b2.ID)
	if err != nil || restored.Status != StatusReady || restored.ID != b2.ID {
		t.Fatalf("sandbox_start restore of an archived box: %+v %v", restored, err)
	}
}

// What a box's URL shows while it is archived and brought back: archived from the moment it is being archived (its snapshot is
// saved, so it isn't gone), claimed while it is restored. A box stopped without a snapshot is stopping, then terminated.
func TestEdgeSeesABoxBeingArchivedAsArchivedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-cold-edge", PlanPro, 3309)
	b := archiveBox(t, h, f, tenant, "seen from its URL")
	for _, c := range []struct{ status, coldURI, want string }{
		{StatusStopping, b.ColdURI, StatusArchived},
		{StatusTerminated, b.ColdURI, StatusArchived},
		{StatusClaimed, b.ColdURI, StatusClaimed},
		{StatusStopping, "", StatusStopping},
		{StatusTerminated, "", StatusTerminated},
	} {
		h.sql(`UPDATE boxes SET status = $2, cold_uri = $3 WHERE id = $1`, b.ID, c.status, c.coldURI)
		if got, err := h.store.EdgeTarget(ctx, b.ID); err != nil || got.Status != c.want {
			t.Fatalf("%s, snapshot %q: edge sees %s (%v), want %s", c.status, c.coldURI, got.Status, err, c.want)
		}
	}
}

// An archived box with no room (a person waits in the App, which calls every 15 seconds, and PersonWaker calls
// too): each try falls back to archived and the activity log records no start; one is recorded only on an
// actual restore.
func TestArchivedBoxRecordsStartOnlyWhenRestoredAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-cold-noroom", PlanPro, 3307)
	b := archiveBox(t, h, f, tenant, "wait for room")
	starts := func() []BoxEvent {
		t.Helper()
		events, err := h.store.ListBoxEvents(ctx, b.ID, 100)
		if err != nil {
			t.Fatal(err)
		}
		var out []BoxEvent
		for _, e := range events {
			if e.Kind == EventStart {
				out = append(out, e)
			}
		}
		return out
	}
	before := len(starts())

	f.mu.Lock()
	f.hosts["h1"].full = true
	f.mu.Unlock()
	boots := f.called("h1 POST /v1/boxes")
	for range 3 {
		cur, _ := h.store.Get(ctx, b.ID)
		var we *ThawWaitError
		if _, err := h.svc.WakeForPerson(ctx, cur, true); !errors.As(err, &we) || we.Status != 503 {
			t.Fatalf("no room to restore: %v", err)
		}
	}
	if n := f.called("h1 POST /v1/boxes") - boots; n != 3 {
		t.Fatalf("each open tries the cold boot again: %d (%v)", n, f.calls)
	}
	if cur, _ := h.store.Get(ctx, b.ID); !cur.Archived() {
		t.Fatalf("no room: back to archived: %s %q", cur.Status, cur.StatusReason)
	}
	if got := starts(); len(got) != before {
		t.Fatalf("tries without room record no start: %+v", got)
	}

	f.mu.Lock()
	f.hosts["h1"].full = false
	f.mu.Unlock()
	cur, _ := h.store.Get(ctx, b.ID)
	if _, err := h.svc.WakeForPerson(ctx, cur, true); err != nil {
		t.Fatalf("room again: %v", err)
	}
	got := starts()
	if len(got) != before+1 || !strings.HasPrefix(got[0].Summary, "restored from its archived copy") {
		t.Fatalf("restored: one start: %+v", got)
	}
}

// A failed restore (the host can't boot it): back to archived, snapshot and handoff kept, a clear error, retried
// next time; only a manual stop deletes the snapshot and cancels the handoff.
func TestFailedRestoreStaysArchivedAndStopDiscardsAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, fe := coldHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-cold-fail", PlanPro, 3303)
	b := archiveBox(t, h, f, tenant, "fragile")
	f.mu.Lock()
	cold := f.s3[b.ColdURI]
	delete(f.s3, b.ColdURI)
	f.mu.Unlock()
	if _, err := h.svc.Exec(WithToolCall(ctx), b, ExecRequest{Cmd: "true"}); err == nil || !strings.Contains(err.Error(), "could not be restored from its archived copy") {
		t.Fatalf("a failed restore: %v", err)
	}
	cur, _ := h.store.Get(ctx, b.ID)
	if !cur.Archived() || cur.ColdURI != b.ColdURI || cur.ColdRestoreAt != nil || cur.PlacementRef != "" {
		t.Fatalf("after a failed restore the box is archived again: %+v", cur)
	}
	if st := reviewStatus(t, h, "rv-"+b.ID); st != ReviewWaiting || len(fe.deletedPrefixes()) != 0 {
		t.Fatalf("a failed restore keeps the review and the copy: %s %v", st, fe.deletedPrefixes())
	}
	f.mu.Lock()
	f.s3[b.ColdURI] = cold
	f.mu.Unlock()

	// sandbox_stop: snapshot deleted, handoff cancelled, the box won't come back
	if err := h.svc.Stop(ctx, cur, "sandbox_stop by test"); err != nil {
		t.Fatal(err)
	}
	stopped, _ := h.store.Get(ctx, b.ID)
	if stopped.Archived() || stopped.ColdURI != "" || len(fe.deletedPrefixes()) != 1 {
		t.Fatalf("a stopped archived box keeps nothing: cold=%q deleted=%v", stopped.ColdURI, fe.deletedPrefixes())
	}
	if st, by := reviewStatus(t, h, "rv-"+b.ID), reviewClosedBy(t, h, "rv-"+b.ID); st != ReviewCancelled || by != ReviewClosedByStop {
		t.Fatalf("stopping an archived box cancels its review as a stop: %s %q", st, by)
	}
	if _, err := h.svc.Exec(WithToolCall(ctx), stopped, ExecRequest{Cmd: "true"}); err == nil || !strings.Contains(err.Error(), "is terminated") {
		t.Fatalf("a stopped box is not restored: %v", err)
	}
}

// Not opened for 7 days after archiving: the reaper deletes the snapshot and cancels the handoff. It counts from
// archiving: even if the last use was over 7 days ago (long idleTimeoutMin), a freshly archived box keeps 7 full days.
func TestExpiredColdSnapshotIsDroppedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, fe := coldHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-cold-expire", PlanPro, 3304)
	b := archiveBox(t, h, f, tenant, "forgotten")
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '8 days' WHERE id = $1`, b.ID)
	h.svc.dropExpiredColds(ctx)
	cur, _ := h.store.Get(ctx, b.ID)
	if !cur.Archived() {
		t.Fatal("dropped right after it was archived")
	}
	if d := time.Until(ColdUntil(cur)); d < 6*24*time.Hour || d > 7*24*time.Hour {
		t.Fatalf("kept 7 days from the archive: %v", d)
	}
	h.sql(`UPDATE boxes SET cold_at = now() - interval '8 days' WHERE id = $1`, b.ID)
	h.svc.dropExpiredColds(ctx)
	cur, _ = h.store.Get(ctx, b.ID)
	if cur.Archived() || cur.ColdURI != "" || len(fe.deletedPrefixes()) != 1 {
		t.Fatalf("expired: cold=%q deleted=%v", cur.ColdURI, fe.deletedPrefixes())
	}
	if st, by := reviewStatus(t, h, "rv-"+b.ID), reviewClosedBy(t, h, "rv-"+b.ID); st != ReviewCancelled || by != ReviewClosedByPlatform {
		t.Fatalf("an expired copy cancels the review as the platform: %s %q", st, by)
	}
}

// The original host is gone and the box is exported to S3: a capable host snapshots from the export; if the
// original host runs an old hostd, it exports first and a newer host takes over.
func TestColdSnapshotFromExportOnAnotherHostAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "old", "new")
	f.mu.Lock()
	f.features["new"] = append(f.features["new"], HostFeatureColdSnapshot)
	f.hosts["new"].full = true // new host is full: the box starts on the old host (old hostd)
	f.mu.Unlock()
	f.heartbeat(t, "new", 0, 0, nil)
	fe := &frozenExports{fakeArtifacts: &fakeArtifacts{}, hostd: f}
	h.svc.artifacts = fe
	tenant, _ := seedTenant(t, h.pool, "tenant-cold-export", PlanPro, 3305)
	b, err := h.svc.Start(ctx, tenant, StartRequest{IdleTimeoutMin: 30})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(b.PlacementRef, "old/") {
		t.Fatalf("placed on %s", b.PlacementRef)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '40 minutes' WHERE id = $1`, b.ID)
	r := NewReaper(h.svc)
	for i := 0; i < 5; i++ {
		r.Once(ctx)
	}
	cur, _ := h.store.Get(ctx, b.ID)
	if !cur.Archived() {
		t.Fatalf("archived through the new host: %s %q (calls %v)", cur.Status, cur.StatusReason, f.calls)
	}
	if f.called("old POST /v1/boxes/"+b.ID+"/export") < 2 || f.called("new POST /v1/boxes/"+b.ID+"/coldsnap") != 2 || f.called("old POST /v1/boxes/"+b.ID+"/coldsnap") != 0 {
		t.Fatalf("the old host exports, the new one takes the cold snapshot from the export: %v", f.calls)
	}
	// once the cold snapshot is taken the export is dropped
	if cur.ParkedURI != "" || len(fe.deletedPrefixes()) != 1 || !strings.HasPrefix(fe.deletedPrefixes()[0], "frozen/"+b.ID+"/") {
		t.Fatalf("the hot export is dropped once archived: parked=%q deleted=%v", cur.ParkedURI, fe.deletedPrefixes())
	}
}

// All hosts run an old hostd (no cold snapshots): reaped the plain way, the hot export kept for restoreWindow
// (retention_test.go covers the full path).
func TestNoColdSnapshotHostFallsBackAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	fe := &frozenExports{fakeArtifacts: &fakeArtifacts{}, hostd: f}
	h.svc.artifacts = fe
	tenant, _ := seedTenant(t, h.pool, "tenant-cold-none", PlanPro, 3306)
	b, err := h.svc.Start(ctx, tenant, StartRequest{IdleTimeoutMin: 30})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '40 minutes' WHERE id = $1`, b.ID)
	r := NewReaper(h.svc)
	r.Once(ctx)
	r.Once(ctx)
	cur, _ := h.store.Get(ctx, b.ID)
	if cur.Status != StatusTerminated || cur.Archived() || cur.ParkedURI == "" {
		t.Fatalf("old hosts: stopped with the hot export kept: %s cold=%q parked=%q", cur.Status, cur.ColdURI, cur.ParkedURI)
	}
}
