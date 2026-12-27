package boxes

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/placement"
)

// retention_test.go: when idle rules reclaim a box (stopsAt), how it is restored afterwards (restore), what happens when the frozen copy is lost,
// who stopped it, and what is said when there is no room (retention.go).

// frozenExports is fake artifacts that can delete exports: its S3 is the fake host's (parkHostd.s3, where exports and cold snapshots are written), and it records which prefixes were deleted.
type frozenExports struct {
	*fakeArtifacts
	hostd   *parkHostd
	mu      sync.Mutex
	deleted []string
}

func (f *frozenExports) Bucket() string { return "parallelsandbox-artifacts-dev" }

func (f *frozenExports) DeletePrefix(_ context.Context, prefix string) error {
	f.mu.Lock()
	f.deleted = append(f.deleted, prefix)
	f.mu.Unlock()
	if f.hostd != nil {
		f.hostd.mu.Lock()
		for uri := range f.hostd.s3 {
			if strings.HasPrefix(uri, "s3://"+f.Bucket()+"/"+prefix) {
				delete(f.hostd.s3, uri)
			}
		}
		f.hostd.mu.Unlock()
	}
	return nil
}

// ListFolders lists the folders one level under prefix on the fake host's S3.
func (f *frozenExports) ListFolders(_ context.Context, prefix string) ([]string, error) {
	if f.hostd == nil {
		return nil, nil
	}
	f.hostd.mu.Lock()
	defer f.hostd.mu.Unlock()
	seen := map[string]bool{}
	var folders []string
	for uri := range f.hostd.s3 {
		rest, ok := strings.CutPrefix(uri, "s3://"+f.Bucket()+"/"+prefix)
		if !ok {
			continue
		}
		i := strings.Index(rest, "/")
		if i < 0 {
			continue
		}
		if folder := prefix + rest[:i+1]; !seen[folder] {
			seen[folder] = true
			folders = append(folders, folder)
		}
	}
	sort.Strings(folders)
	return folders, nil
}

// LatestUnder: every export on the fake hosts' S3 is complete (it has a meta.json).
func (f *frozenExports) LatestUnder(_ context.Context, prefix string) (ObjectInfo, bool, error) {
	folder, ok := strings.CutSuffix(prefix, "meta.json")
	if !ok || f.hostd == nil {
		return ObjectInfo{}, false, nil
	}
	f.hostd.mu.Lock()
	defer f.hostd.mu.Unlock()
	_, ok = f.hostd.s3["s3://"+f.Bucket()+"/"+folder]
	return ObjectInfo{Key: prefix, Size: 1}, ok, nil
}

func (f *frozenExports) deletedPrefixes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

// Idle rules reclaim a frozen box: first make sure an export exists on S3 (if not, ask the host to export and skip this round), and keep the export when reclaiming;
// boxes awaiting review are reclaimed too. Meanwhile sandbox_start { restore } brings back the same box (same id and URL), imported from S3, and the original host can take it;
// the export is deleted once restored. After restoreWindow the reaper deletes the export, and it can no longer be restored.
func TestIdleReclaimKeepsTheFrozenCopyForRestoreAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	fe := &frozenExports{fakeArtifacts: &fakeArtifacts{}, hostd: f}
	h.svc.artifacts = fe
	tenant, _ := seedTenant(t, h.pool, "tenant-restore", PlanPro, 3201)
	b, err := h.svc.Start(ctx, tenant, StartRequest{IdleTimeoutMin: 30, Name: "restore me"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what) VALUES ('rv-restore', $1, $2, 'waiting', 'try it')`, b.ID, tenant.TenantID)
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '40 minutes' WHERE id = $1`, b.ID)
	frozen, _ := h.store.Get(ctx, b.ID)
	if at := h.svc.StopsAt(frozen); at.IsZero() || at.After(time.Now()) || time.Since(at) > 11*time.Minute {
		t.Fatalf("stopsAt of a frozen box 40 minutes unused with idleTimeoutMin 30: %v", at)
	}

	r := NewReaper(h.svc)
	r.Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("a box that is not exported yet waits for its export: %s", st)
	}
	if n := f.called("h1 POST /v1/boxes/" + b.ID + "/export"); n != 1 {
		t.Fatalf("the reaper asks its host to export it: %d (%v)", n, f.calls)
	}
	r.Once(ctx)
	st, reason := h.boxState(b.ID)
	if st != StatusTerminated || !strings.Contains(reason, "over idleTimeoutMin 30") {
		t.Fatalf("exported and due: reclaimed even with a review waiting: %s %q", st, reason)
	}
	gone, _ := h.store.Get(ctx, b.ID)
	uri := "s3://parallelsandbox-artifacts-dev/frozen/" + b.ID + "/20261002T100000Z/"
	if gone.ParkedURI != uri || len(fe.deletedPrefixes()) != 0 {
		t.Fatalf("an idle reclaim keeps the export: parked=%q deleted=%v", gone.ParkedURI, fe.deletedPrefixes())
	}
	if f.called("h1 DELETE /v1/boxes/"+b.ID) != 1 {
		t.Fatalf("the parked copy on the host is dropped: %v", f.calls)
	}
	view := h.svc.Status(ctx, gone)
	if view.RestorableUntil == "" || view.StopsAt != "" {
		t.Fatalf("status of a reclaimed box: restorableUntil=%q stopsAt=%q", view.RestorableUntil, view.StopsAt)
	}
	list, err := h.svc.ListBoxes(ctx, tenant.TenantID, true)
	if err != nil || len(list.Boxes) != 1 || list.Boxes[0].RestorableUntil != view.RestorableUntil {
		t.Fatalf("sandbox_list all shows restorableUntil: %+v %v", list, err)
	}
	msg := h.svc.operable(gone).Error()
	for _, want := range []string{"is terminated (unused for", `sandbox_start {"restore": "` + b.ID + `"`, "kept until " + view.RestorableUntil, "/work"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("the terminated error says how to restore it (%q): %s", want, msg)
		}
	}

	// Import fails (the copy on S3 is broken): back to terminated with the export kept so it can be retried; the restore deadline restarts from the failure (platform errors do not eat into it) and is never earlier than before.
	f.mu.Lock()
	delete(f.s3, uri)
	f.mu.Unlock()
	_, err = h.svc.Restore(ctx, tenant, b.ID)
	failed, _ := h.store.Get(ctx, b.ID)
	failedUntil := h.svc.Status(ctx, failed).RestorableUntil
	if err == nil || !strings.Contains(err.Error(), "could not be restored") || !strings.Contains(err.Error(), "kept until "+failedUntil) {
		t.Fatalf("a failed import: %v", err)
	}
	if failed.Status != StatusTerminated || failed.ParkedURI != uri || failedUntil < view.RestorableUntil {
		t.Fatalf("after a failed restore: %s parked=%q until=%q (was %q)", failed.Status, failed.ParkedURI, failedUntil, view.RestorableUntil)
	}
	f.mu.Lock()
	f.s3[uri] = b.ID
	f.mu.Unlock()

	restored, err := h.svc.Restore(ctx, tenant, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if restored.ID != b.ID || restored.Status != StatusReady || restored.SceneKey != b.SceneKey || restored.ParkedURI != "" ||
		!strings.HasPrefix(restored.PlacementRef, "h1/") || restored.TerminatedAt != nil {
		t.Fatalf("restored box: %+v", restored)
	}
	if got := fe.deletedPrefixes(); len(got) != 1 || got[0] != "frozen/"+b.ID+"/20261002T100000Z/" {
		t.Fatalf("the export is deleted once the box runs again: %v", got)
	}
	if _, err := h.svc.Restore(ctx, tenant, b.ID); err == nil || !strings.Contains(err.Error(), "not stopped") {
		t.Fatalf("restoring a live box: %v", err)
	}

	// Reclaim again, this time past restoreWindow: the reaper deletes the export and it cannot be restored.
	if err := h.svc.Freeze(ctx, restored); err != nil {
		t.Fatal(err)
	}
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '40 minutes' WHERE id = $1`, b.ID)
	r.Once(ctx)
	r.Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusTerminated {
		t.Fatalf("reclaimed again: %s", st)
	}
	h.sql(`UPDATE boxes SET terminated_at = now() - interval '25 hours' WHERE id = $1`, b.ID)
	h.svc.dropExpiredRestores(ctx)
	if cur, _ := h.store.Get(ctx, b.ID); cur.ParkedURI != "" || len(fe.deletedPrefixes()) != 2 {
		t.Fatalf("an expired export is deleted: parked=%q deleted=%v", cur.ParkedURI, fe.deletedPrefixes())
	}
	if _, err := h.svc.Restore(ctx, tenant, b.ID); err == nil || !strings.Contains(err.Error(), "cannot be restored") || !strings.Contains(err.Error(), "restore me") {
		t.Fatalf("past the window: %v", err)
	}
}

// sandbox_stop (and other stops that are not idle rules) still deletes the export and clears it from the table, so it is not treated as restorable.
func TestStopDropsTheFrozenExportAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	fe := &frozenExports{fakeArtifacts: &fakeArtifacts{}, hostd: f}
	h.svc.artifacts = fe
	tenant, _ := seedTenant(t, h.pool, "tenant-stop-export", PlanPro, 3202)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	frozen, _ := h.store.Get(ctx, b.ID)
	for range 2 {
		if _, err := h.svc.microvm.ExportStep(ctx, frozen); err != nil {
			t.Fatal(err)
		}
	}
	// The caller's box was read before the export: the export must still be deleted.
	if err := h.svc.Stop(ctx, frozen, "sandbox_stop"); err != nil {
		t.Fatal(err)
	}
	stopped, _ := h.store.Get(ctx, b.ID)
	if stopped.ParkedURI != "" || len(fe.deletedPrefixes()) != 1 || !h.svc.restorableUntil(stopped).IsZero() {
		t.Fatalf("after sandbox_stop: parked=%q deleted=%v", stopped.ParkedURI, fe.deletedPrefixes())
	}
	if msg := h.svc.operable(stopped).Error(); strings.Contains(msg, "restore") || !strings.Contains(msg, "/work went with it") {
		t.Fatalf("a stopped box without a copy only says how to start again: %s", msg)
	}
	if _, err := h.svc.Restore(ctx, tenant, b.ID); err == nil || !strings.Contains(err.Error(), "cannot be restored") {
		t.Fatalf("no copy, no restore: %v", err)
	}
}

// A frozen box gone from its host (hostd says box not found) and never exported: marked interrupted, returning InterruptedError with the restart parameters,
// rather than staying frozen and hitting the same hostd error on every call.
func TestFrozenBoxLostOnItsHostIsInterruptedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-lost-copy", PlanPro, 3203)
	b, err := h.svc.Start(ctx, tenant, StartRequest{Name: "lost box", Size: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	delete(f.hosts["h1"].parked, b.ID)
	f.mu.Unlock()
	frozen, _ := h.store.Get(ctx, b.ID)
	err = h.svc.Wake(ctx, frozen)
	var ie *InterruptedError
	if !errors.As(err, &ie) || !strings.Contains(ie.Reason, "frozen copy lost") || !strings.Contains(ie.RestartHint, `"name": "lost box"`) ||
		!strings.Contains(err.Error(), `"size": 2`) {
		t.Fatalf("lost frozen copy: %v", err)
	}
	st, reason := h.boxState(b.ID)
	if st != StatusInterrupted || !strings.Contains(reason, "never exported") {
		t.Fatalf("the box is marked interrupted: %s %q", st, reason)
	}
	cur, _ := h.store.Get(ctx, b.ID)
	if err := h.svc.ready(ctx, cur); !errors.As(err, &ie) || ie.RestartHint == "" {
		t.Fatalf("later calls get the same interrupted error: %v", err)
	}
}

// No host has room: no failed box is left behind (the row is deleted), and the message differs from the one during an image switch.
func TestNoCapacityLeavesNoBoxAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	h.svc.microVMOnly = true
	f.mu.Lock()
	f.hosts["h1"].full = true
	f.mu.Unlock()
	tenant, _ := seedTenant(t, h.pool, "tenant-no-room", PlanPro, 3204)
	_, err := h.svc.Start(ctx, tenant, StartRequest{})
	wantNoCapacity(t, "host full", err)
	if !strings.Contains(err.Error(), "every host is full") || !strings.Contains(err.Error(), "No box was created") {
		t.Fatalf("a full host says so: %v", err)
	}
	var n int
	if err := h.pool.QueryRow(`SELECT count(*) FROM boxes WHERE tenant_id = $1`, tenant.TenantID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a start that found no room must not leave a box row: %d %v", n, err)
	}
	golden := h.svc.noCapacity(ctx, "start:golden", 1, nil, placement.ErrGoldenNotReady).Error()
	if !strings.Contains(golden, "switching to a new box image") || !strings.Contains(golden, "again in about 3 minutes") || strings.Contains(golden, "every host is full") {
		t.Fatalf("a host still building the new image says so: %s", golden)
	}
	var waiting int
	if err := h.pool.QueryRow(`SELECT count(*) FROM capacity_waits WHERE wait_key = 'start:golden'`).Scan(&waiting); err != nil || waiting != 0 {
		t.Fatalf("hosts building the new image have room: no wait for the host pool: %d %v", waiting, err)
	}
}

// Who stopped it is recorded in the reason: which agent, which conversation, which key (or signed-in session).
func TestStopSourceNamesWhoStoppedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, _ := seedTenant(t, h.pool, "tenant-stop-source", PlanPro, 3205)
	h.sql(`INSERT INTO api_keys (id, tenant_id, name, prefix, key_hash) VALUES ('key-laptop', $1, 'laptop', 'psbx_abcd', 'hash-laptop')`, tenant.TenantID)
	ctx := WithAgentID(context.Background(), "a1b2c3d4e5f6a7b8")
	p := tenant
	p.KeyID = "key-laptop"
	if got := h.svc.StopSource(ctx, p, "codex"); got != `by codex in conversation a1b2c3d4 with API key "laptop"` {
		t.Fatalf("API key: %q", got)
	}
	if got := h.svc.StopSource(context.Background(), tenant, ""); !strings.Contains(got, "signed-in account session") || strings.Contains(got, "conversation") {
		t.Fatalf("app session: %q", got)
	}
	p.KeyID = "key-unknown"
	if got := h.svc.StopSource(context.Background(), p, "claude-code"); got != "by claude-code with API key key-unknown" {
		t.Fatalf("unknown key: %q", got)
	}
}

// stopsAt follows the reaper: frozen boxes by idleTimeoutMin or frozenRetention (from last use or freeze, whichever is later); running ones must freeze first;
// EC2 boxes by idleTimeoutMin or dedicatedIdleStop; resident and ended boxes have none.
func TestIdleStopAtFollowsTheReaper(t *testing.T) {
	last := time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC)
	frozenAt := last.Add(3 * time.Hour)
	s := &Service{freezeAfter: 10 * time.Minute, frozenRetention: 24 * time.Hour, dedicatedIdleStop: time.Hour}
	for _, c := range []struct {
		name string
		b    Box
		want time.Time
	}{
		{"frozen with idleTimeoutMin", Box{Status: StatusFrozen, PlacementKind: PlacementMicroVM, IdleTimeoutMin: 240, LastUsedAt: &last}, last.Add(4 * time.Hour)},
		{"frozen, retention from the later freeze", Box{Status: StatusFrozen, PlacementKind: PlacementMicroVM, LastUsedAt: &last, FrozenAt: &frozenAt}, frozenAt.Add(24 * time.Hour)},
		{"running, short limit waits for the freeze", Box{Status: StatusReady, PlacementKind: PlacementMicroVM, IdleTimeoutMin: 5, LastUsedAt: &last}, last.Add(10 * time.Minute)},
		{"running, default retention", Box{Status: StatusReady, PlacementKind: PlacementMicroVM, LastUsedAt: &last}, last.Add(10*time.Minute + 24*time.Hour)},
		{"dedicated", Box{Status: StatusReady, PlacementKind: PlacementEC2, TenantID: "t", LastUsedAt: &last}, last.Add(time.Hour)},
		{"dedicated with idleTimeoutMin", Box{Status: StatusReady, PlacementKind: PlacementEC2, TenantID: "t", IdleTimeoutMin: 90, LastUsedAt: &last}, last.Add(90 * time.Minute)},
		{"resident, frozen", Box{Status: StatusFrozen, PlacementKind: PlacementMicroVM, LastUsedAt: &last, Resident: true}, time.Time{}},
		{"resident, running", Box{Status: StatusReady, PlacementKind: PlacementMicroVM, LastUsedAt: &last, Resident: true}, time.Time{}},
		{"resident, dedicated", Box{Status: StatusReady, PlacementKind: PlacementEC2, TenantID: "t", LastUsedAt: &last, Resident: true}, time.Time{}},
		{"terminated", Box{Status: StatusTerminated, PlacementKind: PlacementMicroVM, LastUsedAt: &last}, time.Time{}},
		{"starting", Box{Status: StatusClaimed, PlacementKind: PlacementMicroVM}, time.Time{}},
	} {
		if got := s.StopsAt(&c.b); !got.Equal(c.want) {
			t.Errorf("%s: stopsAt %v, want %v", c.name, got, c.want)
		}
	}
	off := &Service{freezeAfter: 10 * time.Minute}
	if got := off.StopsAt(&Box{Status: StatusFrozen, PlacementKind: PlacementMicroVM, LastUsedAt: &last}); !got.IsZero() {
		t.Errorf("retention off keeps frozen boxes: %v", got)
	}
}

// An interrupted box gets restart parameters just like a stopped one (/work is gone too).
func TestInterruptedBoxSaysHowToStartItAgain(t *testing.T) {
	b := &Box{ID: "bx2", Status: StatusInterrupted, StatusReason: "spot interruption", Name: "ana: refund flow", Size: 4, Toolchains: []string{"android"}}
	err := (&Service{}).operable(b)
	var ie *InterruptedError
	if !errors.As(err, &ie) {
		t.Fatalf("interrupted: %v", err)
	}
	for _, want := range []string{"is interrupted (spot interruption)", "sandbox_start", "ana: refund flow", `"size": 4`, "android", "/work went with it"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error must include %q, got: %s", want, err)
		}
	}
}
