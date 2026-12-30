package mcp

import (
	"context"
	"log"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// entry.go — logs which entry point each remote call came from (web, mobile app, desktop app...).
// Whether feedback gets back depends on the connection: calls through the local adapter have their own hook,
// while direct cloud connections (ChatGPT web, mobile and desktop apps, Codex using a marketplace plugin in the
// desktop app) rely only on the feedback card in the conversation, so delivery rates must be counted per entry
// point. In stateless mode tools/call can't see the clientInfo reported by initialize, so initialize and every
// tool call each log one [mcp-entry] line with the raw values kept: if an entry point is misclassified it can be
// recomputed from the logs.

// entryValueMax is the longest a raw value is kept in the log.
const entryValueMax = 200

// remoteUserAgentKey holds this request's HTTP User-Agent in the context.
type remoteUserAgentKey struct{}

func remoteUserAgentOf(ctx context.Context) string {
	ua, _ := ctx.Value(remoteUserAgentKey{}).(string)
	return ua
}

// remoteCaller holds the raw values useful for telling the entry point.
type remoteCaller struct {
	UserAgent string   // HTTP User-Agent: the client itself when direct, the relaying layer when relayed by OpenAI
	HostAgent string   // openai/userAgent from the tool call's _meta: the device the person is using
	Client    string   // clientInfo.name reported by initialize
	MetaKeys  []string // field names in the tool call's _meta (names only; values may be user identifiers)
	SessionID string   // sessionId from the tool call's _meta: the conversation, as named by the Codex runtime (codexSessionKey)
}

// codexSessionKey is the conversation id the Codex runtime puts in every tool call's _meta. ChatGPT runs its thinking and
// work modes on that runtime too, and then it is an id of ChatGPT's own.
const codexSessionKey = "sessionId"

// codexThreadID matches a Codex thread id. Codex guarantees UUIDv7 (openai/codex, protocol/src/thread_id.rs); the ids
// ChatGPT sends are UUIDv8.
var codexThreadID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-7[0-9a-fA-F]{3}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// remoteEntry reduces the raw values to a short entry name. Unrecognized ones stay other:<name> rather than being
// merged into another entry.
// A call relayed by OpenAI that names Codex (openai-mcp/1.0.0 (Codex)) only says that the Codex runtime made it; whose
// conversation it is shows in SessionID: a Codex thread id is Codex, any other id is ChatGPT. Without an id (initialize)
// the two can't be told apart and it counts as Codex. The Codex runtime doesn't send the person's device, so ChatGPT on it
// is chatgpt-unknown.
func remoteEntry(c remoteCaller) string {
	ua, client := strings.ToLower(c.UserAgent), strings.ToLower(c.Client)
	openAI := strings.HasPrefix(ua, "openai-mcp") || strings.Contains(client, "openai") || strings.Contains(client, "chatgpt")
	codex := strings.Contains(ua, "codex") || strings.Contains(client, "codex")
	for _, key := range c.MetaKeys {
		k := strings.ToLower(key)
		openAI = openAI || strings.HasPrefix(k, "openai/")
		codex = codex || strings.HasPrefix(k, "_codex") || strings.HasPrefix(k, "x-codex") || strings.HasPrefix(k, "codex/")
	}
	switch {
	case codex && (!openAI || c.SessionID == "" || codexThreadID.MatchString(c.SessionID)):
		return "codex"
	case openAI:
		return chatGPTEntry(strings.ToLower(c.HostAgent))
	case strings.Contains(client, "claude") || strings.Contains(ua, "claude"):
		return "claude-web"
	}
	name := c.Client
	if name == "" {
		name, _, _ = strings.Cut(c.UserAgent, " ")
		name, _, _ = strings.Cut(name, "/")
	}
	if name = entryName(name); name != "" {
		return "other:" + name
	}
	return "unknown"
}

// chatGPTEntry tells which ChatGPT entry point from the person's device. Safari on iPad reports itself as
// Macintosh, so the app's own markers are checked first.
func chatGPTEntry(host string) string {
	switch {
	case host == "":
		return "chatgpt-unknown"
	case strings.Contains(host, "iphone"), strings.Contains(host, "ipad"), strings.Contains(host, "ios"), strings.Contains(host, "cfnetwork"):
		return "chatgpt-ios"
	case strings.Contains(host, "android"):
		return "chatgpt-android"
	case strings.Contains(host, "electron"), strings.Contains(host, "chatgpt/"), strings.Contains(host, "chatgptdesktop"):
		return "chatgpt-desktop"
	}
	return "chatgpt-web"
}

// entryName reduces a name to a short form that needs no quotes in the log.
func entryName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if b.Len() >= 32 {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// entrySession is SessionID in the log: which kind of id it is, since the id itself identifies a conversation.
func entrySession(id string) string {
	switch {
	case id == "":
		return "-"
	case codexThreadID.MatchString(id):
		return "codex-thread"
	}
	return "other"
}

// entryValue makes a raw value safe to log: control characters removed, length capped.
func entryValue(raw string) string {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(raw))
	if rs := []rune(clean); len(rs) > entryValueMax {
		return string(rs[:entryValueMax])
	}
	return clean
}

// callerOf extracts the raw values used to tell the entry point from a tool call.
func callerOf(ctx context.Context, req mcp.CallToolRequest) remoteCaller {
	c := remoteCaller{UserAgent: remoteUserAgentOf(ctx)}
	if req.Params.Meta != nil {
		for key, value := range req.Params.Meta.AdditionalFields {
			c.MetaKeys = append(c.MetaKeys, entryValue(key))
			s, _ := value.(string)
			switch key {
			case "openai/userAgent":
				c.HostAgent = s
			case codexSessionKey:
				c.SessionID = s
			}
		}
		sort.Strings(c.MetaKeys)
	}
	return c
}

// hostConversationKey is the conversation id the host sends in the tool call's _meta: ChatGPT's openai/session
// (documented by OpenAI as an anonymous conversation id, the same for every request in a conversation).
const hostConversationKey = "openai/session"

func hostConversationOf(req mcp.CallToolRequest) string {
	if req.Params.Meta == nil {
		return ""
	}
	s, _ := req.Params.Meta.AdditionalFields[hostConversationKey].(string)
	return s
}

// withHostConversation: for remote clients without X-Psbx-Agent, puts the host's conversation id in the context
// (boxes.WithRemoteConversation) so a design remembers which conversation drew it and reports go back to that
// conversation. The local adapter, which sends an agent id, keeps using the agent id.
func withHostConversation(next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if boxes.AgentIDFrom(ctx) == "" {
			ctx = boxes.WithRemoteConversation(ctx, hostConversationOf(req))
		}
		return next(ctx, req)
	}
}

// entryConversation is the conversation in the log: the last 8 characters of the conv- hash (showing whether calls
// in one conversation all carry the same id), or - when absent.
func entryConversation(req mcp.CallToolRequest) string {
	id := boxes.ConversationIDFrom(boxes.WithRemoteConversation(context.Background(), hostConversationOf(req)))
	if len(id) < 8 {
		return "-"
	}
	return id[len(id)-8:]
}

// entryHooks logs remote initialize and tool calls. Clients going through the local adapter report their own
// name (X-Psbx-Client), so they aren't logged here.
func entryHooks() *server.Hooks {
	hooks := &server.Hooks{}
	hooks.AddAfterInitialize(func(ctx context.Context, _ any, req *mcp.InitializeRequest, _ *mcp.InitializeResult) {
		if localAdapterPresent(ctx) {
			return
		}
		c := remoteCaller{UserAgent: remoteUserAgentOf(ctx), Client: req.Params.ClientInfo.Name}
		log.Printf("[mcp-entry] initialize entry=%s tenant=%s client=%q version=%q protocol=%q ua=%q", remoteEntry(c), entryTenant(ctx),
			entryValue(c.Client), entryValue(req.Params.ClientInfo.Version), entryValue(req.Params.ProtocolVersion), entryValue(c.UserAgent))
	})
	hooks.AddBeforeCallTool(func(ctx context.Context, _ any, req *mcp.CallToolRequest) {
		if localAdapterPresent(ctx) {
			return
		}
		c := callerOf(ctx, *req)
		log.Printf("[mcp-entry] call entry=%s tenant=%s tool=%s conv=%s session=%s ua=%q host_ua=%q meta=%q", remoteEntry(c), entryTenant(ctx),
			entryName(req.Params.Name), entryConversation(*req), entrySession(c.SessionID), entryValue(c.UserAgent), entryValue(c.HostAgent), strings.Join(c.MetaKeys, ","))
	})
	return hooks
}

func entryTenant(ctx context.Context) string {
	p, err := principalOf(ctx)
	if err != nil {
		return "-"
	}
	return p.TenantID
}
