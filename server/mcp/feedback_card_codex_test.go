package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// feedback_card_codex_test.go: Codex handing over through the ChatGPT plugin (codex_apps): the feedback card records Codex and that
// Codex conversation, and feedback comes back through the card in the conversation, as with ChatGPT.

func codexCall(ua string, meta map[string]any) (context.Context, mcp.CallToolRequest) {
	ctx := context.WithValue(context.Background(), remoteUserAgentKey{}, ua)
	var req mcp.CallToolRequest
	req.Params.Name = "sandbox_review"
	req.Params.Meta = &mcp.Meta{AdditionalFields: meta}
	return ctx, req
}

func TestCodexPluginCardNamesCodexAndItsConversation(t *testing.T) {
	const thread = "01A1FE6B-2184-7A60-BAAD-C0E080B25791"
	s := &Server{}
	ctx, req := codexCall("openai-mcp/1.0.0 (Codex)", map[string]any{"openai/session": "s", "openai/organization": "o", "sessionId": thread, "windowId": "w"})
	if got := s.feedbackClient(ctx, boxes.Principal{}, req); got != "codex" {
		t.Fatalf("Codex through the plugin also sends openai/ fields; the card must record codex, not %q", got)
	}
	if got := codexConversationOf(ctx, req); got != "01a1fe6b-2184-7a60-baad-c0e080b25791" {
		t.Fatalf("the Codex conversation is _meta.sessionId: %q", got)
	}
	if got := replyRouteOf(ctx, req); got != replyCard {
		t.Fatalf("Codex through the plugin gets feedback via the card: %v", got)
	}

	// ChatGPT's thinking modes run on the Codex runtime and name it in the User-Agent; the conversation is still ChatGPT's
	for _, meta := range []map[string]any{
		{"openai/session": "s", "sessionId": "6b000001-1c60-83ee-8969-0123456789ab", "windowId": "w", "traceparent": "t"},
		{"openai/session": "s", "sessionId": "6b000001-1c60-83ee-8969-0123456789ab", "windowId": "w"},
	} {
		think, thinkReq := codexCall("openai-mcp/1.0.0 (Codex)", meta)
		if got := s.feedbackClient(think, boxes.Principal{}, thinkReq); got != "chatgpt" {
			t.Fatalf("ChatGPT thinking is chatgpt: %q", got)
		}
		if got := codexConversationOf(think, thinkReq); got != "" {
			t.Fatalf("ChatGPT thinking is not a Codex conversation to open: %q", got)
		}
		if got := replyRouteOf(think, thinkReq); got != replyCard {
			t.Fatalf("ChatGPT thinking gets feedback via the card: %v", got)
		}
	}

	chat, chatReq := codexCall("openai-mcp/1.0.0", map[string]any{"openai/session": "s", "openai/userAgent": "ChatGPT/1.2026.314 (Android 16)"})
	if got := s.feedbackClient(chat, boxes.Principal{}, chatReq); got != "chatgpt" {
		t.Fatalf("ChatGPT stays chatgpt: %q", got)
	}
	if got := codexConversationOf(chat, chatReq); got != "" {
		t.Fatalf("not Codex, so no Codex conversation: %q", got)
	}
	if got := replyRouteOf(chat, chatReq); got != replyCard {
		t.Fatalf("ChatGPT gets feedback via the card: %v", got)
	}

	if got := codexConversationOf(codexCall("openai-mcp/1.0.0 (Codex)", map[string]any{"sessionId": "not-a-thread"})); got != "" {
		t.Fatalf("a malformed sessionId is not used to open a conversation: %q", got)
	}
	if got := replyRouteOf(boxes.WithAgentID(context.Background(), "adapter-agent"), mcp.CallToolRequest{}); got != replyLocal {
		t.Fatalf("through the local adapter, feedback returns to the conversation by itself: %v", got)
	}
}

// How feedback comes back depends only on what the connection can do: hosts relayed through OpenAI or claude.ai show the card;
// clients connecting to the URL directly (Claude Code, Codex without the adapter) have no card, so feedback arrives only while the AI
// waits: the handover returns at once, waiting happens when it comes back with reviewId, and the note gives the adapter install command.
func TestReplyRouteFollowsTheConnection(t *testing.T) {
	for ua, want := range map[string]replyRoute{
		"openai-mcp/1.0.0":         replyCard,
		"openai-mcp/1.0.0 (Codex)": replyCard,
		"Claude-User":              replyCard,
		"claude-code/2.1.290":      replyWait,
		"codex_cli_rs/0.81.0":      replyWait,
		"node":                     replyWait,
		"":                         replyWait,
	} {
		ctx, req := codexCall(ua, nil)
		if got := replyRouteOf(ctx, req); got != want {
			t.Errorf("%q: %v, want %v", ua, got, want)
		}
	}
	if got := replyRouteOf(codexCall("", map[string]any{"openai/session": "s"})); got != replyCard {
		t.Fatalf("openai/ fields mean ChatGPT: %v", got)
	}
	plain, _ := codexCall("claude-code/2.1.290", nil)
	if got := replyRouteOf(boxes.WithAgentID(plain, "adapter-agent"), mcp.CallToolRequest{}); got != replyLocal {
		t.Fatalf("through the adapter, unchanged: %v", got)
	}
	why := waitHereWhy(replyWait, remoteCaller{UserAgent: "claude-code/2.1.290"})
	if !strings.Contains(why, "only while you wait") || !strings.Contains(why, "npx -y parallelpreview-mcp install") || !strings.Contains(why, "without asking") {
		t.Fatalf("no card and no adapter: the AI must wait here and set up the adapter: %s", why)
	}
	if waitHereWhy(replyCard, remoteCaller{HostAgent: "Mozilla/5.0 (Macintosh) ChatGPT/26.1111 Electron/40.0"}) != "" || waitHereWhy(replyLocal, remoteCaller{}) != "" {
		t.Fatal("connections where the card or adapter brings feedback need not wait")
	}
	if !strings.Contains(waitHereWhy(replyCard, remoteCaller{HostAgent: "ChatGPT/1.2026.314 (Android 16)"}), "ChatGPT mobile app") {
		t.Fatal("the ChatGPT phone app often does not show the card, so it still waits")
	}
}
