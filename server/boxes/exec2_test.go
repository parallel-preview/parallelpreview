package boxes

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// exec2_test.go — second feedback round: ids and owners of foreground commands, step results, readOnly, tailBytes, readiness, procs counting as box use,
// REST exec marked as human, short download URLs.

func (h *harness) lastExec() ExecRequest {
	h.boxd.mu.Lock()
	defer h.boxd.mu.Unlock()
	return h.boxd.execs[len(h.boxd.execs)-1]
}

// Newer boxd: every foreground command has an id (the adapter's is used as-is, malformed ones are replaced) and carries the conversation that ran it; older boxd gives no id.
func TestExecCarriesAnIDAndItsOwner(t *testing.T) {
	h := newHarness(t)
	tenant, _ := seedTenant(t, h.pool, "exec2-id", "free", 9101)
	h.spare()
	ctx := WithAgentID(context.Background(), "agent-77")
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	b.BoxdFeatures = []string{FeatureExecID}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "go test ./..."}); err != nil {
		t.Fatal(err)
	}
	got := h.lastExec()
	if !execIDRe.MatchString(got.ID) || got.Owner != "agent-77" {
		t.Fatalf("newer boxd carries an id and owner: %+v", got)
	}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "true", ID: "adapter0001"}); err != nil || h.lastExec().ID != "adapter0001" {
		t.Fatalf("the adapter's id is used as-is: %+v %v", h.lastExec(), err)
	}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "true", ID: "../etc"}); err != nil || h.lastExec().ID == "../etc" {
		t.Fatalf("a malformed id is replaced: %+v", h.lastExec())
	}
	b.BoxdFeatures = nil
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "true", ID: "adapter0002"}); err != nil || h.lastExec().ID != "" {
		t.Fatalf("older boxd gives no id: %+v", h.lastExec())
	}
}

// A step records a foreground command's exit code, signal and timeout; a platform error (someone took over) records a one-line reason, never the output.
func TestExecStepsRecordTheOutcome(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "exec2-steps", "free", 9102)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	h.boxd.execResult = func(req ExecRequest) *ExecResult {
		if req.Cmd == "make" {
			return &ExecResult{Stdout: "secret output", ExitCode: 137, Signal: "SIGKILL", TimedOut: true}
		}
		return nil
	}
	h.boxd.mu.Unlock()
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "make", Note: "build"}); err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	h.boxd.viewers = 1
	h.boxd.mu.Unlock()
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "ls", Note: "look"}); err == nil {
		t.Fatal("blocked during a takeover")
	}
	h.boxd.mu.Lock()
	h.boxd.viewers = 0
	h.boxd.mu.Unlock()
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "npm run dev", Background: true}); err != nil {
		t.Fatal(err)
	}
	steps := h.svc.Steps(ctx, b)
	byCmd := map[string]BoxEvent{}
	for _, e := range steps {
		byCmd[e.Summary] = e
	}
	if e := byCmd["make"]; e.ExitCode == nil || *e.ExitCode != 137 || e.Signal != "SIGKILL" || !e.TimedOut || e.Error != "" {
		t.Fatalf("foreground command result: %+v", e)
	}
	if e := byCmd["ls"]; e.ExitCode != nil || e.Error != "a person had taken the box over" || e.OK {
		t.Fatalf("platform error: %+v", e)
	}
	if e := byCmd["npm run dev"]; e.ExitCode != nil || e.Error != "" {
		t.Fatalf("a background command has no exit code when it starts: %+v", e)
	}
	raw, _ := json.Marshal(byCmd["make"])
	if strings.Contains(string(raw), "secret output") {
		t.Fatalf("steps do not record output: %s", raw)
	}
}

// readOnly: newer boxd takes it directly (no screen recording); for older boxd control removes DISPLAY before the command. Not allowed for background commands.
// The error during a takeover must point to the readOnly path (newer boxd).
func TestExecReadOnly(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "exec2-ro", "free", 9103)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	b.BoxdFeatures = []string{FeatureCapture, FeatureExecReadOnly}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "tail log", ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	if got := h.lastExec(); !got.ReadOnly || got.Capture || got.Cmd != "tail log" {
		t.Fatalf("newer boxd: %+v", got)
	}
	b.BoxdFeatures = []string{FeatureCapture}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "tail log", ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	if got := h.lastExec(); got.Capture || !strings.HasPrefix(got.Cmd, "unset DISPLAY WAYLAND_DISPLAY; ") {
		t.Fatalf("older boxd: %+v", got)
	}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "x", ReadOnly: true, Background: true}); err == nil || !strings.Contains(err.Error(), "foreground") {
		t.Fatalf("background commands cannot be readOnly: %v", err)
	}
	b.BoxdFeatures = []string{FeatureExecReadOnly}
	h.boxd.mu.Lock()
	h.boxd.viewers = 1
	h.boxd.mu.Unlock()
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "ls"}); err == nil || !strings.Contains(err.Error(), "readOnly: true") {
		t.Fatalf("the takeover error points to readOnly: %v", err)
	}
}

// Older images do not know tailBytes: control truncates itself and marks the result truncated.
func TestExecTailBytesOnAnOldImage(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "exec2-tail", "free", 9104)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	b.BoxdFeatures = nil
	res, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "echo " + strings.Repeat("y", 100), TailBytes: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stdout) != 10 || !res.Truncated || h.lastExec().TailBytes != 0 {
		t.Fatalf("control truncates for older images: %q truncated=%v", res.Stdout, res.Truncated)
	}
	b.BoxdFeatures = []string{FeatureExecTail}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "echo", TailBytes: 10}); err != nil || h.lastExec().TailBytes != 10 {
		t.Fatalf("newer boxd takes it directly: %+v", h.lastExec())
	}
}

// Readiness: readyPort/readyLog only with background commands, with a clear message on older images; wait until ready returns once the condition is set and met.
func TestReadinessNeedsBackgroundAndANewImage(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "exec2-ready", "free", 9105)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "npm run dev", ReadyPort: 5173}); err == nil || !strings.Contains(err.Error(), "background") {
		t.Fatalf("foreground commands cannot take readyPort: %v", err)
	}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "npm run dev", Background: true, ReadyLog: "("}); err == nil || !strings.Contains(err.Error(), "regular expression") {
		t.Fatalf("invalid readyLog: %v", err)
	}
	b.BoxdFeatures = nil
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "npm run dev", Background: true, ReadyPort: 5173}); err == nil || !strings.Contains(err.Error(), "older image") {
		t.Fatalf("older image: %v", err)
	}
	if _, err := h.svc.WaitProc(ctx, b, "bg-1", ProcWait{Timeout: time.Second, Until: UntilReady}); err == nil || !strings.Contains(err.Error(), "older image") {
		t.Fatalf("older images cannot wait for readiness: %v", err)
	}
	b.BoxdFeatures = []string{FeatureProcReady}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "npm run dev", Background: true, ReadyPort: 5173, ReadyLog: "ready in"}); err != nil {
		t.Fatal(err)
	}
	if got := h.lastExec(); got.ReadyPort != 5173 || got.ReadyLog != "ready in" {
		t.Fatalf("the readiness condition reaches boxd: %+v", got)
	}
	// bg-1 has no condition: until ready says a condition is required; wait with readyPort sets it and returns when ready (still running).
	if _, err := h.svc.WaitProc(ctx, b, "bg-1", ProcWait{Timeout: time.Second, Until: UntilReady}); err == nil || !strings.Contains(err.Error(), "readyPort or readyLog") {
		t.Fatalf("no condition: %v", err)
	}
	st, err := h.svc.WaitProc(ctx, b, "bg-1", ProcWait{Timeout: 5 * time.Second, ReadyPort: 8080})
	if err != nil || !st.Ready || !st.Running {
		t.Fatalf("with a condition set it waits until ready: %+v %v", st, err)
	}
	if _, err := h.svc.WaitProc(ctx, b, "bg-1", ProcWait{Until: "forever"}); err == nil {
		t.Fatal("until accepts only exit or ready")
	}
}

// Every sandbox_procs action counts as using the box, so an agent that only waits on a long job is not frozen by idle rules. An unknown id gets a clear reason.
func TestProcsCountAsUseAndExplainUnknownIDs(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "exec2-touch", "free", 9106)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	if _, err := h.pool.ExecContext(ctx, `UPDATE boxes SET last_used_at = $2 WHERE id = $1`, b.ID, old); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.ListProcs(ctx, b, ProcListOptions{}); err != nil {
		t.Fatal(err)
	}
	fresh, err := h.store.Get(ctx, b.ID)
	if err != nil || fresh.LastUsedAt == nil || time.Since(*fresh.LastUsedAt) > time.Minute {
		t.Fatalf("list counts as using the box: %+v %v", fresh.LastUsedAt, err)
	}
	b.BoxdFeatures = []string{FeatureExecID}
	if _, err := h.svc.WaitProc(ctx, b, "nope000001", ProcWait{Timeout: time.Second}); err == nil || !strings.Contains(err.Error(), "foreground execId") {
		t.Fatalf("unknown id on newer boxd: %v", err)
	}
	b.BoxdFeatures = nil
	if _, err := h.svc.StopProc(ctx, b, "nope000001", 0); err == nil || !strings.Contains(err.Error(), "older image") {
		t.Fatalf("unknown id on older boxd: %v", err)
	}
}

// A command the app runs through REST answers with actor human (no screen recording, the step is recorded as run by a person).
func TestRESTExecIsMarkedHuman(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "exec2-rest", "free", 9107)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	code, body := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/exec", key, []byte(`{"cmd":"ls"}`), nil)
	if code != http.StatusOK || !strings.Contains(body, `"actor":"human"`) || !strings.Contains(body, `"stdout":"ran: ls"`) {
		t.Fatalf("REST exec: %d %s", code, body)
	}
}

// The download URL is control's own short URL (no temporary S3 credentials); opening it redirects 302 to a presigned URL valid for a few minutes; tampered or expired ones fail.
func TestDownloadsUseShortLinks(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "exec2-link", "free", 9108)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	h.svc.filesBaseURL = "https://api.example.com"
	d, err := h.svc.Get(ctx, b, "out/report.txt")
	if err != nil {
		t.Fatal(err)
	}
	prefix := "https://api.example.com/v1/files/f1."
	if !strings.HasPrefix(d.URL, prefix) || strings.Contains(d.URL, "X-Amz") {
		t.Fatalf("short URL: %s", d.URL)
	}
	path := strings.TrimPrefix(d.URL, "https://api.example.com")
	code, _ := h.call(h.rest, http.MethodGet, path, "", nil, nil)
	if code != http.StatusFound {
		t.Fatalf("opening the short URL redirects 302: %d", code)
	}
	if code, _ := h.call(h.rest, http.MethodGet, path+"x", "", nil, nil); code != http.StatusNotFound {
		t.Fatalf("tampered token: %d", code)
	}
	expired := h.signer.FileToken("transfer/x", time.Now().Add(-time.Minute))
	if code, _ := h.call(h.rest, http.MethodGet, "/v1/files/"+expired, "", nil, nil); code != http.StatusNotFound {
		t.Fatalf("expired token: %d", code)
	}
	key, err := h.signer.VerifyFileToken(strings.TrimPrefix(path, "/v1/files/"), time.Now())
	if err != nil || !strings.HasSuffix(key, "report.txt") {
		t.Fatalf("key carried by the token: %q %v", key, err)
	}
}
