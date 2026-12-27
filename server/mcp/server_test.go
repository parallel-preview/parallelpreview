package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/db"
	"github.com/parallel-preview/parallelpreview/server/envs"
	"github.com/parallel-preview/parallelpreview/server/migrations"
)

type fakeAuth struct{ keys map[string]boxes.Principal }

func (a fakeAuth) Authenticate(r *http.Request) (boxes.Principal, error) {
	p, ok := a.keys[boxes.BearerToken(r)]
	if !ok {
		return boxes.Principal{}, boxes.ErrUnauthorized
	}
	return p, nil
}

func rpc(t *testing.T, srv *httptest.Server, key, body string) (int, map[string]any) {
	t.Helper()
	return rpcWithHeaders(t, srv, key, body, nil)
}

func rpcWithHeaders(t *testing.T, srv *httptest.Server, key, body string, headers map[string]string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(body))
	for name, value := range headers {
		if name == "Host" {
			req.Host = value
			continue
		}
		req.Header.Set(name, value)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestMCPRequiresAPIKey(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, NewLogsForwarder("", "", "test"), "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	if code, _ := rpc(t, srv, "", init); code != http.StatusUnauthorized {
		t.Fatalf("no key: %d", code)
	}
	if code, _ := rpc(t, srv, "psk_bad", init); code != http.StatusUnauthorized {
		t.Fatalf("bad key: %d", code)
	}
	code, out := rpc(t, srv, "psk_good", init)
	if code != http.StatusOK || out["result"] == nil {
		t.Fatalf("good key: %d %v", code, out)
	}
	if got, _ := out["result"].(map[string]any)["instructions"].(string); !strings.Contains(got, "sandbox_feedback") {
		t.Fatalf("initialize instructions should ask the agent to file sandbox_feedback when done: %q", got)
	}
}

// A 401 carries OAuth resource_metadata so the MCP client knows where to sign in; a wrong token adds invalid_token. An auth
// service outage (503) carries neither.
func TestMCPUnauthorizedPointsToOAuth(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, NewLogsForwarder("", "", "test"), "test")
	const meta = "https://mcp.example.test/.well-known/oauth-protected-resource/mcp"
	s.SetResourceMetadataURL(func(string) string { return meta })
	srv := httptest.NewServer(s)
	defer srv.Close()
	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	challenge := func(key string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(init))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("WWW-Authenticate")
	}
	if code, h := challenge(""); code != http.StatusUnauthorized || h != `Bearer resource_metadata="`+meta+`"` {
		t.Fatalf("no token: %d %q", code, h)
	}
	if code, h := challenge("psk_bad"); code != http.StatusUnauthorized || h != `Bearer resource_metadata="`+meta+`", error="invalid_token"` {
		t.Fatalf("wrong token: %d %q", code, h)
	}

	down := New(nil, brokenAuth{}, NewLogsForwarder("", "", "test"), "test")
	down.SetResourceMetadataURL(func(string) string { return meta })
	srv2 := httptest.NewServer(down)
	defer srv2.Close()
	req, _ := http.NewRequest(http.MethodPost, srv2.URL, strings.NewReader(init))
	req.Header.Set("Authorization", "Bearer psk_good")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("WWW-Authenticate") != "" {
		t.Fatalf("an auth service outage should be 503 without asking the person to sign in again: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	// A bare {"error":"auth unavailable"} leaves the agent unable to tell maintenance, an outage or a broken box apart, or when to retry.
	var body struct {
		Error         string `json:"error"`
		Reason        string `json:"reason"`
		RetryAfterSec int    `json:"retryAfterSec"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if resp.Header.Get("Retry-After") == "" || body.Reason != boxes.AuthReasonUpstream || body.RetryAfterSec <= 0 || !strings.Contains(body.Error, "did not run") {
		t.Fatalf("503 should carry Retry-After and a reason: %q %+v", resp.Header.Get("Retry-After"), body)
	}
}

type brokenAuth struct{}

// Old and new domains point at the same control: the 401's resource_metadata follows the request's Host, so an MCP client
// connecting through the old domain gets the old domain's metadata.
func TestMCPUnauthorizedMetadataFollowsHost(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{}}, NewLogsForwarder("", "", "test"), "test")
	s.SetResourceMetadataURL(func(host string) string { return "https://" + host + "/.well-known/oauth-protected-resource/mcp" })
	srv := httptest.NewServer(s)
	defer srv.Close()
	for _, host := range []string{"mcp.parallelpreview.com", "mcp.parallelsandbox.com"} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if want := `Bearer resource_metadata="https://` + host + `/.well-known/oauth-protected-resource/mcp"`; resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != want {
			t.Fatalf("%s: %d %q", host, resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
		}
	}
}
func (brokenAuth) Authenticate(*http.Request) (boxes.Principal, error) {
	return boxes.Principal{}, io.ErrUnexpectedEOF
}

// A GET SSE stream returns 405 and ends at once, so clients cannot hold a never-ending connection open on control.
func TestMCPGetStreamIsNotOffered(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, NewLogsForwarder("", "", "test"), "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("Authorization", "Bearer psk_good")
	req.Header.Set("Accept", "text/event-stream")
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET should return at once, not hang: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET should return 405: %d", resp.StatusCode)
	}
}

func TestMCPListsContractTools(t *testing.T) {
	srv := newLogsServer(t, NewLogsForwarder(newFakeLogService(t).srv.URL, "service-token", "test"))
	code, out := rpc(t, srv, "psk_good", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	if code != http.StatusOK {
		t.Fatalf("tools/list: %d %v", code, out)
	}
	result, _ := out["result"].(map[string]any)
	tools, _ := result["tools"].([]any)
	got := map[string]bool{}
	for _, tl := range tools {
		m := tl.(map[string]any)
		got[m["name"].(string)] = true
		if m["inputSchema"] == nil {
			t.Errorf("tool %s has no input schema", m["name"])
		}
	}
	want := strings.Fields("sandbox_start sandbox_build sandbox_say sandbox_exec sandbox_get sandbox_scene sandbox_wire sandbox_shot sandbox_status sandbox_list sandbox_media sandbox_stop sandbox_publish_version sandbox_versions sandbox_takeover sandbox_review sandbox_report sandbox_procs sandbox_feedback sandbox_secrets sandbox_environments sandbox_device logs_search logs_errors logs_tail sandbox_draft sandbox_design_final sandbox_design_delete sandbox_waiting")
	if len(got) != len(want) {
		t.Fatalf("expected %d tools, got %d: %v", len(want), len(got), got)
	}
	for _, name := range want {
		if !got[name] {
			t.Errorf("missing tool %s", name)
		}
	}
}

func TestHTTPFileTransferDiscoveryMatchesAdapterCapabilities(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	for _, tc := range []struct {
		name    string
		headers map[string]string
		local   bool
	}{
		{"remote ChatGPT", nil, false},
		{"current stdio adapter", map[string]string{boxes.AgentHeader: "adapter-agent-1"}, true},
		{"legacy client header", map[string]string{"X-Psbx-Client": "claude-code/1.0"}, true},
		{"invalid agent header", map[string]string{boxes.AgentHeader: "invalid/agent"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out := rpcWithHeaders(t, srv, "psk_good", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, tc.headers)
			if code != http.StatusOK {
				t.Fatalf("HTTP %d: %v", code, out)
			}
			found := map[string]bool{}
			for _, raw := range out["result"].(map[string]any)["tools"].([]any) {
				tool := raw.(map[string]any)
				found[tool["name"].(string)] = true
				if !tc.local && tool["name"] == "sandbox_get" && strings.Contains(tool["description"].(string), "sandbox_pull") {
					t.Error("remote downloads must not direct the model to an unavailable local tool")
				}
			}
			for _, name := range []string{"sandbox_sync", "sandbox_pull"} {
				if found[name] != tc.local {
					t.Errorf("%s advertised=%v, local=%v", name, found[name], tc.local)
				}
			}
			if !found["sandbox_get"] || !found["sandbox_exec"] {
				t.Fatal("remote alternatives must remain available")
			}
		})
	}
}

// The first sentence of sandbox_sync's description must tell people sharing a checkout to use commit: commit mode has long existed,
// but people who notice it late keep running into the problem (reported repeatedly in usage feedback).
// The first sentence starts with sending code into this piece of work's environment and goes on to commit in the same sentence.
// The adapter's prune and submodules must also be in the schema so the agent knows these two switches exist.
func TestSyncDescriptionLeadsWithCommitForSharedCheckouts(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	code, out := rpcWithHeaders(t, srv, "psk_good", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, map[string]string{boxes.AgentHeader: "adapter-agent-1"})
	if code != http.StatusOK {
		t.Fatalf("tools/list: %d %v", code, out)
	}
	for _, raw := range out["result"].(map[string]any)["tools"].([]any) {
		tool := raw.(map[string]any)
		if tool["name"] != "sandbox_sync" {
			continue
		}
		desc := tool["description"].(string)
		if first, _, _ := strings.Cut(desc, ". "); !strings.HasPrefix(first, "Send code from this computer into the environment") || !strings.Contains(first, "in a checkout other sessions also edit, pass commit") {
			t.Errorf("first sentence must recommend commit for shared checkouts: %q", desc)
		}
		for _, want := range []string{"staleInDest", "remotePath", "baseline", "nothing new reached the box"} {
			if !strings.Contains(desc, want) {
				t.Errorf("description must mention %s: %q", want, desc)
			}
		}
		props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
		for _, name := range []string{"prune", "submodules", "alsoPaths", "baseline", "exclude", "dryRun", "maxMB", "baselineDeps"} {
			if props[name] == nil {
				t.Errorf("schema is missing %s", name)
			}
		}
		if dest := props["dest"].(map[string]any)["description"].(string); !strings.Contains(dest, "not /work/app") {
			t.Errorf("dest must say it is relative to /work with an example: %q", dest)
		}
		return
	}
	t.Fatal("sandbox_sync is missing for the stdio adapter")
}

func TestMCPReviewContractUsesProductEntry(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, NewLogsForwarder("", "", "test"), "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	code, out := rpc(t, srv, "psk_good", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	if code != http.StatusOK {
		t.Fatalf("tools/list: %d %v", code, out)
	}
	result := out["result"].(map[string]any)
	var review map[string]any
	for _, raw := range result["tools"].([]any) {
		tool := raw.(map[string]any)
		if tool["name"] == "sandbox_review" {
			review = tool
		}
	}
	if review == nil {
		t.Fatal("missing sandbox_review")
	}
	schema := review["inputSchema"].(map[string]any)
	props := schema["properties"].(map[string]any)
	if len(props) != 8 || props["id"] == nil || props["what"] == nil || props["open"] == nil || props["port"] == nil || props["path"] == nil || props["clearActivity"] == nil || props["reviewId"] == nil || props["waitSec"] == nil || schema["additionalProperties"] != false {
		t.Fatalf("review should accept the handoff entry and exact-round wait fields: %v", schema)
	}
	// path: hand over on the page where the person starts testing, which the AI does without being reminded
	pathDesc, _ := props["path"].(map[string]any)["description"].(string)
	for _, want := range []string{"starts testing on", "not the app's home page", "signed in", "dialog in the way", "cold-load it yourself"} {
		if !strings.Contains(pathDesc, want) {
			t.Errorf("path description missing %q", want)
		}
	}
	for _, want := range []string{"open web with port", "open box", "their own device", "behind sign-in", "sandbox_takeover", "up to 30 minutes", "sandbox_report", "does not wake", "starts testing on (path"} {
		if !strings.Contains(review["description"].(string), want) {
			t.Errorf("review description missing %q", want)
		}
	}
	// The agent says what the person opens; an incomplete entry fails before accessing a box.
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"id": "box-1", "what": "Tested checkout"}, "open is required"},
		{map[string]any{"id": "box-1", "what": "Tested checkout", "open": "screen"}, "open is required"},
		{map[string]any{"id": "box-1", "what": "Tested checkout", "open": "web"}, "needs port"},
		{map[string]any{"id": "box-1", "what": "Tested checkout", "open": "box", "port": 5173}, "go with open: web"},
		{map[string]any{"id": "box-1", "what": "Tested checkout", "open": "box", "path": "/orders"}, "go with open: web"},
		{map[string]any{"id": "box-1", "reviewId": "old", "path": "/orders"}, "go with what"},
		{map[string]any{"id": "box-1", "reviewId": "old", "open": "web", "port": 5173}, "go with what"},
		{map[string]any{"id": "box-1", "reviewId": "old", "clearActivity": true}, "clearActivity go with what"},
		{map[string]any{"id": "box-1", "what": "Tested checkout", "open": "web", "url": "https://example.com"}, "unknown field"},
	} {
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 3, "method": "tools/call",
			"params": map[string]any{"name": "sandbox_review", "arguments": tc.args},
		})
		code, out = rpc(t, srv, "psk_good", string(body))
		result, _ := out["result"].(map[string]any)
		if code != http.StatusOK || result["isError"] != true || !strings.Contains(string(mustJSON(t, result)), tc.want) {
			t.Fatalf("%v should be rejected before accessing a box with %q: %d %v", tc.args, tc.want, code, out)
		}
	}
	for _, args := range []map[string]any{
		{"id": "box-1"},
		{"id": "box-1", "what": "new", "reviewId": "old"},
		{"id": "box-1", "what": "new", "waitSec": -1},
		{"id": "box-1", "what": "new", "waitSec": 1801},
	} {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": map[string]any{"name": "sandbox_review", "arguments": args}})
		code, out = rpc(t, srv, "psk_good", string(body))
		if result, _ := out["result"].(map[string]any); code != http.StatusOK || result["isError"] != true {
			t.Fatalf("invalid wait arguments must fail before box access: %v %v", args, out)
		}
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Without a log service (or when the tenant is not linked to a member), logs_* calls return a tool error.
func TestMCPLogsToolWithoutLogServer(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, NewLogsForwarder("", "", "test"), "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	code, out := rpc(t, srv, "psk_good", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"logs_search","arguments":{"project":"prj_1"}}}`)
	if code != http.StatusOK {
		t.Fatalf("%d %v", code, out)
	}
	result, _ := out["result"].(map[string]any)
	if result["isError"] != true {
		t.Fatalf("expected tool error without log server: %v", out)
	}
}

// Long tool calls must make noise on the connection periodically: control's MCP is stateless, and mcp-go's own SendLogMessageToClient
// is blocked by "session not initialized" and sends not a single byte, so Node's fetch drops the connection after five minutes
// (in practice, sandbox_takeover and an exec of sleep 330 both ended in fetch failed).
func TestKeepAlivePingsLongToolCalls(t *testing.T) {
	old := keepAliveEvery
	keepAliveEvery = 30 * time.Millisecond
	defer func() { keepAliveEvery = old }()

	m := server.NewMCPServer("test", "1", server.WithToolCapabilities(false))
	m.AddTool(mcp.NewToolWithRawSchema("slow", "slow", json.RawMessage(`{"type":"object"}`)),
		keepAlive("slow", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			time.Sleep(200 * time.Millisecond)
			return mcp.NewToolResultText("done"), nil
		}))
	h := server.NewStreamableHTTPServer(m, server.WithStateLess(true))
	srv := httptest.NewServer(h)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow","arguments":{}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("a call that sent notifications should use SSE, got %q", ct)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if !strings.Contains(text, "slow still running") {
		t.Fatalf("no heartbeat on the connection: %q", text)
	}
	// The final result must also be an SSE event, not bare JSON appended after the SSE headers
	var results int
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var msg struct {
			ID     any `json:"id"`
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &msg) == nil && msg.ID != nil {
			results++
			if len(msg.Result.Content) == 0 || msg.Result.Content[0].Text != "done" {
				t.Fatalf("wrong result event: %s", line)
			}
		}
	}
	if results != 1 {
		t.Fatalf("expected exactly one result event, got %d: %q", results, text)
	}
}

func TestJSONResultKeepsURLAmpersands(t *testing.T) {
	const url = "https://bucket.s3.amazonaws.com/shot.png?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Expires=3600"
	res := jsonResult(map[string]string{"url": url})
	text := res.Content[0].(mcp.TextContent).Text
	if !strings.Contains(text, url) || strings.Contains(text, `\u0026`) {
		t.Fatalf("presigned URL must come back verbatim, got %s", text)
	}
	meta, err := jsonText(map[string]string{"url": url}, "")
	if err != nil || meta != `{"url":"`+url+`"}` {
		t.Fatalf("compact form = %q, %v", meta, err)
	}
}

func TestSummaryOfLeavesOutDeclaredServices(t *testing.T) {
	v := &envs.EnvironmentView{Name: "dev", Connections: []envs.ConnectionView{{Online: true, Endpoints: []envs.Endpoint{{Host: "api.internal", Port: 8080}, {Host: "db.internal", Port: 5432}}}}}
	if got := summaryOf(v, nil, false).Reachable; len(got) != 2 {
		t.Fatalf("with no declared services, list everything: %v", got)
	}
	got := summaryOf(v, []boxes.ServiceSpec{{Name: "api.internal", Port: 8080}}, false)
	if len(got.Reachable) != 1 || got.Reachable[0] != "db.internal:5432" || !got.ConnectorOnline {
		t.Fatalf("services the box runs itself are not listed in reachable: %+v", got)
	}
}

// The account chose a language: "in the human's language" in tool descriptions names that language; sandbox_exec and sandbox_build
// without a note are rejected.
func TestToolsNameAccountLanguageAndRequireNoteAgainstPostgres(t *testing.T) {
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	ctx := context.Background()
	schema := "control_test_mcp"
	pool, err := db.Open(ctx, uri, schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	if _, err := pool.ExecContext(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, pool, schema, migrations.FS); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, `INSERT INTO tenants (id, github_user_id, github_login, language) VALUES ('t-zh', 1, 'zh', 'zh-Hant'), ('t-new', 2, 'new', '')`); err != nil {
		t.Fatal(err)
	}
	svc := boxes.NewService(boxes.Deps{Store: boxes.NewStore(pool)})
	s := New(svc, fakeAuth{keys: map[string]boxes.Principal{"psk_zh": {TenantID: "t-zh"}, "psk_new": {TenantID: "t-new"}}}, NewLogsForwarder("", "", "test"), "test")
	srv := httptest.NewServer(s)
	defer srv.Close()

	noteOf := func(key, name string, local bool) (string, []any) {
		var headers map[string]string
		if local {
			headers = map[string]string{boxes.AgentHeader: "language-test-adapter"}
		}
		_, out := rpcWithHeaders(t, srv, key, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, headers)
		for _, tl := range out["result"].(map[string]any)["tools"].([]any) {
			m := tl.(map[string]any)
			if m["name"] != name {
				continue
			}
			schema := m["inputSchema"].(map[string]any)
			note := schema["properties"].(map[string]any)["note"].(map[string]any)
			return note["description"].(string), schema["required"].([]any)
		}
		t.Fatalf("no %s", name)
		return "", nil
	}
	for _, name := range []string{"sandbox_exec", "sandbox_build"} {
		desc, required := noteOf("psk_zh", name, true)
		if !strings.Contains(desc, "in Traditional Chinese, zh-Hant") || strings.Contains(desc, "in the human's language") {
			t.Errorf("%s note description should name Traditional Chinese: %s", name, desc)
		}
		found := false
		for _, r := range required {
			found = found || r == "note"
		}
		if !found {
			t.Errorf("%s note should be required: %v", name, required)
		}
	}
	if desc, _ := noteOf("psk_new", "sandbox_exec", true); !strings.Contains(desc, "in the human's language") {
		t.Errorf("an account with no language chosen keeps the default description: %s", desc)
	}
	if desc, _ := noteOf("psk_zh", "sandbox_exec", false); strings.Contains(desc, "Traditional Chinese") || !strings.Contains(desc, "English by default") {
		t.Errorf("remote tool schemas must not cache one account's locale for all users: %s", desc)
	}

	_, out := rpc(t, srv, "psk_zh", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sandbox_exec","arguments":{"id":"bx","cmd":"ls"}}}`)
	result, _ := json.Marshal(out["result"])
	if !strings.Contains(string(result), `"isError":true`) || !strings.Contains(string(result), "note is required") || !strings.Contains(string(result), "Traditional Chinese") {
		t.Fatalf("a missing note should be rejected, naming the language: %s", result)
	}
}

// With externalBaseUrl (given or from the environment), declared services start as external and the next step says to wire them
// to box first; without it there is nothing to wire.
// A box that declares only links does not say "everything is in box mode"; it says which box each link connects to.
func TestStartNextSaysWhenToWire(t *testing.T) {
	web := []boxes.ServiceSpec{{Name: "web", Port: 5173}}
	withExt := startNext(boxes.StatusReady, "https://staging.example.com", web)
	if !strings.Contains(withExt, "https://staging.example.com") || !strings.Contains(withExt, `mode: "box"`) || !strings.Contains(withExt, "external mode") {
		t.Fatalf("with externalBaseUrl, say to wire to box first: %s", withExt)
	}
	plain := startNext(boxes.StatusReady, "", web)
	if strings.Contains(plain, "external") || !strings.Contains(plain, "nothing to wire") || !strings.Contains(plain, "0.0.0.0") {
		t.Fatalf("without externalBaseUrl, nothing to wire: %s", plain)
	}
	if booting := startNext(boxes.StatusClaimed, "", web); !strings.Contains(booting, "sandbox_status") {
		t.Fatalf("still booting, say to wait for ready: %s", booting)
	}
	link := startNext(boxes.StatusReady, "", []boxes.ServiceSpec{{Name: "api.internal", Port: 8080, FromBox: "bx_other", FromPort: 8080}})
	if strings.Contains(link, "box mode") || strings.Contains(link, "nothing to wire") || !strings.Contains(link, "api.internal → bx_other") || strings.Contains(link, "your process") {
		t.Fatalf("with only links, say the link is connected, not box mode: %s", link)
	}
	if none := startNext(boxes.StatusReady, "https://staging.example.com", nil); strings.Contains(none, "external mode") || strings.Contains(none, "Services you declared") {
		t.Fatalf("no declared services, so don't mention declared services: %s", none)
	}
	if hint := noEnvironmentHint([]string{"acme-dev", "staging"}); !strings.Contains(hint, "acme-dev, staging") || !strings.Contains(hint, "environment") {
		t.Fatalf("the account has environments and none was given at start, so remind: %s", hint)
	}
	if noEnvironmentHint(nil) != "" {
		t.Fatal("an account without environments gets no reminder")
	}
}

// Services at start and in status give only the variable count and notable ones; sandbox_environments lists all keys. Names the box
// runs itself are not connection services.
func TestSummaryOfServicesShowNotableNotEveryKey(t *testing.T) {
	synced := time.Date(2026, 9, 27, 3, 0, 0, 0, time.UTC)
	v := &envs.EnvironmentView{Name: "dev", Services: []envs.ServiceView{{
		Name: "router", Source: "aws-ecs", SourceRef: envs.SourceRef{Image: "1111.dkr.ecr.ap-northeast-1.amazonaws.com/router:8fc8f9c"}, SyncedAt: synced,
		Keys: []string{"API_URL", "DATABASE_URL", "PORT", "SERVER_MODE"},
		Notable: []envs.NotableSetting{
			{Key: "API_URL", Kind: envs.NotableConnection, Host: "api.internal"},
			{Key: "DATABASE_URL", Kind: envs.NotableConnection, Host: "db.internal"},
			{Key: "SERVER_MODE", Kind: envs.NotableMode, Value: "dev"},
		},
	}}}
	got := summaryOf(v, []boxes.ServiceSpec{{Name: "api.internal", Port: 8080}}, false)
	svc := got.Services[0]
	if svc.KeysCount != 4 || svc.Keys != nil || len(svc.Notable) != 2 || svc.Notable[0].Key != "DATABASE_URL" || svc.Notable[1].Value != "dev" {
		t.Fatalf("summary service: %+v", svc)
	}
	if svc.DeployedImage != "1111.dkr.ecr.ap-northeast-1.amazonaws.com/router:8fc8f9c" || svc.SyncedAt == nil || !svc.SyncedAt.Equal(synced) {
		t.Fatalf("ECS imports carry the deployed image and import time: %+v", svc)
	}
	raw, _ := json.Marshal(svc)
	if strings.Contains(string(raw), `"keys"`) {
		t.Fatalf("the start summary does not list all keys: %s", raw)
	}
	if all := summaryOf(v, nil, true).Services[0]; len(all.Keys) != 4 || len(all.Notable) != 3 {
		t.Fatalf("sandbox_environments lists all keys: %+v", all)
	}
}

// When an environment address cannot be reached during a command, the result carries the connector's reason (the program itself
// only sees connection reset).
func TestExecPayloadNamesPrivateEndpointFailures(t *testing.T) {
	out := execPayload(boxes.ExecResult{ExitCode: 7, PrivateEndpointErrors: []boxes.PrivateEndpointError{
		{Target: "chatbot-dev.svc.cluster.local:8000", Error: "the connector could not reach chatbot-dev.svc.cluster.local:8000: lookup chatbot-dev.svc.cluster.local: no such host", Count: 3},
	}})
	hint, _ := out["privateEndpointHint"].(string)
	if !strings.Contains(hint, "chatbot-dev.svc.cluster.local:8000: the connector could not reach") || !strings.Contains(hint, "no such host (3 times)") || out["privateEndpointErrors"] == nil {
		t.Fatalf("the exec result should state why it could not connect: %v", out)
	}
	if _, ok := execPayload(boxes.ExecResult{})["privateEndpointHint"]; ok {
		t.Fatal("nothing is added without failures")
	}
}

// Background command results carry logPath: the tool description promises the output location, so the agent should not build it itself.
func TestExecPayloadCarriesTheBackgroundLogPath(t *testing.T) {
	bg := execPayload(boxes.ExecResult{BgID: "a1", LogPath: "/work/.sbx/logs/a1.log"})
	if bg["bgId"] != "a1" || bg["logPath"] != "/work/.sbx/logs/a1.log" {
		t.Fatalf("a background command should carry logPath: %v", bg)
	}
	if _, ok := execPayload(boxes.ExecResult{Stdout: "ok"})["logPath"]; ok {
		t.Fatal("a foreground command has no logPath")
	}
}

// A target=window screenshot carries the window's position on screen so coordinates on the image map to clickable points.
func TestShotMetaCarriesTheWindowPosition(t *testing.T) {
	if got := shotMeta(boxes.Shot{URL: "u", Window: "10,20,800,600"}); got["window"] != "10,20,800,600" {
		t.Fatalf("target=window should carry the window position: %v", got)
	}
	if _, ok := shotMeta(boxes.Shot{URL: "u"})["window"]; ok {
		t.Fatal("a full-screen screenshot has no window")
	}
}

// Data boxd attaches (capture time, viewport, tabs, ...) goes to the agent as is, but must not overwrite control's own fields (url
// is the download URL).
func TestShotMetaCarriesBoxdInfo(t *testing.T) {
	got := shotMeta(boxes.Shot{URL: "https://s3/x.png", Bytes: 9, Info: map[string]any{
		"capturedAt": "2026-10-05T10:00:00.123Z", "viewport": map[string]any{"width": 390.0}, "url": "http://page", "tab": map[string]any{"emulated": true},
		"path": ".sbx/shots/tab-20261005-100000-abcdef.png", "takeover": true, "pageErrors": map[string]any{"failedRequests": []any{"https://x.invalid/a.json net::ERR_NAME_NOT_RESOLVED"}},
	}})
	if got["capturedAt"] != "2026-10-05T10:00:00.123Z" || got["viewport"] == nil || got["tab"] == nil || got["path"] == nil || got["takeover"] != true || got["pageErrors"] == nil {
		t.Fatalf("boxd's info must reach the agent: %v", got)
	}
	if got["url"] != "https://s3/x.png" {
		t.Fatalf("url is the download link, not overwritten by boxd: %v", got["url"])
	}
}

// sandbox_get paths: images are attached too (preceded by a path line), at most 10 and 8 MB in total; beyond that only URLs are
// given with a note, and failed entries are still listed.
func TestMultiGetShowsImagesUpToTheCap(t *testing.T) {
	img := func(n int) boxes.Download {
		return boxes.Download{URL: "u", ContentType: "image/png", Bytes: int64(n), Inline: make([]byte, n)}
	}
	var got []gotFile
	for i := 0; i < 12; i++ {
		got = append(got, gotFile{path: fmt.Sprintf("shots/%02d.png", i), d: img(1 << 20)})
	}
	got = append(got, gotFile{path: "log.txt", d: boxes.Download{URL: "u", ContentType: "text/plain", Bytes: 3}}, gotFile{path: "gone.png", err: errors.New("no such file")})
	res := multiGetResult(got)
	if res.IsError {
		t.Fatalf("result: %+v", res)
	}
	var out struct {
		Files []map[string]any `json:"files"`
		Note  string           `json:"note"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].(mcp.TextContent).Text), &out); err != nil {
		t.Fatal(err)
	}
	images := 0
	for i, c := range res.Content[1:] {
		if img, ok := c.(mcp.ImageContent); ok {
			images++
			if label := res.Content[i].(mcp.TextContent).Text; label != fmt.Sprintf("shots/%02d.png:", images-1) {
				t.Errorf("image %d is labelled %q", images, label)
			}
			if img.MIMEType != "image/png" {
				t.Errorf("mime %q", img.MIMEType)
			}
		}
	}
	if images != 8 {
		t.Fatalf("12 images of 1 MB: %d shown, want 8 (8 MB in all)", images)
	}
	if out.Files[7]["shown"] != true || out.Files[8]["shown"] != false || !strings.Contains(out.Note, "4 more are URLs only") {
		t.Fatalf("files/note: %v %v %q", out.Files[7], out.Files[8], out.Note)
	}
	if _, ok := out.Files[12]["shown"]; ok || out.Files[13]["error"] != "no such file" {
		t.Fatalf("a text file has no shown flag, a failed one keeps its error: %v %v", out.Files[12], out.Files[13])
	}

	got = got[:0]
	for i := 0; i < 12; i++ {
		got = append(got, gotFile{path: fmt.Sprintf("s/%d.png", i), d: img(100)})
	}
	if res := multiGetResult(got); len(res.Content) != 1+2*maxInlineImages {
		t.Fatalf("small images stop at %d: %d content blocks", maxInlineImages, len(res.Content))
	}
}

// sandbox_shot schema: target includes tab and states its prerequisite (debug port); waitFor, stableMs and mobile are all there.
func TestShotSchemaOffersTabAndWaiting(t *testing.T) {
	var sc struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal([]byte(schemaShot), &sc); err != nil {
		t.Fatal(err)
	}
	enum, _ := sc.Properties["target"]["enum"].([]any)
	if len(enum) != 4 || enum[3] != "tab" || !strings.Contains(sc.Properties["target"]["description"].(string), "--remote-debugging-port=9222") {
		t.Fatalf("target: %v", sc.Properties["target"])
	}
	for _, k := range []string{"waitFor", "stableMs", "mobile", "deviceScaleFactor", "tab", "port", "reset"} {
		if sc.Properties[k] == nil {
			t.Errorf("schema lacks %s", k)
		}
	}
}

// sandbox_start services and sandbox_wire must both accept targetPort (ports 80 and 9095 are boxd's own);
// web must say every service marked web gets its own URL (services[].url), and Use it opens webUrl.
func TestSchemasDescribeTargetPort(t *testing.T) {
	for name, schema := range map[string]string{"sandbox_start": schemaStart, "sandbox_wire": schemaWire} {
		if !json.Valid([]byte(schema)) {
			t.Fatalf("%s schema is not valid JSON", name)
		}
		if !strings.Contains(schema, `"targetPort":{"type":"integer"`) || !strings.Contains(schema, "9095") {
			t.Errorf("%s schema must offer targetPort and say why port 80/9095 need it", name)
		}
	}
	if !strings.Contains(schemaStart, "Each service marked web gets its own URL, returned in services[].url") || !strings.Contains(schemaStart, "webUrl, the first of them, is what Use it opens") {
		t.Error("web must tell agents that each web service gets its own url and that Use it opens webUrl")
	}
}

// Links: sandbox_start services and sandbox_wire both accept fromBox/fromPort, and the description says traffic counts only toward
// the box that opened the link
// (the host counts only bytes sent on connections the box initiated, excluding private network and same-region S3; the box being
// connected to only sends replies).
func TestSchemasDescribeLinks(t *testing.T) {
	for name, schema := range map[string]string{"sandbox_start": schemaStart, "sandbox_wire": schemaWire} {
		if !strings.Contains(schema, `"fromBox":{"type":"string"`) || !strings.Contains(schema, `"fromPort":{"type":"integer"`) {
			t.Errorf("%s schema must offer fromBox and fromPort", name)
		}
	}
	if !strings.Contains(schemaStart, "Egress counts only what a box sends on connections it opens") || !strings.Contains(schemaStart, "for a link, what this box sends") {
		t.Error("sandbox_start must say how link traffic is billed")
	}
}

// Idle rules in the sandbox_start description follow control's settings; rules that are turned off are not mentioned.
func TestIdleRulesFollowTheConfiguredPolicy(t *testing.T) {
	got := idleRules(boxes.IdlePolicy{FreezeAfter: 10 * time.Minute, FrozenRetention: 24 * time.Hour, DedicatedIdleStop: time.Hour, DeviceIdleRelease: 30 * time.Minute, BackgroundBusy: time.Hour,
		URLBusy: 2 * time.Hour, DedicatedURLBusy: 8 * time.Hour, Dedicated: true})
	for _, want := range []string{
		"An idle box is frozen after 10 minutes without a call, with /work kept; the next call thaws it.",
		"A frozen box unused 24 hours is archived: its disk is kept 7 days after that, and any call or page load restores it.",
		"idleTimeoutMin (max 10080) archives a box that many minutes after its last call, frozen or not; a value under 10 minutes deletes it instead.",
		"sandbox_status and sandbox_list give stopsAt and restorableUntil.",
		`(sandbox_status placement "ec2") cannot be frozen and is stopped for good after 1 hour idle unless idleTimeoutMin says otherwise.`,
		"An attached phone freezes with its box (an iPhone wakes when psbx-ios or the box's screen next needs it); while frozen it holds no device slot and is not billed.",
		"On a dedicated machine it is released after 30 minutes idle instead.",
		"A sandbox_review waiting for the person keeps neither the box nor its phone: they freeze and are archived as usual, and opening it wakes both and keeps them awake while open.",
		"Commands started with background: true (a dev server, a long build) count as activity for up to 1 hour after your last call;",
		"Requests through the box's URLs count as activity for up to 2 hours after the last call; after that the box freezes, and the next page load in a browser wakes it again. Background fetches from an open tab don't wake it.",
		"On a dedicated machine they count for up to 8 hours after the last call; then the box is stopped for good like any idle dedicated box, and page loads cannot wake it.",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("idle rules lack %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "no box capacity") {
		t.Fatalf("with EC2 fallback a full host falls back to EC2, no capacity rule: %s", got)
	}
	// A review waiting for the person does not keep the box and phone up: the "kept until reviewed" wording must not appear
	if strings.Contains(got, "keeps its phone and box available") || strings.Contains(got, "up to 2 hours from the handoff") {
		t.Fatalf("a waiting review must not be described as keeping the box: %s", got)
	}
	// microVM only (prod): not a word about EC2, say what happens when there is no room instead; the background command sentence
	// does not mention dedicated either
	mvm := idleRules(boxes.IdlePolicy{FreezeAfter: 10 * time.Minute, FrozenRetention: 24 * time.Hour, DedicatedIdleStop: time.Hour, BackgroundBusy: time.Hour,
		URLBusy: 2 * time.Hour, DedicatedURLBusy: 8 * time.Hour})
	if strings.Contains(strings.ToLower(mvm), "dedicated") || strings.Contains(mvm, "ec2") || !strings.Contains(mvm, "(they carry on when the next call thaws it).") ||
		!strings.Contains(mvm, "An attached phone freezes with its box") ||
		!strings.Contains(mvm, `With no room on any host it fails with "no box capacity right now" (HTTP 503 over REST); waitForCapacitySec waits for room instead.`) {
		t.Fatalf("microVM-only rules:\n%s", mvm)
	}
	// An unopened handover freezes (REVIEW_FREEZE_AFTER_MIN): state the configured minutes; opening the handover link or another AI
	// call wakes it
	rv := idleRules(boxes.IdlePolicy{FreezeAfter: 20 * time.Minute, BackgroundBusy: 20 * time.Minute, URLBusy: 30 * time.Minute, ReviewFreezeAfter: 5 * time.Minute})
	if !strings.Contains(rv, "An unopened sandbox_review lets the box and phone freeze 5 minutes after it or your last call, even with background work; opening it or your next call wakes them.") ||
		strings.Contains(rv, "keeps neither the box nor its phone") {
		t.Fatalf("review freeze rule:\n%s", rv)
	}
	if d := reviewDescription(boxes.IdlePolicy{FreezeAfter: 20 * time.Minute, ReviewFreezeAfter: 5 * time.Minute}); !strings.Contains(d, "Unopened, the box and its phone freeze 5 minutes after the review or your last call") ||
		!strings.Contains(d, "opening the review link or your next call wakes or restores them; stopping the box closes the review.") {
		t.Fatalf("sandbox_review must say when an unopened review's box freezes: %s", d)
	}
	if d := reviewDescription(boxes.IdlePolicy{FreezeAfter: 20 * time.Minute}); strings.Contains(d, "Unopened") || !strings.Contains(d, "keeps neither the box nor its phone") {
		t.Fatalf("with the review rule off sandbox_review keeps the old wording: %s", d)
	}
	off := idleRules(boxes.IdlePolicy{FreezeAfter: 10 * time.Minute, Dedicated: true})
	if strings.Contains(off, "A frozen box is stopped for good") || strings.Contains(off, "dedicated") || strings.Contains(off, "released after") || strings.Contains(off, "background") || strings.Contains(off, "URLs") || !strings.Contains(off, "idleTimeoutMin (max 10080) archives a box") {
		t.Fatalf("rules that are off must not be described:\n%s", off)
	}
}

// Claude Code shows only the first 2048 characters of an MCP tool description (the default of CLAUDE_CODE_MAX_MCP_DESCRIPTION_LENGTH,
// counted as JS string length) and cuts the rest to "… [truncated]". Subagents do not get serverInstructions, so the tool
// description is all the guidance they have, and every tool must fit over both the local adapter
// and remote connections. sandbox_start's length depends on the idle rules: measured for prod (microVM only) local and remote, and
// for dev (which can fall back to EC2)
// through the local adapter. Dev has no users on remote connections (internal blind tests use the adapter too), so that case is
// not measured.
func TestToolDescriptionsFitTheClientLimit(t *testing.T) {
	const limit = 2048
	jsLen := func(s string) int { return len(utf16.Encode([]rune(s))) }
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	for _, headers := range []map[string]string{nil, {boxes.AgentHeader: "adapter-agent-1"}} {
		code, out := rpcWithHeaders(t, srv, "psk_good", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, headers)
		if code != http.StatusOK {
			t.Fatalf("tools/list: %d %v", code, out)
		}
		for _, raw := range out["result"].(map[string]any)["tools"].([]any) {
			tool := raw.(map[string]any)
			if n := jsLen(tool["description"].(string)); n > limit {
				t.Errorf("%s description is %d characters (local=%v), over %d: the client cuts the rest", tool["name"], n, headers != nil, limit)
			}
		}
	}
	prod := boxes.IdlePolicy{FreezeAfter: 20 * time.Minute, FrozenRetention: 24 * time.Hour, DedicatedIdleStop: time.Hour, DeviceIdleRelease: 30 * time.Minute, BackgroundBusy: 20 * time.Minute,
		URLBusy: 30 * time.Minute, DedicatedURLBusy: 8 * time.Hour, ReviewFreezeAfter: 5 * time.Minute}
	dev := prod
	dev.Dedicated = true
	// sandbox_review's description follows the freeze-after-handover setting (New(nil, ...) measures the unset version); the set version
	// must fit as well
	for name, d := range map[string]string{"prod": reviewDescription(prod), "10 minutes": reviewDescription(boxes.IdlePolicy{FreezeAfter: time.Hour, ReviewFreezeAfter: 10 * time.Minute})} {
		if n := jsLen(d); n > limit {
			t.Errorf("%s sandbox_review description is %d characters, over %d", name, n, limit)
		}
	}
	for name, d := range map[string]string{
		"prod local": startDescription(prod), "prod remote": afterFirstSentence(startDescription(prod), remoteFilesNote), "dev local": startDescription(dev),
	} {
		if n := jsLen(d); n > limit {
			t.Errorf("%s sandbox_start description is %d characters, over %d: the client cuts the rest", name, n, limit)
		}
	}
}

// sandbox_exec's description ends with facts about the box environment over both local and remote connections: root, UTC and
// locale, Chromium's minimum width, container DNS, role credentials.
func TestExecDescriptionStatesBoxRuntimeFacts(t *testing.T) {
	for _, want := range []string{"--no-sandbox", "TZ=<zone>", "--accept-lang=<lang>", "--force-device-scale-factor=0.78 --window-size=500,1082", "172.17.0.1", "-e AWS_CONTAINER_CREDENTIALS_FULL_URI -e AWS_REGION"} {
		if !strings.Contains(boxRuntimeFacts, want) {
			t.Errorf("box runtime facts lack %q", want)
		}
	}
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	for _, headers := range []map[string]string{nil, {boxes.AgentHeader: "adapter-agent-1"}} {
		_, out := rpcWithHeaders(t, srv, "psk_good", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, headers)
		found := false
		for _, raw := range out["result"].(map[string]any)["tools"].([]any) {
			tool := raw.(map[string]any)
			if tool["name"] == "sandbox_exec" {
				found = strings.HasSuffix(tool["description"].(string), boxRuntimeFacts)
			}
		}
		if !found {
			t.Errorf("sandbox_exec description (local=%v) must end with the box runtime facts", headers != nil)
		}
	}
}

// A note stays on the box's timeline where anyone opening the box sees it (including a reviewer who reads another language): the
// description must say so, and exec must also point to
// sandbox_review's clearActivity, since a box handed to an English-speaking reviewer could otherwise still carry dozens of notes in
// another language.
func TestNoteSaysWhoSeesItAndHowToClearIt(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	for _, headers := range []map[string]string{nil, {boxes.AgentHeader: "adapter-agent-1"}} {
		_, out := rpcWithHeaders(t, srv, "psk_good", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, headers)
		seen := 0
		for _, raw := range out["result"].(map[string]any)["tools"].([]any) {
			tool := raw.(map[string]any)
			props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
			switch tool["name"] {
			case "sandbox_exec", "sandbox_build":
				seen++
				desc := props["note"].(map[string]any)["description"].(string)
				if !strings.Contains(desc, "shown to everyone who opens the box") || !strings.Contains(desc, "reads another language") {
					t.Errorf("%s note (local=%v) must say everyone who opens the box sees it: %s", tool["name"], headers != nil, desc)
				}
				if tool["name"] == "sandbox_exec" && !strings.Contains(desc, "sandbox_review with clearActivity") {
					t.Errorf("sandbox_exec note must point to clearActivity: %s", desc)
				}
			case "sandbox_review":
				seen++
				desc := props["clearActivity"].(map[string]any)["description"].(string)
				if !strings.Contains(desc, "DELETE /v1/boxes/{id}/events") || !strings.Contains(desc, "cannot be undone") {
					t.Errorf("clearActivity must say what it deletes and that it cannot be undone: %s", desc)
				}
			}
		}
		if seen != 3 {
			t.Fatalf("expected sandbox_exec, sandbox_build and sandbox_review (local=%v), saw %d", headers != nil, seen)
		}
	}
}

// One connection on each of two networks, with the office one down: connectorOnline is still true (at least one is up) and
// connections lists each one;
// the start hint names the one that is down and its address; when all are down it uses the general sentence, and when all are
// online it says nothing.
func TestSummaryOfListsEachConnection(t *testing.T) {
	seen := time.Date(2026, 9, 25, 3, 0, 0, 0, time.UTC)
	v := &envs.EnvironmentView{Name: "dev", Connections: []envs.ConnectionView{
		{Name: "aws", Online: true, Sessions: 2, LastSeenAt: &seen, ConnectorVersion: "8d490ea", Endpoints: []envs.Endpoint{{Host: "api.acme.internal", Port: 8080}, {Host: "billing.acme.internal", Port: 8080}}},
		{Name: "office", Online: false, Endpoints: []envs.Endpoint{{Host: "10.20.0.15", Port: 8443}, {Host: "cache.office.lan", Port: 6379}}},
	}}
	got := summaryOf(v, []boxes.ServiceSpec{{Name: "billing.acme.internal", Port: 8080}}, false)
	if !got.ConnectorOnline || len(got.Connections) != 2 {
		t.Fatalf("summary: %+v", got)
	}
	aws, office := got.Connections[0], got.Connections[1]
	if !aws.Online || aws.Sessions != 2 || aws.ConnectorVersion != "8d490ea" || len(aws.Reachable) != 1 || aws.Reachable[0] != "api.acme.internal:8080" {
		t.Fatalf("aws, without the name the box runs itself: %+v", aws)
	}
	if office.Online || len(office.Reachable) != 2 {
		t.Fatalf("office: %+v", office)
	}
	hint := offlineHint(got)
	if !strings.Contains(hint, "office (10.20.0.15:8443, cache.office.lan:6379)") || strings.Contains(hint, "aws") {
		t.Fatalf("the hint names the offline connection only: %q", hint)
	}
	v.Connections[0].Online = false
	if hint := offlineHint(summaryOf(v, nil, false)); !strings.Contains(hint, "Its connector is offline right now") {
		t.Fatalf("all offline: %q", hint)
	}
	v.Connections[0].Online, v.Connections[1].Online = true, true
	if hint := offlineHint(summaryOf(v, nil, false)); hint != "" {
		t.Fatalf("all online: %q", hint)
	}
}

// A box without a purpose: once the conversation closes, nobody knows what it was meant to become, so sandbox_start requires goal
// and the error says what to write.
func TestStartRequiresAGoal(t *testing.T) {
	if !strings.Contains(schemaStart, `"required":["goal"]`) || !strings.Contains(schemaStart, `"goal":{"type":"string"`) {
		t.Fatal("sandbox_start schema should list goal as required")
	}
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, NewLogsForwarder("", "", "test"), "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	code, out := rpc(t, srv, "psk_good", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"sandbox_start","arguments":{"name":"退款","goal":"  "}}}`)
	if code != http.StatusOK {
		t.Fatalf("%d %v", code, out)
	}
	result, _ := out["result"].(map[string]any)
	if result["isError"] != true {
		t.Fatalf("a missing goal should return a tool error: %v", out)
	}
	b, _ := json.Marshal(result["content"])
	if !strings.Contains(string(b), "goal is required") || !strings.Contains(string(b), "sandbox_status") {
		t.Fatalf("the error should say what to write and who will read it: %s", b)
	}
}

// initialize's server name and display name follow brand; the first sentence of instructions is the canonical "first sentence for
// the AI": it talks about the row of versions handed to the person,
// not about a sandbox or a remote computer, and states that computing unrelated to building a product is not what it is for.
func TestInitializeNamesTheProductAndWhatItIsFor(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	code, out := rpc(t, srv, "psk_good", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	if code != http.StatusOK {
		t.Fatalf("initialize: %d %v", code, out)
	}
	result := out["result"].(map[string]any)
	info := result["serverInfo"].(map[string]any)
	if info["name"] != "parallelpreview" || info["title"] != "ParallelPreview" {
		t.Fatalf("serverInfo: %v", info)
	}
	instructions := result["instructions"].(string)
	first, _, _ := strings.Cut(instructions, ". ")
	if !strings.HasPrefix(first, "ParallelPreview is for developing a product and handing the person versions in one row on the web") ||
		!strings.Contains(first, "computing unrelated to developing a product is not what it is for") {
		t.Fatalf("first sentence: %s", first)
	}
	for _, banned := range []string{"sandbox", "box", "VM", "remote computer", "cloud machine", "Linux"} {
		if strings.Contains(first, banned) {
			t.Errorf("the first sentence mentions %q: %s", banned, first)
		}
	}
}

// Each tool's first sentence says what it does in the loop (build and check a version, hand it to the person to use, talk and
// circle), without describing the box as a remote computer.
func TestToolOpeningsDescribeTheWorkNotAMachine(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	for _, headers := range []map[string]string{nil, {boxes.AgentHeader: "adapter-agent-1"}} {
		_, out := rpcWithHeaders(t, srv, "psk_good", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, headers)
		for _, raw := range out["result"].(map[string]any)["tools"].([]any) {
			tool := raw.(map[string]any)
			name := tool["name"].(string)
			if strings.HasPrefix(name, "logs_") {
				continue
			}
			first, _, _ := strings.Cut(strings.TrimPrefix(tool["description"].(string), getPullFirst), ". ")
			for _, banned := range []string{"remote", "Linux", "VM", "machine", "computer for"} {
				if strings.Contains(first, banned) {
					t.Errorf("%s (local=%v) opens with %q: %s", name, headers != nil, banned, first)
				}
			}
		}
	}
	if d := startDescription(boxes.IdlePolicy{}); !strings.HasPrefix(d, "Start the environment where one piece of work's version is built and checked before the person uses it. ") {
		t.Errorf("sandbox_start opens with what the box is for: %s", d)
	}
	if !strings.HasPrefix(reviewDescriptionBody, "Hand the person the version you built and checked: it joins the row of versions in their app") {
		t.Errorf("sandbox_review opens with the row the version joins: %s", reviewDescriptionBody)
	}
	if got := afterFirstSentence("One. Two.", "Note. "); got != "One. Note. Two." {
		t.Errorf("afterFirstSentence: %q", got)
	}
}

// Clients keep about the first 2,048 characters of the instructions: drafts, working versions, links that can be sent on and
// feedback coming back to this conversation have to be in there.
func TestInstructionsLeadWithWhatPeopleCanOpen(t *testing.T) {
	kept := string(utf16.Decode(utf16.Encode([]rune(serverInstructions))[:2048]))
	for _, want := range []string{"sandbox_draft draws a blueprint, sketch, wireframe or mockup", "藍圖", "appUrl", "sandbox_review hands over a working version", "shareUrl", "anyone they send it to", "says who sent it"} {
		if !strings.Contains(kept, want) {
			t.Errorf("the first 2,048 characters of the instructions should have %q", want)
		}
	}
}

// Finished boxes must be wrapped up: initialize instructions ask the agent to hand over or stop, and tell an agent taking over to
// check sandbox_status first.
func TestInstructionsAskAgentsToFinishTheirBoxes(t *testing.T) {
	for _, want := range []string{"goal", "sandbox_review", "sandbox_stop", "lists only what waits for them", "sandbox_status", "steps[]", "thisConversation", "sandbox_feedback"} {
		if !strings.Contains(serverInstructions, want) {
			t.Errorf("instructions should mention %s", want)
		}
	}
}

// All feedback is finished in this conversation, never in another session: the rule lives in SKILL.md, and on the server side,
// when feedback reaches the AI,
// fromHuman carries the reason alongside (the person sends from a phone and cannot start another session), sandbox_review's
// description says the report comes back to this conversation, and if the report is not delivered both are removed.
func TestFeedbackIsFinishedInThisConversation(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	_, out := rpc(t, srv, "psk_good", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	desc := map[string]string{}
	for _, raw := range out["result"].(map[string]any)["tools"].([]any) {
		tool := raw.(map[string]any)
		desc[tool["name"].(string)] = tool["description"].(string)
	}
	if !strings.Contains(desc["sandbox_review"], "cannot start another session") {
		t.Errorf("sandbox_review's description should say the report comes back to this conversation and the person cannot start another session: %s", desc["sandbox_review"])
	}
	if !strings.Contains(feedbackStaysHere, "another session") || !strings.Contains(feedbackStaysHere, "belongs to this conversation") ||
		!strings.Contains(feedbackStaysHere, "Done with this") || !strings.Contains(feedbackStaysHere, "passed: true") {
		t.Errorf("the text attached to feedback should say all of it belongs to this conversation: %s", feedbackStaysHere)
	}
	payload := map[string]any{"ok": true}
	attachFromHuman(payload, []string{"這裡不要有這條線"})
	if payload["feedbackHandling"] != feedbackStaysHere {
		t.Errorf("fromHuman should carry how to handle it: %v", payload)
	}
	detachFromHuman(payload)
	if _, ok := payload["feedbackHandling"]; ok || payload["fromHuman"] != nil {
		t.Errorf("if the report is not delivered, remove both: %v", payload)
	}
}

// Handover feedback comes from the person who just used that version: the draft tool's description and the instructions both say
// it goes to that product's next version, and back to a draft only when one is asked for.
func TestReviewFeedbackGoesToTheNextBuild(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	_, out := rpc(t, srv, "psk_good", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	draft := ""
	for _, raw := range out["result"].(map[string]any)["tools"].([]any) {
		if tool := raw.(map[string]any); tool["name"] == "sandbox_draft" {
			draft = tool["description"].(string)
		}
	}
	if !strings.Contains(draft, "feedback from sandbox_review gets the next build, not a draft") {
		t.Errorf("sandbox_draft's description should say handover feedback goes to the next build, not a draft: %s", draft)
	}
	if !strings.Contains(serverInstructions, "feedback on a version handed over with sandbox_review goes to the next version of that build") ||
		!strings.Contains(serverInstructions, "back to a draft only when the person asks for one") {
		t.Errorf("instructions should say handover feedback goes to that product's next version: %s", serverInstructions)
	}
}

// The Claude connector directory and the OpenAI directory reject metadata that directs the model (calling tools the user did not ask
// for, reading behavior instructions from outside, interfering with other tools):
// instructions, tool descriptions and parameter descriptions only describe function and timing; behavior rules live in SKILL.md.
// This blocks phrasings that could be taken for prompt injection.
func TestDiscoveryMetadataDescribesInsteadOfDirecting(t *testing.T) {
	banned := []string{"Never propose", "ask the person", "is yours to finish", "ToolSearch", "Guide for every", "skill/SKILL.md",
		"hard rule", "strictly forbidden", "no excuse", "Never choose", "Always include", "never in another session", "Finish every box", "Give every sandbox_start"}
	for _, b := range banned {
		if strings.Contains(serverInstructions, b) {
			t.Errorf("instructions still contain a directive phrase %q", b)
		}
	}
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	for _, headers := range []map[string]string{nil, {boxes.AgentHeader: "adapter-agent-1"}} {
		_, out := rpcWithHeaders(t, srv, "psk_good", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, headers)
		for _, raw := range out["result"].(map[string]any)["tools"].([]any) {
			tool := raw.(map[string]any)
			b, _ := json.Marshal(tool)
			for _, phrase := range banned {
				if strings.Contains(string(b), phrase) {
					t.Errorf("%s description still contains a directive phrase %q", tool["name"], phrase)
				}
			}
		}
	}
}

func TestReadyTabLabelMatchesTheAppInTheAccountLanguage(t *testing.T) {
	for language, want := range map[string]string{
		"":        "Ready for you",
		"en":      "Ready for you",
		"zh-Hant": `"待驗收" (Ready for you)`,
		"ja":      `"確認待ち" (Ready for you)`,
	} {
		if got := readyTabLabel(language); got != want {
			t.Errorf("readyTabLabel(%q) = %q, want %q", language, got, want)
		}
	}
}

// idleTimeoutMin is capped at 7 days: the schema states the cap and what it governs, but sets no JSON maximum (the server uses the
// cap instead and returns a note, rather than rejecting the call).
// sandbox_get/sandbox_pull say transferred files are kept only about a day, and pulling a folder puts its contents directly into localPath.
func TestIdleTimeoutCapAndHandOffAreDescribed(t *testing.T) {
	var s struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal([]byte(schemaStart), &s); err != nil {
		t.Fatal(err)
	}
	idle := s.Properties["idleTimeoutMin"]
	desc, _ := idle["description"].(string)
	if !strings.Contains(desc, "At most 10080 (7 days)") || !strings.Contains(desc, "frozen or not") {
		t.Errorf("idleTimeoutMin description must state the cap and what it stops: %q", desc)
	}
	if _, ok := idle["maximum"]; ok {
		t.Error("idleTimeoutMin must not carry a JSON maximum: over-limit values are capped, not rejected")
	}
	if !strings.Contains(schemaPull, "the directory that receives the directory's contents") {
		t.Error("sandbox_pull localPath must say a directory's contents go straight into it")
	}
}

// path/dest describe the form relative to /work and also accept absolute paths starting with /work (agents write absolute paths in
// sandbox_exec);
// get/pull also accept /tmp/ and /dev/shm/; sync's dest does not.
func TestFilePathsAreDescribed(t *testing.T) {
	prop := func(schema, name string) string {
		var s struct {
			Properties map[string]map[string]any `json:"properties"`
		}
		if err := json.Unmarshal([]byte(schema), &s); err != nil {
			t.Fatal(err)
		}
		desc, _ := s.Properties[name]["description"].(string)
		return desc
	}
	for name, desc := range map[string]string{
		"sandbox_get path":  prop(schemaGet, "path"),
		"sandbox_pull path": prop(schemaPull, "path"),
		"sandbox_sync dest": prop(schemaSync, "dest"),
	} {
		if !strings.Contains(desc, "/work/") || !strings.Contains(desc, "absolute /work/") {
			t.Errorf("%s must show the path relative to /work and say an absolute /work path works too: %q", name, desc)
		}
		if wantTmp := name != "sandbox_sync dest"; strings.Contains(desc, "/tmp/") != wantTmp {
			t.Errorf("%s: /tmp/ mentioned=%v, want %v: %q", name, !wantTmp, wantTmp, desc)
		}
	}
}

// sandbox_get: with the local adapter, the description's first sentence points to sandbox_pull (agents kept fetching the URL and
// curling it themselves); over remote connections that sentence is removed.
// Folder results add a sentence on how to get them locally, and files still being written while packing are called out.
func TestGetLeadsWithPullAndNotesDirectories(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	for _, headers := range []map[string]string{nil, {boxes.AgentHeader: "adapter-agent-1"}} {
		_, out := rpcWithHeaders(t, srv, "psk_good", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, headers)
		for _, raw := range out["result"].(map[string]any)["tools"].([]any) {
			tool := raw.(map[string]any)
			if tool["name"] != "sandbox_get" {
				continue
			}
			desc := tool["description"].(string)
			if local := headers != nil; local != strings.HasPrefix(desc, getPullFirst) {
				t.Errorf("local=%v: sandbox_get must lead with sandbox_pull only for the adapter: %q", local, desc)
			}
			if !strings.HasPrefix(strings.TrimPrefix(desc, getPullFirst), "Download files or directories") {
				t.Errorf("sandbox_get description lost its own first sentence: %q", desc)
			}
		}
	}
	dir := boxes.Download{Archive: true, ChangedWhileReading: []string{"shots/a.png"}}
	if got := getNote(dir, true); !strings.Contains(got, "call sandbox_pull with the same path and a localPath") || !strings.Contains(got, "1 files were still being written") || !strings.Contains(got, "shots/a.png") {
		t.Errorf("local directory note: %q", got)
	}
	if got := getNote(dir, false); strings.Contains(got, "sandbox_pull") || !strings.Contains(got, "tar -xzf") {
		t.Errorf("remote directory note must not point at sandbox_pull: %q", got)
	}
	if got := getNote(boxes.Download{}, true); got != "" {
		t.Errorf("a plain file needs no note: %q", got)
	}
}

// sandbox_build dir/out need relative path examples (agents passed /work/... and were rejected, with no example in the description).
func TestBuildSchemaShowsRelativeExamples(t *testing.T) {
	var sc struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal([]byte(schemaBuild), &sc); err != nil {
		t.Fatal(err)
	}
	if d, _ := sc.Properties["dir"]["description"].(string); !strings.Contains(d, "app for /work/app") {
		t.Errorf("dir needs an example: %q", d)
	}
	if d, _ := sc.Properties["out"]["description"].(string); !strings.Contains(d, `["dist"]`) || !strings.Contains(d, "relative to dir") {
		t.Errorf("out needs an example relative to dir: %q", d)
	}
}
