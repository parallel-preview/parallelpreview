package box

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newPM(t *testing.T) *ProcManager {
	pm, err := NewProcManager(t.TempDir(), func() []string { return append(os.Environ(), "BASE_VAR=1") })
	if err != nil {
		t.Fatal(err)
	}
	return pm
}

func TestExecSplitsStdoutStderr(t *testing.T) {
	pm := newPM(t)
	r := pm.Exec(context.Background(), ExecRequest{Cmd: "echo out; echo err >&2; echo $BASE_VAR; exit 7"})
	if r.Stdout != "out\n1\n" || r.Stderr != "err\n" || r.ExitCode != 7 || r.TimedOut || r.Truncated {
		t.Errorf("result: %+v", r)
	}
	r = pm.Exec(context.Background(), ExecRequest{Cmd: "pwd", Cwd: "sub"})
	if r.ExitCode == 0 {
		t.Error("missing cwd should fail")
	}
	if err := os.MkdirAll(pm.workDir+"/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	r = pm.Exec(context.Background(), ExecRequest{Cmd: "pwd"})
	if !strings.HasSuffix(strings.TrimSpace(r.Stdout), strings.TrimPrefix(pm.workDir, "/private")) {
		t.Errorf("default cwd: %q want %q", r.Stdout, pm.workDir)
	}
}

func TestExecTimeout(t *testing.T) {
	pm := newPM(t)
	start := time.Now()
	r := pm.Exec(context.Background(), ExecRequest{Cmd: "sleep 5", TimeoutSec: 1})
	if !r.TimedOut || r.ExitCode == 0 || time.Since(start) > 4*time.Second {
		t.Errorf("timeout result: %+v after %s", r, time.Since(start))
	}
}

func TestExecTruncates(t *testing.T) {
	pm := newPM(t)
	r := pm.Exec(context.Background(), ExecRequest{Cmd: "head -c 400000 /dev/zero | tr '\\0' 'a'"})
	if !r.Truncated || len(r.Stdout) != maxOutputBytes {
		t.Errorf("truncate: truncated=%v len=%d", r.Truncated, len(r.Stdout))
	}
}

func TestBackgroundProc(t *testing.T) {
	pm := newPM(t)
	r, err := pm.Start(ExecRequest{Cmd: "echo started; sleep 20"})
	if err != nil || r.BgID == "" {
		t.Fatalf("start: %v %+v", err, r)
	}
	// Wait until the log really has output: a fixed 150ms sleep reads an empty log on a busy machine and fails wrongly.
	st, ok := pm.Status(r.BgID, 0)
	for deadline := time.Now().Add(10 * time.Second); ok && !strings.Contains(st.LogTail, "started") && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
		st, ok = pm.Status(r.BgID, 0)
	}
	if !ok || !st.Running || !strings.Contains(st.LogTail, "started") {
		t.Errorf("status: %+v", st)
	}
	if s := pm.Summary(); s.Running != 1 || s.Total != 1 {
		t.Errorf("summary %+v", s)
	}
	if !pm.Kill(r.BgID) {
		t.Error("kill returned false")
	}
	st, _ = pm.Status(r.BgID, 0)
	if st.Running {
		t.Error("still running after kill")
	}
	if pm.Kill("nope") {
		t.Error("kill unknown should be false")
	}
	r2, _ := pm.Start(ExecRequest{Cmd: "sleep 20"})
	pm.KillAll()
	if st, _ := pm.Status(r2.BgID, 0); st.Running {
		t.Error("KillAll left a proc running")
	}
}

func TestClampTimeout(t *testing.T) {
	if clampTimeout(0) != defaultExecSec*time.Second || clampTimeout(99999) != maxExecSec*time.Second || clampTimeout(5) != 5*time.Second {
		t.Error("clamp wrong")
	}
}

// Truncation drops the start and keeps the end, and the reason a build failed is usually at the start: the full output must be kept as a file to fetch.
func TestExecKeepsTheWholeOutputWhenTruncated(t *testing.T) {
	work := t.TempDir()
	pm, err := NewProcManager(work, func() []string { return nil })
	if err != nil {
		t.Fatal(err)
	}
	res := pm.Exec(context.Background(), ExecRequest{
		Cmd: "echo FIRSTLINE; head -c 400000 /dev/zero | tr '\\0' 'x'; echo; echo LASTLINE",
	})
	if !res.Truncated {
		t.Fatalf("output this large should be truncated: %d bytes", len(res.Stdout))
	}
	if res.OutputPath == "" {
		t.Fatal("truncation must leave the path of the full output")
	}
	if filepath.IsAbs(res.OutputPath) {
		t.Fatalf("the path must be relative to /work (sandbox_get takes relative paths): %q", res.OutputPath)
	}
	full, err := os.ReadFile(filepath.Join(work, res.OutputPath))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(full), "FIRSTLINE") {
		t.Fatal("the truncated start must be kept in the file")
	}
	if !strings.Contains(string(full), "LASTLINE") {
		t.Fatal("the end must be there too")
	}
	if strings.Contains(res.Stdout, "FIRSTLINE") {
		t.Fatal("this test did not exercise truncation: the start is still in the response")
	}
}

// Without truncation, no leftover file.
func TestExecLeavesNoSpillWhenOutputFits(t *testing.T) {
	work := t.TempDir()
	pm, err := NewProcManager(work, func() []string { return nil })
	if err != nil {
		t.Fatal(err)
	}
	res := pm.Exec(context.Background(), ExecRequest{Cmd: "echo small"})
	if res.Truncated || res.OutputPath != "" {
		t.Fatalf("small output should have no outputPath: %+v", res)
	}
	entries, err := os.ReadDir(filepath.Join(work, ".sbx", "logs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".full.log") {
			t.Fatalf("not truncated but left %s", e.Name())
		}
	}
}

// Idle means nobody is using the box, not that nobody is calling tools: a long-running command makes no calls at all,
// and without this check the box would be released halfway through it.
func TestBusyCountsForegroundAndBackground(t *testing.T) {
	pm := newPM(t)
	if pm.Busy() {
		t.Fatal("must not report busy when nothing runs")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		pm.Exec(context.Background(), ExecRequest{Cmd: "sleep 1"})
	}()
	sawForeground := false
	for i := 0; i < 100; i++ {
		if s := pm.Summary(); s.Foreground > 0 {
			sawForeground = true
			if !pm.Busy() {
				t.Fatal("must count as busy while a foreground command runs")
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !sawForeground {
		t.Fatal("did not see the foreground command (does Summary leave out pm.fg?)")
	}
	<-done
	if pm.Busy() {
		t.Fatal("must not report busy after it finishes")
	}

	res, err := pm.Start(ExecRequest{Cmd: "sleep 1"})
	if err != nil {
		t.Fatal(err)
	}
	if !pm.Busy() {
		t.Fatal("must count as busy while a background command runs too")
	}
	pm.Kill(res.BgID)
}

func TestExecTruncatedOutputFitsInAToolResult(t *testing.T) {
	pm := newPM(t)
	r := pm.Exec(context.Background(), ExecRequest{Cmd: "head -c 400000 /dev/zero | tr '\\0' 'a'; head -c 400000 /dev/zero | tr '\\0' 'b' >&2"})
	if !r.Truncated {
		t.Fatalf("this should be truncated: %+v", r)
	}
	const budget = 64 << 10
	if n := len(r.Stdout) + len(r.Stderr); n > budget {
		t.Errorf("after truncation %d bytes remain, more than %d: the client would reject the whole result and nobody would see outputUrl", n, budget)
	}
}
