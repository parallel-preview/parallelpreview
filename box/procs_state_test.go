package box

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// waitUntil checks cond every 20ms, for at most d.
func waitUntil(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// A foreground command given an id can be looked up by it while running (foreground, running, output tail),
// and afterwards returns its result. This is how a caller whose connection dropped gets the result back.
func TestForegroundExecIsQueryableByID(t *testing.T) {
	pm := newPM(t)
	done := make(chan ExecResult, 1)
	go func() {
		done <- pm.Exec(context.Background(), ExecRequest{ID: "fgabc123", Cmd: "echo first; sleep 1; echo second >&2; exit 3", Note: "測試", Owner: "agent-1"})
	}()
	waitUntil(t, 5*time.Second, "running foreground", func() bool {
		st, ok := pm.Status("fgabc123", 0)
		return ok && st.Running && strings.Contains(st.LogTail, "first")
	})
	st, _ := pm.Status("fgabc123", 0)
	if !st.Foreground || st.Owner != "agent-1" || st.Note != "測試" {
		t.Fatalf("running foreground status: %+v", st)
	}
	if fg := pm.Foreground(); len(fg) != 1 || fg[0].BgID != "fgabc123" || fg[0].Owner != "agent-1" {
		t.Fatalf("Foreground(): %+v", fg)
	}
	res := <-done
	if res.ExecID != "fgabc123" || res.ExitCode != 3 {
		t.Fatalf("result: %+v", res)
	}
	st, ok := pm.Status("fgabc123", 0)
	if !ok || st.Running || st.ExitCode != 3 || st.Result == nil || st.Result.Stdout != "first\n" || st.Result.Stderr != "second\n" {
		t.Fatalf("finished foreground status: ok=%v %+v", ok, st)
	}
	if !strings.Contains(st.LogTail, "first") || !strings.Contains(st.LogTail, "second") {
		t.Errorf("logTail of a finished foreground: %q", st.LogTail)
	}
	if !pm.Known("fgabc123") || pm.Known("zzzzzz99") {
		t.Error("Known")
	}
	// Commands without an id still get an execId; unknown ids and path-like ids are not found.
	if r := pm.Exec(context.Background(), ExecRequest{Cmd: "true"}); r.ExecID == "" {
		t.Error("an exec without id gets an execId")
	}
	if _, ok := pm.Status("../../etc/passwd", 0); ok {
		t.Error("path-like id must not resolve")
	}
	// The background list excludes foreground commands.
	if l := pm.List(-1); len(l) != 0 {
		t.Errorf("List lists background commands only: %+v", l)
	}
}

// sandbox_procs stop also stops foreground commands; the end reason says it was stopped, not out of memory.
func TestKillForegroundByExecID(t *testing.T) {
	pm := newPM(t)
	done := make(chan ExecResult, 1)
	go func() { done <- pm.Exec(context.Background(), ExecRequest{ID: "fgkill01", Cmd: "sleep 30"}) }()
	waitUntil(t, 5*time.Second, "foreground to start", func() bool { st, ok := pm.Status("fgkill01", -1); return ok && st.Running })
	if !pm.Kill("fgkill01") {
		t.Fatal("kill")
	}
	res := <-done
	if res.Signal != "SIGTERM" || res.EndReason != "stopped by sandbox_procs stop" {
		t.Fatalf("killed foreground: %+v", res)
	}
}

// Foreground and background commands get PYTHONUNBUFFERED=1 (so Python doesn't block-buffer output to files
// or pipes) and PSBX_STEPS for psbx-step; a PYTHONUNBUFFERED given by the caller is kept. readOnly omits
// DISPLAY; tailBytes caps each stream's length.
func TestExecEnvironmentAndTail(t *testing.T) {
	pm, err := NewProcManager(t.TempDir(), func() []string { return append(os.Environ(), "DISPLAY=:99") })
	if err != nil {
		t.Fatal(err)
	}
	r := pm.Exec(context.Background(), ExecRequest{ID: "envtest1", Cmd: `echo "$PYTHONUNBUFFERED $PSBX_JOB_ID $PSBX_STEPS $DISPLAY"`})
	want := "1 envtest1 " + filepath.Join(pm.logDir, "envtest1.steps.jsonl") + " :99\n"
	if r.Stdout != want {
		t.Errorf("env: %q want %q", r.Stdout, want)
	}
	if r := pm.Exec(context.Background(), ExecRequest{Cmd: `echo "$PYTHONUNBUFFERED"`, Env: map[string]string{"PYTHONUNBUFFERED": "0"}}); r.Stdout != "0\n" {
		t.Errorf("caller's PYTHONUNBUFFERED wins: %q", r.Stdout)
	}
	if r := pm.Exec(context.Background(), ExecRequest{Cmd: `echo "${DISPLAY:-none}"`, ReadOnly: true}); r.Stdout != "none\n" {
		t.Errorf("readOnly keeps DISPLAY: %q", r.Stdout)
	}
	r = pm.Exec(context.Background(), ExecRequest{Cmd: "seq 1 2000", TailBytes: 100})
	if !r.Truncated || len(r.Stdout) != 100 || !strings.HasSuffix(r.Stdout, "2000\n") || r.OutputPath == "" {
		t.Errorf("tailBytes: truncated=%v len=%d outputPath=%q", r.Truncated, len(r.Stdout), r.OutputPath)
	}
}

// All-NUL output is not returned (only its size; the full copy stays at outputPath); text with scattered NULs has them collapsed into markers.
func TestBinaryOutputIsNotReturnedRaw(t *testing.T) {
	pm := newPM(t)
	r := pm.Exec(context.Background(), ExecRequest{Cmd: "head -c 5000 /dev/zero"})
	if strings.ContainsRune(r.Stdout, 0) || !strings.Contains(r.Stdout, "binary output: 5000 bytes") || r.OutputPath == "" {
		t.Fatalf("binary: %q outputPath=%q", r.Stdout, r.OutputPath)
	}
	if b, err := os.ReadFile(filepath.Join(pm.workDir, r.OutputPath)); err != nil || len(b) != 5000 {
		t.Fatalf("the complete output is kept: %d %v", len(b), err)
	}
	r = pm.Exec(context.Background(), ExecRequest{Cmd: `printf 'a\0b\0\0\0\0\0c\n'`})
	if r.Stdout != "a␀b[5 NUL bytes]c\n" || r.OutputPath != "" {
		t.Errorf("text with NULs: %q", r.Stdout)
	}
	if got, bin := textOf([]byte("plain\n"), 6, ""); got != "plain\n" || bin {
		t.Errorf("plain text: %q %v", got, bin)
	}
	if got, _ := textOf([]byte{'o', 'k', 0xff, '\n'}, 4, ""); got != "ok�\n" {
		t.Errorf("invalid UTF-8: %q", got)
	}
}

// After a boxd restart (new ProcManager, same /work): running background commands are adopted and can be
// looked up and stopped; finished ones are listed as recorded; records from another boot are marked finished
// with an unknown exit code.
func TestBackgroundProcsSurviveABoxdRestart(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /proc")
	}
	work := t.TempDir()
	env := func() []string { return os.Environ() }
	pm1, err := NewProcManager(work, env)
	if err != nil {
		t.Fatal(err)
	}
	live, err := pm1.Start(ExecRequest{Cmd: "echo up; sleep 60", Note: "dev server", Owner: "agent-a", ReadyLog: "^up$"})
	if err != nil {
		t.Fatal(err)
	}
	ended, _ := pm1.Start(ExecRequest{Cmd: "exit 4"})
	waitUntil(t, 5*time.Second, "short job to end", func() bool { st, _ := pm1.Status(ended.BgID, -1); return !st.Running })
	waitUntil(t, 5*time.Second, "ready", func() bool { st, _ := pm1.Status(live.BgID, -1); return st.Ready })
	// A record from another boot that claims to be still running.
	stale := procRecord{ID: "stale00001", Cmd: "sleep 1", LogPath: "/nonexistent", StartedAt: time.Now(), PGID: 1, BootID: "another-boot"}
	raw, _ := json.Marshal(stale)
	if err := os.WriteFile(filepath.Join(work, ".sbx", "procs", "stale00001.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	pm2, err := NewProcManager(work, env)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := pm2.Status(live.BgID, 0)
	if !ok || !st.Running || st.Note != "dev server" || st.Owner != "agent-a" || !strings.Contains(st.LogTail, "up") || !st.Ready {
		t.Fatalf("adopted: ok=%v %+v", ok, st)
	}
	st, ok = pm2.Status(ended.BgID, -1)
	if !ok || st.Running || st.ExitCode != 4 {
		t.Fatalf("finished before the restart: ok=%v %+v", ok, st)
	}
	st, ok = pm2.Status("stale00001", -1)
	if !ok || st.Running || st.ExitCode != -1 || !strings.Contains(st.EndReason, "restarted") {
		t.Fatalf("record from another boot: ok=%v %+v", ok, st)
	}
	if s := pm2.Summary(); s.Running != 1 {
		t.Fatalf("summary after restart: %+v", s)
	}
	if !pm2.Kill(live.BgID) {
		t.Fatal("kill adopted")
	}
	st, _ = pm2.Status(live.BgID, -1)
	if st.Running || st.EndReason != "stopped by sandbox_procs stop" {
		t.Fatalf("adopted after kill: %+v", st)
	}
}

// Readiness is recorded when the port accepts connections or a matching log line appears; the condition can also be given later (at sandbox_procs wait), and the log is searched from the start.
func TestBackgroundReadiness(t *testing.T) {
	pm := newPM(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	byPort, _ := pm.Start(ExecRequest{Cmd: "sleep 30", ReadyPort: port})
	waitUntil(t, 5*time.Second, "port readiness", func() bool { st, _ := pm.Status(byPort.BgID, -1); return st.Ready })
	st, _ := pm.Status(byPort.BgID, -1)
	if st.ReadyAt == "" || !strings.Contains(st.ReadyWhen, "port") {
		t.Errorf("port ready: %+v", st)
	}
	ln.Close()

	late, _ := pm.Start(ExecRequest{Cmd: "echo 'Listening on :3000'; sleep 30"})
	waitUntil(t, 5*time.Second, "log line", func() bool { st, _ := pm.Status(late.BgID, 0); return strings.Contains(st.LogTail, "Listening") })
	if st, _ := pm.Status(late.BgID, -1); st.ReadyWhen != "" || st.Ready {
		t.Fatalf("no condition yet: %+v", st)
	}
	if !pm.SetReady(late.BgID, 0, regexp.MustCompile(`Listening on`)) {
		t.Fatal("SetReady")
	}
	waitUntil(t, 5*time.Second, "log readiness set afterwards", func() bool { st, _ := pm.Status(late.BgID, -1); return st.Ready })

	never, _ := pm.Start(ExecRequest{Cmd: "sleep 30", ReadyLog: "never-printed"})
	time.Sleep(700 * time.Millisecond)
	if st, _ := pm.Status(never.BgID, -1); st.Ready || st.ReadyWhen != "log /never-printed/" {
		t.Errorf("not ready: %+v", st)
	}
	pm.KillAll()
}

// psbx-step start and end records pair into one entry per step; a running step has no exit code. Runs the actual script from the image.
func TestJobStepsFromPsbxStep(t *testing.T) {
	script, err := filepath.Abs("image/files/psbx-step")
	if err != nil {
		t.Fatal(err)
	}
	pm := newPM(t)
	step := "bash " + script
	cmd := step + " build -- true && " + step + " 'test \"unit\"' -- bash -c 'exit 2'; " + step + " never -- true"
	r := pm.Exec(context.Background(), ExecRequest{ID: "steps001", Cmd: cmd})
	if r.ExitCode != 0 || !strings.Contains(r.Stdout, "[psbx-step] build: exit 0") {
		t.Fatalf("run: %+v", r)
	}
	st, ok := pm.StatusWithSteps("steps001", -1)
	if !ok || len(st.Steps) != 3 {
		t.Fatalf("steps: %+v", st.Steps)
	}
	if s := st.Steps[1]; s.Name != `test "unit"` || s.ExitCode == nil || *s.ExitCode != 2 || s.Running {
		t.Errorf("failed step: %+v", s)
	}
	// A step that has started but not ended.
	if err := os.WriteFile(pm.stepsPath("steps002"), []byte(`{"event":"start","name":"deploy","at":"2026-10-06T00:00:00Z"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readSteps(pm.stepsPath("steps002")); len(got) != 1 || !got[0].Running || got[0].ExitCode != nil {
		t.Errorf("running step: %+v", got)
	}
	// It also works outside commands started by boxd, passing the exit code through.
	if err := exec.Command("bash", script, "x", "--", "bash", "-c", "exit 5").Run(); err == nil {
		t.Error("exit code must pass through")
	}
}

// Running entries in the list carry their process group's CPU; finished ones don't.
func TestListCarriesCPU(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs ps with pgid")
	}
	pm := newPM(t)
	busy, _ := pm.Start(ExecRequest{Cmd: "sleep 30"})
	done, _ := pm.Start(ExecRequest{Cmd: "true"})
	waitUntil(t, 5*time.Second, "short job", func() bool { st, _ := pm.Status(done.BgID, -1); return !st.Running })
	list := pm.withCPU(pm.List(-1), groupCPU())
	for _, st := range list {
		if st.BgID == busy.BgID && st.CPU == nil {
			t.Errorf("running job without cpu: %+v", st)
		}
		if st.BgID == done.BgID && st.CPU != nil {
			t.Errorf("finished job with cpu: %+v", st)
		}
	}
	pm.KillAll()
}

func TestColdBootKeepsBackgroundUser(t *testing.T) {
	work := t.TempDir()
	env := func() []string { return os.Environ() }
	first, err := NewProcManager(work, env)
	if err != nil {
		t.Fatal(err)
	}
	// No process is started. Simulate the saved record from the previous kernel.
	first.bootID = "previous-boot"
	first.save(&proc{id: "saved123", user: "tester", cmd: "run-app", cwd: work, owner: "review", startedAt: time.Now(), done: make(chan struct{})})
	second, err := NewProcManager(work, env)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := second.Status("saved123", -1)
	if !ok || st.Running || st.User != "tester" || st.Cwd != work || st.Owner != "review" || !strings.HasPrefix(st.EndReason, "the box restarted") {
		t.Fatalf("after restart: %+v", st)
	}
}
