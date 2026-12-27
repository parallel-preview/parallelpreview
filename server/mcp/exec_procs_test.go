package mcp

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// A foreground command's shell exits while child processes started with & are still running: the result must flag
// it and point to background.
func TestExecPayloadPointsLeftoverChildrenAtBackground(t *testing.T) {
	out := execPayload(boxes.ExecResult{Stdout: "started", LeftoverChildren: true})
	if out["leftoverChildren"] != true || !strings.Contains(out["hint"].(string), "background: true") {
		t.Fatalf("should flag remaining child processes and suggest background: %v", out)
	}
	if _, ok := execPayload(boxes.ExecResult{Stdout: "ok"})["hint"]; ok {
		t.Fatal("should not mention child processes when there are none")
	}
}

// One background command: cmd is cut to one line, a running one carries no exitCode (that 0 isn't an exit code),
// and logTail is omitted when empty.
func TestProcViewIsShortAndHonest(t *testing.T) {
	long := "cat <<'EOF' > a.txt\n" + strings.Repeat("line of a heredoc ", 20) + "\nEOF"
	v := procView(boxes.ProcStatus{BgID: "b1", Note: "vite", Cmd: long, StartedAt: "2026-10-05T10:00:00Z", Running: true, LogPath: "/work/.sbx/logs/b1.log"}, "")
	cmd := v["cmd"].(string)
	if n := len([]rune(cmd)); n != procCmdMax+1 || strings.Contains(cmd, "\n") || !strings.HasSuffix(cmd, "…") {
		t.Fatalf("cmd should be cut to one line of %d characters plus …: %q (%d)", procCmdMax, cmd, n)
	}
	if _, ok := v["exitCode"]; ok {
		t.Fatal("a running command carries no exitCode")
	}
	if _, ok := v["logTail"]; ok {
		t.Fatal("logTail should be omitted when empty")
	}
	if v["note"] != "vite" || v["startedAt"] == nil {
		t.Fatalf("should carry note and startedAt: %v", v)
	}
	done := procView(boxes.ProcStatus{BgID: "b2", Running: false, ExitCode: 2, LogTail: "boom"}, "")
	if done["exitCode"] != 2 || done["logTail"] != "boom" {
		t.Fatalf("a finished command should carry exitCode and logTail: %v", done)
	}
}

// The descriptions must spell out how pkill/pgrep -f match, that a timeout SIGKILLs the whole process group,
// strict and user; procs without action means list.
func TestExecAndProcsSchemasDescribeTheirBehaviour(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	_, out := rpcWithHeaders(t, srv, "psk_good", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, map[string]string{boxes.AgentHeader: "adapter-agent-1"})
	tools := map[string]map[string]any{}
	for _, raw := range out["result"].(map[string]any)["tools"].([]any) {
		m := raw.(map[string]any)
		tools[m["name"].(string)] = m
	}
	propDesc := func(tool, prop string) string {
		p, _ := tools[tool]["inputSchema"].(map[string]any)["properties"].(map[string]any)[prop].(map[string]any)
		d, _ := p["description"].(string)
		return d
	}
	exec := tools["sandbox_exec"]["description"].(string)
	for _, want := range []string{"pkill -f", "pgrep -f", "sandbox_procs", "****", "user: \"tester\""} {
		if !strings.Contains(exec, want) {
			t.Errorf("sandbox_exec description should contain %q", want)
		}
	}
	if d := propDesc("sandbox_exec", "timeoutSec"); !strings.Contains(d, "SIGKILL") || !strings.Contains(d, "process group") {
		t.Errorf("timeoutSec should say a timeout SIGKILLs the whole process group: %q", d)
	}
	if d := propDesc("sandbox_exec", "background"); !strings.Contains(d, "dev servers") || !strings.Contains(d, "leftoverChildren") {
		t.Errorf("background should say long-running processes always use it: %q", d)
	}
	if d := propDesc("sandbox_exec", "strict"); !strings.Contains(d, "set -eo pipefail") {
		t.Errorf("strict: %q", d)
	}
	if d := propDesc("sandbox_exec", "user"); !strings.Contains(d, "switch uid") {
		t.Errorf("user: %q", d)
	}
	if !strings.Contains(tools["sandbox_procs"]["description"].(string), "pkill -f") {
		t.Error("sandbox_procs description should spell out pkill -f")
	}
	required, _ := tools["sandbox_procs"]["inputSchema"].(map[string]any)["required"].([]any)
	if len(required) != 1 || required[0] != "id" {
		t.Errorf("sandbox_procs without action is list, only id is required: %v", required)
	}
	for _, p := range []string{"all", "bgId", "tailBytes"} {
		if propDesc("sandbox_procs", p) == "" {
			t.Errorf("sandbox_procs should have %s", p)
		}
	}
}

func TestExecRejectsUnknownUsersBeforeTouchingTheBox(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	_, out := rpc(t, srv, "psk_good", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sandbox_exec","arguments":{"id":"bx","cmd":"id","note":"n","user":"admin"}}}`)
	result, _ := json.Marshal(out["result"])
	if !strings.Contains(string(result), `"isError":true`) || !strings.Contains(string(result), `user must be`) {
		t.Fatalf("an unknown user should be rejected: %s", result)
	}
}
