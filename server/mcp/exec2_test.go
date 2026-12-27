package mcp

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

func callExec(t *testing.T, args string) string {
	t.Helper()
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	_, out := rpc(t, srv, "psk_good", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sandbox_exec","arguments":`+args+`}}`)
	raw, _ := json.Marshal(out["result"])
	return string(raw)
}

// A bad-argument error must say how to fix it directly: the type, using sandbox_sync instead of a long heredoc,
// and a complete example; command is an alias for cmd.
func TestExecArgumentErrorsSayHowToFixThem(t *testing.T) {
	got := callExec(t, `{"id":"bx","cmd":"ls","note":"n","strict":"true"}`)
	for _, want := range []string{`"isError":true`, "arguments:", "not \\\"true\\\"", "sandbox_sync", "Example:"} {
		if !strings.Contains(got, want) {
			t.Errorf("type error should contain %q: %s", want, got)
		}
	}
	if got := callExec(t, `{"id":"bx","note":"n"}`); !strings.Contains(got, "cmd is required") || !strings.Contains(got, "Example:") {
		t.Errorf("no cmd: %s", got)
	}
	if got := callExec(t, `{"id":"bx","cmd":"ls"}`); !strings.Contains(got, "note is required") || !strings.Contains(got, "Example:") {
		t.Errorf("no note: %s", got)
	}
	// command is taken as cmd: it passes the cmd check and stops at the later tailBytes check.
	if got := callExec(t, `{"id":"bx","command":"ls","note":"n","tailBytes":999999}`); !strings.Contains(got, "tailBytes must be") {
		t.Errorf("command is an alias for cmd: %s", got)
	}
	if got := callExec(t, `{"id":"bx","cmd":"`+strings.Repeat("x", maxCmdBytes+1)+`","note":"n"}`); !strings.Contains(got, "sandbox_sync") {
		t.Errorf("a command that is too long should point to sandbox_sync: %.300s", got)
	}
}

// The new parameters are all in the schema; the description covers execId, readOnly, where truncated output goes,
// readiness, and TTY.
func TestExecAndProcsDescribeTheNewOptions(t *testing.T) {
	for _, want := range []string{`"readOnly"`, `"tailBytes"`, `"baseline"`, `"readyPort"`, `"readyLog"`, "sed -u", "grep --line-buffered", "psbx-step", "<<'EOF'", "sandbox_sync", "execId"} {
		if !strings.Contains(schemaExec, want) {
			t.Errorf("schemaExec should have %s", want)
		}
	}
	for _, want := range []string{`"until"`, `"readyPort"`, `"readyLog"`, "execId", "mine"} {
		if !strings.Contains(schemaProcs, want) {
			t.Errorf("schemaProcs should have %s", want)
		}
	}
	for _, v := range []string{schemaExec, schemaProcs} {
		var m map[string]any
		if err := json.Unmarshal([]byte(strings.ReplaceAll(v, humanLanguagePlaceholder, "x")), &m); err != nil {
			t.Fatalf("schema is not valid JSON: %v", err)
		}
	}
	if !strings.Contains(boxRuntimeFacts, "TAP") || !strings.Contains(boxRuntimeFacts, "not a TTY") {
		t.Error("the environment facts should say output is not a TTY and node --test prints TAP")
	}
	if !strings.Contains(missingGoal, "reconnect") {
		t.Error("the missing-goal error should mention the tool list may be stale")
	}
}

// procView: owner is not exposed, only mine; a finished foreground command carries result (its output) without
// repeating logTail; steps, readiness and end reason are all included.
func TestProcViewShowsOwnershipResultsAndSteps(t *testing.T) {
	code := 2
	cpu := 37.5
	v := procView(boxes.ProcStatus{BgID: "e1", Foreground: true, Owner: "agent-1", Running: false, ExitCode: 2, EndReason: "stopped by sandbox_procs stop", Signal: "SIGTERM",
		LogTail: "dup", Steps: []boxes.JobStep{{Name: "build", ExitCode: &code}}, Result: &boxes.ExecResult{Stdout: "out", Stderr: "err", ExitCode: 2}}, "agent-1")
	if v["mine"] != true || v["foreground"] != true || v["endReason"] == nil || v["signal"] != "SIGTERM" || v["steps"] == nil {
		t.Fatalf("view: %v", v)
	}
	if _, ok := v["owner"]; ok {
		t.Fatal("agent id must not be returned")
	}
	if _, ok := v["logTail"]; ok {
		t.Fatal("with a result, logTail must not be repeated")
	}
	if r := v["result"].(map[string]any); r["stdout"] != "out" || r["exitCode"] != 2 {
		t.Fatalf("result: %v", r)
	}
	other := procView(boxes.ProcStatus{BgID: "b1", Owner: "agent-2", Running: true, CPU: &cpu, ReadyWhen: "port 5173"}, "agent-1")
	if other["mine"] != false || other["cpu"] != 37.5 || other["ready"] != false || other["readyWhen"] != "port 5173" {
		t.Fatalf("another conversation's: %v", other)
	}
	if _, ok := procView(boxes.ProcStatus{BgID: "b2", Running: true}, "agent-1")["mine"]; ok {
		t.Fatal("an older boxd without owner should not say mine")
	}
}

func TestParseCompare(t *testing.T) {
	out := "BOTH\tTestOld\nFIXED\tTestFixed\nONLY\tTestNew\nONLY\tFAIL example.com/pkg\nPSBX_BASE app-baseline/sub\nPSBX_COUNTS 2 1 1\nPSBX_EXIT 1 1\n"
	r := parseCompare(out)
	if !r.found || r.exitMine != 1 || r.nOnly != 2 || !slices.Equal(r.onlyMine, []string{"TestNew", "FAIL example.com/pkg"}) || r.baseDir != "app-baseline/sub" {
		t.Fatalf("%+v", r)
	}
	if r := parseCompare("PSBX_NOBASE\n"); !r.noBase || r.found {
		t.Fatalf("%+v", r)
	}
}

// Runs the compare script for real: one failure name each from go test, node --test (TAP) and jest, recognized as
// the same test even when timings and numbering differ.
func TestCompareScriptAgainstRealOutputs(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	work := t.TempDir()
	for _, d := range []string{"app/sub", "app-baseline/sub"} {
		if err := os.MkdirAll(filepath.Join(work, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mine := "--- FAIL: TestShared (0.31s)\n    --- FAIL: TestNew/case_1 (0.00s)\nFAIL\texample.com/app/sub\t0.512s\nnot ok 4 - parses dates\n  ✕ adds numbers (5 ms)\nok  \texample.com/app/other\t0.1s\n"
	base := "--- FAIL: TestShared (0.02s)\nnot ok 9 - parses dates\nnot ok 10 - old bug # TODO\nFAIL\texample.com/app/sub\t0.4s\n"
	if err := os.WriteFile(filepath.Join(work, "app/sub/out.txt"), []byte(mine), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "app-baseline/sub/out.txt"), []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", `eval "$PSBX_COMPARE"`)
	cmd.Env = append(os.Environ(), "PSBX_COMPARE="+compareScript, "PSBX_CMPCMD=cat out.txt; exit 1", "PSBX_CMPCWD=app/sub", "PSBX_CMPID=t1", "PSBX_WORK="+work)
	raw, _ := cmd.CombinedOutput()
	r := parseCompare(string(raw))
	if !r.found || r.exitMine != 1 || r.exitBase != 1 || r.baseDir != "app-baseline/sub" {
		t.Fatalf("output:\n%s\n%+v", raw, r)
	}
	if !slices.Equal(r.onlyMine, []string{"TestNew/case_1", "adds numbers"}) {
		t.Errorf("onlyMine: %q\n%s", r.onlyMine, raw)
	}
	if !slices.Equal(r.both, []string{"FAIL example.com/app/sub", "TestShared", "parses dates"}) {
		t.Errorf("alreadyFailing: %q", r.both)
	}
	if !slices.Equal(r.fixed, []string{"old bug"}) {
		t.Errorf("fixedByMine: %q", r.fixed)
	}
	// A directory without a baseline.
	cmd = exec.Command("bash", "-c", `eval "$PSBX_COMPARE"`)
	cmd.Env = append(os.Environ(), "PSBX_COMPARE="+compareScript, "PSBX_CMPCMD=true", "PSBX_CMPCWD=other", "PSBX_CMPID=t2", "PSBX_WORK="+work)
	raw, _ = cmd.CombinedOutput()
	if r := parseCompare(string(raw)); !r.noBase {
		t.Errorf("no baseline: %s", raw)
	}
}
