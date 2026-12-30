package mcp

import (
	"bytes"
	"context"
	"log"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/parallel-preview/parallelpreview/server/boxes"
)

func TestRemoteEntry(t *testing.T) {
	const safari = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Safari/605.1.15"
	const codexRuntime = "openai-mcp/1.0.0 (Codex)"
	openAI := []string{"openai/locale", "openai/userAgent"}
	runtimeMeta := []string{"callId", "itemId", "openai/organization", "openai/request_id", "openai/session", "openai/subject", "openai/userLocation", "sessionId", "windowId"}
	tracedMeta := append([]string{"traceparent", "tracestate"}, runtimeMeta...)
	const chatGPTSession, codexThread = "6b000001-1c60-83ee-8969-0123456789ab", "01a1fe6b-2184-7a60-baad-c0e080b25791"
	cases := []struct {
		name string
		in   remoteCaller
		want string
	}{
		{"ChatGPT web", remoteCaller{UserAgent: "openai-mcp/1.0.0", HostAgent: safari, MetaKeys: openAI}, "chatgpt-web"},
		{"ChatGPT iPhone", remoteCaller{UserAgent: "openai-mcp/1.0.0", HostAgent: "Mozilla/5.0 (iPhone; CPU iPhone OS 18_7 like Mac OS X)", MetaKeys: openAI}, "chatgpt-ios"},
		{"ChatGPT Android", remoteCaller{UserAgent: "openai-mcp/1.0.0", HostAgent: "Mozilla/5.0 (Linux; Android 15; Pixel 9)", MetaKeys: openAI}, "chatgpt-android"},
		{"ChatGPT desktop", remoteCaller{UserAgent: "openai-mcp/1.0.0", HostAgent: "Mozilla/5.0 (Macintosh) ChatGPT/26.1111 Electron/40.0", MetaKeys: openAI}, "chatgpt-desktop"},
		{"ChatGPT without a device", remoteCaller{UserAgent: "openai-mcp/1.0.0", MetaKeys: []string{"openai/locale"}}, "chatgpt-unknown"},
		{"initialize with only a UA", remoteCaller{UserAgent: "openai-mcp/1.0.0"}, "chatgpt-unknown"},
		{"Codex in the desktop app: _meta", remoteCaller{UserAgent: "openai-mcp/1.0.0", MetaKeys: []string{"_codex_apps", "openai/locale"}}, "codex"},
		{"Codex through the plugin", remoteCaller{UserAgent: codexRuntime, MetaKeys: runtimeMeta, SessionID: codexThread}, "codex"},
		{"Codex through the plugin, traced", remoteCaller{UserAgent: codexRuntime, MetaKeys: tracedMeta, SessionID: strings.ToUpper(codexThread)}, "codex"},
		{"ChatGPT thinking, on the Codex runtime", remoteCaller{UserAgent: codexRuntime, MetaKeys: tracedMeta, SessionID: chatGPTSession}, "chatgpt-unknown"},
		{"ChatGPT thinking, not traced", remoteCaller{UserAgent: codexRuntime, MetaKeys: runtimeMeta, SessionID: chatGPTSession}, "chatgpt-unknown"},
		{"ChatGPT in the Codex app's browser", remoteCaller{UserAgent: "openai-mcp/1.0.0", HostAgent: "CodexBrowser Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/159.0.0.0", MetaKeys: openAI}, "chatgpt-web"},
		{"Codex runtime, initialize carries no conversation", remoteCaller{UserAgent: codexRuntime, Client: "openai-mcp (Codex)"}, "codex"},
		{"Codex CLI direct", remoteCaller{UserAgent: "codex_cli_rs/0.169.0 (Mac OS 26.0; arm64)"}, "codex"},
		{"Codex initialize", remoteCaller{Client: "codex-mcp-client"}, "codex"},
		{"Claude web", remoteCaller{UserAgent: "Claude-User/1.0", Client: "claude-ai"}, "claude-web"},
		{"other client by clientInfo", remoteCaller{UserAgent: "node", Client: "Toffu Agent"}, "other:toffu-agent"},
		{"other client by UA", remoteCaller{UserAgent: "python-httpx/0.28.1"}, "other:python-httpx"},
		{"nothing sent", remoteCaller{}, "unknown"},
	}
	for _, c := range cases {
		if got := remoteEntry(c.in); got != c.want {
			t.Errorf("%s: entry %q, want %q", c.name, got, c.want)
		}
	}
}

func TestEntryValueDropsControlCharactersAndCaps(t *testing.T) {
	if got := entryValue(" a\nb\tc\x00 "); got != "abc" {
		t.Fatalf("control characters not removed: %q", got)
	}
	if got := []rune(entryValue(strings.Repeat("字", entryValueMax+50))); len(got) != entryValueMax {
		t.Fatalf("not capped: %d", len(got))
	}
}

// Remote initialize and tool calls each leave one line; _meta keeps only field names so user identifiers stay out
// of the log. Calls through the local adapter aren't logged.
func TestEntryLogLines(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"test_key": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"openai-mcp","version":"1.0.0"}}}`
	const call = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sandbox_list","arguments":{},"_meta":{"openai/userAgent":"Mozilla/5.0 (iPhone; CPU iPhone OS 18_7 like Mac OS X)","openai/subject":"secret-subject-id","openai/session":"secret-session-id"}}}`
	conv := boxes.ConversationIDFrom(boxes.WithRemoteConversation(context.Background(), "secret-session-id"))

	rpcWithHeaders(t, srv, "test_key", initialize, map[string]string{"User-Agent": "openai-mcp/1.0.0"})
	rpcWithHeaders(t, srv, "test_key", call, map[string]string{"User-Agent": "openai-mcp/1.0.0"})
	out := buf.String()
	for _, want := range []string{
		`[mcp-entry] initialize entry=chatgpt-unknown tenant=t1 client="openai-mcp" version="1.0.0" protocol="2025-06-18" ua="openai-mcp/1.0.0"`,
		`[mcp-entry] call entry=chatgpt-ios tenant=t1 tool=sandbox_list conv=` + conv[len(conv)-8:] + ` session=- ua="openai-mcp/1.0.0"`,
		`meta="openai/session,openai/subject,openai/userAgent"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("log is missing %s:\n%s", want, out)
		}
	}
	for _, secret := range []string{"secret-subject-id", "secret-session-id"} {
		if strings.Contains(out, secret) {
			t.Fatalf("a user identifier got into the log (%s):\n%s", secret, out)
		}
	}

	buf.Reset()
	rpcWithHeaders(t, srv, "test_key", call, map[string]string{"X-Psbx-Client": "claude-code/2.1.309"})
	if strings.Contains(buf.String(), "[mcp-entry]") {
		t.Fatalf("calls through the local adapter should not be logged:\n%s", buf.String())
	}

	// On the Codex runtime the log says which kind of conversation id came, without the id
	for id, want := range map[string]string{
		"6b000001-1c60-83ee-8969-0123456789ab": `entry=chatgpt-unknown tenant=t1 tool=sandbox_list conv=- session=other ua="openai-mcp/1.0.0 (Codex)"`,
		"01a1fe6b-2184-7a60-baad-c0e080b25791": `entry=codex tenant=t1 tool=sandbox_list conv=- session=codex-thread ua="openai-mcp/1.0.0 (Codex)"`,
	} {
		buf.Reset()
		rpcWithHeaders(t, srv, "test_key", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sandbox_list","arguments":{},"_meta":{"openai/subject":"s","sessionId":"`+id+`"}}}`,
			map[string]string{"User-Agent": "openai-mcp/1.0.0 (Codex)"})
		if out := buf.String(); !strings.Contains(out, want) || strings.Contains(out, id) {
			t.Fatalf("log should have %s and not the id:\n%s", want, out)
		}
	}
}

// A remote client without X-Psbx-Agent: the tool's context carries the host's conversation id (a hash of
// openai/session), which designs use to identify the conversation; the local adapter, which sends an agent id,
// keeps using the agent id.
func TestWithHostConversation(t *testing.T) {
	var got string
	next := withHostConversation(func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		got = boxes.ConversationIDFrom(ctx)
		return nil, nil
	})
	call := func(ctx context.Context, meta map[string]any) string {
		t.Helper()
		req := mcp.CallToolRequest{}
		if meta != nil {
			req.Params.Meta = &mcp.Meta{AdditionalFields: meta}
		}
		got = "unset"
		if _, err := next(ctx, req); err != nil {
			t.Fatal(err)
		}
		return got
	}
	a := call(context.Background(), map[string]any{"openai/session": "conversation-a"})
	if !strings.HasPrefix(a, "conv-") || strings.Contains(a, "conversation-a") {
		t.Fatalf("the conversation id should be hashed: %q", a)
	}
	if again := call(context.Background(), map[string]any{"openai/session": "conversation-a"}); again != a {
		t.Fatalf("the same conversation should get the same id: %q %q", a, again)
	}
	if b := call(context.Background(), map[string]any{"openai/session": "conversation-b"}); b == a {
		t.Fatalf("different conversations got the same id: %q", b)
	}
	if none := call(context.Background(), nil); none != "" {
		t.Fatalf("no conversation id sent: %q", none)
	}
	if agent := call(boxes.WithAgentID(context.Background(), "adapter-1"), map[string]any{"openai/session": "conversation-a"}); agent != "adapter-1" {
		t.Fatalf("a call with an agent id should keep using the agent id: %q", agent)
	}
}
