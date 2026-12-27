package mcp

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/db"
	"github.com/parallel-preview/parallelpreview/server/migrations"
)

// long_exec_test.go — remote OpenAI clients give up on a tool call after about 300 seconds: sandbox_exec foreground
// commands and sandbox_procs wait each wait at most remoteCallWindow per call, returning stillRunning and execId if
// still running; calls through the local adapter or that declared a wait limit behave as before.

func TestReturnByOnlyForRemoteOpenAIClients(t *testing.T) {
	started := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	const android = `{"params":{"name":"sandbox_exec","_meta":{"openai/session":"s1","openai/userAgent":"ChatGPT/1.2026.314 (Android 16; RMX5303; build 2631431)"}}}`
	const plain = `{"params":{"name":"sandbox_exec"}}`
	for _, tc := range []struct {
		name    string
		headers map[string]string
		call    string
		capped  bool
	}{
		{"chatgpt web", map[string]string{"User-Agent": "openai-mcp/1.0.0"}, plain, true},
		{"chatgpt android", map[string]string{"User-Agent": "openai-mcp/1.0.0"}, android, true},
		{"codex in the chatgpt app", map[string]string{"User-Agent": "openai-mcp/1.0.0 (Codex)"}, plain, true},
		{"claude web", map[string]string{"User-Agent": "Claude-User"}, plain, false},
		{"another client", map[string]string{"User-Agent": "python-httpx/0.28.1"}, plain, false},
		{"local adapter", map[string]string{"User-Agent": "openai-mcp/1.0.0", boxes.AgentHeader: "agent-1"}, android, false},
		{"adapter by name", map[string]string{"User-Agent": "node", "X-Psbx-Client": "codex-mcp-client"}, plain, false},
		{"declared wait", map[string]string{"User-Agent": "openai-mcp/1.0.0", "X-Psbx-Tool-Wait-Sec": "1800"}, android, false},
	} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		for k, v := range tc.headers {
			r.Header.Set(k, v)
		}
		var req mcp.CallToolRequest
		if err := json.Unmarshal([]byte(tc.call), &req); err != nil {
			t.Fatal(err)
		}
		got := returnByOf(requestContext(context.Background(), r), req, started)
		if want := started.Add(remoteCallWindow); tc.capped && !got.Equal(want) || !tc.capped && !got.IsZero() {
			t.Errorf("%s: returnBy %v", tc.name, got)
		}
	}
}

// A still-running result: no exitCode (that 0 isn't an exit code); it says how long it waited, that the command keeps
// running, and which bgId to wait on.
func TestExecStillRunningPointsAtProcsWait(t *testing.T) {
	out := execStillRunning("late000001", "run the tests", 271*time.Second)
	if out["stillRunning"] != true || out["execId"] != "late000001" || out["note"] != "run the tests" {
		t.Fatalf("still running: %v", out)
	}
	if _, ok := out["exitCode"]; ok {
		t.Fatal("a running command carries no exitCode")
	}
	for _, want := range []string{"271 seconds", "keeps running", "sandbox_procs wait", `"late000001"`} {
		if !strings.Contains(out["hint"].(string), want) {
			t.Errorf("hint should contain %q: %s", want, out["hint"])
		}
	}
	if n := procWaitCutNote(270 * time.Second); !strings.Contains(n, "270 seconds") || !strings.Contains(n, "keeps running") || !strings.Contains(n, "again") {
		t.Fatalf("procs wait hitting the limit should say to wait again: %s", n)
	}
}

// longExecMCP is a running box: boxd accepts exec and never answers (the command keeps running), and
// GET /procs/{id} returns a still-running foreground command.
func longExecMCP(t *testing.T) (*Server, *sql.DB, chan boxes.ExecRequest) {
	t.Helper()
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	execs := make(chan boxes.ExecRequest, 4)
	release := make(chan struct{})
	boxd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/exec":
			var req boxes.ExecRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			execs <- req
			select {
			case <-r.Context().Done():
			case <-release:
			}
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/procs/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"bgId":%q,"running":true,"foreground":true}`, strings.TrimPrefix(r.URL.Path, "/procs/"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(boxd.Close)
	t.Cleanup(func() { close(release) })
	u, _ := url.Parse(boxd.URL)
	port, _ := strconv.Atoi(u.Port())

	ctx := context.Background()
	const schema = "control_test_mcp_long_exec"
	pool, err := db.Open(ctx, uri, schema)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, pool, schema, migrations.FS); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		pool.Close()
	})
	if _, err := pool.ExecContext(ctx, `INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t-long', 811, 'long')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, `INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, claimed_at, scene_host, box_token, scene_key, private_ip, boxd_port, last_used_at, boxd_features)
		VALUES ('longbox0001', 't-long', 'ready', 'spare', 'spot', now(), 'h1', 'tok1', 'k3y9x2m8p1', '127.0.0.1', $1, now(), '{exec-id}')`, port); err != nil {
		t.Fatal(err)
	}
	signer, err := boxes.NewSigner("unit-mcp-long-exec-secret-at-least-16-chars")
	if err != nil {
		t.Fatal(err)
	}
	svc := boxes.NewService(boxes.Deps{Store: boxes.NewStore(pool), Boxd: boxes.NewBoxdClient(port, port), Artifacts: &reportArtifacts{}, Signer: signer,
		Domain: "box.test", AppURL: "https://app.example.test"})
	return New(svc, fakeAuth{keys: map[string]boxes.Principal{"long-key": {TenantID: "t-long"}}}, NewLogsForwarder("", "", "test"), "test"), pool, execs
}

// callTool calls a tool and returns the JSON decoded from the result text (plain JSON or an event stream).
func callTool(t *testing.T, srv *httptest.Server, key string, headers map[string]string, body string) map[string]any {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+key)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var result map[string]any
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 1<<20), 1<<22)
	for scanner.Scan() && result == nil {
		var event map[string]any
		if json.Unmarshal([]byte(strings.TrimPrefix(scanner.Text(), "data: ")), &event) == nil && event["result"] != nil {
			result = event["result"].(map[string]any)
		}
	}
	if result == nil {
		t.Fatalf("no result received: %v", scanner.Err())
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(result["content"].([]any)[0].(map[string]any)["text"].(string)), &out); err != nil {
		t.Fatalf("%v: %v", err, result)
	}
	return out
}

// ChatGPT (Android) runs a long build: this side returns stillRunning and execId first, the box receives that same
// id, and the step is recorded as still running; then sandbox_procs wait also waits only remoteCallWindow per
// call and says to wait again if it is still running.
func TestRemoteOpenAIExecReturnsStillRunningAgainstPostgres(t *testing.T) {
	old := remoteCallWindow
	remoteCallWindow = 300 * time.Millisecond
	t.Cleanup(func() { remoteCallWindow = old })
	s, pool, execs := longExecMCP(t)
	srv := httptest.NewServer(s)
	defer srv.Close()
	chatgpt := map[string]string{"User-Agent": "openai-mcp/1.0.0"}
	const meta = `"_meta":{"openai/session":"s1","openai/userAgent":"ChatGPT/1.2026.314 (Android 16; RMX5303; build 2631431)"}`

	begin := time.Now()
	out := callTool(t, srv, "long-key", chatgpt, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{`+meta+`,"name":"sandbox_exec","arguments":{"id":"longbox0001","cmd":"cargo build --release","note":"build"}}}`)
	took := time.Since(begin)
	var sent boxes.ExecRequest
	select {
	case sent = <-execs:
	case <-time.After(5 * time.Second):
		t.Fatal("exec never reached the box")
	}
	if out["stillRunning"] != true || sent.ID == "" || out["execId"] != sent.ID || !strings.Contains(fmt.Sprint(out["hint"]), "sandbox_procs wait") {
		t.Fatalf("a running command should return stillRunning and the execId on the box: %v (box got %q)", out, sent.ID)
	}
	if took > 15*time.Second {
		t.Fatalf("should return soon after sending: %v", took)
	}
	var ok bool
	var stepErr sql.NullString
	if err := pool.QueryRow(`SELECT ok, error FROM box_events WHERE box_id = 'longbox0001' AND kind = 'exec'`).Scan(&ok, &stepErr); err != nil {
		t.Fatal(err)
	}
	if !ok || !strings.Contains(stepErr.String, "kept running on the box") || strings.Contains(stepErr.String, "did not respond") {
		t.Fatalf("the step should be recorded as still running: ok=%v %q", ok, stepErr.String)
	}

	out = callTool(t, srv, "long-key", chatgpt, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{`+meta+`,"name":"sandbox_procs","arguments":{"id":"longbox0001","action":"wait","bgId":"`+sent.ID+`"}}}`)
	if out["stillRunning"] != true || !strings.Contains(fmt.Sprint(out["hint"]), "again") {
		t.Fatalf("procs wait at the limit should return still running and say to wait again: %v", out)
	}
}
