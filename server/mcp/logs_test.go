package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// remoteLogsSearchSchema is the logs_search parameters from the fake log service: control must pass them to the AI unchanged
// (additionalProperties included).
const remoteLogsSearchSchema = `{"type":"object","required":["project"],"additionalProperties":false,"properties":{"project":{"type":"string","description":"remote project field"},"since":{"type":"string"}}}`

// fakeLogService is the log service's /mcp: it accepts only the service token plus an owner, records each request's headers,
// and returns 503 when down is set.
type fakeLogService struct {
	mu      sync.Mutex
	headers []http.Header
	down    bool
	srv     *httptest.Server
}

func newFakeLogService(t *testing.T) *fakeLogService {
	t.Helper()
	f := &fakeLogService{}
	m := server.NewMCPServer("log-service", "test", server.WithToolCapabilities(false))
	m.AddTool(mcp.NewToolWithRawSchema("logs_search", "Search logs, as the log service describes it.", json.RawMessage(remoteLogsSearchSchema)),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("rows for " + req.GetString("project", "")), nil
		})
	m.AddTool(mcp.NewTool("logs_errors", mcp.WithDescription("Errors, from the log service."), mcp.WithString("project", mcp.Required())), nil)
	m.AddTool(mcp.NewTool("logs_tail", mcp.WithDescription("Tail, from the log service."), mcp.WithString("project", mcp.Required())), nil)
	m.AddTool(mcp.NewTool("apps_admin", mcp.WithDescription("Not one of the forwarded tools.")), nil)
	h := server.NewStreamableHTTPServer(m, server.WithStateLess(true))
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.headers = append(f.headers, r.Header.Clone())
		down := f.down
		f.mu.Unlock()
		if down {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("X-Log-Service-Token") != "service-token" || r.Header.Get("X-Owner") == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeLogService) setDown(down bool) {
	f.mu.Lock()
	f.down = down
	f.mu.Unlock()
}

func (f *fakeLogService) seen() []http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]http.Header(nil), f.headers...)
}

// newLogsServer is a control MCP wired to the log service; t1 is linked to member dev:7, t2 is not linked.
func newLogsServer(t *testing.T, fwd *LogsForwarder) *httptest.Server {
	t.Helper()
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{
		"psk_good":    {TenantID: "t1", Plan: "free"},
		"psk_unbound": {TenantID: "t2", Plan: "free"},
	}}, fwd, "test")
	s.member = func(_ context.Context, tenantID string) (string, error) {
		if tenantID == "t1" {
			return "dev:7", nil
		}
		return "", nil
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return srv
}

func listedTools(t *testing.T, srv *httptest.Server, key string) map[string]map[string]any {
	t.Helper()
	code, out := rpc(t, srv, key, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	if code != http.StatusOK {
		t.Fatalf("tools/list: %d %v", code, out)
	}
	tools := map[string]map[string]any{}
	for _, raw := range out["result"].(map[string]any)["tools"].([]any) {
		m := raw.(map[string]any)
		tools[m["name"].(string)] = m
	}
	return tools
}

func waitLogToolsIdle(t *testing.T, f *LogsForwarder) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		idle := f.inflight == nil
		f.mu.Unlock()
		if idle {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("fetching the tool list never finished")
}

// The logs_* names, descriptions and parameters are the ones from the log service's tools/list, placed in control's list as they are;
// titles and read-only hints are control's own; the log service's other tools are not listed.
func TestLogsToolsComeFromLogService(t *testing.T) {
	logSvc := newFakeLogService(t)
	srv := newLogsServer(t, NewLogsForwarder(logSvc.srv.URL, "service-token", "test"))
	tools := listedTools(t, srv, "psk_good")
	search := tools["logs_search"]
	if search == nil || tools["logs_errors"] == nil || tools["logs_tail"] == nil {
		t.Fatalf("all three logs_* tools should be listed: %v", tools)
	}
	if tools["apps_admin"] != nil {
		t.Fatal("the log service's other tools are not forwarded")
	}
	if search["description"] != "Search logs, as the log service describes it." {
		t.Fatalf("description should be the log service's: %v", search["description"])
	}
	got, _ := json.Marshal(search["inputSchema"])
	var want, have any
	_ = json.Unmarshal([]byte(remoteLogsSearchSchema), &want)
	_ = json.Unmarshal(got, &have)
	wantJSON, _ := json.Marshal(want)
	haveJSON, _ := json.Marshal(have)
	if string(wantJSON) != string(haveJSON) {
		t.Fatalf("parameters should be unchanged:\n got %s\nwant %s", haveJSON, wantJSON)
	}
	annotations := search["annotations"].(map[string]any)
	if annotations["title"] != "Search client logs" || annotations["readOnlyHint"] != true || annotations["destructiveHint"] != false {
		t.Fatalf("title and read-only hint come from control: %v", annotations)
	}
	for _, h := range logSvc.seen() {
		if h.Get("X-Log-Service-Token") != "service-token" || h.Get("X-Owner") != "dev:7" {
			t.Fatalf("listing tools also sends the service token and owner: %v", h)
		}
	}
}

// Forwarding logs_* sends X-Log-Service-Token and X-Owner (the linked member ID as is), and none of ParallelPreview's internal headers.
func TestLogsToolCallSendsServiceTokenAndOwner(t *testing.T) {
	logSvc := newFakeLogService(t)
	srv := newLogsServer(t, NewLogsForwarder(logSvc.srv.URL, "service-token", "test"))
	code, out := rpc(t, srv, "psk_good", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"logs_search","arguments":{"project":"prj_1"}}}`)
	if code != http.StatusOK {
		t.Fatalf("%d %v", code, out)
	}
	result, _ := out["result"].(map[string]any)
	if result["isError"] == true || !strings.Contains(mustString(t, result), "rows for prj_1") {
		t.Fatalf("should get the log service's result: %v", out)
	}
	seen := logSvc.seen()
	if len(seen) == 0 {
		t.Fatal("the log service was not called")
	}
	for _, h := range seen {
		if h.Get("X-Log-Service-Token") != "service-token" || h.Get("X-Owner") != "dev:7" {
			t.Fatalf("wrong headers: %v", h)
		}
		for _, name := range []string{"X-Internal-Token", "X-Tenant", "X-Tenant-Plan"} {
			if h.Get(name) != "" {
				t.Fatalf("must not send %s: %v", name, h)
			}
		}
	}
}

// Tenant not linked to a member: return a clear error and never send an empty owner (the log service receives no request).
func TestLogsToolCallWithoutMember(t *testing.T) {
	logSvc := newFakeLogService(t)
	srv := newLogsServer(t, NewLogsForwarder(logSvc.srv.URL, "service-token", "test"))
	_, out := rpc(t, srv, "psk_unbound", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"logs_search","arguments":{"project":"prj_1"}}}`)
	result, _ := out["result"].(map[string]any)
	if result["isError"] != true || !strings.Contains(mustString(t, result), "not linked to a member account") {
		t.Fatalf("an unlinked tenant should get a clear error: %v", out)
	}
	if n := len(logSvc.seen()); n != 0 {
		t.Fatalf("an unlinked tenant must not reach the log service: %d", n)
	}
}

// The list is cached for a few minutes; once stale, the previous one is used if the log service fails; if it was never fetched,
// logs_* are not listed and calling one returns a clear error.
func TestLogsToolsCacheAndFallback(t *testing.T) {
	logSvc := newFakeLogService(t)
	fwd := NewLogsForwarder(logSvc.srv.URL, "service-token", "test")
	now := time.Now()
	fwd.now = func() time.Time { return now }
	owner := func() string { return "dev:7" }
	ctx := context.Background()

	if got := fwd.Tools(ctx, owner); len(got) != 3 {
		t.Fatalf("the first call should fetch all three right away: %v", got)
	}
	calls := len(logSvc.seen())
	if got := fwd.Tools(ctx, owner); len(got) != 3 || len(logSvc.seen()) != calls {
		t.Fatalf("no log service calls within the cache time: %d → %d", calls, len(logSvc.seen()))
	}

	logSvc.setDown(true)
	now = now.Add(logToolsTTL + time.Second)
	if got := fwd.Tools(ctx, owner); len(got) != 3 {
		t.Fatalf("once stale, return the previous list first: %v", got)
	}
	waitLogToolsIdle(t, fwd)
	if got := fwd.Tools(ctx, owner); len(got) != 3 || got[0].Description == "" {
		t.Fatalf("on failure, use the previously fetched list: %v", got)
	}

	never := newFakeLogService(t)
	never.setDown(true)
	srv := newLogsServer(t, NewLogsForwarder(never.srv.URL, "service-token", "test"))
	tools := listedTools(t, srv, "psk_good")
	for name := range logToolNames {
		if tools[name] != nil {
			t.Fatalf("%s is not listed when the log service's list was never fetched", name)
		}
	}
	if tools["sandbox_start"] == nil {
		t.Fatal("other tools are still listed")
	}
	_, out := rpc(t, srv, "psk_good", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"logs_errors","arguments":{"project":"prj_1"}}}`)
	result, _ := out["result"].(map[string]any)
	if result["isError"] != true || !strings.Contains(mustString(t, result), "log service") {
		t.Fatalf("calling it should return a clear error: %v", out)
	}
}

func mustString(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
