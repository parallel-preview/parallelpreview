package boxes

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stop_test.go: a box someone stops (stop.go) is archived the same way idle rules reclaim one: /work checked before stopping, frozen, stop_requested_at recorded;
// the reaper's next round takes a cold snapshot and archives it; a waiting review is cancelled at stop whoever stopped it (idle-archived ones keep theirs); any open brings it back; used again means not stopped; stopping an archived box again deletes it; boxes that cannot be archived, or stopped by the cli-worker, are deleted on the spot.
// Tests that need the database use real Postgres (skipped when TEST_POSTGRES_URI is unset).

// unsavedOutput is what the fake boxd returns for the /work check before stopping.
const unsavedOutput = "nogit\t/work/app\t42\nunpushed\t/work/site\t3\t1\nloose\t/work\t2\n"

var unsavedWant = []UnsavedWork{
	{Path: "/work/app", Why: "not a git repository (42 files)"},
	{Path: "/work/site", Why: "3 commits not on any remote, 1 uncommitted change"},
	{Path: "/work", Why: "2 files directly in /work"},
}

func answerUnsavedCheck(h *harness) {
	h.boxd.mu.Lock()
	defer h.boxd.mu.Unlock()
	h.boxd.execResult = func(req ExecRequest) *ExecResult {
		if req.Cmd != unsavedCheckCmd {
			return nil
		}
		return &ExecResult{Stdout: unsavedOutput}
	}
}

// unsavedChecks returns how many /work checks the fake boxd received and whether all were read-only.
func unsavedChecks(h *harness) (n int, readOnly bool) {
	h.boxd.mu.Lock()
	defer h.boxd.mu.Unlock()
	readOnly = true
	for _, e := range h.boxd.execs {
		if e.Cmd == unsavedCheckCmd {
			n++
			readOnly = readOnly && e.ReadOnly
		}
	}
	return n, readOnly
}

// Stopping a running box: check /work, freeze, record the stop, cancel the waiting review; the reaper takes a cold snapshot and archives without waiting for idle rules, kept 7 days from the stop;
// any call brings back the same box and clears the stop mark; stopping again re-archives, and stopping an archived box deletes its cold snapshot.
func TestStopArchivesLikeIdleAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, fe := coldHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-stop-archive", PlanPro, 3311)
	b, err := h.svc.Start(ctx, tenant, StartRequest{Name: "stop me"})
	if err != nil {
		t.Fatal(err)
	}
	h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what) VALUES ($1, $2, $3, 'waiting', 'try it')`, "rv-"+b.ID, b.ID, tenant.TenantID)
	answerUnsavedCheck(h)

	out, err := h.svc.StopAndArchive(ctx, b, "sandbox_stop by test", "claude-code")
	if err != nil {
		t.Fatal(err)
	}
	if !out.Archived || out.Discarded || out.CheckNote != "" || len(out.Unsaved) != len(unsavedWant) {
		t.Fatalf("stop outcome: %+v", out)
	}
	if st := reviewStatus(t, h, "rv-"+b.ID); st != ReviewCancelled {
		t.Fatalf("stopping a box cancels its waiting review: %s", st)
	}
	for i, w := range unsavedWant {
		if out.Unsaved[i] != w {
			t.Fatalf("unsaved[%d] = %+v, want %+v", i, out.Unsaved[i], w)
		}
	}
	if d := time.Until(out.KeptUntil); d < 6*24*time.Hour || d > 7*24*time.Hour {
		t.Fatalf("kept 7 days from the stop: %v", d)
	}
	if n, ro := unsavedChecks(h); n != 1 || !ro {
		t.Fatalf("/work is checked once, read-only, before stopping: %d %v", n, ro)
	}
	note := out.Note(b.ID)
	for _, s := range []string{"kept until " + out.KeptUntil.UTC().Format(time.RFC3339), `"restore": "` + b.ID + `"`, "deletes it for good", "unsavedWork is not pushed"} {
		if !strings.Contains(note, s) {
			t.Fatalf("note lacks %q: %s", s, note)
		}
	}
	cur, _ := h.store.Get(ctx, b.ID)
	if cur.Status != StatusFrozen || cur.StopRequestedAt == nil || cur.StatusReason != "sandbox_stop by test" || PublicStatus(cur) != StatusStopping {
		t.Fatalf("a stopped box waits frozen for the reaper: %s %q %v %s", cur.Status, cur.StatusReason, cur.StopRequestedAt, PublicStatus(cur))
	}
	if at := h.svc.StopsAt(cur); at.IsZero() || time.Since(at) > time.Minute {
		t.Fatalf("stopsAt of a stopped box is the stop: %v", at)
	}
	if exp, err := h.svc.ExpiringSoon(ctx, tenant.TenantID, "", b.ID, time.Hour); err != nil || len(exp) != 0 {
		t.Fatalf("no expiry warning for a box that was stopped on purpose: %+v %v", exp, err)
	}

	r := NewReaper(h.svc)
	r.Once(ctx)
	r.Once(ctx)
	cur, _ = h.store.Get(ctx, b.ID)
	if !cur.Archived() || cur.StatusReason != "archived: sandbox_stop by test" {
		t.Fatalf("the reaper archives a stopped box without waiting for the idle rules: %s %q cold=%q (calls %v)", cur.Status, cur.StatusReason, cur.ColdURI, f.calls)
	}
	if d := time.Until(ColdUntil(cur)); d < 6*24*time.Hour {
		t.Fatalf("an archived stopped box is kept 7 days: %v", d)
	}

	if res, err := h.svc.Exec(WithToolCall(ctx), cur, ExecRequest{Cmd: "echo back"}); err != nil || res.Stdout != "ran: echo back" {
		t.Fatalf("a call on a stopped box brings it back: %+v %v", res, err)
	}
	cur, _ = h.store.Get(ctx, b.ID)
	if cur.Status != StatusReady || cur.StopRequestedAt != nil {
		t.Fatalf("restored box: %s stop requested %v", cur.Status, cur.StopRequestedAt)
	}

	if out, err := h.svc.StopAndArchive(ctx, cur, "sandbox_stop by test again", "claude-code"); err != nil || !out.Archived {
		t.Fatalf("stopping it again archives it again: %+v %v", out, err)
	}
	r.Once(ctx)
	r.Once(ctx)
	cur, _ = h.store.Get(ctx, b.ID)
	if !cur.Archived() {
		t.Fatalf("archived again: %s %q", cur.Status, cur.StatusReason)
	}
	out, err = h.svc.StopAndArchive(ctx, cur, "sandbox_stop by test, archived", "claude-code")
	if err != nil || !out.Discarded || out.Archived {
		t.Fatalf("stopping an archived box deletes it: %+v %v", out, err)
	}
	if !strings.Contains(out.Note(b.ID), "deleted for good") {
		t.Fatalf("note: %s", out.Note(b.ID))
	}
	cur, _ = h.store.Get(ctx, b.ID)
	if cur.Archived() || cur.ColdURI != "" || len(fe.deletedPrefixes()) != 2 {
		t.Fatalf("nothing is kept: cold=%q deleted=%v", cur.ColdURI, fe.deletedPrefixes())
	}
}

// Stopping from the app and the API (DELETE /v1/boxes/:id) takes the same path: returns stopping, how long it is kept, what was not saved outside and a note; the reason records an API stop.
func TestRESTStopArchivesAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	coldHosts(t, h, "h1")
	tenant, key := seedTenant(t, h.pool, "tenant-stop-rest", PlanPro, 3315)
	b, err := h.svc.Start(ctx, tenant, StartRequest{Name: "app stop"})
	if err != nil {
		t.Fatal(err)
	}
	answerUnsavedCheck(h)
	code, body := h.call(h.rest, http.MethodDelete, "/v1/boxes/"+b.ID, key, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("DELETE: %d %s", code, body)
	}
	got := decode[struct {
		Status      string        `json:"status"`
		KeptUntil   string        `json:"keptUntil"`
		UnsavedWork []UnsavedWork `json:"unsavedWork"`
		Note        string        `json:"note"`
	}](t, body)
	if got.Status != StatusStopping || got.KeptUntil == "" || len(got.UnsavedWork) != len(unsavedWant) || !strings.Contains(got.Note, "archived") {
		t.Fatalf("DELETE response: %s", body)
	}
	cur, _ := h.store.Get(ctx, b.ID)
	if !stopRequested(cur) || !strings.HasPrefix(cur.StatusReason, "stopped via API") {
		t.Fatalf("stopped through the API: %s %q", cur.Status, cur.StatusReason)
	}
}

// Closing from the app (stopped by the signed-in account) and stopping with an API key both cancel the waiting review: the archived box shows no review on the list and is not awaiting review.
func TestRESTStopCancelsReviewAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	coldHosts(t, h, "h1")
	tenant, key := seedTenant(t, h.pool, "tenant-stop-person", PlanPro, 3317)
	session := "app-session-" + NewID()
	testKeys[session] = Principal{TenantID: tenant.TenantID, Plan: tenant.Plan}
	byPerson, err := h.svc.Start(ctx, tenant, StartRequest{Name: "closed in the app"})
	if err != nil {
		t.Fatal(err)
	}
	byKey, err := h.svc.Start(ctx, tenant, StartRequest{Name: "stopped with a key"})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []*Box{byPerson, byKey} {
		h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what) VALUES ($1, $2, $3, 'waiting', 'try it')`, "rv-"+b.ID, b.ID, tenant.TenantID)
	}
	answerUnsavedCheck(h)
	for _, stop := range []struct {
		box   *Box
		token string
	}{{byPerson, session}, {byKey, key}} {
		if code, body := h.call(h.rest, http.MethodDelete, "/v1/boxes/"+stop.box.ID, stop.token, nil, nil); code != http.StatusOK {
			t.Fatalf("DELETE %s: %d %s", stop.box.Name, code, body)
		}
		if st := reviewStatus(t, h, "rv-"+stop.box.ID); st != ReviewCancelled {
			t.Fatalf("stopping %q cancels its review: %s", stop.box.Name, st)
		}
	}

	r := NewReaper(h.svc)
	r.Once(ctx)
	r.Once(ctx)
	code, body := h.call(h.rest, http.MethodGet, "/v1/boxes?archived=1", session, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list: %d %s", code, body)
	}
	got := decode[struct {
		Boxes []struct {
			ID     string      `json:"id"`
			Status string      `json:"status"`
			Review *reviewView `json:"review"`
		} `json:"boxes"`
	}](t, body)
	if len(got.Boxes) != 2 {
		t.Fatalf("both stopped boxes are listed: %s", body)
	}
	for _, b := range got.Boxes {
		if b.Status != StatusArchived || b.Review != nil {
			t.Fatalf("%s is listed archived without a review: %s %+v", b.ID, b.Status, b.Review)
		}
	}
}

// Used again after stopping but before the reaper archives it: thawed, stop mark cleared, the box runs as usual and the reaper leaves it.
func TestStoppedBoxUsedAgainKeepsRunningAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	coldHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-stop-used", PlanPro, 3312)
	b, err := h.svc.Start(ctx, tenant, StartRequest{Name: "changed my mind"})
	if err != nil {
		t.Fatal(err)
	}
	answerUnsavedCheck(h)
	if _, err := h.svc.StopAndArchive(ctx, b, "sandbox_stop by test", "claude-code"); err != nil {
		t.Fatal(err)
	}
	cur, _ := h.store.Get(ctx, b.ID)
	if _, err := h.svc.Exec(WithToolCall(ctx), cur, ExecRequest{Cmd: "true"}); err != nil {
		t.Fatal(err)
	}
	r := NewReaper(h.svc)
	r.Once(ctx)
	r.Once(ctx)
	cur, _ = h.store.Get(ctx, b.ID)
	if cur.Status != StatusReady || cur.StopRequestedAt != nil || PublicStatus(cur) != StatusReady {
		t.Fatalf("a box used again after its stop keeps running: %s %v", cur.Status, cur.StopRequestedAt)
	}
}

// Stopping a frozen box: it is not woken to check /work, the stop is just recorded and the reaper archives it. A frozen resident box cannot be stopped and
// stays frozen for the next person; once resident is off it stops.
func TestStopFrozenBoxAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-stop-frozen", PlanPro, 3313)
	b, err := h.svc.Start(ctx, tenant, StartRequest{Name: "frozen one"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	answerUnsavedCheck(h)
	r := NewReaper(h.svc)
	stop := func(resident bool) StopOutcome {
		t.Helper()
		h.sql(`UPDATE boxes SET resident = $2 WHERE id = $1`, b.ID, resident)
		cur, _ := h.store.Get(ctx, b.ID)
		out, err := h.svc.StopAndArchive(ctx, cur, "stopped via API by test", "claude-code")
		if err != nil {
			t.Fatal(err)
		}
		r.Once(ctx)
		r.Once(ctx)
		return out
	}

	out := stop(true)
	cur, _ := h.store.Get(ctx, b.ID)
	if !out.Resident || out.Archived || cur.Status != StatusFrozen || cur.StopRequestedAt != nil {
		t.Fatalf("a frozen resident box stays as it is: %+v %s %v", out, cur.Status, cur.StopRequestedAt)
	}

	out = stop(false)
	if !out.Archived || len(out.Unsaved) != 0 || !strings.Contains(out.CheckNote, "frozen") {
		t.Fatalf("stopping a frozen box: %+v", out)
	}
	if n, _ := unsavedChecks(h); n != 0 {
		t.Fatalf("a frozen box is not woken to check /work: %d", n)
	}
	cur, _ = h.store.Get(ctx, b.ID)
	if !cur.Archived() {
		t.Fatalf("a stopped frozen box is archived, not woken: %s %q (calls %v)", cur.Status, cur.StatusReason, f.calls)
	}
}

// No host can take a cold snapshot: it cannot be archived, so it is reclaimed on the spot and the reply says clearly what was deleted.
func TestStopWithoutColdSnapshotHostDeletesAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	h.svc.artifacts = &frozenExports{fakeArtifacts: &fakeArtifacts{}, hostd: f}
	tenant, _ := seedTenant(t, h.pool, "tenant-stop-nocold", PlanPro, 3314)
	b, err := h.svc.Start(ctx, tenant, StartRequest{Name: "old hosts"})
	if err != nil {
		t.Fatal(err)
	}
	answerUnsavedCheck(h)
	out, err := h.svc.StopAndArchive(ctx, b, "sandbox_stop by test", "claude-code")
	if err != nil || out.Archived || len(out.Unsaved) != len(unsavedWant) {
		t.Fatalf("stop on old hosts: %+v %v", out, err)
	}
	cur, _ := h.store.Get(ctx, b.ID)
	if cur.Status != StatusTerminated || cur.StopRequestedAt != nil {
		t.Fatalf("deleted at once: %s", cur.Status)
	}
	if note := out.Note(b.ID); !strings.Contains(note, "could not be archived") || !strings.Contains(note, "deleted with it") {
		t.Fatalf("note: %s", note)
	}
}

// Boxes the cli-worker stops are disposable: /work not checked, not archived, everything deleted on the spot and the review cancelled, and the reaper takes no cold snapshot; same for MCP and DELETE.
func TestCLIWorkerStopDeletesAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := coldHosts(t, h, "h1")
	tenant, key := seedTenant(t, h.pool, "tenant-stop-cliworker", PlanPro, 3316)
	b, err := h.svc.Start(ctx, tenant, StartRequest{Name: "browser lease"})
	if err != nil {
		t.Fatal(err)
	}
	h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what) VALUES ($1, $2, $3, 'waiting', 'try it')`, "rv-"+b.ID, b.ID, tenant.TenantID)
	answerUnsavedCheck(h)

	out, err := h.svc.StopAndArchive(ctx, b, "sandbox_stop by cubelv-cli-worker", CLIWorkerClient)
	if err != nil || out.Archived || !out.Disposable || len(out.Unsaved) != 0 {
		t.Fatalf("cli-worker stop: %+v %v", out, err)
	}
	if n, _ := unsavedChecks(h); n != 0 {
		t.Fatalf("/work is not checked for a box cli-worker stops: %d", n)
	}
	if note := out.Note(b.ID); !strings.Contains(note, "cli-worker stops are not archived") {
		t.Fatalf("note: %s", note)
	}
	cur, _ := h.store.Get(ctx, b.ID)
	if cur.Status != StatusTerminated || cur.StopRequestedAt != nil {
		t.Fatalf("deleted at once: %s %v", cur.Status, cur.StopRequestedAt)
	}
	if st := reviewStatus(t, h, "rv-"+b.ID); st == "waiting" {
		t.Fatalf("its review is cancelled: %s", st)
	}
	r := NewReaper(h.svc)
	r.Once(ctx)
	r.Once(ctx)
	cur, _ = h.store.Get(ctx, b.ID)
	if cur.Archived() || cur.ColdURI != "" {
		t.Fatalf("no cold snapshot: %s %q (calls %v)", cur.Status, cur.ColdURI, f.calls)
	}

	b2, err := h.svc.Start(ctx, tenant, StartRequest{Name: "employee box"})
	if err != nil {
		t.Fatal(err)
	}
	code, body := h.call(h.rest, http.MethodDelete, "/v1/boxes/"+b2.ID, key, nil, map[string]string{"X-Psbx-Client": CLIWorkerClient})
	if code != http.StatusOK {
		t.Fatalf("DELETE: %d %s", code, body)
	}
	got := decode[struct {
		Status    string `json:"status"`
		KeptUntil string `json:"keptUntil"`
		Note      string `json:"note"`
	}](t, body)
	if got.Status != StatusTerminated || got.KeptUntil != "" || !strings.Contains(got.Note, "cli-worker") {
		t.Fatalf("DELETE response: %s", body)
	}
	if cur, _ := h.store.Get(ctx, b2.ID); cur.Status != StatusTerminated {
		t.Fatalf("deleted through the API: %s", cur.Status)
	}
}

func TestParseUnsaved(t *testing.T) {
	got := parseUnsaved("nogit\t/work/a\t100001\nnogit\t/work/empty\t0\nnoremote\t/work/b\t1\t2\nunpushed\t/work/c\t0\t0\n" +
		"unpushed\t/work/d\t0\t1\nloose\t/work\t1\ngarbage\nnogit\trelative\t3\n")
	want := []UnsavedWork{
		{Path: "/work/a", Why: "not a git repository (100000+ files)"},
		{Path: "/work/b", Why: "git repository with no remote (1 commit), 2 uncommitted changes"},
		{Path: "/work/d", Why: "1 uncommitted change"},
		{Path: "/work", Why: "1 file directly in /work"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("[%d] got %+v, want %+v", i, got[i], want[i])
		}
	}
}

// Runs unsavedCheckCmd once against a real directory (/work replaced by a temp dir): projects not in git, repos without a remote, commits not pushed,
// uncommitted changes, repos one level down and loose files are all listed; pushed repos, hidden entries, full output files and empty directories are not.
func TestUnsavedCheckCmdOnRealDirectories(t *testing.T) {
	for _, tool := range []string{"bash", "git", "timeout", "find"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " is not installed")
		}
	}
	root := t.TempDir()
	work := filepath.Join(root, "work")
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	write := func(p, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	initRepo := func(dir string) {
		write(filepath.Join(dir, "README"), "x")
		run(dir, "git", "init", "-q", "-b", "main")
		run(dir, "git", "add", ".")
		run(dir, "git", "commit", "-qm", "first")
	}
	write(filepath.Join(work, "app", "main.go"), "package main")
	write(filepath.Join(work, "app", "src", "a.txt"), "a")
	initRepo(filepath.Join(work, "local"))
	bare := filepath.Join(root, "remote.git")
	run(root, "git", "init", "-q", "--bare", "-b", "main", bare)
	seed := filepath.Join(root, "seed")
	initRepo(seed)
	run(seed, "git", "push", "-q", bare, "HEAD:main")
	run(work, "git", "clone", "-q", bare, "pushed")
	run(work, "git", "clone", "-q", bare, "ahead")
	write(filepath.Join(work, "ahead", "new.txt"), "n")
	run(filepath.Join(work, "ahead"), "git", "add", ".")
	run(filepath.Join(work, "ahead"), "git", "commit", "-qm", "local only")
	run(work, "git", "clone", "-q", bare, "dirty")
	write(filepath.Join(work, "dirty", "README"), "changed")
	if err := os.MkdirAll(filepath.Join(work, "mono"), 0o755); err != nil {
		t.Fatal(err)
	}
	run(filepath.Join(work, "mono"), "git", "clone", "-q", bare, "web")
	initRepo(filepath.Join(work, "mono", "api"))
	write(filepath.Join(work, ".sbx", "procs", "x.json"), "{}")
	write(filepath.Join(work, "0123456789abcdef0123.full.log"), "log")
	if err := os.MkdirAll(filepath.Join(work, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(work, "notes.txt"), "loose")

	out, err := exec.Command("bash", "-c", strings.ReplaceAll(unsavedCheckCmd, "/work", work)).Output()
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	got := map[string]string{}
	for _, u := range parseUnsaved(string(out)) {
		got[u.Path] = u.Why
	}
	want := map[string]string{
		work + "/app":      "not a git repository (2 files)",
		work + "/local":    "git repository with no remote (1 commit)",
		work + "/ahead":    "1 commit not on any remote",
		work + "/dirty":    "1 uncommitted change",
		work + "/mono/api": "git repository with no remote (1 commit)",
		work:               "1 file directly in /work",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v\nraw:\n%s", got, out)
	}
	for p, w := range want {
		if got[p] != w {
			t.Fatalf("%s: got %q, want %q\nraw:\n%s", p, got[p], w, out)
		}
	}
}
