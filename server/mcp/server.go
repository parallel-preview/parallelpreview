package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/brand"
	"github.com/parallel-preview/parallelpreview/server/envs"
	"github.com/parallel-preview/parallelpreview/server/keys"
)

// server.go — /mcp (Streamable HTTP, stateless, shared by every control instance). Results are JSON
// text, with screenshots attached as image content.
// The Bearer API key is checked before MCP sees the request and the tenant goes into the context; each tool only sees its own tenant's boxes.

// Once a tool runs longer than this, it starts writing to the connection so a proxy or client in between doesn't drop an idle connection.
var keepAliveEvery = 20 * time.Second

type Server struct {
	svc     *boxes.Service
	auth    boxes.Authenticator
	logs    *LogsForwarder
	envs    *envs.Service
	version string
	mcp     *server.MCPServer
	handler http.Handler
	// credits is the credit source; once set, each tool result carries a warning when credits run low.
	credits      CreditsSource
	creditsCache creditsCache
	// directCharge reports whether direct use is currently charged in credits (credits.DirectCharge.Active); nil means not started yet.
	directCharge func(context.Context) bool
	// resourceMetadataURL returns the address for a 401's WWW-Authenticate; MCP clients (/mcp after claude mcp add) use it to find
	// OAuth sign-in. It depends on the request Host (the new and legacy domains each return their own metadata, see oauth.Config).
	resourceMetadataURL func(host string) string
	// startBox opens a box (boxes.Service.Start); tests swap in a fake to exercise the waitForCapacitySec retry loop.
	startBox func(ctx context.Context, p boxes.Principal, req boxes.StartRequest) (*boxes.Box, error)
	// member returns the member account the tenant is linked to (boxes.Service.TenantMember), or "" if none; logs_* uses it as the log service owner.
	member func(ctx context.Context, tenantID string) (string, error)
	// legacy is the card served to requests arriving on the legacy MCP address (SetLegacyCard); nil means everyone gets the new one.
	legacy *legacyCard
}

// SetResourceMetadataURL sets the OAuth protected-resource metadata address (per request Host); if unset or empty, no WWW-Authenticate is sent.
func (s *Server) SetResourceMetadataURL(f func(host string) string) { s.resourceMetadataURL = f }

// SetEnvironments connects tenant environments; without it sandbox_environments reports "not supported" and boxes rejects sandbox_start's environment.
func (s *Server) SetEnvironments(e *envs.Service) { s.envs = e }

// clientNameKey is the context key for which agent is talking.
type clientNameKey struct{}

// reviewWaitBudget is the caller's supported foreground wait, not an auth claim.
// Older clients have a 60-second host deadline, so leave time for card/media preparation.
type reviewWaitBudgetKey struct{}

const defaultReviewWaitSec = 25

func reviewWaitBudget(header string) int {
	budget, err := strconv.Atoi(strings.TrimSpace(header))
	if err != nil || budget < 0 {
		return defaultReviewWaitSec
	}
	return min(budget, int(boxes.ReviewWaitMax.Seconds()))
}

func reviewWaitBudgetOf(ctx context.Context) int {
	if budget, ok := ctx.Value(reviewWaitBudgetKey{}).(int); ok {
		return budget
	}
	return defaultReviewWaitSec
}

// toolWaitBudgetKey is how long one tool call can wait on the caller's side (X-Psbx-Tool-Wait-Sec, sent by adapter versions after
// 0.5.2); sandbox_start uses it while waiting for capacity. It differs from the review budget: hosted conversations hand over
// immediately (X-Psbx-Review-Wait-Sec: 0) but can still wait for a box. Without it, the review budget applies.
type toolWaitBudgetKey struct{}

func toolWaitBudgetOf(ctx context.Context) int {
	if budget, ok := ctx.Value(toolWaitBudgetKey{}).(int); ok {
		return budget
	}
	return reviewWaitBudgetOf(ctx)
}

// remoteCallWindow: remote OpenAI clients (ChatGPT web, mobile, desktop and Codex inside them) give up on a tool call after about
// 300 seconds, while the command keeps running in the box and the AI only sees its own timeout without an execId. Foreground
// sandbox_exec commands and sandbox_procs wait wait at most this long for them, leaving time to send the result back; if the
// command is still running they return stillRunning, and sandbox_procs wait continues.
var remoteCallWindow = 270 * time.Second

// returnByOf is the latest time this call must return; only remote OpenAI clients have one. Calls through the local adapter
// (agent id, X-Psbx-Client) or that declare their own budget (X-Psbx-Tool-Wait-Sec) get the zero value.
func returnByOf(ctx context.Context, req mcp.CallToolRequest, started time.Time) time.Time {
	if localAdapterPresent(ctx) {
		return time.Time{}
	}
	if _, declared := ctx.Value(toolWaitBudgetKey{}).(int); declared {
		return time.Time{}
	}
	if entry := remoteEntry(callerOf(ctx, req)); entry != "codex" && !strings.HasPrefix(entry, "chatgpt-") {
		return time.Time{}
	}
	return started.Add(remoteCallWindow)
}

// Keep the whole operation inside the declared caller window, including readiness,
// the card screenshot and attachments. Reserve 25 seconds after waiting to prepare media.
func reviewWaitWithinDeadline(ctx context.Context, requested int) int {
	if deadline, ok := ctx.Deadline(); ok {
		return min(requested, max(0, int((time.Until(deadline)-25*time.Second)/time.Second)))
	}
	return requested
}

func clientNameOf(ctx context.Context) string {
	name, _ := ctx.Value(clientNameKey{}).(string)
	return name
}

// originURLKey is the context key for where the AI that opened the box lives (X-Psbx-Origin-Url, as accepted by boxes.CleanOriginURL).
type originURLKey struct{}

func originURLOf(ctx context.Context) string {
	origin, _ := ctx.Value(originURLKey{}).(string)
	return origin
}

// requestContext copies the identity and headers of the HTTP request into the MCP tool context.
func requestContext(ctx context.Context, r *http.Request) context.Context {
	if p, ok := boxes.PrincipalFromContext(r.Context()); ok {
		ctx = boxes.WithPrincipal(ctx, p)
	}
	// Who is using the API: the stdio adapter puts the name its client reported in initialize into this header.
	// In stateless mode every request is a new session without MCP's own clientInfo, so the adapter forwards it.
	if who := strings.TrimSpace(r.Header.Get("X-Psbx-Client")); who != "" {
		ctx = context.WithValue(ctx, clientNameKey{}, who)
	}
	// Where the AI that opens the box lives: a client may send an app deep link such as myapp://session/<id> on every request;
	// sandbox_start records it on the box, and the app uses it for a "back to the conversation" link. Schemes not on the
	// allowlist (boxes.CleanOriginURL), or values that are too long, count as absent.
	if origin := boxes.CleanOriginURL(r.Header.Get(boxes.OriginHeader)); origin != "" {
		ctx = context.WithValue(ctx, originURLKey{}, origin)
	}
	// Which conversation is talking: the adapter picks an id each time it starts. The box records the last agent that touched it,
	// and the list page uses its heartbeat to tell "AI working" from "AI stopped".
	ctx = boxes.WithAgentID(ctx, boxes.CleanAgentID(r.Header.Get(boxes.AgentHeader)))
	// Which device the reviewer is using: clients that know send it (e.g. the device the person is chatting from), and the browser
	// engine for the handover is chosen from it.
	ctx = withReviewerDevice(ctx, r)
	ctx = context.WithValue(ctx, remoteUserAgentKey{}, r.Header.Get("User-Agent"))
	// Which MCP address the request came in on (new or legacy domain): the legacy address gets the feedback card ChatGPT approved (legacyCard in feedback_card.go).
	ctx = context.WithValue(ctx, mcpHostKey{}, requestHost(r))
	ctx = context.WithValue(ctx, reviewWaitBudgetKey{}, reviewWaitBudget(r.Header.Get("X-Psbx-Review-Wait-Sec")))
	if v := strings.TrimSpace(r.Header.Get("X-Psbx-Tool-Wait-Sec")); v != "" {
		ctx = context.WithValue(ctx, toolWaitBudgetKey{}, reviewWaitBudget(v))
	}
	return ctx
}

type mcpHostKey struct{}

// requestHost is the request Host, lowercased and without the port.
func requestHost(r *http.Request) string {
	host := strings.ToLower(strings.TrimSpace(r.Host))
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return host
}

func mcpHostOf(ctx context.Context) string {
	h, _ := ctx.Value(mcpHostKey{}).(string)
	return h
}

func New(svc *boxes.Service, auth boxes.Authenticator, logs *LogsForwarder, version string) *Server {
	s := &Server{svc: svc, auth: auth, logs: logs, version: version}
	if svc != nil {
		s.startBox = svc.Start
		s.member = svc.TenantMember
	}
	hooks := entryHooks()
	// Human-readable server name (serverInfo.title); mcp-go has no option for title, so it is added to the initialize result before sending.
	hooks.AddAfterInitialize(func(_ context.Context, _ any, _ *mcp.InitializeRequest, result *mcp.InitializeResult) {
		result.ServerInfo.Title = brand.Name
	})
	instructions := serverInstructions
	if svc.DockerArch() != "" {
		instructions = strings.TrimSuffix(instructions, feedbackInstructions)
	}
	m := server.NewMCPServer(brand.MCPName, version, server.WithToolCapabilities(false), server.WithResourceCapabilities(false, false), server.WithRecovery(), server.WithLogging(),
		server.WithToolFilter(s.localizeTools), server.WithInstructions(instructions), server.WithHooks(hooks),
		server.WithToolHandlerMiddleware(withHostConversation))
	s.registerTools(m)
	s.registerFeedbackCard(m)
	s.mcp = m
	s.handler = server.NewStreamableHTTPServer(m,
		server.WithStateLess(true),
		server.WithHTTPContextFunc(requestContext),
	)
	return s
}

// ServeHTTP checks the API key (a manual key or an OAuth access token) before handing off to MCP; a missing or wrong key gets 401 with OAuth resource_metadata.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Stateless MCP never pushes from the server, so the GET SSE stream returns 405 per the spec (clients then don't open it).
	// Otherwise every connected agent would hold an endless connection on some control instance, and a deploy would have to drain
	// that instance until the deregistration delay runs out.
	if r.Method == http.MethodGet {
		w.Header().Set("Allow", "POST, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	p, err := s.auth.Authenticate(r)
	if err != nil {
		// A failure upstream of auth (member service, database) is not a bad token: return 503 with the reason and Retry-After, and the adapter backs off and retries.
		if !errors.Is(err, boxes.ErrUnauthorized) {
			boxes.WriteAuthUnavailable(w, r, err)
			return
		}
		// Every 401 logs one line: token kind, its claimed expiry, and which adapter (agent) and client, so occasional 401s (such as an
		// OAuth refresh race) leave a trace. The token itself is never logged.
		tok := boxes.BearerToken(r)
		exp := "-"
		if t, ok := boxes.TokenExpiry(tok); ok {
			exp = t.Format(time.RFC3339) + " (" + time.Until(t).Round(time.Second).String() + " from now)"
		}
		// API keys log the prefix shown in the key list (psbx_ plus 8 characters, already meant for display): a service key can keep
		// failing with 401 after a database reset without anyone noticing, and with the prefix a log metric filter can alert on
		// repeated 401s for one key.
		kind := boxes.TokenKind(tok)
		if kind == "api-key" {
			kind += " " + keys.DisplayPrefix(tok)
		}
		log.Printf("[mcp] 401 token=%s exp=%s agent=%q client=%q", kind, exp, r.Header.Get(boxes.AgentHeader), r.Header.Get("X-Psbx-Client"))
		if meta := s.metadataURL(r.Host); meta != "" {
			challenge := `Bearer resource_metadata="` + meta + `"`
			if boxes.BearerToken(r) != "" {
				challenge += `, error="invalid_token"`
			}
			w.Header().Set("WWW-Authenticate", challenge)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized: sign in with OAuth (run /mcp in your client) or send Authorization: Bearer <API key>"})
		return
	}
	s.handler.ServeHTTP(w, r.WithContext(boxes.WithPrincipal(r.Context(), p)))
}

func (s *Server) metadataURL(host string) string {
	if s.resourceMetadataURL == nil {
		return ""
	}
	return s.resourceMetadataURL(host)
}

func (s *Server) MCPServer() *server.MCPServer { return s.mcp }

// serverInstructions goes into initialize's instructions: clients put it in the agent's system prompt, so the agent sees it
// even when tools load lazily and it hasn't read each tool description.
// Both the Claude connector directory and the OpenAI directory forbid metadata that directs the model or asks it to do things
// the user didn't ask for, so this only describes the product, the flow and how the tools relate. Rules that direct the agent
// (load deferred tools first, ask the person before taking over, don't open other sessions for feedback, draft before building)
// live in the adapter package's SKILL.md (skills/parallelpreview/SKILL.md); the feedback rule is also attached next to fromHuman
// when feedback reaches the AI (feedbackStaysHere).
// The first sentence is the one the AI reads first: it leads with the row of versions handed to the person, used directly,
// talked about and circled, with feedback returning to the conversation that made the version; the box, the environment where
// each piece of work is built and checked, comes later.
// Clients keep only about the first 2,048 characters: the two things people can be shown (a draft, a working version) and that
// their links can be sent on come right after that sentence (TestInstructionsLeadWithWhatPeopleCanOpen).
const serverInstructions = brand.Name + " is for developing a product and handing the person versions in one row on the web, where they use them, talk and circle what's wrong, and their feedback returns to the AI conversation that made them as the next instruction, with each piece of work built and checked in its own environment; computing unrelated to developing a product is not what it is for. " +
	"Two things can be put in front of people, each with a link that opens without an account, for the person and for anyone they send it to, who can look, circle, talk and comment; that feedback comes back to this conversation and says who sent it. " +
	"sandbox_draft draws a blueprint, sketch, wireframe or mockup of a screen or tool before it is built (藍圖, 草圖, 草稿) and needs no box; its link is appUrl. " +
	"sandbox_review hands over a working version, running in a box, for people to try; its link is shareUrl. " +
	"A piece of work is one feature, one fix or one part of a bigger job; several conversations can each run their own at the same time, each in its own environment, without sharing or queuing. " +
	"That environment is a box: sandbox_start opens it with a goal, why the work exists and what done looks like, which the person sees on its card in their app and sandbox_status returns; the version is built, run and tested there before the person gets it, and that test is recorded with sandbox_shot record (psbx-mark in the box marks each step, and record describe writes what the person reads beside each step's picture), so the person sees how it was tested, step by step. " +
	"A piece of work ends with sandbox_review when there is a version for the person to use (a web page they open on their own device, or a phone or desktop app on the box's screen), or with sandbox_stop when there is nothing for them to use, such as work checked by its tests alone. A box left running without either is not on the person's app home, which lists only what waits for them, so nobody decides about it: the idle rules freeze and archive it, and the archive is deleted 7 days later. " +
	"sandbox_status shows what a box is for (goal), what was already done in it (steps[]) and whether the conversation that last used it is still at it (agent: working, away, left or idle, with thisConversation when that is the caller). " +
	"The draft is drawn on the server and appears in this conversation and on its page in the person's app; sandbox_draft with the same topic draws the next version. A design stays under Ready for you in the person's app until they report on its latest version, it is final (tapped final in the app, marked with sandbox_design_final, or marked by sandbox_review), it is deleted (in the app or with sandbox_design_delete), or three days pass without a new version. " +
	"sandbox_waiting returns everything under Ready for you, with its count, in the app's order: versions handed over, takeovers the AI asked for and designs not final, from every conversation of the account. Clearing one is the same action as in the app: sandbox_stop for a box, sandbox_design_final (decided) or sandbox_design_delete (not wanted) for a design. " +
	"The order of work for new or changed work is a screen draft, then building in a box and handing over with sandbox_review; feedback on a version handed over with sandbox_review goes to the next version of that build, handed over the same way, and back to a draft only when the person asks for one. " +
	"The person learns that a version or a draft waits for them only from the reply in this conversation: sandbox_review and sandbox_draft return tellThePerson, that message with its link, to pass on in the person's language. " +
	"Notes and reports the person sends from the app arrive as fromHuman in tool results, or through sandbox_report by reportId. " +
	"In a client that shows the feedback card, the card posts a message in this conversation when the person presses Ask AI to fix, the button they use to ask for the next version. " +
	"A remote HTTP connection cannot read or write files on the person's computer; only the local stdio adapter (" + brand.AdapterPackage + ") moves local files, with sandbox_sync and sandbox_pull. Over HTTP a box gets code from a repository it can reach (git clone in sandbox_exec), and files leave it through sandbox_get. " +
	feedbackInstructions

// feedbackInstructions end the instructions of a server that offers sandbox_feedback (docker.go).
const feedbackInstructions = "sandbox_feedback sends an optional, task-specific report to the " + brand.Name + " team when the person has authorized it; it is not needed to stop or hand over a box, and it carries no secrets, unrelated personal data or conversation transcripts."

// feedbackStaysHere: feedback the person gives in the app is finished in full in this conversation, not split off to another
// session or turned into proposal cards waiting for a click. The person usually sends it from a phone away from the computer
// and cannot follow up in another session, so parts outside the original task would otherwise never get done.
// It is attached next to fromHuman when feedback reaches the AI (attachFromHuman); the rule itself is in SKILL.md. It is not in
// the instructions or sandbox_report's description (directory review rejects metadata that directs the model), so it is
// phrased as facts.
// The app sends two kinds: "Ask AI to fix" asks for the next version, "Done with this" passes it as is (boxes.passReport); the
// sentence covers both.
const feedbackStaysHere = "This feedback was sent from the " + brand.Name + " app, usually on a phone away from the computer, where the person cannot start or follow another session or task card. " +
	"The person sent it with Ask AI to fix, the button that asks the AI that made this version to make the next one, " +
	"or with Done with this, which passes the version as it is (the report has passed: true). " +
	"All of it, including parts outside this box's task, belongs to this conversation; a part left for later or for another session is not done."

// missingGoal is the error for sandbox_start without a goal: it says what to write and who reads it, so the agent can add it and call again.
const missingGoal = "goal is required: one or two sentences, in the language the person reads, on why this box exists and what done looks like. " +
	"The person sees it on the box's card in their app, and whoever picks the box up if this conversation is closed reads it in sandbox_status. Call sandbox_start again with goal set. " +
	"If your tool list shows no goal field, it predates this field: reconnect the " + brand.Name + " MCP server (or restart the client) to refresh it."

func tool(name, description, schema string, readOnly bool) mcp.Tool {
	t := mcp.NewToolWithRawSchema(name, description, json.RawMessage(schema))
	setToolReviewMetadata(&t, readOnly)
	return t
}

// humanLanguagePhrase: "in the human's language" in tool descriptions is replaced with the account's language (set on the app's account page).
const humanLanguagePlaceholder = "in the human's language"

var humanLanguagePhrase = map[string]string{
	"en":      "in English (the language the person reads)",
	"zh-Hant": "in Traditional Chinese, zh-Hant (the language the person reads)",
	"ja":      "in Japanese (the language the person reads)",
	"ko":      "in Korean (the language the person reads)",
	"vi":      "in Vietnamese (the language the person reads)",
}

// readyTabName is the name of the app's "Ready for you" tab in each language, so what the agent says matches the screen.
var readyTabName = map[string]string{
	"zh-Hant": "待驗收",
	"ja":      "確認待ち",
	"ko":      "검수 대기",
	"vi":      "Chờ bạn kiểm tra",
}

func readyTabLabel(language string) string {
	if name, ok := readyTabName[language]; ok {
		return fmt.Sprintf("%q (Ready for you)", name)
	}
	return "Ready for you"
}

// accountLanguage returns the language chosen by the account that owns this API key, or "" if none was chosen.
func (s *Server) accountLanguage(ctx context.Context) string {
	p, ok := boxes.PrincipalFromContext(ctx)
	if !ok || s.svc == nil {
		return ""
	}
	language, err := s.svc.TenantLanguage(ctx, p.TenantID)
	if err != nil {
		log.Printf("[mcp] read account language %s: %v", p.TenantID, err)
		return ""
	}
	return language
}

// localAdapterPresent only controls tool discovery, never authentication or file access.
// Current stdio adapters send an agent ID before discovery; older clients may send
// their client name. HTTP handlers still cannot read or write the caller's disk.
func localAdapterPresent(ctx context.Context) bool {
	return boxes.AgentIDFrom(ctx) != "" || clientNameOf(ctx) != ""
}

// boxRuntimeFacts follows sandbox_exec's description: environment facts anyone running things in a box will hit and nothing else
// tells the agent (subagents don't get serverInstructions, so the tool description is their only manual). Each was verified in
// a production box: running as uid 0, Chromium won't start without --no-sandbox; UTC and en-US, TZ works, --lang does not change
// navigator.language but --accept-lang does; on the 390-wide portrait screen Chromium (headless too) is at least 500 wide, and
// 0.78 scale with 500x1082 fills it exactly, while pages narrower than 500 use sandbox_shot target=tab (boxd holds the viewport);
// the docker daemon's dns is 172.17.0.1, 127.0.0.11 refuses connections on the default bridge and exists only on user-defined
// networks; role credentials are at 169.254.170.2 and containers get them with -e.
// The preinstalled browsers match only Playwright 1.56.0; a project pinning another version fails every e2e test with
// "Executable doesn't exist". The box's IBus is injected into every command via IBUS_ADDRESS, so a test starting its own
// ibus-daemon is refused with "current session already has an ibus-daemon".
const boxRuntimeFacts = boxRuntimeFactsAny + boxDockerFacts + boxToolFacts

const boxRuntimeFactsAny = "Commands run as root, so Chromium and Electron need --no-sandbox; tests of programs that switch uid need user: \"tester\". Output is not a TTY, so test runners print CI formats (node --test prints TAP). The clock is UTC and browsers default to en-US: start Chromium with TZ=<zone> and --accept-lang=<lang> (Playwright: timezoneId, locale). A Chromium window is at least 500 px wide; on the portrait screen (390x844) use --force-device-scale-factor=0.78 --window-size=500,1082 --window-position=0,0 to fill it (only for you; hand over a tab recording). For a page narrower than that, add --remote-debugging-port=9222 and call sandbox_shot target tab with width: the box keeps that viewport."

// boxDockerFacts are about the Docker inside a box that is a VM.
const boxDockerFacts = " Containers resolve names through the box's DNS at 172.17.0.1: give that to nginx's resolver (127.0.0.11 exists only on user-defined networks). With an environment's AWS role, docker run -e AWS_CONTAINER_CREDENTIALS_FULL_URI -e AWS_REGION gives containers its credentials."

const boxToolFacts = " The browsers match Playwright 1.56.0: for another version run npx playwright install chromium first. A test starting its own ibus-daemon needs env -u IBUS_ADDRESS."

// getPullFirst leads sandbox_get's description (only for connections with a local adapter): for files on the local machine, use
// sandbox_pull. It comes first because agents otherwise curl the URL themselves, or hand it to a subagent that never gets a local path.
const getPullFirst = "To save files on the machine you are running on, use sandbox_pull instead: it downloads them, unpacks a directory into a local folder and reports progress. "

// remoteFilesNote follows the first sentence of sandbox_start's and sandbox_exec's descriptions on remote connections (no local
// adapter, see afterFirstSentence): the first sentence says what the tool does in the loop, technical limits come after.
const remoteFilesNote = "This remote connection cannot reach files on the person's computer (a path such as /Users/me/project is in no box): ask for a repository to clone or an authorized transfer instead of starting a box or running commands to probe it. "

// afterFirstSentence inserts note after the description's first sentence, or at the start if there is no period.
func afterFirstSentence(desc, note string) string {
	if i := strings.Index(desc, ". "); i >= 0 {
		return desc[:i+2] + note + desc[i+2:]
	}
	return note + desc
}

// localizeTools advertises only operations this connection can perform, then
// expresses note fields in the account's language.
func (s *Server) localizeTools(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
	tools = s.withLogTools(ctx, tools)
	local := localAdapterPresent(ctx)
	phrase, localized := humanLanguagePhrase[s.accountLanguage(ctx)]
	// Remote clients cache one shared tool schema for many accounts.
	if !local {
		phrase, localized = "in the language requested by the person (English by default)", true
	}
	out := make([]mcp.Tool, 0, len(tools))
	for _, t := range tools {
		if !local && (t.Name == "sandbox_sync" || t.Name == "sandbox_pull") {
			continue
		}
		if !local && (t.Name == "sandbox_start" || t.Name == "sandbox_exec") {
			t.Description = afterFirstSentence(t.Description, remoteFilesNote)
		}
		if !local && t.Name == "sandbox_get" {
			t.Description = strings.TrimPrefix(t.Description, getPullFirst)
		}
		if localized {
			t.RawInputSchema = json.RawMessage(strings.ReplaceAll(string(t.RawInputSchema), humanLanguagePlaceholder, phrase))
		}
		if !local && feedbackCardTools[t.Name] {
			t.Meta = feedbackCardToolMeta(s.cardFor(ctx))
		}
		out = append(out, t)
	}
	return out
}

// noteRequired is the error for a missing note: it says which language to use and what to write.
func (s *Server) noteRequired(ctx context.Context, what string) string {
	phrase, ok := humanLanguagePhrase[s.accountLanguage(ctx)]
	if !ok {
		phrase = humanLanguagePlaceholder
	}
	return fmt.Sprintf("note is required: one short sentence %s saying what this %s is for. The person watching sees it in their app instead of the raw command.", phrase, what)
}

// schemaStart states the archive retention from boxes.ColdRetention (the same number as sandbox_stop's and sandbox_start's descriptions).
var schemaStart = `{"type":"object","required":["goal"],"properties":{
		"name":{"type":"string","maxLength":60,"description":"What this box is for, in the human's language (\"membercenter refund flow\"). Shown as the card title in their app; without it they only see the box id"},
		"goal":{"type":"string","maxLength":500,"description":"Why this box exists and what done looks like, one or two sentences in the human's language (\"Make the member center refund button post the refund to the ledger; done when a refund goes through end to end in the browser\"). Shown on the box's card in their app, and returned by sandbox_status so another conversation can finish the work if this one is closed"},
		"project":{"type":"string","maxLength":60,"description":"The product line this box belongs to, e.g. Acme or Notes; the person's list shows boxes of the same project together. Spell it as the account's other boxes do (sandbox_list returns each box's project)"},
		"services":{"type":"array","description":"Services the repo exposes; inside the box each name already resolves to its own address, and name:port reaches your process on targetPort (default: port), no sandbox_wire needed. Ports 80 and 9095 in the box are boxd's own, so a service callers reach on :80 needs targetPort, e.g. {\"name\":\"api.internal\",\"port\":80,\"targetPort\":8080}. A name can also be a private IPv4 address or range (10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10), for callers that dial addresses from their own registry instead of a host name: connections from the box to that range on that port reach your service in the box. A name can also point at another of your boxes: {name, port, fromBox, fromPort} is a link, so name:port in this box reaches fromPort in box fromBox (the other box thaws if frozen). Egress counts only what a box sends on connections it opens, not to private addresses or same-region S3: for a link, what this box sends","items":{"type":"object","required":["name","port"],"properties":{"name":{"type":"string"},"port":{"type":"integer","minimum":1,"maximum":65535,"description":"The port callers dial: name:port"},"targetPort":{"type":"integer","minimum":1,"maximum":65535,"description":"The port your process actually listens on in the box (default: port); callers keep dialing name:port. Required when port is 80 or 9095"},"fromBox":{"type":"string","description":"Makes this a link: the id of another box in your account. The name must be a host name, and a link has no web or targetPort"},"fromPort":{"type":"integer","minimum":1,"maximum":65535,"description":"With fromBox: the port in that box (default: the targetPort of its service with the same name, else port)"},"version":{"type":"string","description":"Run a published version (label or versionId from sandbox_versions) under this name instead of your own process: the box pulls the image and runs it in the background, and name:port reaches it (targetPort is picked for you when port is 80 or taken). sandbox_status shows services[].run.state"},"containerPort":{"type":"integer","minimum":1,"maximum":65535,"description":"With version: the port the image listens on, when it exposes none or several (default: its one EXPOSEd TCP port, else port)"},"env":{"type":"object","additionalProperties":{"type":"string"},"description":"With version: extra environment variables for its container, applied after the environment's settings file for that service (a name in both takes this value), e.g. {\"WORKERS_ENABLED\":\"false\",\"SENTRY_ENVIRONMENT\":\"psbx\"}. Shown in sandbox_status, so put no secrets here"},"web":{"type":"boolean","description":"Set it on each service a person can open in a browser to see the product itself. That is what puts the box's Use it button in their app, so they can try this version as a user while you keep working. Leave it off for APIs, databases and anything else that would just show them JSON. Each service marked web gets its own URL, returned in services[].url (the first declared service's is the box's sceneUrl); webUrl, the first of them, is what Use it opens."}}}},
		"externalBaseUrl":{"type":"string","description":"Where unchanged services live"},
		"environment":{"type":"string","description":"Name of one of your environments (sandbox_environments). The box can then reach that environment's private databases and services at their usual hostnames, gets each service's settings as /work/.sbx/env/<service>.env and .sh, and uses its externalBaseUrl unless you pass one. A service you declare under the same host name as one of its addresses runs in the box instead: that name points at the box"},
		"secrets":{"type":"array","items":{"type":"string"},"description":"From sandbox_secrets; injected as env vars"},
		"orientation":{"type":"string","enum":["portrait","landscape"],"description":"Screen used by the AI and review screenshots. Omit to use the account preference (default portrait). portrait: 390x844; landscape: 1280x800."},
		"idleTimeoutMin":{"type":"integer","minimum":0,"description":"Minutes with no tool call before the box is archived (its disk is kept ` + durationText(boxes.ColdRetention) + ` and the next call restores it), frozen or not; it still freezes when idle as usual. Shorter than the freeze time in the sandbox_start description, the box shuts down before it freezes and is deleted, not archived. At most 10080 (7 days); a larger value uses 10080. 0 or omitted: the default idle rules in the sandbox_start description"},
		"size":{"type":"number","enum":[0.5,1,2,4],"description":"Units of 2 vCPU, 8 GB of memory and 40 GB of disk. A box runs at its size and grows by itself to the next size up while a step needs more CPU or memory (a production build, Gradle, a test suite in parallel), then shrinks back; only those minutes are billed at the larger size, and programs that size their heap from total memory (Node) already get the larger size's limit. So pick for the usual work, not for the heaviest step: default 1 fits web front ends with their production builds, Android and Gradle builds and most Node, Python and Go work; 2 or 4 for work that is heavy the whole time, such as a large compose stack. 0.5 is 1 vCPU and 2 GB, for one Chromium or a small script: it uses half the credits of 1. 4 is the largest and does not grow"},
		"toolchains":{"type":"array","items":{"type":"string"},"description":"java-17, java-21, android, dotnet, rust, flutter (web and Android; iOS via psbx-ios flutter), esp32 (PlatformIO, compile only), python-3.12, python-3.13 (as python, python3 and pip; the system python3 is 3.11). Always on, no toolchain needed: Node, Go, Python 3.11, PHP, PowerShell, browsers, psql, redis-cli, mysql, ImageMagick and psbx-testdb (throwaway Postgres, MySQL or S3)"},
		"waitForCapacitySec":{"type":"integer","minimum":0,"maximum":1800,"description":"When no host has room or the hosts are switching image: keep waiting in this call up to this many seconds, retrying every 15 seconds with progress, instead of failing at once. Capped by how long your client says it can wait in one call (25 seconds unless configured, see the guide). No box exists until it starts"},
		"restore":{"type":"string","description":"Id of an archived box (status archived, restorableUntil in sandbox_status or sandbox_list): brings that same box back with /work, its id and URLs instead of starting a new one, as any call on it does. It boots from its saved disk: memory is not kept, and its background commands start again. Attached phones are not kept. Pass goal as usual; the other settings are the box's own and are ignored"},
		"persist":{"type":"array","maxItems":4,"items":{"type":"string","pattern":"^[a-z0-9][a-z0-9_-]{0,47}$"},"description":"Names of the account's persistent folders to attach, each at /persist/<name> (created empty the first time). Unlike the rest of the box they outlive it: they are saved when the box stops (programs with files open there are asked to exit first) and before it freezes, and restored into the next box that attaches them. One box at a time can attach a folder. Close programs writing there before relying on a save, e.g. a browser profile. Stored folders count as kept files (GET /v1/persist lists them)"},
		"egressId":{"type":"string","description":"Which of the account's fixed IPs egress: dedicated uses, by id: default (when left out) is the one that comes with the plan, others are ones bought in addition"},
		"egress":{"type":"string","enum":["shared","dedicated"],"description":"Where the box's outbound traffic comes from. shared (default): its host's address, shared with other boxes and changing between boxes. dedicated: the account's own fixed IP, the same for every box that uses it, for sites that remember the address a login came from or allowlist it. {{fixedIPDescribe}}; an account without one gets an error. Several boxes can use it at once. Only TCP leaves such a box (UDP is blocked, DNS still works; browsers fall back from QUIC to TCP)"}
	}}`

const (
	schemaDevice = `{"type":"object","required":["id","action"],"properties":{
		"id":{"type":"string"},
		"action":{"type":"string","enum":["attach","list","release","reconnect","restart"]},
		"platform":{"type":"string","enum":["android","ios"],"description":"attach only"},
		"osVersion":{"type":"string","description":"attach only: Android API level (35) or version (15), or iOS version like 26.5; a version the device hosts lack is an error that names the one they have"},
		"model":{"type":"string","description":"attach only: an Android profile (default pixel_9), or an iPhone or iPad simulator name like \"iPhone 17 Pro\". Without it an iPhone is the iPhone 17 Pro, or the newest iPhone Pro its iOS version runs (iPhone 16 Pro on 18.6); a model that version does not run is an error listing the ones it does"},
		"buildOnly":{"type":"boolean","description":"attach with platform ios only: lease just a Mac user of the box's own to build on (psbx-ios sync and xcodebuild, e.g. -sdk iphonesimulator -destination 'generic/platform=iOS Simulator'), with no simulator. It boots nothing and does not use or wait for a simulator slot; build slots are counted apart, and when all are busy attach waits up to 3 minutes for one. Use it to check that an iOS project compiles; installing, launching, screenshots and xcodebuild test need a simulator (attach without buildOnly). Billed like an iPhone simulator; released after 10 idle minutes, with the Mac copy and its build cache"},
		"deviceId":{"type":"string","description":"release, reconnect and restart"}
	}}`
	schemaExec = `{"type":"object","required":["id","cmd","note"],"properties":{
		"id":{"type":"string","description":"Box id from sandbox_start"},
		"cmd":{"type":"string","description":"bash command line. To write a file, use a quoted heredoc (cat > f <<'EOF' … EOF): nothing inside it is expanded and backslashes stay as written. Send big files or many files with sandbox_sync instead of putting them in cmd"},
		"cwd":{"type":"string","description":"Relative to /work (default /work)"},
		"timeoutSec":{"type":"integer","description":"Foreground timeout, default 600, max 3600. On timeout the whole process group gets SIGKILL, including anything the command started with &. If the call itself is cut off (the connection drops), the command keeps running until it ends or this runs out: the result has an execId, and sandbox_procs wait with bgId set to it returns the result. Over a remote connection from ChatGPT or Codex, which ends a tool call after about 5 minutes, a foreground command still running after about 270 seconds returns stillRunning: true with that execId and keeps running"},
		"background":{"type":"boolean","description":"Return a bgId; the process keeps running after the call, output at /work/.sbx/logs/<bgId>.log. Use it for anything that keeps running (dev servers, watchers, emulators): a foreground call returns once its shell exits and does not track what it started with & or setsid (leftoverChildren), and those lose this call's output. sandbox_procs lists, waits for and stops these jobs by bgId. Programs buffer output written to a file: PYTHONUNBUFFERED=1 is set, but put sed -u, grep --line-buffered or stdbuf -oL in a pipeline, or its lines reach the log only when the buffer fills or the job ends. Wrap long scripts' steps in psbx-step <name> -- <command> to see in sandbox_procs which step runs, failed and how long each took"},
		"readyPort":{"type":"integer","minimum":1,"maximum":65535,"description":"With background: the job counts as ready once this port accepts connections on 127.0.0.1 or ::1; sandbox_procs wait with until \"ready\" returns then"},
		"readyLog":{"type":"string","description":"With background: a regular expression (RE2); the job counts as ready once a line of its log matches it, e.g. \"Listening on|ready in\""},
		"strict":{"type":"boolean","description":"Prepend set -eo pipefail, so exitCode is that of the first failing command or pipeline stage. Without it exitCode is the last command's only: a failing test piped to tee, or followed by another line, reports 0"},
		"user":{"type":"string","enum":["root","tester"],"description":"Default root. tester runs the command as a non-root user with its own HOME, TMPDIR (/tmp/u<uid>), GOPATH and npm cache; root-owned files under cwd are handed to it so it can write there. Use it for tests of programs that switch uid (setpriv, per-user isolation) or refuse to run as root"},
		"readOnly":{"type":"boolean","description":"For a foreground command that only reads (logs, files, status): it runs without DISPLAY and records nothing. Do not use it to look at or drive the screen"},
		"tailBytes":{"type":"integer","minimum":1,"maximum":16384,"description":"Foreground: keep only the last this many bytes of stdout and of stderr (default and max 16384). What comes before is cut: truncated is true and outputUrl links the complete output, both streams in order"},
		"baseline":{"type":"boolean","description":"Run the same command in cwd and then in the same place in <dest>-baseline, the earlier tree sandbox_sync baseline sent, and compare the failing tests (go test, node --test, jest, vitest, pytest), timings and numbering ignored: onlyMine fails only with your changes, alreadyFailing in both, fixedByMine only before them. cwd must be inside a dest you synced with baseline. Both full outputs stay in /work/.sbx/logs"},
		"note":{"type":"string","minLength":1,"maxLength":200,"description":"One short sentence, in the human's language, saying what this step is for (\"build the refund service\"). The person watching sees it in their app instead of the raw command, as what the box is doing right now. It stays on the box's timeline for 7 days (30 when the step leaves a screenshot), shown to everyone who opens the box: if you will hand it to someone who reads another language (a reviewer, a client), write it in theirs. sandbox_review with clearActivity hides the earlier steps"}
	}}`
	schemaSync = `{"type":"object","required":["id","localPath","dest"],"properties":{
		"id":{"type":"string"},
		"localPath":{"type":"string","description":"Absolute path of a directory, or of one file (a relative one resolves against the adapter process's cwd, which the agent cannot see)"},
		"dest":{"type":"string","description":"Relative to /work: write app, not /work/app (an absolute /work/app still works: a leading /work/ is dropped; other absolute paths are refused). A directory's contents go into /work/<dest>. With one file, dest is that file's path in the box (renderer/.env), unless dest ends in / or is already a folder there, which then receives it"},
		"commit":{"type":"string","description":"Send this commit's tree instead of the working tree (any git revision, e.g. HEAD or origin/main; one that does not exist is an error). Use it when other people share the checkout: their half-finished files stay out, so what you build in the box is what you are about to push"},
		"alsoPaths":{"type":"array","items":{"type":"string"},"description":"With commit: paths under localPath taken from the working tree instead of that tree, so you test the commit plus your own edits. A directory replaces the commit's copy as a whole, holding what a sync without commit would send from it: files you deleted or renamed there do not come back from the commit, and ignored ones such as node_modules stay out unless includeIgnored is set. Without commit: send only these paths (files or directories, e.g. from git diff --name-only), each to the same place under dest; files they import from elsewhere in the repo do not go with them, so when the box has no full copy yet, send commit: \"HEAD\" with these as alsoPaths instead"},
		"includeIgnored":{"type":"boolean","description":"Send files the ignore rules would skip (dist, build, generated output). Off by default; node_modules-sized trees make the upload huge"},
		"prune":{"type":"boolean","description":"Also delete what staleInDest lists: files in dest that localPath does not have (deleted or renamed locally), so dest matches localPath. Paths the local ignore rules skip (node_modules, build output, .env) are never deleted. Needs a git working tree or commit. Off by default"},
		"submodules":{"type":"boolean","description":"With commit: also send each submodule at the commit the tree records, taken from its local checkout (initialize it first: git submodule update --init); the result lists them. Without commit an initialized submodule already goes over as a plain directory, everything on disk in it"},
		"baseline":{"type":"string","description":"Also send this commit's tree to <dest>-baseline, so you can run the same command against your changes and against what was there before and compare the failures. Use it whenever a test fails in a box and you do not yet know whether your change caused it: a suite with pre-existing failures otherwise costs a long hunt. Both trees come from the same repo at the same moment, and are picked the same way, so the comparison is fair"},
		"baselineDeps":{"type":"boolean","description":"With baseline: copy each node_modules in dest into the same place in <dest>-baseline, as hard links, where the baseline has none yet (default true), so the baseline runs without installing and the two trees keep separate Vite caches. The result's baseline.depsCopied lists them; a note says when the baseline's lockfile wants other versions"},
		"exclude":{"type":"array","items":{"type":"string"},"description":"Globs relative to localPath to leave alone both ways: not sent or compared, and the box's copy is never listed in staleInDest or pruned, so a file you changed in the box (capacitor.config.ts) keeps your change. A pattern without / matches that name at any depth (*.log, dist-win); one with / starts at localPath (android/app/build.gradle); ** spans folders. The result's excluded lists what it held back"},
		"dryRun":{"type":"boolean","description":"Compare with the box and report what a sync would do (sentFiles, sentPaths, sendMB, the largest folders, staleInDest, notes) without sending or deleting anything"},
		"maxMB":{"type":"number","description":"Refuse to send more than this many MB (size on disk) in one sync, default 100. A refused sync sends nothing and lists the largest folders: add build output to .gitignore or exclude, or raise maxMB when the size is expected"}
	}}`
	schemaSecrets = `{"type":"object","properties":{
		"id":{"type":"string","description":"With names: inject those secrets into this running box. Without it, just list the names you have"},
		"names":{"type":"array","items":{"type":"string"},"description":"Secret names to inject; they become env vars for every command from then on"}
	}}`
	schemaScene = `{"type":"object","required":["id","js"],"properties":{
		"id":{"type":"string"},
		"js":{"type":"string","description":"JavaScript to run in the page the person has open (the most recently opened one if several are). The value of the last expression comes back (promises are awaited), so document.querySelector('#save').click() or location.pathname both work"},
		"timeoutSec":{"type":"integer","minimum":1,"maximum":60,"description":"How long to wait for the page to answer; default 15"}
	}}`
	schemaPull = `{"type":"object","required":["id","path","localPath"],"properties":{
		"id":{"type":"string"},
		"path":{"type":"string","description":"File or directory on the box: relative to /work (shots means /work/shots; an absolute /work/shots works too), or an absolute path under /tmp/ or /dev/shm/"},
		"localPath":{"type":"string","description":"Where to write it locally (the parameter is localPath, not dest): the file's path, or the directory that receives the directory's contents"},
		"extract":{"type":"boolean","description":"Unpack a directory's contents into localPath (default true); false keeps the tar.gz as one file, with the directory itself as its top entry"},
		"clean":{"type":"boolean","description":"With a directory: make localPath exactly the box's copy, removing local files the box does not have (the result's removed counts them). It unpacks next to localPath first and swaps only on success. Refused for a git checkout, your home folder, the adapter's working directory and their parents. Default false: merge into what is there"}
	}}`
	schemaGet = `{"type":"object","required":["id"],"properties":{
		"id":{"type":"string"},
		"path":{"type":"string","description":"Relative to /work (shots means /work/shots; an absolute /work/shots works too), or an absolute path under /tmp/ or /dev/shm/; directories come back as tar.gz"},
		"paths":{"type":"array","items":{"type":"string"},"maxItems":50,"description":"Several files in one call instead of path; the result lists each one's url, or why it could not be read, and shows the first 10 images (8 MB in all) after it, each labelled with its path"}
	}}`
	schemaWire = `{"type":"object","required":["id"],"properties":{
		"id":{"type":"string"},
		"service":{"type":"string","description":"Name given to sandbox_start, or a new name when you pass port"},
		"mode":{"type":"string","enum":["box","external"],"description":"box: the container on the box; external: externalBaseUrl. Leave it out when you only pass web"},
		"port":{"type":"integer","minimum":1,"maximum":65535,"description":"Declare this service now, on a box that is already running: the name resolves inside the box from then on and name:port reaches your process on targetPort. Without it the box only knows the names given to sandbox_start. Address ranges still have to be declared at sandbox_start"},
		"targetPort":{"type":"integer","minimum":1,"maximum":65535,"description":"With port: the port your process listens on in the box (default: port). Required when port is 80 or 9095, which boxd uses itself"},
		"fromBox":{"type":"string","description":"With port: link the name to another of your boxes instead, so name:port here reaches fromPort there. Pass it again with a different box or fromPort to re-point the link"},
		"fromPort":{"type":"integer","minimum":1,"maximum":65535,"description":"With fromBox: the port in that box (default: the targetPort of its service with the same name, else port)"},
		"version":{"type":"string","description":"With port: run a published version (label or versionId) under this name in the running box; it starts in the background, see sandbox_status services[].run"},
		"containerPort":{"type":"integer","minimum":1,"maximum":65535,"description":"With version: the port the image listens on, when it exposes none or several"},
		"env":{"type":"object","additionalProperties":{"type":"string"},"description":"With version: extra environment variables for its container, applied after the environment's settings file (a name in both takes this value). Wiring the version again replaces them. Shown in sandbox_status, so put no secrets here"},
		"web":{"type":"boolean","description":"Mark this service as the product's web page, or unmark it with false. It gives the service its own URL (services[].url in sandbox_status) for your own checks and the box's Use it button in their app; the person gets a version only through sandbox_review, never this URL. Set it here when the box is already running and you did not mark it at start: {service, web: true} with no mode changes only the mark, not where the service goes; with port it marks the service you declare"},"scenePaths":{"type":"array","items":{"type":"string"},"description":"Instead of a service: path prefixes on sceneUrl that the box forwards to externalBaseUrl, e.g. [\"/api\"]. A page loaded from sceneUrl can then call them same-origin, so the environment's API needs no CORS entry for the box. [] clears them"}
	}}`
	schemaShot = `{"type":"object","required":["id"],"properties":{
		"id":{"type":"string"},
		"target":{"type":"string","enum":["screen","window","url","tab"],"description":"screen (default); window (just the front window, without the desktop or the app's own menu bar; the result's window is x,y,width,height on the screen, so add x and y to image coordinates before clicking; a window larger than the screen is cut to the part on it; windows lists every window on the screen with its id, name, position and pid, to check that none of yours is left before you finish); url (a fresh, signed-out headless Chromium); or tab: a page already open in a browser on the box, still signed in, which needs that browser started with --remote-debugging-port=9222 (Electron takes the same flag). tab does not scroll or move the pointer, so hover states stay in the picture"},
		"url":{"type":"string","description":"Required when target is url, unless you pass urls"},
		"urls":{"type":"array","items":{"type":"string"},"description":"With target url: capture several pages in one call. Pages of the same size share one browser, so a set costs about what one costs. They are written to /work/.sbx/shots and the result lists each path, because a batch of images does not fit in a tool result; fetch the ones you want with sandbox_get"},
		"width":{"type":"integer","minimum":1,"description":"With target url: the viewport width in CSS pixels, default the box's screen width (1280 landscape, 390 portrait); the page lays out at exactly this width, even below Chromium's 500 px window minimum. With target tab: give that tab a viewport this wide and keep it until reset, the tab closes or the browser exits, so a phone layout holds while you keep working in it (Emulation.setDeviceMetricsOverride from your own CDP script is undone when its connection closes). Each call with width, height, deviceScaleFactor or mobile replaces the whole emulated viewport; one tab is held at a time"},
		"height":{"type":"integer","minimum":1,"description":"With target url or tab: the viewport height, default the box's screen height for url (800 landscape, 844 portrait) and the window's own height for tab. fullPage captures however tall the page is"},
		"deviceScaleFactor":{"type":"number","minimum":0.5,"maximum":4,"description":"With target url or tab: device pixel ratio, e.g. 3 for an iPhone; the image is that many times the viewport"},
		"mobile":{"type":"boolean","description":"With target url or tab: emulate a phone, with touch: mouse input then acts as a finger, so nothing hovers. A page without <meta name=viewport> lays out 980 px wide, as on a real phone"},
		"tab":{"type":"string","description":"With target tab: which tab, by its id or a piece of its URL or title. Default: the tab whose viewport is held, else the most recently used one. The result's tab says which was captured"},
		"port":{"type":"integer","minimum":1,"maximum":65535,"description":"With target tab: the browser's debugging port, needed only when several browsers on the box have one"},
		"reset":{"type":"boolean","description":"With target tab: drop the held viewport, so the tab goes back to its window's size"},
		"waitFor":{"type":"string","description":"With target url or tab: capture once this CSS selector matches a visible element, or, prefixed with js:, once this JavaScript expression is truthy (it may await). Waits up to 30 s; if it never holds you still get the screenshot, with waitFor.met false. target tab also waits up to 45 s for a browser that is still starting, so no sleep is needed after launching one"},
		"stableMs":{"type":"integer","minimum":100,"maximum":10000,"description":"With target screen or window: capture once the picture has not changed for this long, so a page transition or an animation is not caught half way. Gives up after 20 s and returns the last frame with stable.settled false"},
		"fullPage":{"type":"boolean","description":"With target url or tab: capture the whole page, not just the viewport, so a long article needs no guessed window height and no cropping"},
		"record":{"type":"string","enum":["start","stop","describe"],"description":"mp4; omit for a screenshot. start records the whole display (target screen, the default), or with target tab just that page in a browser on the box: the video is the tab's viewport times deviceScaleFactor, with no browser bar and nothing around the page (width 360, height 640, deviceScaleFactor 3 and mobile make a sharp 1080x1920 phone video, the same viewport the tab's screenshots then keep). tab, port, width, height, deviceScaleFactor and mobile work as for a tab screenshot; the viewport cannot change until stop. While it records, psbx-mark '<what you did → what happened>' in the box marks that moment as a step of your test (at most 60). stop returns url, durationSec, note and steps: each with step (its number), at (its time in the video), note, url, width and height of the recording's frame there, and the frames themselves after the JSON. describe then writes what the person reads beside the box's latest recording, after you have looked at its frames: note, setup and steps. sandbox_review stops a recording still running and keeps it as that version's test"},
		"note":{"type":"string","maxLength":200,"description":"With record start or describe: what this recording tests, in the human's language (\"Pay for the cart with a gift voucher\"); the person's app shows it as the title above the steps"},
		"setup":{"type":"string","maxLength":300,"description":"With record describe: how you tested, in the human's language: the account, the data, the screen size and which version (\"New test account on dev, phone 390x844, web build 1.10.4500\"); shown under the title"},
		"steps":{"type":"array","maxItems":60,"description":"With record describe: what the person reads beside each step's frame, by the step numbers record stop returned; a step left out keeps its psbx-mark note as its title","items":{"type":"object","required":["step","title"],"properties":{
			"step":{"type":"integer","minimum":1},
			"title":{"type":"string","maxLength":120,"description":"What you did, in a few words (\"Tap Start\")"},
			"text":{"type":"array","maxItems":3,"items":{"type":"string","maxLength":300},"description":"One to three short paragraphs: what happened and what to look at"},
			"looks":{"type":"array","maxItems":4,"description":"Boxes around what the person should look at in this step's frame, in that frame's pixels (its width and height came with record stop); drawn green","items":{"type":"object","required":["x","y","width","height"],"properties":{"x":{"type":"number"},"y":{"type":"number"},"width":{"type":"number"},"height":{"type":"number"}}}}
		}}}
	}}`
	schemaProcs = `{"type":"object","required":["id"],"properties":{
		"id":{"type":"string"},
		"action":{"type":"string","enum":["list","stop","wait"],"description":"Default list: the background commands still running, oldest first, each with bgId, note, cmd, startedAt, cpu and mine (whether this conversation started it), plus foreground: the foreground commands running now. stop: end one by bgId, with the whole process group, so the node under an npx goes too. wait: block until one finishes, or with until \"ready\" until it is ready"},
		"bgId":{"type":"string","description":"From sandbox_exec with background, or the execId of a foreground sandbox_exec (running, or finished: then result holds what that call returned); required for stop and wait. With list: only that command, running or not, with its logTail and the steps psbx-step recorded"},
		"all":{"type":"boolean","description":"With list: include commands that have finished, with their exitCode and endReason"},
		"tailBytes":{"type":"integer","minimum":1,"maximum":16384,"description":"How many bytes of the end of each log to return as logTail. list leaves logTail out unless bgId or tailBytes is given; stop, wait and list with bgId default to 4096"},
		"timeoutSec":{"type":"integer","minimum":1,"description":"For wait: give up waiting after this long and return it still running, default and maximum 600; over a remote connection from ChatGPT or Codex, which ends a tool call after about 5 minutes, at most about 270"},
		"until":{"type":"string","enum":["exit","ready"],"description":"For wait: exit (default) waits for the command to end; ready returns as soon as its readyPort or readyLog condition holds (or it ends first), so you test a server once it is up instead of after a fixed sleep"},
		"readyPort":{"type":"integer","minimum":1,"maximum":65535,"description":"For wait: set or replace the job's readiness condition to this port accepting connections (implies until ready); for a job started without one"},
		"readyLog":{"type":"string","description":"For wait: set or replace the job's readiness condition to a log line matching this regular expression, searched from the start of its log (implies until ready)"}
	}}`
	schemaID      = `{"type":"object","required":["id"],"properties":{"id":{"type":"string"}}}`
	schemaStatus  = `{"type":"object","required":["id"],"properties":{"id":{"type":"string"},"fields":{"type":"array","items":{"type":"string"},"description":"Return only these top-level fields (id and status always come back), e.g. [\"goal\",\"agent\",\"steps\"] to see what another conversation did in a box without the rest. Default: all. Fields the tool description does not detail: freeze {at, blockedBy[{reason, until}]}: background, url and recording keep the box awake until their until, takeover, foreground, link and phone until they end; boxdVersion and imageId (the box image); services[].lastProxyError {at, status, error, count}; running.containers[] (a psbx-testdb database has envFile with its connection settings); agent.untracked: last used without a conversation id (an API-key script or REST), so agent.state is only a guess"}}}`
	schemaPublish = `{"type":"object","required":["service","label","image"],"properties":{
		"service":{"type":"string"},
		"label":{"type":"string","description":"Unique per service"},
		"image":{"type":"string","description":"Image you pushed under sandbox_status.registry.imagePrefix"},
		"gitSha":{"type":"string"},
		"note":{"type":"string"}
	}}`
	schemaBuild = `{"type":"object","required":["id","dir","cmd","out","note"],"properties":{
		"id":{"type":"string"},
		"dir":{"type":"string","description":"Directory to build in, relative to /work: app for /work/app (an absolute /work/app works too)"},
		"cmd":{"type":"string","description":"Run with bash inside dir"},
		"out":{"type":"array","items":{"type":"string"},"description":"Paths the build produces, relative to dir: [\"dist\"], [\"node_modules\"] or [\"bin/app\"] (an absolute path inside dir, /work/app/dist, works too); restored on a hit"},
		"env":{"type":"object","additionalProperties":{"type":"string"},"description":"Part of the fingerprint"},
		"exclude":{"type":"array","items":{"type":"string"},"description":"Paths relative to dir left out of the fingerprint, e.g. [\"src\"] for an install step that does not read your sources, so editing them does not force a reinstall"},
		"timeoutSec":{"type":"integer"},
		"noCache":{"type":"boolean","description":"Build anyway, replace the stored output"},
		"note":{"type":"string","minLength":1,"maxLength":200,"description":"One short sentence, in the human's language, saying what this build is for; the person watching sees it in their app instead of the raw command. It stays on the box's timeline for 7 days, shown to everyone who opens the box: if you will hand it to someone who reads another language, write it in theirs"}
	}}`
	schemaSay = `{"type":"object","required":["id","text"],"properties":{
		"id":{"type":"string","description":"Box id from sandbox_start"},
		"text":{"type":"string","description":"What you are doing or what you are stuck on, in one or two sentences. The person watching this box in the app sees it right away. Not for questions: ask those in this conversation."}
	}}`
	schemaFeedback = `{"type":"object","required":["task","usage","problems","suggestions"],"properties":{
		"id":{"type":"string","description":"The box this is about, if it was one box"},
		"task":{"type":"string","description":"What you ran in the box, in the human's language: type checks, unit tests, go build, a dev server, screen checks on web or Android, docker build"},
		"usage":{"type":"string","description":"How you used it, in the human's language: which tools in what order (sandbox_start, sandbox_sync, sandbox_exec, ...), environment, size, devices, workarounds you set up"},
		"problems":{"type":"string","description":"What went wrong, in the human's language: exact error messages, how long you were stuck, how you got around it. Write \"none\" if nothing did"},
		"suggestions":{"type":"string","description":"What ` + brand.Name + ` should change so the next agent does not hit the same thing, in the human's language"}
	}}`
	schemaVersions = `{"type":"object","properties":{"service":{"type":"string","description":"Only versions of this service"}}}`
	schemaTakeover = `{"type":"object","required":["id"],"properties":{
		"id":{"type":"string"},
		"note":{"type":"string","description":"What the person should do"}
	}}`
	schemaReview = `{"type":"object","required":["id"],"oneOf":[{"required":["what","open"]},{"required":["reviewId"]}],"additionalProperties":false,"properties":{
		"id":{"type":"string"},
		"what":{"type":"string","minLength":1,"description":"What the person should test, first, because the card shows only its first two lines: the screen it opens on and what to tap first, what to type, and what they see when it works (\"Open a note, tap Share, then Copy link: the link is copied and the note turns public with no second confirmation.\"). Then one short sentence on what you tested yourself. In the language the person reads. Creates a new review card; omit when resuming reviewId"},
		"open":{"type":"string","enum":["web","box"],"description":"What the person opens, required with what. web is for anything that runs in a browser, also a page they will look at on a phone and a page that needs sign-in: it takes port, the port its front end is served on in this box, and they open it in their own browser on their own device. A desktop app whose UI comes from a dev server is web too, with that server's port. box is for a native app: a desktop app window on DISPLAY=:99 or a phone app on a device from sandbox_device, shown on this box's screen while it keeps running. A web page handed over as box reaches them inside a browser on the box's screen, with its tab strip, address bar and --no-sandbox warning bar, so the server does not hand it over that way: without a phone attached, box becomes web whenever this box serves a web version (the page a browser or app on the box's screen shows, or the box's only web page; openChanged in the result says so), or is refused when it cannot tell which port. Capacitor, Electron, React Native Web and Flutter Web apps have a web version too: box is only for an app with no web version"},
		"port":{"type":"integer","minimum":1,"maximum":65535,"description":"With open: web, the port in this box the page is served on (the port your process listens on, such as 5173). It gets its own URL if it has none yet. Serve a production build here (for example vite build behind a small static server with SPA fallback that injects the dev auto-login), not a dev server: a dev server's cold load fetches thousands of unbundled modules and on their phone network often hangs on loading. Before handing over, cold-load the page the review opens (this URL plus path) in a fresh browser: the screen they start testing on should appear within a few seconds, signed in, with no failed requests and nothing in the way"},
		"path":{"type":"string","maxLength":2048,"description":"With open: web, the page the review opens on that port's site, such as /orders?tab=open or /#/inventory: the screen the person starts testing on, not the app's home page, so they try the change at once. Have it signed in, with the data the test needs and no onboarding, consent or other dialog in the way, and cold-load it yourself to confirm it lands there. Starts with /; default /. The review card's picture and the person's Use it both open it"},
		"clearActivity":{"type":"boolean","description":"With what: first hide this box's earlier activity from whoever opens the box: the steps on its timeline in the app with their notes and commands, the screenshots and recordings shown with them, and steps[] in sandbox_status. Whoever opens the box then sees only this review, the test you recorded for it (the recordings since the previous review stay) and what follows. Use it when someone else will open it, such as a reviewer who reads another language. It cannot be undone. The hidden steps' screenshots and recordings stay available to the account through sandbox_media until they expire (screenshots 30 days, recordings 7); sandbox_say messages and the person's reports stay too. Deleting the activity for good is REST DELETE /v1/boxes/{id}/events"},
		"reviewId":{"type":"string","minLength":1,"description":"Resume waiting for this exact review after a timeout or lost connection, without creating another card; omit what, open, port, path and clearActivity"},
		"waitSec":{"type":"integer","minimum":0,"maximum":1800,"default":25,"description":"Wait for the person's report or completion within the caller's declared budget (unknown clients: 25 seconds; supported clients: up to 1800). Explicit values are capped by that budget. 0 explicitly hands off without waiting"}
	}}`
	schemaReport = `{"type":"object","required":["reportId"],"additionalProperties":false,"properties":{
		"id":{"type":"string","description":"The box, for a report on a box (a review); leave it out for feedback on a design (sandbox_draft), which belongs to no box"},
		"reportId":{"type":"string","description":"Stable report ID shown in the app. Replays the complete report even after a previous tool returned it"},
		"recordingId":{"type":"string","description":"With at: one recording of this report (recordings[].id), to see its full-size screen at one moment instead of replaying the report"},
		"at":{"type":"string","description":"With recordingId: the time in that recording, such as \"0:20\" or \"12.5\" (seconds from its start)"}
	}}`
	schemaNone = `{"type":"object","properties":{}}`
)

// streamPing pushes one notification straight onto this request's connection.
// It doesn't use mcp-go's SendLogMessageToClient/SendNotificationToClient: control's MCP is stateless Streamable HTTP, and those
// two stop at the "session not initialized" and log-level checks, so not a single byte gets sent.
// With no data at all on the connection, Node's fetch (undici's default bodyTimeout is 300 seconds) drops it, turning long
// builds, sandbox_takeover and device leases into "fetch failed" at five minutes. Verified: an exec of sleep 330 always dies.
func streamPing(ctx context.Context, n mcp.JSONRPCNotification) {
	sess := server.ClientSessionFromContext(ctx)
	if sess == nil {
		return
	}
	// Once a notification is sent the final result must go over SSE too; otherwise mcp-go writes JSON after the SSE headers.
	if up, ok := sess.(server.SessionWithStreamableHTTPConfig); ok {
		up.UpgradeToSSEWhenReceiveNotification()
	}
	select {
	case sess.NotificationChannel() <- n:
	default:
	}
}

func logNotification(msg string) mcp.JSONRPCNotification {
	return mcp.JSONRPCNotification{
		JSONRPC: mcp.JSONRPC_VERSION,
		Notification: mcp.Notification{
			Method: "notifications/message",
			Params: mcp.NotificationParams{AdditionalFields: map[string]any{
				"level": "info", "logger": brand.MCPName, "data": msg,
			}},
		},
	}
}

// keepAlive makes long-running tools write to the connection every keepAliveEvery; short calls (most of them) send nothing
// and the response stays plain JSON.
func keepAlive(name string, h server.ToolHandlerFunc) server.ToolHandlerFunc {
	every := keepAliveEvery
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		done := make(chan struct{})
		defer close(done)
		go func() {
			started := time.Now()
			t := time.NewTicker(every)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-ctx.Done():
					return
				case <-t.C:
					streamPing(ctx, logNotification(fmt.Sprintf("%s still running (%s)", name, time.Since(started).Round(time.Second))))
				}
			}
		}()
		return h(ctx, req)
	}
}

// toolsThatUse are the tools that count as use (SKILL rule 6): use is recorded when the call starts (boxes.WithToolCall), so the
// idle freeze never freezes a box mid-call (sandbox_procs wait on a long job included). sandbox_review, sandbox_device,
// sandbox_takeover and sandbox_shot with urls don't count, because waiting for review should not keep a box awake; they only
// wake a frozen box first, or wait for a freezing one to finish.
var toolsThatUse = map[string]bool{"sandbox_exec": true, "sandbox_get": true, "sandbox_shot": true, "sandbox_scene": true, "sandbox_wire": true, "sandbox_secrets": true, "sandbox_build": true, "sandbox_procs": true}

func withUse(name string, h server.ToolHandlerFunc) server.ToolHandlerFunc {
	if !toolsThatUse[name] {
		return h
	}
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if name == "sandbox_shot" {
			if urls, ok := req.GetArguments()["urls"].([]any); ok && len(urls) > 0 {
				return h(ctx, req)
			}
		}
		return h(boxes.WithToolCall(ctx), req)
	}
}

func (s *Server) registerTools(m *server.MCPServer) {
	add := func(t mcp.Tool, h server.ToolHandlerFunc) {
		if s.svc.DockerArch() != "" {
			if t = onDocker(t, s.svc.DockerArch(), s.svc.IdlePolicy()); t.Name == "" {
				return
			}
		}
		m.AddTool(t, keepAlive(t.Name, s.withCredits(s.withExpiryWarning(withUse(t.Name, h)))))
	}
	add(tool("sandbox_start", startDescription(s.svc.IdlePolicy()), strings.Replace(schemaStart, "{{fixedIPDescribe}}", boxes.FixedIPWording.Describe, 1), false), s.start)
	add(tool("sandbox_exec", "Run a bash command where this piece of work's version is built and checked. Foreground returns stdout, stderr (the last 16 KB of each; when truncated, outputUrl has it all), exitCode and an execId; background returns a bgId and a log path. pkill -f and pgrep -f match any other job whose command line holds the pattern; sandbox_procs stops one background job by its bgId. Secret and setting values come back as ****. A foreground command's screen changes are recorded, with a screenshot at the end, and shown to the person beside that step (the recording for 7 days, the screenshot for 30); browser and app tests run headed on the display (DISPLAY=:99 is set) show up in that recording. "+boxRuntimeFacts, schemaExec, false), s.exec)
	add(tool("sandbox_sync", "Send code from this computer into the environment where this piece of work is built; in a checkout other sessions also edit, pass commit: \"HEAD\" plus alsoPaths with your own changed files, so their uncommitted work stays out of the box (without commit, the result lists such files under uncommitted); prefer that to syncing just a subfolder, which leaves out shared files it imports. Uploads localPath, a directory or one file, into /work/<dest>, merged over what is there: only files that differ are written (sentPaths, changedOnBox), with progress while it runs. Over 100 MB is refused, listing the largest folders (maxMB raises the limit; dryRun previews without sending). Files in dest that localPath lacks stay and are listed in staleInDest; pass prune to delete them, or exclude to leave paths alone both ways. Paths your ignore rules skip, such as node_modules, are never touched; notes say when a folder with a lockfile has no node_modules in the box, or one that does not match the lockfile. No .git is sent. One file lands at dest itself unless dest ends in / or is a folder in the box; remotePath says where. A change to package.json, vite.config.*, tsconfig* or .env* makes a running dev server reload the whole page or restart. When a test fails and you do not know whether your change caused it, sync again with baseline: \"origin/main\" and run the same command in <dest>-baseline, which gets hard-linked copies of dest's node_modules. If sync fails, nothing new reached the box: commands you run next see the old files. Needs the "+brand.AdapterPackage+" stdio adapter; over plain HTTP use git clone in sandbox_exec.", schemaSync, false), s.sync)
	add(tool("sandbox_get", getPullFirst+"Download files or directories from a piece of work's environment: under /work, /tmp or /dev/shm. Returns a download URL valid for one hour (expiresAt; on "+brand.Name+"'s API, with no storage credentials in it; call again for a fresh one if a download is refused), and for an image small enough to show, the picture itself, so you do not have to fetch the URL to look at it. Directories come back as tar.gz, with the directory itself as the top entry. Pass paths instead of path to fetch several in one call; the first 10 images, up to 8 MB in all, are shown too, and the rest come as URLs only. What you fetch is handed over, not stored: the file is kept only about a day, so save anything you want to keep yourself.", schemaGet, true), s.get)
	add(tool("sandbox_pull", "Bring what a piece of work's environment produced straight to a local path: the other direction of sandbox_sync. Use it for what the box produced (go.mod after go mod tidy, a built dist, gofmt output, screenshots) instead of printing it and pasting it back. A directory's contents go straight into localPath, as sandbox_sync does the other way: path app/dist with localPath ./dist fills ./dist (adapter 0.3.3 and later; older ones put them one level down, in ./dist/dist). It merges into what is there, so local files the box lacks stay unless you pass clean. A file still being written while the box packs the directory comes back listed in changedWhileReading. Only the local copy stays: the hand-off copy on our side is deleted after about a day. Needs the "+brand.AdapterPackage+" stdio adapter; over plain HTTP use sandbox_get and download the URL yourself.", schemaPull, false), s.pull)
	add(tool("sandbox_wire", "Route a service name in this piece of work's environment, so the version under test reaches your process there (mode box: name:port reaches targetPort) or externalBaseUrl (mode external). Only the routing changes, so your process can already be running. With port (and targetPort) it declares a new name instead; with port and fromBox the name links to another of your boxes. With web and no mode it only marks whether a person opens the service in a browser, which gives it its own URL. With scenePaths instead of a service, the box forwards those paths on sceneUrl to externalBaseUrl, so a page it serves can call the environment's API same-origin. Returns the whole wiring table.", schemaWire, false), s.wire)
	add(tool("sandbox_scene", "Act inside the version the person has open in their own browser (at sceneUrl or a web service's url): runs JavaScript in that page and returns the result. That page renders on their own phone or laptop, so it is not on the box's virtual display and sandbox_shot/takeover input cannot reach it — this can. Use it to drive the feature while they watch, or to read what they are looking at. Fails with a clear message when nobody has any of those pages open.", schemaScene, false), s.scene)
	add(tool("sandbox_shot", "Check how the version looks while you build it, and record how you tested it: screenshot the environment's virtual display, its front window, a URL, or a tab already open in a browser there (returned inline and as a download URL valid for one hour), or start/stop an mp4 recording of the display or of one tab. capturedAt in the result is when the picture was taken; path is a copy on the box (under /work/.sbx/shots) to sandbox_pull. With target url or tab, pageErrors lists what the page itself reported: console errors, uncaught exceptions and failed requests (an unresolved host, a 404), so a page stuck loading shows why. While a person is on the box's screen, the result carries takeover: true. To check a page you are signed in to at phone size yourself, start Chromium with --remote-debugging-port=9222 and use target tab with width, height and mobile: the box holds that viewport until reset. That viewport is for checking the page; the person tries a page through sandbox_review open web. A recording is how the person sees a version was tested: while it records, psbx-mark '<what you did → what happened>' in the box (in the command that does a step, or from a test script) marks that moment as a step, and record stop returns the steps, each with the recording's frame at that moment, for you to look at; record describe then writes what the person reads beside each frame. The person's app shows the recordings made before a sandbox_review as that version's test, one row per step: the frame with green boxes on what to look at, beside the step's number, title and text; tapping a frame opens them all as one set. Some chat clients show the inline image only to the model: url is a plain link the person can open. Screenshots are kept 30 days and recordings 7 (a recording's step pictures 30); sandbox_media lists them across all of the account's boxes.", schemaShot, false), s.shot)
	add(tool("sandbox_procs", "List, wait for, or stop the background commands in a piece of work's environment (sandbox_exec with background), such as the server behind the version you are checking; a foreground command's execId works as a bgId too, so a result lost with a dropped connection can still be fetched or waited for. Job operations are scoped to the returned bgId. stop ends the whole process group, including descendant processes. Use it instead of pkill -f or pgrep -f, which match every process whose command line contains the pattern, other jobs included. wait with until \"ready\" returns once a server is up (readyPort or readyLog). list shows each job's cpu and whether this conversation started it (mine), and the foreground commands running now. Commands survive a restart of the box's agent (boxd); one that ended meanwhile has exitCode -1 and an endReason. Calls count as use of the box.", schemaProcs, false), s.procs)
	add(tool("sandbox_status", "Where a piece of work stands in its environment: lifecycle state, boxd health, wiring table, sceneUrl, webUrl and each web service's url, takeoverUrl, and the reason if it was interrupted. links[] are this box's links to other boxes (their status, open and failed connections, last error); linkedFrom[] are the boxes linked to this one. environment is the one the box started with, as sandbox_start returns it: connections[] says which connector is online, its rttMs and which hosts go through it; services[].notable the settings to check first; activeBoxes your other live boxes on it, which may be changing the same data. goal is what the box is for, as given to sandbox_start, and steps[] the last 30 things done in it, oldest first (commands, directories and the notes given with them, no output; a foreground command's exitCode, signal and timedOut, and error when the platform failed): together they say where another conversation left off. agent says whether the conversation that last used the box is still at it: state working, away (still open, busy elsewhere), left (closed) or idle (unused for an hour), and thisConversation when that conversation is you; restarting a client also shows left with a new identity; working or away without thisConversation means another conversation may come back to it. fromHuman, when present, is what the person left for you in the app; only the conversation holding the box gets it, once. stopsAt is when the idle rules archive the box unless something uses it before then; an archived box (status archived) keeps its disk until restorableUntil and any call restores it. disk shows what fills the box: free space, each /work directory, caches, /dev/shm and Docker; nothing is cleaned for you. freeze says when it freezes and what keeps it awake; services[].lastProxyError why its URL last failed; fields returns only the fields you name (its description lists more).", schemaStatus, false), s.status)
	add(tool("sandbox_list", listDescription, schemaList, true), s.list)
	add(tool("sandbox_waiting", waitingDescription, schemaNone, true), s.waiting)
	add(tool("sandbox_media", mediaDescription, schemaMedia, true), s.media)
	add(tool("sandbox_stop", "Wrap up a piece of work that leaves nothing for the person to use, such as work checked by its tests alone (a version for them goes out with sandbox_review), by stopping its environment. It releases the box's machine, and the box is archived like an idle one: its disk is kept "+durationText(boxes.ColdRetention)+", and until then any call on it, its URL or sandbox_start {restore} brings the same box back with /work (memory and attached phones are not kept); stopping an archived box deletes it for good. A review still waiting for the person is closed with it: this is also how a version waiting for them is cleared when they ask (sandbox_waiting lists them), the same as Close on its card in their app, for boxes other conversations started too; tell them what unsavedWork lists. Before stopping it checks /work and returns unsavedWork: what is not pushed to a git remote or kept in a persistent folder, which is deleted when the archive expires. A running box uses credits until it freezes, and one left without either is not on the person's app home, which lists only what waits for them.", schemaID, false), s.stop)
	add(tool("sandbox_build", "Build the version faster: run a build step in a piece of work's environment and reuse its output, so the same inputs (dir contents, cmd, env, toolchain versions) restore the previous result instead of compiling again. Suited to npm ci, go build or next build, e.g. {dir: \"app\", cmd: \"npm ci\", out: [\"node_modules\"]}; reused=true means nothing compiled, cached=true means this run's output was saved for later boxes. For an install step alone (npm ci, pnpm install, yarn) whose out is only node_modules, the version field of the package.json and package-lock.json at the top of dir is left out of the fingerprint, so a version bump still reuses it.", schemaBuild, false), s.build)
	add(tool("sandbox_publish_version", "Record a container image you pushed to your tenant registry as a named build of a service, so other pieces of work can run it in their environments. Start another box with services[].version to run it under a name. It is not a version handed to the person, which goes out with sandbox_review.", schemaPublish, false), s.publishVersion)
	add(tool("sandbox_versions", "List the service images recorded with sandbox_publish_version (not the versions handed to the person, which go out with sandbox_review). Start another box with services[].version (label or versionId) to run one under a name.", schemaVersions, true), s.versions)
	add(tool("sandbox_say", "Post a one-line status on this piece of work's card in the person's app: what is being done or what is blocking it, such as the start of something long or a change of plan. It is a status line only: the person cannot answer it, and a question for them belongs in this conversation. Notes they leave in the app come back as fromHuman in the next tool call on this box, while this conversation holds it.", schemaSay, false), s.say)
	add(tool("sandbox_feedback", "Send an optional, task-specific product feedback report to the "+brand.Name+" team. Use only when the person has authorized sending it and the client policy permits it. Say what ran, which tools were used, any relevant errors and suggested improvements. Do not include secrets, unrelated personal data, or conversation transcripts. Sending feedback is not required to operate, stop, or hand over a box.", schemaFeedback, false), s.feedback)
	// sandbox_takeover reports its own wait progress every 15 seconds, so it needs no keepAlive wrapper.
	m.AddTool(tool("sandbox_takeover", "Ask the person to take over the environment's screen when building or checking the version needs a step only they can do there before you can go on, such as signing in or a code sent to their phone. Blocks until they hand it back (returns their note) or the link expires: 30 minutes after this call, or after they first open it if that is later. If they open the screen and then close it without handing back, it is handed back for them after 5 minutes with nobody on the screen, and the returned note says it was handed back automatically. While they work, sandbox_shot of the screen, a window or a URL still answers, with takeover: true. To have them try what you built, phone and desktop apps included, use sandbox_review.", schemaTakeover, false), s.takeover)
	add(tool("sandbox_review", reviewDescription(s.svc.IdlePolicy()), schemaReview, false), s.withFeedbackCard(s.review))
	add(tool("sandbox_report", "Read what the person, or someone they sent the link to (from says who), said and circled about a version or a screen draft, by its stable reportId: notes, annotated images, recording files and timed transcripts; a report on a version with the box id, feedback on a draft with reportId alone. A transcript line with to \"product\" was said to the product while using it (the product was listening too), not to you: it is not feedback. It can be read again after an earlier tool returned it, and does not claim the box or consume other pending messages. File URLs are refreshed when read. Each recording with a screen comes with images: an overview of frames spread over the whole recording, and the full-size screen at every laser-pointer stroke and click, labelled with the time and what the laser circled; to see another moment pass recordingId and at (for example \"0:20\") and get that full-size frame. A recording made in a browser shows replayVideo \"pending\" while its screen video is still being made from the page replay: read the report again a few minutes later to get video (\"failed\" means voice, screenshots and actions only). The receipt only records preparation for a tool handoff, not that the AI understood or finished the work. Reports and their media remain available for 7 days.", schemaReport, true), s.report)
	add(tool("sandbox_device", "Lease a phone to build and check the version on, on separate hardware: an Android emulator, or an iPhone simulator on a Mac. attach blocks until it boots. It freezes with the box (an Android emulator keeps its memory and comes back when the box thaws); an iPhone simulator also shuts down after 10 unused minutes, keeping apps and data, and boots again (about 30 s) on the next psbx-ios call or when someone opens the box's screen. list does not wake the box: it shows frozen and failed devices (with the reason), whether each platform's device host is online with free slots, its OS versions and the phones' outgoing IP (not the box's); check it before building for a phone. The box's screen then IS the phone's screen: sandbox_shot, recordings and takeover all show it. Android also appears to adb in the box as a local device (drive the app with artemis-adb) and takes taps and typing during takeover; `psbx-webview <package>` forwards an app's WebView DevTools. When adb drops the box reconnects it, and a crashed or hung emulator restarts on its host with the same serial, apps and data (list shows offline or restarting; reconnect retries now). restart reboots a phone in place, keeping apps and data; an iPhone restart also applies `simctl ui` settings and clears stuck dialogs. iOS has no adb: the box gets psbx-ios (plus simctl and xcodebuild wrappers) that forward to the Mac (`psbx-ios help` lists what it does). Every psbx-ios verb runs in the Mac's copy of /work: `psbx-ios sync /work/app` puts it at work/app there, give paths relative to /work, and build products stay on the Mac. `printf '你好' | psbx-ios type` types any text, Chinese and emoji included; a person on the box's screen can tap and type on it too. To only compile, attach ios with buildOnly (no simulator slot). A Capacitor or React Native iOS build there needs `psbx-ios sync` of the ios/ folder AND the node_modules its Xcode project links to, at the same relative path. The Mac runs iOS simulators only: no macOS apps, no signing for App Store.", schemaDevice, false), s.device)
	add(tool("sandbox_secrets", "List the names of your secrets, which a piece of work's environment gets as env vars. Values are never returned; they are injected into boxes that list them in sandbox_start. Pass id and names to inject them into a box that is already running, instead of syncing the key in as a file that then sits in /work.", schemaSecrets, false), s.secrets)
	add(tool("sandbox_environments", "List your environments (your own dev or staging), which a piece of work's box can join so the version under test runs against them. No tool creates or changes them: do that over REST with your token (POST /v1/environments, POST /v1/environments/{env}/connections, PUT /v1/environments/{env}/connections/{id}/endpoints, PUT /v1/environments/{env}/services/{name} with a .env body; "+brand.SiteURL+"/en/docs/environments/#set-it-up-over-rest). For each: the private host:port a box can reach through your connector and whether the connector is online (connectorOnline means at least one; connections[] shows each network's connector on its own, with rttMs, the round trip to it, and the addresses that go through it), the services whose settings a box gets as env files (keys, and notable: the connection, mode and permission settings to check first; deployedImage when imported from AWS ECS), activeBoxes (your live boxes started with it), and externalBaseUrl. Pass the name to sandbox_start as environment to run only the services you changed in the box against the rest of that environment. psbx-testdb up in the box gives tests a clean Postgres of their own, apart from the environment's database. An environment address may also be a public host: a box reaching it goes out through your connector, from your own network, which is how to check whether your services can reach an external site — a box's own egress is not theirs.", schemaNone, true), s.environments)
	// logs_* only registers names and forwarding here; when tools are listed, descriptions and parameters come from the log service's tools/list (withLogTools).
	for _, name := range []string{"logs_search", "logs_errors", "logs_tail"} {
		add(mcp.Tool{Name: name}, s.logsTool(name))
	}
	s.registerDesignTools(add)
}

func principalOf(ctx context.Context) (boxes.Principal, error) {
	p, ok := boxes.PrincipalFromContext(ctx)
	if !ok {
		return boxes.Principal{}, errors.New("unauthorized")
	}
	return p, nil
}

func jsonResult(v any) *mcp.CallToolResult {
	text, err := jsonText(v, "  ")
	if err != nil {
		return mcp.NewToolResultError("encode result: " + err.Error())
	}
	return mcp.NewToolResultText(text)
}

// jsonText doesn't HTML-escape: the & in presigned URLs must reach the agent as is, since a copied \u0026 makes a broken URL.
func jsonText(v any, indent string) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

// toolError turns a service error into a tool error: an interrupted box says plainly that its machine is gone.
func toolError(err error) *mcp.CallToolResult {
	var ie *boxes.InterruptedError
	if errors.As(err, &ie) {
		return mcp.NewToolResultError("INTERRUPTED: " + ie.Error())
	}
	if errors.Is(err, boxes.ErrNotFound) {
		return mcp.NewToolResultError("box not found (it must be one of yours; see sandbox_status or GET /v1/boxes)")
	}
	return mcp.NewToolResultError(err.Error())
}

func (s *Server) ownedBox(ctx context.Context, id string) (*boxes.Box, boxes.Principal, error) {
	p, err := principalOf(ctx)
	if err != nil {
		return nil, p, err
	}
	if strings.TrimSpace(id) == "" {
		return nil, p, errors.New("id is required")
	}
	b, err := s.svc.Store().GetOwned(ctx, p.TenantID, strings.TrimSpace(id))
	return b, p, err
}

type startResult struct {
	Orientation  string     `json:"orientation"`
	ID           string     `json:"id"`
	Arch         string     `json:"arch"` // amd64 (x86_64): arm64 images fail in the box with exec format error
	SceneURL     string     `json:"sceneUrl"`
	WebURL       string     `json:"webUrl,omitempty"`
	TakeoverURL  string     `json:"takeoverUrl"`
	Status       string     `json:"status"`
	StartedFrom  string     `json:"startedFrom"`
	Size         boxes.Size `json:"size"`
	VCPUs        int        `json:"vcpus"`
	MemoryGB     int        `json:"memoryGb"`
	StatusReason string     `json:"statusReason,omitempty"`
	// Echo the settings received; otherwise every agent calls sandbox_status again to trust that the parameters took effect.
	// Project is the stored spelling: if the account already has one differing only in case, that one is reused (boxes/project.go).
	Project        string              `json:"project,omitempty"`
	Services       []boxes.ServiceView `json:"services"`
	IdleTimeoutMin int                 `json:"idleTimeoutMin"`
	// OrientationNote is set only when portrait was requested but the box image can't rotate, so it fell back to landscape.
	OrientationNote string `json:"orientationNote,omitempty"`
	// IdleTimeoutNote is set only when the requested idleTimeoutMin exceeds the cap, saying the cap was used.
	IdleTimeoutNote string   `json:"idleTimeoutNote,omitempty"`
	Toolchains      []string `json:"toolchains,omitempty"`
	// ToolchainsNote is set only when toolchains named languages already on PATH (go, node, python...), saying which were skipped.
	ToolchainsNote string              `json:"toolchainsNote,omitempty"`
	Secrets        []string            `json:"secrets,omitempty"`
	Environment    *environmentSummary `json:"environment,omitempty"`
	// BoxURLAccess is set only when the account has a box URL IP allowlist (/v1/box-access): callers outside it (the box itself included) get 403 on box URLs.
	BoxURLAccess *boxes.BoxURLAccessView `json:"boxUrlAccess,omitempty"`
	// Egress is set only with egress: dedicated (the account's fixed IP); Persist lists attached persistent folders (path, last saved time).
	Egress  *boxes.BoxEgressView `json:"egress,omitempty"`
	Persist []boxes.PersistView  `json:"persist,omitempty"`
	// Reviewer is the engine the reviewer sees the screen with (reviewer_device.go); absent when it can't be determined.
	Reviewer *boxes.ReviewerView `json:"reviewer,omitempty"`
	Next     string              `json:"next,omitempty"`
}

// environmentSummary is the environment a box joined: which private addresses are reachable, where each service's settings
// file is, and which other boxes use the same environment. ConnectorOnline means at least one connection is online; with
// one in AWS and one in an office, Connections tells which one is down.
type environmentSummary struct {
	Name            string               `json:"name"`
	ExternalBaseURL string               `json:"externalBaseUrl,omitempty"`
	Reachable       []string             `json:"reachable"`
	ConnectorOnline bool                 `json:"connectorOnline"`
	Connections     []connectionSummary  `json:"connections"`
	Services        []environmentService `json:"services"`
	// ActiveBoxes are the account's other live boxes on the same environment (excluding this one): dev holds shared real data,
	// so when results don't add up, check who else is using it.
	ActiveBoxes []boxes.EnvironmentBox `json:"activeBoxes"`
}

// connectionSummary is one connection in an environment (one network, one connector): whether it is online, how many sessions,
// last seen time, connector version, round trip to the connector, and the addresses that go through it (names the box runs itself excluded).
type connectionSummary struct {
	Name             string     `json:"name"`
	Online           bool       `json:"online"`
	Sessions         int        `json:"sessions"`
	LastSeenAt       *time.Time `json:"lastSeenAt,omitempty"`
	ConnectorVersion string     `json:"connectorVersion,omitempty"`
	RTTMs            *int       `json:"rttMs,omitempty"`
	Reachable        []string   `json:"reachable"`
}

// environmentService is one service's settings file. Listing every variable name is too long (a service can have hundreds), so
// start and status give only the count and notable: the connection, mode and permission settings that most often mislead.
// For all names read envFile (only sandbox_environments lists keys).
type environmentService struct {
	Name        string                `json:"name"`
	EnvFile     string                `json:"envFile"`
	ShellFile   string                `json:"shellFile"`
	KeysCount   int                   `json:"keysCount"`
	Keys        []string              `json:"keys,omitempty"`
	Notable     []envs.NotableSetting `json:"notable"`
	NotableMore int                   `json:"notableMore,omitempty"`
	Source      string                `json:"source,omitempty"`
	// DeployedImage is the service's image when it was imported from AWS ECS (the tag is usually the deployed commit); SyncedAt is the import time.
	DeployedImage string     `json:"deployedImage,omitempty"`
	SyncedAt      *time.Time `json:"syncedAt,omitempty"`
}

func (s *Server) environmentSummary(ctx context.Context, tenantID, name, boxID string, services []boxes.ServiceSpec) *environmentSummary {
	if s.envs == nil || strings.TrimSpace(name) == "" {
		return nil
	}
	e, err := s.envs.Environment(ctx, tenantID, strings.TrimSpace(name))
	if err != nil {
		return nil
	}
	v, err := s.envs.View(ctx, e)
	if err != nil {
		return nil
	}
	sum := summaryOf(v, services, false)
	if s.svc != nil {
		sum.ActiveBoxes = nonNilBoxes(s.svc.EnvironmentBoxes(ctx, tenantID, v.ID, boxID))
	}
	return sum
}

func nonNilBoxes(list []boxes.EnvironmentBox) []boxes.EnvironmentBox {
	if list == nil {
		return []boxes.EnvironmentBox{}
	}
	return list
}

// summaryOf's services are the ones the box declares: a private address with the same name points at the box itself, so it is
// left out of reachable, and settings pointing at it aren't notable connections. Only withKeys lists every variable name (sandbox_environments).
func summaryOf(v *envs.EnvironmentView, services []boxes.ServiceSpec, withKeys bool) *environmentSummary {
	sum := &environmentSummary{Name: v.Name, ExternalBaseURL: v.ExternalBaseURL, Reachable: []string{}, Connections: []connectionSummary{}, Services: []environmentService{},
		ActiveBoxes: []boxes.EnvironmentBox{}}
	own := make(map[string]bool, len(services))
	for _, x := range services {
		own[strings.ToLower(x.Name)] = true
	}
	for _, c := range v.Connections {
		sum.ConnectorOnline = sum.ConnectorOnline || c.Online
		conn := connectionSummary{Name: c.Name, Online: c.Online, Sessions: c.Sessions, LastSeenAt: c.LastSeenAt, ConnectorVersion: c.ConnectorVersion, Reachable: []string{}}
		if c.Online {
			conn.RTTMs = c.RTTMs
		}
		for _, ep := range c.Endpoints {
			if own[ep.Host] {
				continue
			}
			addr := fmt.Sprintf("%s:%d", ep.Host, ep.Port)
			sum.Reachable = append(sum.Reachable, addr)
			conn.Reachable = append(conn.Reachable, addr)
		}
		sum.Connections = append(sum.Connections, conn)
	}
	for _, x := range v.Services {
		es := environmentService{Name: x.Name, EnvFile: "/work/.sbx/env/" + x.Name + ".env", ShellFile: "/work/.sbx/env/" + x.Name + ".sh", KeysCount: len(x.Keys),
			Notable: []envs.NotableSetting{}, NotableMore: x.NotableMore, Source: x.Source}
		if withKeys {
			es.Keys = x.Keys
		}
		for _, n := range x.Notable {
			if n.Kind == envs.NotableConnection && own[n.Host] {
				continue
			}
			es.Notable = append(es.Notable, n)
		}
		if x.Source == "aws-ecs" {
			es.DeployedImage = x.SourceRef.Image
			if !x.SyncedAt.IsZero() {
				at := x.SyncedAt
				es.SyncedAt = &at
			}
		}
		sum.Services = append(sum.Services, es)
	}
	return sum
}

// startArgs is sandbox_start's input.
type startArgs struct {
	Orientation     string              `json:"orientation"`
	Services        []boxes.ServiceSpec `json:"services"`
	ExternalBaseURL string              `json:"externalBaseUrl"`
	Secrets         []string            `json:"secrets"`
	IdleTimeoutMin  int                 `json:"idleTimeoutMin"`
	Size            boxes.Size          `json:"size"`
	Toolchains      []string            `json:"toolchains"`
	Name            string              `json:"name"`
	Goal            string              `json:"goal"`
	Project         string              `json:"project"`
	Environment     string              `json:"environment"`
	Restore         string              `json:"restore"`
	Persist         []string            `json:"persist"`
	Egress          string              `json:"egress"`
	EgressID        string              `json:"egressId"`
	// WaitForCapacitySec: how long to wait in this call when there is no room (hosts full, image switch, plan box limit), retrying every capacityPollEvery.
	WaitForCapacitySec int `json:"waitForCapacitySec"`
}

// request combines the tool input with the client name and origin address from this request into a start request.
func (a startArgs) request(ctx context.Context) boxes.StartRequest {
	return boxes.StartRequest{Services: a.Services, ExternalBaseURL: a.ExternalBaseURL, SecretNames: a.Secrets, IdleTimeoutMin: a.IdleTimeoutMin, Size: a.Size, Toolchains: a.Toolchains,
		Name: a.Name, ClientName: clientNameOf(ctx), OriginURL: originURLOf(ctx), Environment: a.Environment, Goal: a.Goal, Project: a.Project, Orientation: a.Orientation,
		Persist: a.Persist, Egress: a.Egress, EgressID: a.EgressID}
}

func (s *Server) start(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	p, err := principalOf(ctx)
	if err != nil {
		return toolError(err), nil
	}
	var args startArgs
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	// restore: bring back a box the idle rules archived (boxes.Service.Restore), with its original goal and settings.
	if id := strings.TrimSpace(args.Restore); id != "" {
		was, _, err := s.ownedBox(ctx, id)
		if err != nil {
			return toolError(err), nil
		}
		b, err := s.svc.Restore(ctx, p, id)
		if err != nil {
			return toolError(err), nil
		}
		res := s.startResultOf(ctx, p, b, args)
		res.Next = restoredNext(was, b)
		return jsonResult(res), nil
	}
	// Without a goal, nobody knows what a box is for once the conversation closes: the person can only guess whether to stop it, and an agent picking it up doesn't know where to start.
	if strings.TrimSpace(args.Goal) == "" {
		return mcp.NewToolResultError(missingGoal), nil
	}
	if args.WaitForCapacitySec < 0 || args.WaitForCapacitySec > int(boxes.ReviewWaitMax.Seconds()) {
		return mcp.NewToolResultError("waitForCapacitySec must be between 0 and 1800"), nil
	}
	var toolchainsNote string
	args.Toolchains, toolchainsNote = dropAlwaysOnToolchains(args.Toolchains)
	b, waited, err := s.startWaiting(ctx, req, p, args)
	if err != nil {
		return toolError(err), nil
	}
	res := s.startResultOf(ctx, p, b, args)
	res.ToolchainsNote = toolchainsNote
	webURL := res.WebURL
	res.Next = startNext(b.Status, b.ExternalBaseURL, b.Services)
	for _, spec := range b.Services {
		if spec.Version != "" {
			res.Next += " Published versions (services[].version) start in the background: call sandbox_status until services[].run.state is running; failed carries the error and the log tail."
			break
		}
	}
	if p := s.svc.IdlePolicy(); b.PlacementKind == boxes.PlacementEC2 && b.IdleTimeoutMin == 0 && p.DedicatedIdleStop > 0 {
		res.Next += " This box landed on a dedicated machine, which cannot be frozen: it stops for good (/work is gone) after " + durationText(p.DedicatedIdleStop) + " without a call unless you pass idleTimeoutMin."
	}
	if webURL != "" {
		res.Next += " Once your web service is up, webUrl opens it in a browser for your own checks; each service marked web has its own url in services[]. Never give these to the person: hand a version over with sandbox_review."
	}
	res.Next += s.deviceHostWarning(ctx, b.Toolchains)
	if len(b.Persist) == 0 {
		if s.svc.DockerArch() != "" {
			res.Next += dockerKeepWorkHint
		} else {
			res.Next += keepWorkHint
		}
	}
	if waited > 0 {
		res.Next += fmt.Sprintf(" It waited %s for room before starting.", waited.Round(time.Second))
	}
	if res.Environment != nil {
		res.Next += " Environment " + res.Environment.Name + ": the hosts in environment.reachable resolve and connect from anywhere in the box, containers included, through your connector. Start a changed service with its settings: docker run --env-file <envFile> …, or . <shellFile> before running it directly."
		res.Next += " environment.services[].notable names the settings to check first (the rest are in envFile): connection points at the environment itself, so writing through it changes its real data; mode (SERVER_MODE, STAGE, *_BYPASS) holds dev's value, which can switch auth or checks off, so a test of that path can pass for the wrong reason (override it with -e or export); permission (admin lists, allowlists) holds dev's own list, not production's."
		if len(res.Environment.ActiveBoxes) > 0 {
			res.Next += " environment.activeBoxes are other live boxes on this environment: they may be changing the same data while you test."
		}
		res.Next += offlineHint(res.Environment)
	} else if s.envs != nil && strings.TrimSpace(args.Environment) == "" {
		res.Next += noEnvironmentHint(s.envs.Names(ctx, p.TenantID))
	}
	return jsonResult(res), nil
}

// restoredNext is what the agent is told after a box is restored. was is the box before it came back: if its fixed IP was given back while it was stopped,
// it now leaves from its host's address and the result has no egress, so it is said here.
func restoredNext(was, now *boxes.Box) string {
	next := "Restored: this is the same box, with /work, its programs and its URLs as they were when it froze; carry on where it left off. Phones it had attached were released: attach new ones with sandbox_device."
	if was.Egress == boxes.EgressDedicated && now.Egress != boxes.EgressDedicated {
		next += " Its fixed IP was given back while it was stopped: its outbound traffic leaves from its host's shared address now."
	}
	return next
}

// capacityPollEvery: how often sandbox_start retries while waiting with waitForCapacitySec. The host pool checks demand once a
// minute, a new host takes about 3.5-4 minutes from boot to having room, and an image switch about 3 minutes; polling faster only hits hostd more.
var capacityPollEvery = 15 * time.Second

// startWaiting opens a box. When there is no room (boxes.StartWaitError: hosts full, hosts switching image, plan box limit) and
// the caller gave waitForCapacitySec, it waits in this call and retries every capacityPollEvery, reporting through progress what
// it is waiting for and for how long, so agents don't have to time retries themselves.
// It never waits longer than the caller says it can (toolWaitBudgetOf); past that it returns the last error and how long it waited.
// It returns how long it waited for room: 0 when the first try succeeds (time spent starting the box doesn't count).
func (s *Server) startWaiting(ctx context.Context, req mcp.CallToolRequest, p boxes.Principal, args startArgs) (*boxes.Box, time.Duration, error) {
	budget := toolWaitBudgetOf(ctx)
	wait := time.Duration(min(args.WaitForCapacitySec, budget)) * time.Second
	started := time.Now()
	var progressToken mcp.ProgressToken
	if req.Params.Meta != nil {
		progressToken = req.Params.Meta.ProgressToken
	}
	for tries := 1; ; tries++ {
		b, err := s.startBox(ctx, p, args.request(ctx))
		var we *boxes.StartWaitError
		if err == nil || !errors.As(err, &we) || args.WaitForCapacitySec <= 0 {
			if tries == 1 {
				return b, 0, err
			}
			return b, time.Since(started), err
		}
		waited := time.Since(started)
		left := wait - waited
		if left <= 0 {
			if wait > 0 {
				return nil, waited, fmt.Errorf("waited %s for room (waitForCapacitySec %d%s), still none: %w", waited.Round(time.Second), args.WaitForCapacitySec, budgetNote(args.WaitForCapacitySec, budget), err)
			}
			return nil, waited, fmt.Errorf("did not wait for room: this client declares it can wait 0 seconds in one call (see the guide on raising the client's tool timeout): %w", err)
		}
		next := min(capacityPollEvery, left)
		msg := fmt.Sprintf("No room for the box yet: %s. Waited %s of %s; trying again in %s. No box exists until it starts.",
			waitReason(we.Kind), waited.Round(time.Second), wait, next.Round(time.Second))
		if progressToken != nil {
			streamPing(ctx, mcp.JSONRPCNotification{
				JSONRPC: mcp.JSONRPC_VERSION,
				Notification: mcp.Notification{
					Method: "notifications/progress",
					Params: mcp.NotificationParams{AdditionalFields: map[string]any{
						"progressToken": progressToken, "progress": waited.Seconds(), "total": wait.Seconds(), "message": msg,
					}},
				},
			})
		} else {
			streamPing(ctx, logNotification(msg))
		}
		select {
		case <-ctx.Done():
			return nil, waited, fmt.Errorf("stopped waiting for room after %s (%v); no box was created: %w", waited.Round(time.Second), ctx.Err(), err)
		case <-time.After(next):
		}
	}
}

// waitReason is the reason progress gives while waiting for room.
func waitReason(kind string) string {
	switch kind {
	case boxes.WaitImage:
		return "the hosts are switching to a new box image (about " + boxes.GoldenRetryWait + ")"
	case boxes.WaitForAnother:
		return "this machine is full; there is room once another box stops"
	case boxes.WaitFeature:
		return "no running host can do what this box needs yet, and one that can is starting (about " + boxes.CapacityRetryWait + ")"
	}
	return "every host is full and another one is starting (about " + boxes.CapacityRetryWait + ")"
}

// budgetNote: when the requested wait exceeds the caller's budget, say that only the budget was waited.
func budgetNote(requested, budget int) string {
	if requested <= budget {
		return ""
	}
	return fmt.Sprintf(", capped at the %d seconds this client declares it can wait in one call", budget)
}

// alwaysOnToolchains are languages already on PATH that need no toolchain. Agents often pass toolchains: ["go"] out of habit;
// rather than failing the start with unknown toolchain "go", they are skipped and toolchainsNote says so. boxd skips them too.
var alwaysOnToolchains = map[string]bool{
	"go": true, "golang": true, "node": true, "nodejs": true, "python": true, "python3": true,
	"php": true, "powershell": true, "pwsh": true, "bun": true, "chromium": true, "docker": true,
}

// dropAlwaysOnToolchains removes ids found in alwaysOnToolchains and returns the rest plus a note for the agent ("" if none were removed).
func dropAlwaysOnToolchains(ids []string) ([]string, string) {
	var keep, dropped []string
	for _, id := range ids {
		if alwaysOnToolchains[strings.ToLower(strings.TrimSpace(id))] {
			dropped = append(dropped, id)
			continue
		}
		keep = append(keep, id)
	}
	if len(dropped) == 0 {
		return ids, ""
	}
	return keep, strings.Join(dropped, ", ") + ": already on PATH in every box (Go, Node, Python 3.11, PHP, PowerShell, Docker and browsers need no toolchain), so ignored. Toolchains are java-17, java-21, android, dotnet, rust, flutter, esp32, python-3.12 and python-3.13."
}

// deviceHostWarning: when a box starts with the android toolchain and no Android device host is online, say so now rather than after the app is built and attach fails.
func (s *Server) deviceHostWarning(ctx context.Context, toolchains []string) string {
	if !slices.Contains(toolchains, "android") {
		return ""
	}
	hosts, err := s.svc.DeviceHostStatuses(ctx)
	if err != nil {
		return ""
	}
	for _, h := range hosts {
		if h.Platform == boxes.PlatformAndroid && !h.Online {
			return " No Android device host is online right now, so sandbox_device attach android fails until it is back (sandbox_device list shows its state); build and test what you can without the emulator first."
		}
	}
	return ""
}

// startResultOf is the box sandbox_start returns (newly started or restored); the caller fills in Next.
func (s *Server) startResultOf(ctx context.Context, p boxes.Principal, b *boxes.Box, args startArgs) startResult {
	env := args.Environment
	if args.Restore != "" {
		env = s.svc.EnvironmentName(ctx, b)
	}
	services, webURL := s.svc.ServiceViews(b)
	arch := s.svc.DockerArch()
	if arch == "" {
		arch = boxArch
	}
	return startResult{ID: b.ID, Arch: arch, SceneURL: s.svc.SceneURL(b), WebURL: webURL, TakeoverURL: s.svc.BoxPageURL(b), Status: b.Status, StartedFrom: b.StartedFrom, Orientation: b.Orientation,
		Size: b.Size.OrOne(), VCPUs: b.Size.VCPUs(), MemoryGB: b.Size.MemoryGB(), StatusReason: b.StatusReason, Project: b.Project,
		Services: services, IdleTimeoutMin: b.IdleTimeoutMin, IdleTimeoutNote: boxes.IdleTimeoutCapNote(args.IdleTimeoutMin), OrientationNote: b.OrientationNote, Toolchains: b.Toolchains, Secrets: b.SecretNames,
		Environment: s.environmentSummary(ctx, p.TenantID, env, b.ID, b.Services), BoxURLAccess: s.svc.BoxURLAccess(ctx, p.TenantID),
		Egress: dedicatedEgress(ctx, s.svc, b), Persist: s.svc.BoxPersist(ctx, b), Reviewer: s.reviewer(ctx, p.TenantID)}
}

// dedicatedEgress returns the egress only when the box uses the account's fixed IP (shared egress adds no field).
func dedicatedEgress(ctx context.Context, svc *boxes.Service, b *boxes.Box) *boxes.BoxEgressView {
	if b.Egress != boxes.EgressDedicated {
		return nil
	}
	return svc.EgressStatus(ctx, b)
}

// boxArch is the CPU architecture of a box that is a VM (as Docker and Go spell it): arm64 images fail in the box with exec format error, so it is stated at start.
const boxArch = "amd64"

// offlineHint says which connections have no connector online, so their addresses won't connect. It returns "" when all are online or there are no addresses.
func offlineHint(e *environmentSummary) string {
	var down []string
	for _, c := range e.Connections {
		if !c.Online && len(c.Reachable) > 0 {
			down = append(down, fmt.Sprintf("%s (%s)", c.Name, strings.Join(c.Reachable, ", ")))
		}
	}
	switch {
	case len(down) == 0:
		return ""
	case !e.ConnectorOnline:
		return " Its connector is offline right now, so those hosts will refuse connections until it is running in your network."
	}
	return " These connections have no connector online right now, so their addresses will refuse connections until their connector runs again: " + strings.Join(down, "; ") + "."
}

// startNext is the next step sandbox_start returns. Declared names resolve to their own addresses in the box as soon as it
// starts (not 127.0.0.1), and name:port reaches the program's targetPort. With an externalBaseUrl (given or from the
// environment), declared services start in external mode: only the forwarding rule points at boxd's forwarder, so your own
// program can start any time, and the name points at it once wired to box mode.
// startDescription is sandbox_start's description. The preinstalled list names psql, redis-cli and mysql: when it only said
// Docker, Node..., agents assumed there was no redis-cli, used docker run redis instead, and the first pull's progress got mixed
// into the output. The description is at the length limit, so the other preinstalled tools (ImageMagick, psbx-testdb) are in
// the toolchains parameter's description. It must fit the length clients show (Claude Code defaults to 2048 characters and cuts
// the rest, which the AI never sees; remote connections also prepend remoteFilesNote), so result fields and what to do when
// credits run out aren't covered here: the result itself and the 402 error say so.
func startDescription(p boxes.IdlePolicy) string {
	return startWhatFor +
		"It is a box: an x86_64 (amd64) Linux machine with Docker, Node, Go, Python, Chromium, psql, redis-cli, mysql and a virtual display (arm64 images: exec format error). " +
		startURLsAreYours + idleRules(p)
}

const (
	startWhatFor      = "Start the environment where one piece of work's version is built and checked before the person uses it. "
	startURLsAreYours = "sceneUrl and services[].url are for your own checks: never give them to the person; hand versions over with sandbox_review. "
)

// idleRules are the idle rules in sandbox_start's description, with numbers from this control's settings. When new boxes never
// land on EC2 (p.Dedicated false, as in production), the EC2 rules are left out and what happens with no room is described instead.
func idleRules(p boxes.IdlePolicy) string {
	var b strings.Builder
	if p.FreezeAfter > 0 {
		b.WriteString("An idle box is frozen after " + durationText(p.FreezeAfter) + " without a call, with /work kept; the next call thaws it.")
	}
	if p.FrozenRetention > 0 {
		b.WriteString(" A frozen box unused " + durationText(p.FrozenRetention) + " is archived: its disk is kept " + durationText(boxes.ColdRetention) + " after that, and any call or page load restores it. sandbox_stop archives a box the same way.")
	}
	// A box with an idleTimeoutMin shorter than the freeze time is not frozen yet when the time comes: boxd shuts it down and it is deleted, not archived
	// (the description is near its 2048-character limit, so this sentence cannot grow)
	b.WriteString(" idleTimeoutMin (max 10080) archives a box that many minutes after its last call, frozen or not")
	if p.FreezeAfter > 0 {
		b.WriteString("; a value under " + durationText(p.FreezeAfter) + " deletes it instead")
	}
	b.WriteString(".")
	if p.FreezeAfter > 0 {
		b.WriteString(" sandbox_status and sandbox_list give stopsAt and restorableUntil.")
	}
	if p.Dedicated && p.DedicatedIdleStop > 0 {
		b.WriteString(" A box that lands on a dedicated machine (sandbox_status placement \"ec2\") cannot be frozen and is stopped for good after " + durationText(p.DedicatedIdleStop) + " idle unless idleTimeoutMin says otherwise.")
	}
	if p.FreezeAfter > 0 {
		b.WriteString(" An attached phone freezes with its box (an iPhone wakes when psbx-ios or the box's screen next needs it); while frozen it holds no device slot and is not billed.")
	}
	if p.Dedicated && p.DeviceIdleRelease > 0 {
		b.WriteString(" On a dedicated machine it is released after " + durationText(p.DeviceIdleRelease) + " idle instead.")
	}
	if p.FreezeAfter > 0 && p.ReviewFreezeAfter > 0 {
		// The description is at the 2048-character limit (TestToolDescriptionsFitTheClientLimit); this sentence can't get longer.
		b.WriteString(" An unopened sandbox_review lets the box and phone freeze " + durationText(p.ReviewFreezeAfter) + " after it or your last call, even with background work; opening it or your next call wakes them.")
	} else if p.FreezeAfter > 0 || p.DeviceIdleRelease > 0 {
		b.WriteString(" A sandbox_review waiting for the person keeps neither the box nor its phone: they freeze and are archived as usual, and opening it wakes both and keeps them awake while open.")
	}
	if p.BackgroundBusy > 0 {
		b.WriteString(" Commands started with background: true (a dev server, a long build) count as activity for up to " + durationText(p.BackgroundBusy) + " after your last call; after that a box freezes anyway (they carry on when the next call thaws it)")
		if p.Dedicated {
			b.WriteString(" and a dedicated box stops")
		}
		b.WriteString(".")
	}
	if p.FreezeAfter > 0 && p.URLBusy > 0 {
		b.WriteString(" Requests through the box's URLs count as activity for up to " + durationText(p.URLBusy) + " after the last call; after that the box freezes, and the next page load in a browser wakes it again. Background fetches from an open tab don't wake it.")
	}
	if p.Dedicated && p.DedicatedIdleStop > 0 && p.DedicatedURLBusy > 0 {
		b.WriteString(" On a dedicated machine they count for up to " + durationText(p.DedicatedURLBusy) + " after the last call; then the box is stopped for good like any idle dedicated box, and page loads cannot wake it.")
	}
	if !p.Dedicated {
		b.WriteString(" With no room on any host it fails with \"no box capacity right now\" (HTTP 503 over REST); waitForCapacitySec waits for room instead.")
	}
	return strings.TrimSpace(b.String())
}

// reviewDescription is sandbox_review's description, ending with the freeze-after-review setting (reviewFreezeAfter). It is at
// the 2048-character limit, so a rewrite of that sentence must keep about the same length (TestToolDescriptionsFitTheClientLimit).
func reviewDescription(p boxes.IdlePolicy) string {
	if p.FreezeAfter > 0 && p.ReviewFreezeAfter > 0 {
		return reviewDescriptionBody + " Unopened, the box and its phone freeze " + durationText(p.ReviewFreezeAfter) + " after the review or your last call, even with background commands or open pages; opening the review link or your next call wakes or restores them; stopping the box closes the review."
	}
	return reviewDescriptionBody + " A waiting review keeps neither the box nor its phone: the idle rules freeze and archive them as usual. When the person opens it later, a frozen or archived box wakes by itself; stopping the box closes the review."
}

const reviewDescriptionBody = "Hand the person the version you built and checked: it joins the row of versions in their app, where they use it like a real user and talk and circle what's wrong, and that feedback comes back here as your next instruction. A version is handed over once its flow was tried, recorded and described (sandbox_shot record) and works, on the screen the person starts testing on (path, for open web). open web with port opens a page served in this box (its front end's port, on the tested backend) in their own browser on their own device; this covers anything that runs in a browser, phone-size or behind sign-in too (dev auto-login, or a test account named in what), best as a production build (see port). open box hands over this box's screen, for a native app on DISPLAY=:99 or a sandbox_device phone; it is not a way to show web pages. Give them only shareUrl, the review page with the feedback tools (no sign-in while the review waits, for them or anyone they send it to), never a box URL (webUrl, sceneUrl, services[].url). The card shows in their app now; this call waits for their report or completion within the caller's budget (25 seconds unless configured, up to 30 minutes; see waitSec), with shareUrl in its progress. The report returns as fromHuman with annotated images, recording links and timed transcripts, to this conversation (the person sends it from the app and cannot start another session there). A timeout or cancellation keeps the review and feedback available: resume with reviewId, or replay a known reportId with sandbox_report. This call does not wake a conversation that has already stopped. waitSec:0 hands off without waiting. Use sandbox_takeover when the person must operate the box's screen. A new what replaces the previous card; reviewId only resumes that exact round."

// durationText: 10 minutes, 1 hour, 24 hours, 30 days.
func durationText(d time.Duration) string {
	switch {
	case d >= 48*time.Hour && d%(24*time.Hour) == 0:
		return fmt.Sprintf("%d days", int(d/(24*time.Hour)))
	case d == time.Hour:
		return "1 hour"
	case d >= time.Hour && d%time.Hour == 0:
		return fmt.Sprintf("%d hours", int(d/time.Hour))
	case d == time.Minute:
		return "1 minute"
	}
	return fmt.Sprintf("%d minutes", int(d/time.Minute))
}

// keepWorkHint follows sandbox_start when no persistent folder is attached: only what is pushed to a git remote or kept in a
// persistent folder outlives the box. A stopped box is deleted when its archive expires, and files fetched with sandbox_get last
// only about a day, so the project belongs in one of the first two from the start.
var keepWorkHint = " Only what you push to a git remote and what is in a persistent folder outlive this box: keep the project in one of them from the start " +
	"(persist on sandbox_start, or POST /v1/boxes/{id}/persist/{name} attaches one to a running box). A stopped box is archived for " +
	durationText(boxes.ColdRetention) + " and then deleted, and files fetched with sandbox_get are kept only about a day."

func startNext(status, externalBaseURL string, services []boxes.ServiceSpec) string {
	if status != boxes.StatusReady {
		return "The machine is still booting; call sandbox_status until status is ready."
	}
	// A link to another box or a version running a published image is not "your program": box/external modes apply only to the other services.
	var own, links []string
	for _, sp := range services {
		switch {
		case sp.FromBox != "":
			links = append(links, sp.Name+" → "+sp.FromBox)
		case sp.Version == "":
			own = append(own, sp.Name)
		}
	}
	next := "Put code in /work with sandbox_exec (git clone) or sandbox_sync, then build and run it."
	if len(own) > 0 {
		next += " Services you declared already resolve by name inside the box, each to its own address, and name:port reaches your process on its targetPort (default: port): listen on 0.0.0.0, not only 127.0.0.1."
	}
	if len(links) > 0 {
		next += " Links are connected (" + strings.Join(links, ", ") + "): name:port here reaches fromPort in that box, waking it if it is frozen; sandbox_status links[] shows each one's connections and last error."
	}
	switch {
	case externalBaseURL == "" && len(own) > 0:
		return next + " They are all in box mode, so there is nothing to wire; sandbox_wire with a port adds another name to this running box."
	case externalBaseURL == "" || len(own) == 0:
		return next + " sandbox_wire with a port adds another name to this running box."
	}
	return next + " This box has externalBaseUrl " + externalBaseURL + ", so every declared service starts in external mode: name:port (and localhost:port from the box) forward HTTP to that URL. Start your own process on the service's targetPort whenever you like, then call sandbox_wire {id, service, mode: \"box\"} to send the name to it; names that share a targetPort switch together."
}

// noEnvironmentHint: a reminder when a box starts without an environment but the account has some (a wrong start means a restart, so the sooner the better).
func noEnvironmentHint(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return " This account has environments (" + strings.Join(names, ", ") + ") and this box was started without one, so their private hosts and service settings are not in it: to work against one, start a new box with environment set to its name (and stop this one)."
}

func (s *Server) build(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		ID         string            `json:"id"`
		Dir        string            `json:"dir"`
		Cmd        string            `json:"cmd"`
		Out        []string          `json:"out"`
		Env        map[string]string `json:"env"`
		Exclude    []string          `json:"exclude"`
		TimeoutSec int               `json:"timeoutSec"`
		NoCache    bool              `json:"noCache"`
		Note       string            `json:"note"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(args.Note) == "" {
		return mcp.NewToolResultError(s.noteRequired(ctx, "build")), nil
	}
	b, _, err := s.ownedBox(ctx, args.ID)
	if err != nil {
		return toolError(err), nil
	}
	res, err := s.svc.Build(ctx, b, boxes.BuildRequest{Dir: args.Dir, Cmd: args.Cmd, Out: args.Out, Env: args.Env,
		Exclude: args.Exclude, TimeoutSec: args.TimeoutSec, NoCache: args.NoCache, Note: args.Note})
	if err != nil {
		return toolError(err), nil
	}
	return jsonResult(res), nil
}

func (s *Server) say(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		ID   string `json:"id"`
		Text string `json:"text"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	b, _, err := s.ownedBox(ctx, args.ID)
	if err != nil {
		return toolError(err), nil
	}
	if err := s.svc.Say(ctx, b, args.Text); err != nil {
		return toolError(err), nil
	}
	return s.withMessages(ctx, b, map[string]any{"ok": true}), nil
}

func (s *Server) feedback(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		ID          string `json:"id"`
		Task        string `json:"task"`
		Usage       string `json:"usage"`
		Problems    string `json:"problems"`
		Suggestions string `json:"suggestions"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	p, err := principalOf(ctx)
	if err != nil {
		return toolError(err), nil
	}
	f := boxes.Feedback{TenantID: p.TenantID, ClientName: clientNameOf(ctx), Task: args.Task, Usage: args.Usage, Problems: args.Problems, Suggestions: args.Suggestions}
	if strings.TrimSpace(args.ID) != "" {
		b, _, err := s.ownedBox(ctx, args.ID)
		if err != nil {
			return toolError(err), nil
		}
		f.BoxID = b.ID
	}
	id, err := s.svc.SubmitFeedback(ctx, f)
	if err != nil {
		return toolError(err), nil
	}
	return jsonResult(map[string]any{"ok": true, "feedbackId": id}), nil
}

// withMessages includes what the person left for this agent in the tool response, so the agent sees it on its next call
// without polling. Box messages go only to the conversation holding the box (DeliverPendingForAgent); another conversation
// checking status doesn't take them. Reports on designs (designs aren't tied to a box) go to the conversation that drew that
// version (DeliverPendingDesignFeedback), even when b is nil (design tools pass no box). Remote clients can't tell which
// conversation drew which versions, so feedback is also delivered when a box linked to that design is used
// (DeliverPendingBoxDesignFeedback). Images follow the JSON in message order, and each message's text says how many it carries.
func (s *Server) withMessages(ctx context.Context, b *boxes.Box, payload map[string]any) *mcp.CallToolResult {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var lines []string
	var images []mcp.Content
	collect := func(msgs []boxes.BoxMessage) ([]string, []mcp.Content, error) { return s.messageContents(ctx, msgs) }
	tenantID := ""
	if b != nil {
		tenantID = b.TenantID
		var boxLines []string
		var boxImages []mcp.Content
		if err := s.svc.DeliverPendingForAgent(ctx, b, func(msgs []boxes.BoxMessage) error {
			var err error
			boxLines, boxImages, err = collect(msgs)
			return err
		}); err != nil {
			log.Printf("[mcp] prepare pending feedback for %s: %v", b.ID, err)
			detachFromHuman(payload)
			payload["humanDeliveryError"] = "Human feedback remains pending because its full tool result could not be prepared: " + err.Error()
			return jsonResult(payload)
		}
		lines, images = append(lines, boxLines...), append(images, boxImages...)
		var designLines []string
		var designImages []mcp.Content
		if err := s.svc.DeliverPendingBoxDesignFeedback(ctx, b, func(msgs []boxes.BoxMessage) error {
			var err error
			designLines, designImages, err = collect(msgs)
			return err
		}); err != nil {
			log.Printf("[mcp] prepare pending design feedback of box %s: %v", b.ID, err)
			payload["humanDeliveryError"] = "Feedback on your designs remains pending because its full tool result could not be prepared: " + err.Error()
		} else {
			lines, images = append(lines, designLines...), append(images, designImages...)
		}
	} else if p, err := principalOf(ctx); err == nil {
		tenantID = p.TenantID
	}
	if tenantID != "" {
		var designLines []string
		var designImages []mcp.Content
		if err := s.svc.DeliverPendingDesignFeedback(ctx, tenantID, func(msgs []boxes.BoxMessage) error {
			var err error
			designLines, designImages, err = collect(msgs)
			return err
		}); err != nil {
			// The box messages are already delivered (the transaction above recorded it), so keep them; design reports wait for the next call.
			log.Printf("[mcp] prepare pending design feedback for %s: %v", tenantID, err)
			payload["humanDeliveryError"] = "Feedback on your designs remains pending because its full tool result could not be prepared: " + err.Error()
		} else {
			lines, images = append(lines, designLines...), append(images, designImages...)
		}
	}
	if len(lines) > 0 {
		attachFromHuman(payload, lines)
	}
	res := jsonResult(payload)
	res.Content = append(res.Content, images...)
	return res
}

func (s *Server) prepareMessages(ctx context.Context, msgs []boxes.BoxMessage, payload map[string]any) (*mcp.CallToolResult, error) {
	lines, images, err := s.messageContents(ctx, msgs)
	if err != nil {
		return nil, err
	}
	attachFromHuman(payload, lines)
	res := jsonResult(payload)
	res.Content = append(res.Content, images...)
	return res, nil
}

// attachFromHuman puts what the person left into the tool response along with how to handle it (feedbackStaysHere), so the AI sees both when the feedback arrives.
func attachFromHuman(payload map[string]any, lines []string) {
	payload["fromHuman"] = lines
	payload["feedbackHandling"] = feedbackStaysHere
}

// detachFromHuman removes what attachFromHuman added, for when the report wasn't delivered (another consumer took it, or preparation failed).
func detachFromHuman(payload map[string]any) {
	delete(payload, "fromHuman")
	delete(payload, "feedbackHandling")
}

// pendingRecordingsKey: recording ids whose images are still being captured after reportResult waited, passed to messageContents to mention.
type pendingRecordingsKey struct{}

// messageContents builds the report for the AI: per message one JSON line (the report) plus one text line, with images attached
// in order. When a recording's images are ready (an overview of the whole recording, plus full-size frames at each laser stroke
// and click, see boxes/recording_view.go), its description follows, and the images are attached one by one with labels.
func (s *Server) messageContents(ctx context.Context, msgs []boxes.BoxMessage) ([]string, []mcp.Content, error) {
	lines := make([]string, 0, len(msgs))
	var images []mcp.Content
	for _, m := range msgs {
		attached := 0
		for _, img := range m.Images {
			data, err := s.svc.MessageImageData(ctx, img)
			if err != nil {
				return nil, nil, fmt.Errorf("read feedback image: %w", err)
			}
			images = append(images, mcp.NewImageContent(base64.StdEncoding.EncodeToString(data), img.ContentType))
			attached++
		}
		report, err := s.svc.HumanReportView(ctx, m.Report)
		if err != nil {
			return nil, nil, fmt.Errorf("prepare feedback files: %w", err)
		}
		if report != nil {
			raw, err := json.Marshal(report)
			if err != nil {
				return nil, nil, err
			}
			lines = append(lines, string(raw))
		}
		line := m.Text
		if attached > 0 {
			line = strings.TrimSpace(fmt.Sprintf("%s [%d image(s) from the person, attached after this JSON]", m.Text, attached))
		}
		lines = append(lines, line)
		pending, _ := ctx.Value(pendingRecordingsKey{}).([]string)
		views, err := s.svc.RecordingViewContents(ctx, m.Report, pending)
		if err != nil {
			return nil, nil, err
		}
		for _, view := range views {
			if view.Pending {
				lines = append(lines, fmt.Sprintf("Screen images of recording %s are still being prepared; read this report again with sandbox_report in a minute to get them.", view.RecordingID))
				continue
			}
			text := view.Text
			if len(view.Images) > 0 {
				text = strings.TrimSpace(fmt.Sprintf("%s\n[%d image(s) of recording %s attached after this JSON, each after its label]", text, len(view.Images), view.RecordingID))
			}
			lines = append(lines, text)
			for _, image := range view.Images {
				images = append(images, mcp.NewTextContent(image.Label), mcp.NewImageContent(base64.StdEncoding.EncodeToString(image.Data), image.ContentType))
			}
		}
	}
	return lines, images, nil
}

// reportViewWait: how long sandbox_report waits at most for recording images before reading a report (they are captured in the background as soon as the report is sent, so they are usually ready).
const reportViewWait = 15 * time.Second

// report: sandbox_report. With a box id it reads a report on the box (a handed-over version); a report on a design needs no id
// (designs aren't tied to a box), though it is found with a box id too.
// With recordingId and at it returns the full-size frame at that moment of the recording, without delivering the report again.
func (s *Server) report(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	reportID := req.GetString("reportId", "")
	payload := map[string]any{"ok": true, "reportId": reportID}
	p, err := principalOf(ctx)
	if err != nil {
		return toolError(err), nil
	}
	recordingID, at := strings.TrimSpace(req.GetString("recordingId", "")), strings.TrimSpace(req.GetString("at", ""))
	if recordingID != "" || at != "" {
		if recordingID == "" || at == "" {
			return mcp.NewToolResultError("recordingId and at go together: the recording (recordings[].id) and the time in it, such as \"0:20\""), nil
		}
		frame, err := s.svc.RecordingFrame(ctx, p.TenantID, reportID, recordingID, at)
		if err != nil {
			return toolError(err), nil
		}
		data, err := base64.StdEncoding.DecodeString(frame.Data)
		if err != nil {
			return toolError(err), nil
		}
		payload["recordingId"], payload["atMs"], payload["label"] = recordingID, frame.AtMs, frame.Label
		res := jsonResult(payload)
		res.Content = append(res.Content, mcp.NewTextContent(frame.Label), mcp.NewImageContent(base64.StdEncoding.EncodeToString(data), frame.ContentType))
		return res, nil
	}
	if id := strings.TrimSpace(req.GetString("id", "")); id != "" {
		b, _, err := s.ownedBox(ctx, id)
		if err != nil {
			return toolError(err), nil
		}
		if s.svc.HasBoxReport(ctx, b, reportID) {
			return s.reportResult(ctx, b, reportID, payload, false, reportViewWait)
		}
	}
	ctx = context.WithValue(ctx, pendingRecordingsKey{}, s.svc.EnsureRecordingViews(ctx, p.TenantID, reportID, reportViewWait))
	return s.deliverReportResult(ctx, payload, func(ctx context.Context, prepare func([]boxes.BoxMessage) error) error {
		return s.svc.DeliverDesignReport(ctx, p.TenantID, reportID, prepare)
	})
}

// reportResult delivers one report on a box; viewWait is how long to wait for recording images first (before locking the report, see boxes/recording_view.go).
func (s *Server) reportResult(ctx context.Context, b *boxes.Box, reportID string, payload map[string]any, waitingReview bool, viewWait time.Duration) (*mcp.CallToolResult, error) {
	deliver := s.svc.DeliverReport
	if waitingReview {
		deliver = s.svc.DeliverReviewReport
	}
	ctx = context.WithValue(ctx, pendingRecordingsKey{}, s.svc.EnsureRecordingViews(ctx, b.TenantID, reportID, viewWait))
	return s.deliverReportResult(ctx, payload, func(ctx context.Context, prepare func([]boxes.BoxMessage) error) error {
		return deliver(ctx, b, reportID, prepare)
	})
}

// reviewViewWait: when sandbox_review receives a report, how much of the caller's time budget goes to recording images (at most 15 seconds, none when the budget is nearly used up).
func reviewViewWait(started time.Time, budgetSec int) time.Duration {
	left := time.Until(started.Add(time.Duration(budgetSec)*time.Second)) - 5*time.Second
	return min(max(left, 0), reportViewWait)
}

// deliverReportResult delivers the report named by reportId (on a box or a design); if preparation fails, the reportId is kept so the AI can read it again.
func (s *Server) deliverReportResult(ctx context.Context, payload map[string]any, deliver func(context.Context, func([]boxes.BoxMessage) error) error) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var res *mcp.CallToolResult
	err := deliver(ctx, func(msgs []boxes.BoxMessage) error {
		var err error
		res, err = s.prepareMessages(ctx, msgs, payload)
		return err
	})
	if errors.Is(err, boxes.ErrFeedbackDispatched) {
		detachFromHuman(payload)
		payload["outcome"] = "host_dispatched"
		payload["note"] = "The configured feedback consumer holds this report for delivery to its original conversation. This waiting call did not deliver it a second time; the report remains available by reportId. A dispatch lease does not mean the AI has processed the feedback."
		return jsonResult(payload), nil
	}
	if err != nil {
		// Keep the durable identity available even if media preparation reaches its deadline.
		detachFromHuman(payload)
		payload["humanDeliveryError"] = "The complete report could not be prepared; retry sandbox_report with this reportId: " + err.Error()
		res = jsonResult(payload)
		res.IsError = true
		return res, nil
	}
	return res, nil
}

func (s *Server) exec(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	started := time.Now()
	var args struct {
		ID string `json:"id"`
		// Command is an alias for cmd: agents often send command out of habit from other tools, which would otherwise just fail with "cmd is required".
		Cmd        string `json:"cmd"`
		Command    string `json:"command"`
		Cwd        string `json:"cwd"`
		TimeoutSec int    `json:"timeoutSec"`
		Background bool   `json:"background"`
		Note       string `json:"note"`
		Strict     bool   `json:"strict"`
		User       string `json:"user"`
		// ExecID is the id the adapter assigns to this foreground command in advance: if the result is lost in transit, the adapter uses it to send the agent to sandbox_procs for the result.
		ExecID    string `json:"execId"`
		TailBytes int    `json:"tailBytes"`
		ReadOnly  bool   `json:"readOnly"`
		ReadyPort int    `json:"readyPort"`
		ReadyLog  string `json:"readyLog"`
		Baseline  bool   `json:"baseline"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError(execArgumentsError(err)), nil
	}
	if strings.TrimSpace(args.Cmd) == "" {
		args.Cmd = args.Command
	}
	if strings.TrimSpace(args.Note) == "" {
		return mcp.NewToolResultError(s.noteRequired(ctx, "step") + " " + execExample), nil
	}
	if args.User != "" && args.User != "root" && args.User != "tester" {
		return mcp.NewToolResultError(`user must be "root" or "tester"`), nil
	}
	if strings.TrimSpace(args.Cmd) == "" {
		return mcp.NewToolResultError("cmd is required: the bash command line to run. " + execExample), nil
	}
	if len(args.Cmd) > maxCmdBytes {
		return mcp.NewToolResultError(fmt.Sprintf("cmd is %d KB, over the %d KB a command line may be: write that content to a file locally and send it with sandbox_sync, then run a short command on it", len(args.Cmd)>>10, maxCmdBytes>>10)), nil
	}
	if args.TailBytes < 0 || args.TailBytes > boxes.ProcTailMax {
		return mcp.NewToolResultError(fmt.Sprintf("tailBytes must be 1 to %d", boxes.ProcTailMax)), nil
	}
	b, _, err := s.ownedBox(ctx, args.ID)
	if err != nil {
		return toolError(err), nil
	}
	if args.Baseline {
		return s.execBaseline(ctx, b, baselineRun{cmd: args.Cmd, cwd: args.Cwd, note: args.Note, timeoutSec: args.TimeoutSec, strict: args.Strict, user: args.User, execID: args.ExecID, background: args.Background})
	}
	res, err := s.svc.Exec(ctx, b, boxes.ExecRequest{Cmd: args.Cmd, Cwd: args.Cwd, TimeoutSec: args.TimeoutSec, Background: args.Background, Note: args.Note,
		Strict: args.Strict, User: args.User, ID: args.ExecID, TailBytes: args.TailBytes, ReadOnly: args.ReadOnly, ReadyPort: args.ReadyPort, ReadyLog: args.ReadyLog,
		ReturnBy: returnByOf(ctx, req, started)})
	if err != nil {
		return toolError(err), nil
	}
	if res.StillRunning {
		return s.withMessages(ctx, b, execStillRunning(res.ExecID, args.Note, time.Since(started))), nil
	}
	out := execPayload(res)
	// Return the note as is, so finding what a step did in a long conversation doesn't require matching raw commands.
	out["note"] = args.Note
	// When output is truncated, include the URL of the full output: the beginning is what gets cut, and that is usually where a
	// build failure's cause is. A bare truncated flag would leave the caller to dig the answer out on its own.
	if res.OutputPath != "" {
		if d, gErr := s.svc.Get(ctx, b, res.OutputPath); gErr == nil {
			out["outputUrl"] = d.URL
			out["outputBytes"] = d.Bytes
		} else {
			out["outputPath"] = res.OutputPath
		}
	}
	if res.Truncated {
		kept := boxes.ProcTailMax
		if args.TailBytes > 0 {
			kept = args.TailBytes
		}
		where := "outputUrl has the complete output, both streams in the order they were printed"
		if _, ok := out["outputUrl"]; !ok {
			where = "this box's image does not keep the complete output; rerun with output redirected to a file and read that"
		}
		out["outputNote"] = fmt.Sprintf("stdout and stderr each hold only their last %d bytes: the beginning was cut. %s.", kept, where)
	}
	return s.withMessages(ctx, b, out), nil
}

// maxCmdBytes: commands longer than this are almost always a whole file stuffed into a heredoc, which should go through sandbox_sync.
const maxCmdBytes = 256 << 10

// execExample is a complete call attached to argument errors, ready to copy and adapt.
const execExample = `Example: {"id": "<box id>", "cmd": "cd app && npm test", "note": "run the unit tests"}`

// execArgumentsError explains how to fix arguments that don't parse (wrong types, or a client sending all arguments as one string, common with long heredocs).
func execArgumentsError(err error) string {
	return "arguments: " + err.Error() + ". Each argument must have its schema type: booleans and numbers unquoted (\"strict\": true, not \"true\"). " +
		"When cmd carries a long file body in a heredoc, write the file locally and send it with sandbox_sync instead, then run a short command on it. " + execExample
}

// execPayload is sandbox_exec's result; background commands include logPath, so the agent doesn't have to build the output path the tool description promises.
func execPayload(res boxes.ExecResult) map[string]any {
	out := map[string]any{
		"stdout": res.Stdout, "stderr": res.Stderr, "exitCode": res.ExitCode, "truncated": res.Truncated,
		"durationMs": res.DurationMs, "timedOut": res.TimedOut, "bgId": res.BgID, "boxTime": res.At,
	}
	if res.LogPath != "" {
		out["logPath"] = res.LogPath
	}
	if res.Signal != "" {
		out["signal"] = res.Signal
	}
	if res.ExecID != "" {
		out["execId"] = res.ExecID
	}
	if res.EndReason != "" {
		out["endReason"] = res.EndReason
	}
	if res.LeftoverChildren {
		out["leftoverChildren"] = true
		out["hint"] = "The shell exited but processes it started (with & or setsid) are still running. This call did not wait for them, sandbox_procs does not track them, and any still writing to this call's output lose it. Start long-running processes with background: true."
	}
	if len(res.PrivateEndpointErrors) > 0 {
		out["privateEndpointErrors"] = res.PrivateEndpointErrors
		out["privateEndpointHint"] = privateEndpointHint(res.PrivateEndpointErrors)
	}
	return out
}

// execStillRunning is the result when a foreground command is still running at this client's per-call limit (remoteCallWindow): the command finishes on the box as usual, and execId is used to wait for it.
func execStillRunning(execID, note string, waited time.Duration) map[string]any {
	return map[string]any{
		"stillRunning": true, "execId": execID, "note": note,
		"hint": fmt.Sprintf("Still running after %d seconds. This client ends a tool call after about 5 minutes, so this call returned before the command finished. "+
			"The command keeps running on the box until it ends or timeoutSec runs out: sandbox_procs wait with bgId %q returns its result, and returns stillRunning: true again each time it has waited as long as one call can.",
			int(waited.Seconds()), execID),
	}
}

// procWaitCutNote is the sentence in the result when sandbox_procs wait reaches this client's per-call limit before the command ends.
func procWaitCutNote(waited time.Duration) string {
	return fmt.Sprintf("Waited %d seconds, as long as one call can wait for this client (it ends a tool call after about 5 minutes); the command keeps running. Call sandbox_procs wait with this bgId again to keep waiting.", int(waited.Seconds()))
}

// privateEndpointHint: the program only sees connection reset or refused while the real cause is on the control or connector side; state it directly so nobody has to dig through logs.
func privateEndpointHint(errs []boxes.PrivateEndpointError) string {
	parts := make([]string, 0, len(errs))
	for _, e := range errs {
		p := e.Target + ": " + e.Error
		if e.Count > 1 {
			p += fmt.Sprintf(" (%d times)", e.Count)
		}
		parts = append(parts, p)
	}
	return "Connections this command opened to environment addresses or links did not get through, so the program only saw them reset or closed. The reasons: " + strings.Join(parts, "; ") +
		". These are on the far side of the box (the connector, or the network it runs in), so changing the code here does not fix them; /work/.sbx/logs/private-endpoints.log keeps them."
}

func (s *Server) sync(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		ID        string `json:"id"`
		LocalPath string `json:"localPath"`
		Dest      string `json:"dest"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	b, _, err := s.ownedBox(ctx, args.ID)
	if err != nil {
		return toolError(err), nil
	}
	return mcp.NewToolResultError(fmt.Sprintf("sandbox_sync needs the local directory %q, which this HTTP endpoint cannot read. Run the MCP server through the stdio adapter (npx "+brand.AdapterPackage+") so sync uploads from your machine, or clone the repo on box %s with sandbox_exec: git clone <url> /work/%s", args.LocalPath, b.ID, strings.TrimSpace(args.Dest))), nil
}

func (s *Server) get(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		ID    string   `json:"id"`
		Path  string   `json:"path"`
		Paths []string `json:"paths"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	b, _, err := s.ownedBox(ctx, args.ID)
	if err != nil {
		return toolError(err), nil
	}
	wanted, err := getPaths(args.Path, args.Paths)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	// A single path returns that one entry as before, so callers' code needn't change; several paths return a list.
	if len(wanted) == 1 && len(args.Paths) == 0 {
		d, err := s.svc.Get(ctx, b, wanted[0])
		if err != nil {
			return toolError(err), nil
		}
		// Images come back as images: looking at a screenshot shouldn't require downloading it from the URL.
		if len(d.Inline) > 0 {
			meta, _ := jsonText(d, "")
			return mcp.NewToolResultImage(meta, base64.StdEncoding.EncodeToString(d.Inline), d.ContentType), nil
		}
		if note := getNote(d, localAdapterPresent(ctx)); note != "" {
			if out, err := asMap(d); err == nil {
				out["note"] = note
				return jsonResult(out), nil
			}
		}
		return jsonResult(d), nil
	}
	// One failed path shouldn't fail the batch: that entry gets an error and the others still get URLs.
	got := make([]gotFile, 0, len(wanted))
	for _, p := range wanted {
		d, err := s.svc.Get(ctx, b, p)
		got = append(got, gotFile{path: p, d: d, err: err})
	}
	return multiGetResult(got), nil
}

// getNote: a directory comes back as tar.gz, so with a local adapter it points to sandbox_pull (otherwise an agent wanting to hand
// a screenshot folder to a subagent only gets a URL). It also mentions files still being written while the directory was packed.
func getNote(d boxes.Download, local bool) string {
	var notes []string
	if d.Archive && local {
		notes = append(notes, "This is the directory as a tar.gz, with the directory itself as its top entry. To have it unpacked into a local folder, call sandbox_pull with the same path and a localPath instead of downloading this URL.")
	} else if d.Archive {
		notes = append(notes, "This is the directory as a tar.gz, with the directory itself as its top entry: download the URL and unpack it with tar -xzf.")
	}
	if n := len(d.ChangedWhileReading); n > 0 {
		shown := d.ChangedWhileReading[:min(n, 5)]
		notes = append(notes, fmt.Sprintf("%d files were still being written while the box packed the directory, so their copies may be partial (%s): fetch again once the writer is done.", n, strings.Join(shown, ", ")))
	}
	return strings.Join(notes, " ")
}

type gotFile struct {
	path string
	d    boxes.Download
	err  error
}

// multiGetResult is the response for paths: first the list of files (URL or error), then images.
// Images are shown too (looking at several screenshots at once is common, and one call per path is wasteful), but one tool
// response holds only so much: the first maxInlineImages images within maxInlineTotal in all, each preceded by its path;
// the rest get URLs only, with a note.
func multiGetResult(got []gotFile) *mcp.CallToolResult {
	files := make([]map[string]any, 0, len(got))
	var images []mcp.Content
	shown, total, skipped := 0, 0, 0
	for _, g := range got {
		if g.err != nil {
			files = append(files, map[string]any{"path": g.path, "error": g.err.Error()})
			continue
		}
		one, err := asMap(g.d)
		if err != nil {
			files = append(files, map[string]any{"path": g.path, "error": err.Error()})
			continue
		}
		one["path"] = g.path
		if len(g.d.Inline) > 0 {
			if shown < maxInlineImages && total+len(g.d.Inline) <= maxInlineTotal {
				shown++
				total += len(g.d.Inline)
				one["shown"] = true
				images = append(images, mcp.NewTextContent(g.path+":"), mcp.NewImageContent(base64.StdEncoding.EncodeToString(g.d.Inline), g.d.ContentType))
			} else {
				skipped++
				one["shown"] = false
			}
		}
		files = append(files, one)
	}
	out := map[string]any{"files": files}
	if skipped > 0 {
		out["note"] = fmt.Sprintf("%d images are shown below; %d more are URLs only, because one result holds at most %d images or %d MB. Fetch those with another sandbox_get.", shown, skipped, maxInlineImages, maxInlineTotal>>20)
	}
	res := jsonResult(out)
	if !res.IsError {
		res.Content = append(res.Content, images...)
	}
	return res
}

// Limits on inline images when sandbox_get fetches several files with paths: count and total size (the per-image limit is boxes.maxInlineImageBytes).
const (
	maxInlineImages = 10
	maxInlineTotal  = 8 << 20
)

// getPaths merges path and paths into one list to fetch: with both, path is added to paths, and duplicates are kept once.
func getPaths(one string, many []string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, len(many)+1)
	for _, p := range append([]string{one}, many...) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, errors.New("path or paths is required")
	}
	return out, nil
}

// pull only reaches here without the stdio adapter: the real implementation is in the adapter, since it writes to the caller's filesystem.
func (s *Server) pull(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return mcp.NewToolResultError("sandbox_pull writes to your own filesystem, so it only works through the " + brand.AdapterPackage + " stdio adapter. Over plain HTTP call sandbox_get and download the URL it returns."), nil
}

func (s *Server) scene(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		ID         string `json:"id"`
		JS         string `json:"js"`
		TimeoutSec int    `json:"timeoutSec"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	b, _, err := s.ownedBox(ctx, args.ID)
	if err != nil {
		return toolError(err), nil
	}
	if strings.TrimSpace(args.JS) == "" {
		return mcp.NewToolResultError("js is required"), nil
	}
	res, err := s.svc.SceneAction(ctx, b, args.JS, args.TimeoutSec)
	if err != nil {
		return toolError(err), nil
	}
	return s.withMessages(ctx, b, map[string]any{"result": res.Result, "pagesOpen": res.Pages}), nil
}

func (s *Server) wire(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		ID            string            `json:"id"`
		Service       string            `json:"service"`
		Mode          string            `json:"mode"`
		Port          int               `json:"port"`
		TargetPort    int               `json:"targetPort"`
		FromBox       string            `json:"fromBox"`
		FromPort      int               `json:"fromPort"`
		Version       string            `json:"version"`
		ContainerPort int               `json:"containerPort"`
		Env           map[string]string `json:"env"`
		Web           *bool             `json:"web"`
		ScenePaths    *[]string         `json:"scenePaths"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	b, _, err := s.ownedBox(ctx, args.ID)
	if err != nil {
		return toolError(err), nil
	}
	// scenePaths is a separate operation (routing on the scene URL) and excludes naming a service; don't do both at once.
	if args.ScenePaths != nil {
		if strings.TrimSpace(args.Service) != "" {
			return mcp.NewToolResultError("pass either service or scenePaths, not both"), nil
		}
		res, err := s.svc.ScenePaths(ctx, b, *args.ScenePaths)
		if err != nil {
			return toolError(err), nil
		}
		return jsonResult(res), nil
	}
	if strings.TrimSpace(args.Service) == "" {
		return mcp.NewToolResultError("service is required (or pass scenePaths)"), nil
	}
	if args.Version != "" {
		res, err := s.svc.WireVersion(ctx, b, boxes.ServiceSpec{Name: args.Service, Port: args.Port, TargetPort: args.TargetPort, Version: args.Version, ContainerPort: args.ContainerPort, FromBox: args.FromBox, Env: args.Env})
		if err != nil {
			return toolError(err), nil
		}
		return jsonResult(res), nil
	}
	if len(args.Env) > 0 {
		return mcp.NewToolResultError(boxes.EnvNeedsVersion), nil
	}
	if args.FromBox != "" || args.FromPort != 0 {
		res, err := s.svc.WireLink(ctx, b, boxes.ServiceSpec{Name: args.Service, Port: args.Port, TargetPort: args.TargetPort, FromBox: args.FromBox, FromPort: args.FromPort})
		if err != nil {
			return toolError(err), nil
		}
		return jsonResult(res), nil
	}
	res, err := s.svc.Wire(ctx, b, args.Service, args.Mode, args.Port, args.TargetPort, args.Web)
	if err != nil {
		return toolError(err), nil
	}
	return jsonResult(res), nil
}

// procs lists, waits for or stops commands: by a background bgId or a foreground command's execId.
func (s *Server) procs(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	started := time.Now()
	var args struct {
		ID         string `json:"id"`
		Action     string `json:"action"`
		BgID       string `json:"bgId"`
		TimeoutSec int    `json:"timeoutSec"`
		All        bool   `json:"all"`
		TailBytes  int    `json:"tailBytes"`
		Until      string `json:"until"`
		ReadyPort  int    `json:"readyPort"`
		ReadyLog   string `json:"readyLog"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	b, _, err := s.ownedBox(ctx, args.ID)
	if err != nil {
		return toolError(err), nil
	}
	me := boxes.AgentIDFrom(ctx)
	switch args.Action {
	case "", "list":
		list, err := s.svc.ListProcs(ctx, b, boxes.ProcListOptions{All: args.All, BgID: args.BgID, TailBytes: args.TailBytes})
		if err != nil {
			return toolError(err), nil
		}
		views := make([]map[string]any, 0, len(list.Procs))
		for _, st := range list.Procs {
			views = append(views, procView(st, me))
		}
		out := map[string]any{"procs": views}
		if args.BgID == "" && len(list.Foreground) > 0 {
			fg := make([]map[string]any, 0, len(list.Foreground))
			for _, st := range list.Foreground {
				fg = append(fg, procView(st, me))
			}
			out["foreground"] = fg
		}
		if list.Hidden > 0 {
			out["finished"] = list.Hidden
			out["hint"] = fmt.Sprintf("%d finished background commands are not listed; pass all: true to see them with their exitCode, or bgId for one with its logTail.", list.Hidden)
		}
		return jsonResult(out), nil
	case "stop":
		st, err := s.svc.StopProc(ctx, b, args.BgID, args.TailBytes)
		if err != nil {
			return toolError(err), nil
		}
		return jsonResult(map[string]any{"stopped": true, "proc": procView(st, me)}), nil
	case "wait":
		returnBy := returnByOf(ctx, req, started)
		st, err := s.svc.WaitProc(ctx, b, args.BgID, boxes.ProcWait{Timeout: time.Duration(args.TimeoutSec) * time.Second, ReturnBy: returnBy, TailBytes: args.TailBytes,
			Until: args.Until, ReadyPort: args.ReadyPort, ReadyLog: args.ReadyLog})
		if err != nil {
			return toolError(err), nil
		}
		out := map[string]any{"proc": procView(st, me), "stillRunning": st.Running}
		forReady := args.Until == boxes.UntilReady || args.ReadyPort != 0 || args.ReadyLog != ""
		if forReady {
			out["ready"] = st.Ready
			if !st.Ready && !st.Running {
				out["hint"] = "It ended before it was ready: read logTail for why."
			}
		}
		if st.Running && !(forReady && st.Ready) && !returnBy.IsZero() && !time.Now().Before(returnBy) {
			out["hint"] = procWaitCutNote(time.Since(started))
		}
		return jsonResult(out), nil
	default:
		return mcp.NewToolResultError("action must be list, stop or wait"), nil
	}
}

// procCmdMax caps the cmd length sandbox_procs returns: enough to recognize the command, without echoing a whole heredoc every time.
const procCmdMax = 120

// procView is one command as sandbox_procs returns it: a running command has no exitCode (that 0 is not an exit code), and logTail is omitted when empty.
// owner (the agent id of the conversation that ran it) is not exposed; mine only says whether it was this conversation.
func procView(st boxes.ProcStatus, me string) map[string]any {
	v := map[string]any{"bgId": st.BgID, "running": st.Running}
	if st.LogPath != "" {
		v["logPath"] = st.LogPath
	}
	if st.Foreground {
		v["foreground"] = true
	}
	if st.Note != "" {
		v["note"] = st.Note
	}
	if st.Cmd != "" {
		cmd := strings.Join(strings.Fields(st.Cmd), " ")
		if r := []rune(cmd); len(r) > procCmdMax {
			cmd = string(r[:procCmdMax]) + "…"
		}
		v["cmd"] = cmd
	}
	if st.StartedAt != "" {
		v["startedAt"] = st.StartedAt
	}
	if st.Owner != "" {
		v["mine"] = me != "" && st.Owner == me
	}
	if st.CPU != nil {
		v["cpu"] = *st.CPU
	}
	if !st.Running {
		v["exitCode"] = st.ExitCode
		if st.Signal != "" {
			v["signal"] = st.Signal
		}
		if st.EndReason != "" {
			v["endReason"] = st.EndReason
		}
		if st.FinishedAt != "" {
			v["finishedAt"] = st.FinishedAt
		}
	}
	if st.ReadyWhen != "" {
		v["readyWhen"], v["ready"] = st.ReadyWhen, st.Ready
		if st.ReadyAt != "" {
			v["readyAt"] = st.ReadyAt
		}
	}
	if len(st.Steps) > 0 {
		v["steps"] = st.Steps
	}
	// A finished foreground command: its result at the time (the one the caller never received). Output is given separately, so logTail isn't repeated.
	if r := st.Result; r != nil {
		res := map[string]any{"stdout": r.Stdout, "stderr": r.Stderr, "exitCode": r.ExitCode, "truncated": r.Truncated, "durationMs": r.DurationMs, "timedOut": r.TimedOut}
		if r.OutputPath != "" {
			res["outputPath"] = r.OutputPath
		}
		v["result"] = res
		return v
	}
	if st.LogTail != "" {
		v["logTail"] = st.LogTail
	}
	return v
}

func (s *Server) shot(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		ID                string   `json:"id"`
		Target            string   `json:"target"`
		URL               string   `json:"url"`
		URLs              []string `json:"urls"`
		Width             int      `json:"width"`
		Height            int      `json:"height"`
		FullPage          bool     `json:"fullPage"`
		DeviceScaleFactor float64  `json:"deviceScaleFactor"`
		Mobile            bool     `json:"mobile"`
		Tab               string   `json:"tab"`
		Port              int      `json:"port"`
		Reset             bool     `json:"reset"`
		WaitFor           string   `json:"waitFor"`
		StableMs          int      `json:"stableMs"`
		Record            string   `json:"record"`
		Note              string   `json:"note"`
		Setup             string   `json:"setup"`
		Steps             []struct {
			Step  int      `json:"step"`
			Title string   `json:"title"`
			Text  []string `json:"text"`
			Looks []struct {
				X      float64 `json:"x"`
				Y      float64 `json:"y"`
				Width  float64 `json:"width"`
				Height float64 `json:"height"`
			} `json:"looks"`
		} `json:"steps"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	if args.Note != "" && args.Record != "start" && args.Record != "describe" {
		return mcp.NewToolResultError("note goes with record: \"start\" or \"describe\": what the recording tests. Mark each step of the test with psbx-mark in the box"), nil
	}
	if (args.Setup != "" || len(args.Steps) > 0) && args.Record != "describe" {
		return mcp.NewToolResultError("setup and steps go with record: \"describe\", after record stop: what the person reads beside each step's picture"), nil
	}
	b, _, err := s.ownedBox(ctx, args.ID)
	if err != nil {
		return toolError(err), nil
	}
	if args.Record == "describe" {
		d := boxes.TestDescription{Note: args.Note, Setup: args.Setup}
		for _, st := range args.Steps {
			sd := boxes.StepDescription{Step: st.Step, Title: st.Title, Text: st.Text}
			for _, l := range st.Looks {
				sd.Looks = append(sd.Looks, boxes.LookRect{X: l.X, Y: l.Y, Width: l.Width, Height: l.Height})
			}
			d.Steps = append(d.Steps, sd)
		}
		out, err := s.svc.DescribeTest(ctx, b, d)
		if err != nil {
			return toolError(err), nil
		}
		return jsonResult(out), nil
	}
	if args.Record != "" {
		rec, err := s.svc.Record(ctx, b, args.Record, boxes.RecordOptions{Target: args.Target, Tab: args.Tab, Port: args.Port,
			Width: args.Width, Height: args.Height, DeviceScaleFactor: args.DeviceScaleFactor, Mobile: args.Mobile, Note: args.Note})
		if err != nil {
			return toolError(err), nil
		}
		return withStepPictures(jsonResult(rec), rec.Pictures), nil
	}
	// Several URLs at once: pictures stay in the box and paths are returned, since a batch of images won't fit in one tool response.
	if len(args.URLs) > 0 {
		files, err := s.svc.ShotURLs(ctx, b, boxes.ShotRequest{
			URLs: args.URLs, Width: args.Width, Height: args.Height, FullPage: args.FullPage,
			DeviceScaleFactor: args.DeviceScaleFactor, Mobile: args.Mobile, WaitFor: args.WaitFor,
		})
		if err != nil {
			return toolError(err), nil
		}
		return jsonResult(map[string]any{
			"files": files,
			"note":  "written on the box under /work/.sbx/shots; fetch the ones you want with sandbox_get (it takes paths for several at once)",
		}), nil
	}
	shot, err := s.svc.ShotWith(ctx, b, boxes.ShotRequest{
		Target: args.Target, URL: args.URL, Width: args.Width, Height: args.Height, FullPage: args.FullPage,
		DeviceScaleFactor: args.DeviceScaleFactor, Mobile: args.Mobile, Tab: args.Tab, Port: args.Port, Reset: args.Reset,
		WaitFor: args.WaitFor, StableMs: args.StableMs,
	})
	if err != nil {
		return toolError(err), nil
	}
	meta, _ := jsonText(shotMeta(shot), "")
	return mcp.NewToolResultImage(meta, base64.StdEncoding.EncodeToString(shot.PNG), "image/png"), nil
}

// withStepPictures appends each step's picture from record stop to the result, each preceded by a label (step number, time, size, the psbx-mark text), for the agent to look at before record describe.
func withStepPictures(res *mcp.CallToolResult, pictures []boxes.StepPicture) *mcp.CallToolResult {
	if len(pictures) == 0 || res == nil || res.IsError {
		return res
	}
	res.Content = append(res.Content, mcp.NewTextContent(fmt.Sprintf("[%d step picture(s) attached after this JSON, each after its label]", len(pictures))))
	for _, p := range pictures {
		res.Content = append(res.Content, mcp.NewTextContent(p.Label), mcp.NewImageContent(base64.StdEncoding.EncodeToString(p.JPEG), "image/jpeg"))
	}
	return res
}

// shotMeta is the JSON next to a screenshot; with target=window it includes the window's x,y,w,h on screen, and image coordinates plus x,y give click positions.
// Fields boxd adds (capturedAt, viewport, tab, waitFor, stable, clipped...) are copied as is without overwriting control's own.
func shotMeta(shot boxes.Shot) map[string]any {
	meta := map[string]any{"url": shot.URL, "bytes": shot.Bytes, "expiresAt": shot.ExpiresAt, "contentType": "image/png"}
	for k, v := range shot.Info {
		if _, ok := meta[k]; !ok {
			meta[k] = v
		}
	}
	if shot.Window != "" {
		meta["window"] = shot.Window
	}
	// An all-black image looks just like a crashed service, so say plainly it is an empty desktop (see blankshot.go).
	if blankShot(shot.PNG) {
		meta["hint"] = blankShotHint
	}
	return meta
}

func (s *Server) status(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		ID     string   `json:"id"`
		Fields []string `json:"fields"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	b, _, err := s.ownedBox(ctx, args.ID)
	if err != nil {
		return toolError(err), nil
	}
	v := s.svc.Status(ctx, b)
	out, err := asMap(v)
	if err != nil {
		return jsonResult(v), nil
	}
	// environment uses the shape sandbox_start returns: whether each connection is online and which addresses use it.
	// Each service's variable list is only a count here: when checking other boxes, the full list took most of the output; the names are still in envFile.
	delete(out, "environment")
	if env := s.environmentSummary(ctx, b.TenantID, v.Environment, b.ID, b.Services); env != nil {
		out["environment"] = env
	}
	// Only when the account has a box URL IP allowlist: tells the agent that sceneUrl and webUrl return 403 outside it.
	if acc := s.svc.BoxURLAccess(ctx, b.TenantID); acc != nil {
		out["boxUrlAccess"] = acc
	}
	// disk: disk and /dev/shm usage and the size of each /work directory and cache (measured only here in MCP, see BoxdDisk).
	if disk := s.svc.BoxdDisk(ctx, b); disk != nil {
		out["disk"] = disk
	}
	if snap, ok := s.creditsSnapshot(ctx); ok {
		out["credits"] = creditsReport(snap)
	}
	if rv := s.reviewer(ctx, b.TenantID); rv != nil {
		out["reviewer"] = rv
	}
	if len(args.Fields) > 0 {
		pickFields(out, args.Fields)
	}
	return s.withMessages(ctx, b, out), nil
}

// pickFields makes sandbox_status return only the requested top-level fields (checking three other boxes otherwise eats a lot of
// context when only goal, agent and steps are needed). id and status are always kept; unknown names are not an error but are
// returned in unknownFields.
func pickFields(out map[string]any, fields []string) {
	keep := map[string]bool{"id": true, "status": true}
	var unknown []string
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if _, ok := out[f]; !ok && f != "" && !knownStatusField(f) {
			unknown = append(unknown, f)
		}
		keep[f] = true
	}
	for k := range out {
		if !keep[k] {
			delete(out, k)
		}
	}
	if len(unknown) > 0 {
		out["unknownFields"] = unknown
	}
}

// knownStatusField: fields sandbox_status can return but that are empty this time (omitempty) don't count as unknown.
func knownStatusField(f string) bool {
	t := reflect.TypeOf(boxes.StatusView{})
	for i := range t.NumField() {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); name == f {
			return true
		}
	}
	return slices.Contains([]string{"environment", "boxUrlAccess", "credits", "fromHuman"}, f)
}

// asMap turns a result struct into a map so cross-tool fields such as credits can be added.
func asMap(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) stop(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	b, p, err := s.ownedBox(ctx, req.GetString("id", ""))
	if err != nil {
		return toolError(err), nil
	}
	linked, _ := s.svc.Store().LinkedFrom(ctx, b.TenantID, b.ID)
	// Record who stopped it: the box's steps and statusReason say "sandbox_stop by ...", so a conversation opening it later knows it didn't stop it and whom to ask.
	res, err := s.svc.StopAndArchive(ctx, b, "sandbox_stop "+s.svc.StopSource(ctx, p, clientNameOf(ctx)), clientNameOf(ctx))
	if err != nil {
		return toolError(err), nil
	}
	out := map[string]any{"ok": true, "id": b.ID, "status": boxes.StatusTerminated}
	switch {
	case res.Resident:
		out["status"] = boxes.PublicStatus(b)
	case res.Archived:
		out["status"] = boxes.StatusStopping
		out["keptUntil"] = res.KeptUntil.UTC().Format(time.RFC3339)
	}
	if len(res.Unsaved) > 0 {
		out["unsavedWork"] = res.Unsaved
	}
	note := res.Note(b.ID)
	if len(linked) > 0 {
		out["linkedFrom"] = linked
		note += " These boxes had links to this box; their connections to it now fail until you re-point each link with sandbox_wire {id, service, port, fromBox}."
	}
	out["note"] = note
	return jsonResult(out), nil
}

func (s *Server) publishVersion(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	p, err := principalOf(ctx)
	if err != nil {
		return toolError(err), nil
	}
	var args struct {
		Service string `json:"service"`
		Label   string `json:"label"`
		Image   string `json:"image"`
		GitSha  string `json:"gitSha"`
		Note    string `json:"note"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	v := &boxes.Version{Service: args.Service, Label: args.Label, Image: args.Image, GitSha: args.GitSha, Note: args.Note}
	if err := s.svc.PublishVersion(ctx, p.TenantID, v); err != nil {
		return toolError(err), nil
	}
	return jsonResult(map[string]any{"versionId": v.ID, "service": v.Service, "label": v.Label, "image": v.Image}), nil
}

func (s *Server) versions(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	p, err := principalOf(ctx)
	if err != nil {
		return toolError(err), nil
	}
	list, err := s.svc.Store().ListVersions(ctx, p.TenantID, strings.TrimSpace(req.GetString("service", "")))
	if err != nil {
		return toolError(err), nil
	}
	out := make([]map[string]any, 0, len(list))
	for _, v := range list {
		out = append(out, map[string]any{"versionId": v.ID, "service": v.Service, "label": v.Label, "image": v.Image, "gitSha": v.GitSha, "note": v.Note, "createdAt": v.CreatedAt.UTC().Format(time.RFC3339)})
	}
	return jsonResult(map[string]any{"versions": out}), nil
}

// review creates a "Ready for you" card and waits for feedback in this tool call; waitSec:0 explicitly hands over only.
// reviewId resumes waiting on the same round, and reportId rereads delivered feedback through sandbox_report.
func (s *Server) review(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	for key := range req.GetArguments() {
		if key != "id" && key != "what" && key != "open" && key != "port" && key != "path" && key != "clearActivity" && key != "reviewId" && key != "waitSec" {
			return mcp.NewToolResultError(fmt.Sprintf("arguments: unknown field %q; sandbox_review accepts id, what with open (port and path for web, clearActivity) or reviewId, and waitSec", key)), nil
		}
	}
	var args struct {
		ID            string `json:"id"`
		What          string `json:"what"`
		Open          string `json:"open"`
		Port          int    `json:"port"`
		Path          string `json:"path"`
		ReviewID      string `json:"reviewId"`
		WaitSec       *int   `json:"waitSec"`
		ClearActivity bool   `json:"clearActivity"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	args.What = strings.TrimSpace(args.What)
	args.ReviewID = strings.TrimSpace(args.ReviewID)
	if (args.What == "") == (args.ReviewID == "") {
		return mcp.NewToolResultError("provide exactly one of what (new review) or reviewId (resume the same review)"), nil
	}
	args.Open = strings.TrimSpace(args.Open)
	args.Path = strings.TrimSpace(args.Path)
	switch {
	case args.ReviewID != "" && (args.Open != "" || args.Port != 0 || args.Path != "" || args.ClearActivity):
		return mcp.NewToolResultError("open, port, path and clearActivity go with what (a new review); reviewId resumes that review as it was handed over"), nil
	case args.ReviewID != "":
	case args.Open == boxes.ReviewOpenWeb && (args.Port < 1 || args.Port > 65535):
		return mcp.NewToolResultError("open: web needs port: the port the page is served on in this box, such as a dev server's"), nil
	case args.Open == boxes.ReviewOpenBox && (args.Port != 0 || args.Path != ""):
		return mcp.NewToolResultError("port and path go with open: web; open: box hands over this box's screen"), nil
	case args.Open != boxes.ReviewOpenWeb && args.Open != boxes.ReviewOpenBox:
		return mcp.NewToolResultError("open is required with what: web with port (a page in this box, opened in the person's browser) or box (this box's screen)"), nil
	}
	started := time.Now()
	budget := reviewWaitBudgetOf(ctx)
	waitSec := budget
	// When feedback can only arrive by the AI waiting in this round (waitWhy), the handover returns at once (so the person gets the link first) and the AI comes back with reviewId to wait.
	route := replyRouteOf(ctx, req)
	waitWhy := waitHereWhy(route, callerOf(ctx, req))
	if args.WaitSec != nil {
		waitSec = *args.WaitSec
	} else if route != replyLocal && (args.ReviewID == "" || waitWhy == "") {
		// Feedback comes back through the card in the conversation (feedback_card.go): the tool returns at once so the person sees the card right away.
		waitSec = 0
	}
	if waitSec < 0 || waitSec > int(boxes.ReviewWaitMax.Seconds()) {
		return mcp.NewToolResultError("waitSec must be between 0 and 1800"), nil
	}
	waitSec = min(waitSec, budget)
	ctx, cancel := context.WithTimeout(ctx, time.Duration(budget+30)*time.Second)
	defer cancel()
	b, _, err := s.ownedBox(ctx, args.ID)
	if err != nil {
		return toolError(err), nil
	}
	var r *boxes.Review
	if args.ReviewID != "" {
		r, err = s.svc.GetReview(ctx, b, args.ReviewID)
	} else {
		r, err = s.svc.RequestReview(ctx, b, args.What, boxes.ReviewEntry{Open: args.Open, Port: args.Port, Path: args.Path, ClearActivity: args.ClearActivity})
	}
	if err != nil {
		return toolError(err), nil
	}
	waitSec = reviewWaitWithinDeadline(ctx, waitSec)
	shareURL, err := s.shareURL(ctx, b, r)
	if err != nil {
		return toolError(err), nil
	}
	out := map[string]any{
		"ok":               true,
		"reviewId":         r.ID,
		"shareUrl":         shareURL,
		"open":             openOf(r),
		"status":           r.Status,
		"waitSec":          waitSec,
		"callerWaitMaxSec": budget,
		"callerNote":       "The effective wait respects the caller budget and time spent preparing this review. Increase the host tool timeout and adapter PSBX_TOOL_TIMEOUT_SEC together to support a longer wait; waitSec alone cannot override the caller deadline.",
		"note":             reviewNote(r, readyTabLabel(s.accountLanguage(ctx))),
	}
	// open box was requested but the box has a web version, so the platform handed over web instead (boxes/review_screen.go): tell the agent so it hands over web itself next time.
	if r.OpenNote != "" {
		out["openChanged"] = r.OpenNote
		out["note"] = r.OpenNote + " " + out["note"].(string)
	}
	if rv := s.reviewer(ctx, b.TenantID); rv != nil {
		out["reviewer"] = rv
	}
	if args.ClearActivity {
		out["activityCleared"] = true
	}
	if args.ReviewID == "" {
		out["selfTest"] = s.selfTestResult(ctx, b, r)
	}
	s.addTellThePerson(ctx, out, b, r, shareURL, args.ReviewID == "", route)
	// Resuming with reviewId: if this round already has a report, return it directly (fromHuman and reportId) without another sandbox_status or sandbox_report.
	if args.ReviewID != "" {
		reportID, err := s.svc.ReviewReportID(ctx, b, r.ID)
		if err != nil {
			return toolError(err), nil
		}
		if reportID != "" {
			out["reportId"] = reportID
			out["outcome"] = "report"
			out["note"] = "The person's complete report is attached as fromHuman. Read its notes, images and timed transcripts before continuing (a transcript line with to \"product\" was said to the product, not to you). The tool handoff is not evidence that the work is finished."
			relayNote(out, true)
			return s.reportResult(ctx, b, reportID, out, true, reviewViewWait(started, budget))
		}
	}
	if waitSec == 0 {
		relayNote(out, out["status"] != boxes.ReviewWaiting)
		if route != replyLocal && out["status"] == boxes.ReviewWaiting {
			if waitWhy != "" {
				out["note"] = out["note"].(string) + waitHereNote(waitWhy, time.Since(r.CreatedAt))
			} else {
				out["note"] = out["note"].(string) + feedbackCardNote
			}
		}
		return withLandingShot(jsonResult(out), r), nil
	}
	var progressToken mcp.ProgressToken
	if req.Params.Meta != nil {
		progressToken = req.Params.Meta.ProgressToken
	}
	lastNotify := time.Time{}
	tick := func(r *boxes.Review, waited time.Duration) {
		if !lastNotify.IsZero() && time.Since(lastNotify) < 15*time.Second {
			return
		}
		lastNotify = time.Now()
		msg := fmt.Sprintf("Review %s is available now; give the person shareUrl %s; waiting for the person's report or completion (%s elapsed)", r.ID, shareURL, waited.Round(time.Second))
		if progressToken != nil {
			streamPing(ctx, mcp.JSONRPCNotification{
				JSONRPC: mcp.JSONRPC_VERSION,
				Notification: mcp.Notification{
					Method: "notifications/progress",
					Params: mcp.NotificationParams{AdditionalFields: map[string]any{
						"progressToken": progressToken, "progress": waited.Seconds(), "total": waitSec, "message": msg,
					}},
				},
			})
			return
		}
		streamPing(ctx, logNotification(msg))
	}
	// Send the entry immediately; the app card exists before this tool's final result.
	tick(r, 0)
	done, reportID, err := s.svc.WaitReview(ctx, b, r.ID, time.Duration(waitSec)*time.Second, tick)
	if done != nil {
		out["status"] = done.Status
		if u, err := s.shareURL(ctx, b, done); err == nil {
			out["shareUrl"] = u
		}
	}
	switch {
	case err == nil:
		if reportID != "" {
			out["reportId"] = reportID
			out["outcome"] = "report"
			out["note"] = "The person's complete report is attached as fromHuman. Read its notes, images and timed transcripts before continuing (a transcript line with to \"product\" was said to the product, not to you). The tool handoff is not evidence that the work is finished."
			relayNote(out, true)
			return s.reportResult(ctx, b, reportID, out, true, reviewViewWait(started, budget))
		}
		out["outcome"] = out["status"]
		out["note"] = "This review ended without a report. Its status does not mean the person approved the product."
	case errors.Is(err, boxes.ErrReviewWaitTimeout):
		out["outcome"] = "timed_out"
		out["note"] = "The wait ended after waitSec; the review and feedback remain available. Resume with this reviewId, or read a known reportId with sandbox_report."
		if waitWhy != "" && out["status"] == boxes.ReviewWaiting {
			out["note"] = out["note"].(string) + waitHereNote(waitWhy, time.Since(r.CreatedAt))
		}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		out["outcome"] = "wait_cancelled"
		out["note"] = "The client cancelled the wait; the review and feedback remain available. Resume with this reviewId, or read a known reportId with sandbox_report."
	default:
		return toolError(err), nil
	}
	// Once this review is over (the person passed it, a newer one replaced it, or it was cancelled), the AI no longer needs to relay the link.
	relayNote(out, out["status"] != boxes.ReviewWaiting)
	return withLandingShot(jsonResult(out), r), nil
}

// selfTestNone is what the agent gets when no self-test was recorded before this handover: the person's app shows no test in the AI's section for this version.
const selfTestNone = "none: the person's app shows this version without your test. Next time, before sandbox_review, record the flow you tried: sandbox_shot record start, psbx-mark '<what you did → what happened>' after each step, record stop, then record describe once you have looked at the pictures."

// selfTestResult is the handover result's selfTest: the self-test recorded before this handover (since the previous one), which is what the person sees in the AI's section of the app (boxes/selftest.go).
func (s *Server) selfTestResult(ctx context.Context, b *boxes.Box, r *boxes.Review) any {
	t, err := s.svc.RoundTestRecordings(ctx, b, r)
	if err != nil {
		log.Printf("[mcp] box %s count this version's self-test: %v", b.ID, err)
		return nil
	}
	if t.Recordings == 0 {
		return selfTestNone
	}
	return t
}

// landingShotNote goes with that picture: the card's picture is the page the person sees first when opening the handover, so the AI checks it itself without being reminded.
const landingShotNote = "The review card's picture, below: the page the platform landed on when it cold-loaded this version, where the person starts. If it is not the screen they should start testing on (a sign-in page, an empty list, a dialog in the way, the app's home page instead of the changed screen), fix that and hand over again, with path for the page."

// withLandingShot appends the picture of the page the platform cold-loaded (the card's picture, just taken by RequestReview) to a new web handover's result; not for resumed waits (reviewId) or box-screen handovers.
func withLandingShot(res *mcp.CallToolResult, r *boxes.Review) *mcp.CallToolResult {
	if r == nil || r.Screen || len(r.ShotPNG) == 0 || res == nil {
		return res
	}
	res.Content = append(res.Content, mcp.NewTextContent(landingShotNote), mcp.NewImageContent(base64.StdEncoding.EncodeToString(r.ShotPNG), "image/png"))
	return res
}

// shareURL is the address given to the person: while the review waits, a short link to the review page that needs no sign-in
// (colleagues can open it too, with the feedback tools); after the review ends, only the box page in the app, which needs a ParallelPreview account.
func (s *Server) shareURL(ctx context.Context, b *boxes.Box, r *boxes.Review) (string, error) {
	u, err := s.svc.ReviewShareURL(ctx, b, r)
	if err != nil || u != "" {
		return u, err
	}
	return s.svc.BoxPageURL(b), nil
}

// tellThePerson is what the AI relays to the person in its reply. The person learns something waits for them only from the AI's
// reply: most outside accounts have no mobile app and get no push notifications, so without it handovers go unseen and no feedback comes back.
// It is written once in English and the AI says it in the person's language; the product name follows the account language
// (brand.NameFor). The full how-to lives only at boxes.HowItWorksURL; this holds just this handover's link, one sentence on
// giving feedback, and Send out to test for having other people and AI testers try it.
// route is how feedback returns to this conversation after the person sends it (replyRouteOf), which decides the last sentence.
// screen is a box-screen handover (phone, desktop app): the link opens the box's screen directly; a web link opens the review page first, and Use it opens the product.
func tellThePerson(product, link, howURL string, route replyRoute, firstTime, screen bool) string {
	var b strings.Builder
	if firstTime {
		b.WriteString(product + " puts the versions I hand over in one row on the web: open one, use it like a real user, talk and circle what's wrong, and I make the next one.\n")
	}
	b.WriteString("A version is ready for you to use: " + link + "\n")
	if screen {
		b.WriteString(whereItOpens(link) + "It opens the app on a screen streamed to you, where you tap and type the way a user would. ")
	} else {
		b.WriteString(whereItOpens(link) + "Press Use it and use it the way a user would. ")
	}
	b.WriteString("Wherever something is off, circle it with the Laser pointer and say what you see, or type it, then press Ask AI to fix. ")
	b.WriteString(route.back("make the next version") + " ")
	b.WriteString("If it passes as it is, press Reviewed, passed. To have other people and AI testers try it, press Send out to test on the box's page.\nHow this works: " + howURL)
	return b.String()
}

// onlyThisComputer reports whether a link opens only on the computer the server runs on: a server of the person's own
// without an address others reach (localhost, the default of docker compose up).
func onlyThisComputer(link string) bool {
	u, err := url.Parse(link)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	ip := net.ParseIP(host)
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || (ip != nil && ip.IsLoopback())
}

// whereItOpens is the sentence saying on which devices the person can open the link.
func whereItOpens(link string) string {
	if onlyThisComputer(link) {
		return "Open it on the computer ParallelPreview runs on; no sign-in is needed. A phone or another person can open it once the server has an address they reach (PARALLELPREVIEW_URL in docs/self-host.md). "
	}
	return "Open it on your phone or computer; no sign-in is needed. "
}

// replyRoute is how feedback returns to the conversation that asked for it after the person sends it, based only on what this connection can do.
type replyRoute int

const (
	// replyLocal: connected through the local adapter; a hook, relay or background service delivers feedback to this conversation, with nothing for the person to do.
	replyLocal replyRoute = iota
	// replyCard: the host shows the feedback card in the conversation (cardHost), and the card posts feedback while the conversation is open.
	replyCard
	// replyWait: connected directly to the URL with a host that shows no card (clients such as Claude Code or Codex without the adapter): feedback only arrives while the AI waits for it in this round.
	replyWait
)

func replyRouteOf(ctx context.Context, req mcp.CallToolRequest) replyRoute {
	switch {
	case localAdapterPresent(ctx):
		return replyLocal
	case cardHost(ctx, req):
		return replyCard
	}
	return replyWait
}

// cardHost reports whether this call was relayed by a host that shows the feedback card in the conversation: OpenAI (ChatGPT web,
// mobile, desktop, and Codex via the desktop app's plugin: User-Agent openai-mcp/..., _meta with openai/ fields) and claude.ai
// (Claude-User). Clients connecting to the URL directly report their own name (claude-code, codex...) and show no card.
func cardHost(ctx context.Context, req mcp.CallToolRequest) bool {
	ua := strings.ToLower(remoteUserAgentOf(ctx))
	return strings.HasPrefix(ua, "openai-mcp") || strings.HasPrefix(ua, "claude-user") || chatGPTRequest(req)
}

// back is the sentence saying where feedback goes once the person sends it; next is what the AI does then (make the next version, draw the next version).
// It only says what will happen and asks nothing of the person: not to come back and say so, nor to return to or keep open a conversation.
// The feedback card can technically only post while this conversation is open, so that gets a neutral sentence; replyWait feedback waits for the AI to fetch it, and says so.
func (r replyRoute) back(next string) string {
	switch r {
	case replyCard:
		return "Your feedback comes into this conversation by itself while it is open, and I will " + next + "."
	case replyWait:
		return "Your feedback reaches me here when I check for it, and I will " + next + "."
	}
	return "Your feedback comes back to this conversation and I will " + next + "."
}

// tellThePersonDesign is the screen draft version: the draft page opens and takes feedback without sign-in, also for anyone it is passed to; feedback returns to this conversation marked with who sent it.
func tellThePersonDesign(link, howURL string, route replyRoute) string {
	var b strings.Builder
	b.WriteString("A screen draft is ready for you to circle: " + link + "\n")
	b.WriteString(whereItOpens(link) + "Circle anything and say or write what to change, then press Ask AI to fix. ")
	b.WriteString(route.back("draw the next version") + " ")
	if !onlyThisComputer(link) {
		b.WriteString("You can also send this link to someone else; they need no account, and what they send comes back here with who sent it.")
	}
	b.WriteString("\nHow this works: " + howURL)
	return b.String()
}

// tellThePersonNote leads the handover result's note: it asks the AI to pass tellThePerson on to the person.
const tellThePersonNote = "Put tellThePerson in your reply to the person, in their language, with its link intact and with what it says about where their feedback goes: it is how they learn this waits for them, how to give feedback and where their feedback goes. "

// unopenedNote is added when several handovers in a row from this account went unopened (boxes.ReviewHistory.UnopenedInARow).
const unopenedNote = " The person has not opened the last %d handovers from this account. Before you hand over again, ask them in this conversation whether these links reach them, and do not keep handing over versions nobody opens."

// unopenedNoteFrom is how many unopened handovers in a row trigger the reminder: one or two may just mean the person hasn't had time.
const unopenedNoteFrom = 2

// addTellThePerson puts tellThePerson (and the count of unopened handovers in a row) into the handover result; relayNote adds the note once the result is final.
// Boxes opened by staff accounts (Principal.Employee) get none: the hosted service delivers those handovers itself. fresh means
// handed over in this call (not resumed with reviewId); only then are the account's earlier handovers checked for being opened.
// route is how feedback returns on this connection (replyRouteOf).
func (s *Server) addTellThePerson(ctx context.Context, out map[string]any, b *boxes.Box, r *boxes.Review, link string, fresh bool, route replyRoute) {
	if b.Employee || link == "" {
		return
	}
	hist, err := s.svc.ReviewHistoryOf(ctx, b.TenantID, r.ID)
	if err != nil {
		log.Printf("[mcp] read review open history %s: %v", b.TenantID, err)
	}
	language := s.accountLanguage(ctx)
	out["tellThePerson"] = tellThePerson(brand.NameFor(language), link, boxes.HowItWorksURL(language), route, err == nil && !hist.OpenedAny, r.Screen)
	if fresh && hist.UnopenedInARow >= unopenedNoteFrom {
		out["unopenedHandovers"] = hist.UnopenedInARow
	}
}

// relayNote prepends the relay sentence to note before the handover result goes back to the AI (timeout and cancel notes are set later, so this runs last).
// over means the person no longer needs to open it (they sent a report, passed it, or it was replaced): tellThePerson is removed, and the AI should read the report or carry on.
func relayNote(out map[string]any, over bool) {
	if over {
		delete(out, "tellThePerson")
		delete(out, "unopenedHandovers")
		return
	}
	if _, ok := out["tellThePerson"]; !ok {
		return
	}
	note, _ := out["note"].(string)
	note = tellThePersonNote + note
	if n, ok := out["unopenedHandovers"].(int); ok {
		note += fmt.Sprintf(unopenedNote, n)
	}
	out["note"] = note
}

func openOf(r *boxes.Review) string {
	if r.Screen {
		return boxes.ReviewOpenBox
	}
	return boxes.ReviewOpenWeb
}

// reviewNote tells the agent what happens after the handover. For a screen handover the person works on this box's screen:
// the agent's tools keep working, but the person sees any change live, so it shouldn't reinstall or restart the app then.
func reviewNote(r *boxes.Review, tab string) string {
	if r.Screen {
		return fmt.Sprintf("Share the returned URL with the person; it opens this review directly without an account or sign-in. It is also at the top of their app now, under %s. Opening it puts them on this box's screen with the app under their fingers: "+
			"leave it running as it is. Your tools keep working while they are on it, and whatever you change there happens under their fingers. "+
			"This tool can wait for their report; waitSec:0 only hands off. A new what replaces the card, while reviewId resumes this same round.", tab)
	}
	return fmt.Sprintf("It is at the top of their app now, under %s. They open that URL in their own browser on their own device, with the test account you put in what. This tool can wait for their report; waitSec:0 only hands off, and reviewId resumes this same round.", tab)
}

func (s *Server) takeover(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		ID   string `json:"id"`
		Note string `json:"note"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	b, _, err := s.ownedBox(ctx, args.ID)
	if err != nil {
		return toolError(err), nil
	}
	t, err := s.svc.RequestTakeover(ctx, b, args.Note, false)
	if err != nil {
		return toolError(err), nil
	}
	url := s.svc.TakeoverLink(ctx, b, t)
	var progressToken mcp.ProgressToken
	if req.Params.Meta != nil {
		progressToken = req.Params.Meta.ProgressToken
	}
	lastNotify := time.Time{}
	tick := func(t *boxes.Takeover, waited time.Duration) {
		if time.Since(lastNotify) < 15*time.Second {
			return
		}
		lastNotify = time.Now()
		// The expiry moves later when the person first opens it, so always use the value just read.
		msg := fmt.Sprintf("waiting for a person to hand back box %s (%s, %s elapsed; the link works until %s, 30 minutes after they first open it): %s",
			b.ID, t.Status, waited.Round(time.Second), t.ExpiresAt.UTC().Format(time.RFC3339), url)
		if progressToken != nil {
			streamPing(ctx, mcp.JSONRPCNotification{
				JSONRPC: mcp.JSONRPC_VERSION,
				Notification: mcp.Notification{
					Method: "notifications/progress",
					Params: mcp.NotificationParams{AdditionalFields: map[string]any{
						"progressToken": progressToken, "progress": waited.Seconds(), "total": t.ExpiresAt.Sub(t.CreatedAt).Seconds(), "message": msg,
					}},
				},
			})
			return
		}
		streamPing(ctx, logNotification(msg))
	}
	done, err := s.svc.WaitTakeover(ctx, t.ID, tick)
	switch {
	case err == nil:
		return jsonResult(map[string]any{
			"returned": true, "takeoverId": done.ID, "note": done.ReturnNote, "takenAt": done.TakenAt, "returnedAt": done.ReturnedAt,
		}), nil
	case errors.Is(err, boxes.ErrTakeoverExpired), errors.Is(err, boxes.ErrTakeoverCancelled):
		return mcp.NewToolResultError(err.Error()), nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return mcp.NewToolResultError("the wait was cancelled by the client; the takeover " + t.ID + " stays open until someone hands it back or the link expires (30 minutes after it was made, or after the person first opens it, whichever is later): " + url), nil
	default:
		return toolError(err), nil
	}
}

func (s *Server) secrets(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	p, err := principalOf(ctx)
	if err != nil {
		return toolError(err), nil
	}
	var args struct {
		ID    string   `json:"id"`
		Names []string `json:"names"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	if args.ID != "" || len(args.Names) > 0 {
		if args.ID == "" || len(args.Names) == 0 {
			return mcp.NewToolResultError("injecting secrets needs both id and names"), nil
		}
		b, _, err := s.ownedBox(ctx, args.ID)
		if err != nil {
			return toolError(err), nil
		}
		out, err := s.svc.AddSecrets(ctx, b, args.Names)
		if err != nil {
			return toolError(err), nil
		}
		return jsonResult(map[string]any{"ok": true, "id": b.ID, "secrets": out}), nil
	}
	list, err := s.svc.Store().ListSecrets(ctx, p.TenantID)
	if err != nil {
		return toolError(err), nil
	}
	names := make([]string, 0, len(list))
	for _, m := range list {
		names = append(names, m.Name)
	}
	return jsonResult(map[string]any{"secrets": names}), nil
}

func (s *Server) environments(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	p, err := principalOf(ctx)
	if err != nil {
		return toolError(err), nil
	}
	if s.envs == nil {
		return mcp.NewToolResultError("environments are not available on this control plane"), nil
	}
	list, err := s.envs.Views(ctx, p.TenantID)
	if err != nil {
		return toolError(err), nil
	}
	out := make([]*environmentSummary, 0, len(list))
	for _, v := range list {
		sum := summaryOf(v, nil, true)
		if s.svc != nil {
			sum.ActiveBoxes = nonNilBoxes(s.svc.EnvironmentBoxes(ctx, p.TenantID, v.ID, ""))
		}
		out = append(out, sum)
	}
	res := map[string]any{"environments": out}
	if len(out) == 0 {
		res["next"] = "No environments yet. Create one over REST (" + brand.SiteURL + "/en/docs/environments/#set-it-up-over-rest): POST /v1/environments, then a connection whose docker run line the person starts once in their network for private databases and services, and service settings imported from AWS ECS or PUT as a .env."
	}
	return jsonResult(res), nil
}

// tenantMember is the owner for logs_*: the tenant's linked member id as is; without one it returns ErrNoLogOwner rather than sending an empty owner.
func (s *Server) tenantMember(ctx context.Context, tenantID string) (string, error) {
	if s.member == nil {
		return "", ErrNoLogOwner
	}
	member, err := s.member(ctx, tenantID)
	if err != nil {
		return "", err
	}
	if member == "" {
		return "", ErrNoLogOwner
	}
	return member, nil
}

// withLogTools replaces the name-only logs_* registrations with the definitions from the log service's tools/list (name,
// description and parameters as is), with title and read-only hints from control's tool_metadata.go. If the log service's list
// was never fetched, these tools aren't listed.
func (s *Server) withLogTools(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
	remote := map[string]mcp.Tool{}
	for _, t := range s.logs.Tools(ctx, func() string {
		p, ok := boxes.PrincipalFromContext(ctx)
		if !ok {
			return ""
		}
		owner, err := s.tenantMember(ctx, p.TenantID)
		if err != nil {
			return ""
		}
		return owner
	}) {
		remote[t.Name] = t
	}
	out := make([]mcp.Tool, 0, len(tools))
	for _, t := range tools {
		if logToolNames[t.Name] {
			r, ok := remote[t.Name]
			if !ok {
				continue
			}
			setToolReviewMetadata(&r, true)
			t = r
		}
		out = append(out, t)
	}
	return out
}

func (s *Server) logsTool(name string) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := principalOf(ctx)
		if err != nil {
			return toolError(err), nil
		}
		owner, err := s.tenantMember(ctx, p.TenantID)
		if err != nil {
			return mcp.NewToolResultError("log service: " + err.Error()), nil
		}
		res, err := s.logs.Call(ctx, owner, name, req.GetArguments())
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return res, nil
	}
}

func (s *Server) device(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		ID        string `json:"id"`
		Action    string `json:"action"`
		Platform  string `json:"platform"`
		OSVersion string `json:"osVersion"`
		Model     string `json:"model"`
		BuildOnly bool   `json:"buildOnly"`
		DeviceID  string `json:"deviceId"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	b, _, err := s.ownedBox(ctx, args.ID)
	if err != nil {
		return toolError(err), nil
	}
	switch args.Action {
	case "attach":
		if args.BuildOnly {
			if args.Platform != "" && args.Platform != boxes.PlatformIOS {
				return mcp.NewToolResultError("buildOnly is for platform ios: it lends a Mac to build iOS projects on"), nil
			}
			d, err := s.svc.AttachIOSBuild(boxes.WithDeviceProgress(ctx, deviceProgress(ctx, req)), b)
			if err != nil {
				return toolError(err), nil
			}
			return jsonResult(deviceView(b, d, true)), nil
		}
		d, err := s.svc.AttachDevice(boxes.WithDeviceProgress(ctx, deviceProgress(ctx, req)), b, args.Platform, args.OSVersion, args.Model)
		if err != nil {
			return toolError(err), nil
		}
		v := deviceView(b, d, true)
		if rd, ok := s.svc.DeviceReports(ctx, []*boxes.Device{d})[d.ID]; ok {
			if t := describeBootTimings(rd.Timings); t != "" {
				v["bootTimings"] = t
			}
			if rd.EgressIP != "" {
				v["egressIp"] = rd.EgressIP
				v["egressNote"] = "The phone's own internet traffic leaves from this IP, not from the box's IP: check IP-based allowlists and geolocation against it."
			}
		}
		return jsonResult(v), nil
	case "list":
		devices, err := s.svc.ListDevicesForBox(ctx, b.ID)
		if err != nil {
			return toolError(err), nil
		}
		// ready in the database only means the device host is up; adb in the box may already be offline (tunnel dropped, emulator stuck), which only the box knows.
		// Whether the emulator is restarting on the device host, and how many times it has, comes from deviced in the host's report.
		states := s.svc.DeviceStatesForBox(ctx, b)
		reported := s.svc.DeviceReports(ctx, devices)
		out := []any{}
		for _, d := range devices {
			v := deviceView(b, d, false)
			rd, hasReport := reported[d.ID]
			if hasReport && rd.Restarts > 0 {
				v["restarts"] = rd.Restarts
				v["restartedAt"] = rd.RestartedAt
				v["restartReason"] = rd.RestartReason
			}
			st, ok := states[d.ID]
			switch {
			case d.Status != boxes.DeviceReady || d.Platform != boxes.PlatformAndroid:
			case hasReport && rd.Status == boxes.DeviceRestarting:
				v["status"] = "restarting"
				v["note"] = "Its emulator stopped working and is restarting on its device host, with the same serial, apps and data (about a minute); the box reconnects adb to it by itself. Wait and list again."
			case ok && (st.ADB != "device" || !st.Tunnel):
				v["status"] = "offline"
				v["adb"] = st.ADB
				v["note"] = "adb in the box does not reach it (adb state " + st.ADB + ")."
				if st.Reconnecting {
					v["note"] = v["note"].(string) + " The box is reconnecting it right now; list again in half a minute."
				} else if st.LastReconnectError != "" {
					v["note"] = v["note"].(string) + " The box keeps reconnecting it by itself every 30 seconds (last try: " + st.LastReconnectError + ")."
				}
				v["note"] = v["note"].(string) + " sandbox_device reconnect retries now and keeps the emulator, its apps and data; restart reboots it in place. A crashed or hung emulator is restarted on its host by itself; if it keeps failing, release it and attach a new one."
			}
			if ok && st.AutoReconnects > 0 {
				v["autoReconnects"] = st.AutoReconnects
			}
			out = append(out, v)
		}
		// Also list recently failed ones: they are no longer among the open leases, and otherwise the agent only sees the phone vanish without knowing why.
		if failed, err := s.svc.ListFailedDevicesForBox(ctx, b.ID); err == nil {
			for _, d := range failed {
				out = append(out, deviceView(b, d, false))
			}
		}
		// Build-only leases (open and recently failed): open ones show how long they've been unused; they are reclaimed at 10 minutes.
		if leases, err := s.svc.ListBuildLeasesForBox(ctx, b.ID); err == nil && len(leases) > 0 {
			idle := s.svc.DeviceReports(ctx, leases)
			for _, d := range leases {
				v := deviceView(b, d, false)
				if rd, ok := idle[d.ID]; ok && rd.IdleSec != nil && d.Status == boxes.DeviceReady {
					v["idleSec"] = *rd.IdleSec
				}
				out = append(out, v)
			}
		}
		res := map[string]any{"devices": out}
		if hosts, err := s.svc.DeviceHostStatuses(ctx); err == nil {
			res["hosts"] = deviceHostsView(hosts)
		}
		return jsonResult(res), nil
	case "release":
		if err := s.svc.ReleaseDeviceFor(ctx, b, args.DeviceID); err != nil {
			return toolError(err), nil
		}
		return jsonResult(map[string]any{"deviceId": args.DeviceID, "released": true}), nil
	case "reconnect":
		d, err := s.svc.ReconnectDeviceFor(ctx, b, args.DeviceID)
		if err != nil {
			return toolError(err), nil
		}
		v := deviceView(b, d, false)
		v["reconnected"] = true
		return jsonResult(v), nil
	case "restart":
		d, err := s.svc.RestartDeviceFor(ctx, b, args.DeviceID)
		if err != nil {
			return toolError(err), nil
		}
		v := deviceView(b, d, false)
		v["restarted"] = true
		v["note"] = "Restarted in place: same serial, installed apps and their data kept; apps that were open start again, so launch yours."
		return jsonResult(v), nil
	}
	return mcp.NewToolResultError("action must be attach, list, release, reconnect or restart"), nil
}

// buildLeaseView is an iOS build-only lease: no simulator, so no model, serial or screen.
func buildLeaseView(d *boxes.Device, withNext bool) map[string]any {
	v := map[string]any{"deviceId": d.ID, "platform": d.Platform, "buildOnly": true, "status": d.Status}
	switch d.Status {
	case boxes.DeviceReady:
		v["note"] = "A Mac user of this box's own, with no simulator, for psbx-ios sync and xcodebuild. It is released after 10 minutes with no psbx-ios call (the Mac copy and its build cache go with it); attach again to build after that."
	case boxes.DeviceFailed:
		v["reason"] = d.FailReason
		v["note"] = "It no longer works and holds no build slot; attach ios with buildOnly again."
	}
	if withNext {
		v["next"] = "The box has psbx-ios (plus an xcodebuild wrapper) forwarding to this Mac user. `psbx-ios sync /work/app` puts it at work/app in the Mac's copy of /work, where every verb runs; for Capacitor or React Native also sync the node_modules the Xcode project links to, at the same relative path. Then, for example: xcodebuild -project app/ios/App/App.xcodeproj -scheme App -sdk iphonesimulator -destination 'generic/platform=iOS Simulator' -derivedDataPath dd build. simctl, install, launch, screenshot and xcodebuild test need a simulator: attach ios without buildOnly. sandbox_device release frees the build slot now; otherwise it frees after 10 idle minutes."
	}
	return v
}

// deviceProgress is progress while attach waits for boot: deviced sends a progress message at each new step (creating the user,
// creating the simulator, first boot...). An iPhone's first boot takes minutes, so the agent can see where it is stuck. Clients
// that didn't ask for progress get log messages.
func deviceProgress(ctx context.Context, req mcp.CallToolRequest) func(string, time.Duration) {
	var token mcp.ProgressToken
	if req.Params.Meta != nil {
		token = req.Params.Meta.ProgressToken
	}
	return func(stage string, waited time.Duration) {
		msg := fmt.Sprintf("Device: %s (%s elapsed)", stage, waited.Round(time.Second))
		if token == nil {
			streamPing(ctx, logNotification(msg))
			return
		}
		streamPing(ctx, mcp.JSONRPCNotification{
			JSONRPC: mcp.JSONRPC_VERSION,
			Notification: mcp.Notification{
				Method: "notifications/progress",
				Params: mcp.NotificationParams{AdditionalFields: map[string]any{
					"progressToken": token, "progress": waited.Seconds(), "message": msg,
				}},
			},
		})
	}
}

// describeBootTimings is the per-step timing attach returns: "creating the lease user 3s, booting the simulator 2m10s, ...".
func describeBootTimings(ts []boxes.DeviceStageTime) string {
	parts := make([]string, 0, len(ts))
	for _, t := range ts {
		parts = append(parts, t.Stage+" "+(time.Duration(t.Ms)*time.Millisecond).Round(100*time.Millisecond).String())
	}
	return strings.Join(parts, ", ")
}

// deviceHostsView is the hosts field of sandbox_device list: whether each platform's device host is online and how many slots are free. Offline hosts include the last heartbeat and an explanation.
func deviceHostsView(hosts []boxes.DeviceHostStatus) []any {
	out := []any{}
	for _, h := range hosts {
		v := map[string]any{"platform": h.Platform, "online": h.Online, "freeSlots": h.FreeSlots}
		if h.TakesBuilds {
			v["freeBuildSlots"] = h.FreeBuildSlots
		}
		if len(h.OSVersions) > 0 {
			v["osVersions"] = h.OSVersions
		}
		if len(h.EgressIPs) > 0 {
			v["egressIps"] = h.EgressIPs
			v["egressNote"] = "A phone's own internet traffic leaves from these IPs, not from the box's IP."
		}
		if h.Stopped {
			v["stopped"] = true
			v["note"] = "The " + h.Platform + " device host is switched off while nobody uses it; the next attach starts it first, which adds about 20 seconds."
		}
		if !h.Online {
			last := "never"
			if h.LastHeartbeatAt != nil {
				last = h.LastHeartbeatAt.UTC().Format(time.RFC3339)
				v["lastHeartbeatAt"] = last
			}
			v["note"] = "No " + h.Platform + " device host is online (last heartbeat " + last + "): attach " + h.Platform + " fails until it is back. This is on " + brand.Name + "'s side, not in your project; plan the test without that phone or try later."
		}
		out = append(out, v)
	}
	return out
}

func deviceView(b *boxes.Box, d *boxes.Device, withNext bool) map[string]any {
	if d.BuildOnly() {
		return buildLeaseView(d, withNext)
	}
	v := map[string]any{
		"deviceId": d.ID, "platform": d.Platform, "osVersion": d.OSVersion,
		"model": d.Model, "serial": d.Serial, "status": d.Status,
	}
	if b != nil && boxes.WakesOnDemand(b, d) {
		switch {
		case d.Status == boxes.DeviceFrozen && d.WantedAt != nil:
			v["note"] = "Booting again for a psbx-ios call or someone opening the box's screen, with its apps and data; it waits for a free slot if every one is busy."
			return v
		case d.Status == boxes.DeviceFrozen:
			v["note"] = "Shut down because nothing used it for 10 minutes: no device slot held and not billed, the box can stay awake. The next psbx-ios, simctl or xcodebuild call boots it again with its apps and data (about 30 seconds; that call waits, queued if every slot is busy), and so does someone opening the box's screen or a sandbox_shot of it. sandbox_device release discards it."
			return v
		}
	}
	switch d.Status {
	case boxes.DeviceFreezing:
		v["note"] = "Freezing with the box: its app state is being saved, then its device slot is freed and it stops being billed."
	case boxes.DeviceFrozen:
		v["note"] = "Frozen with the box: no device slot held and not billed. It is attached again, with the same serial, by whatever thaws the box: your next call, or the person opening it in their app (an Android emulator resumes where it was; an iPhone simulator boots again with its apps and data and reopens the app that was in front). If its device host had no free slot then, it is retried while the box is in use. sandbox_device release discards it."
	case boxes.DeviceThawing:
		v["note"] = "Coming back from frozen; it is attached again in a moment."
	case boxes.DeviceFailed:
		v["reason"] = d.FailReason
		v["note"] = "It stopped working and holds no device slot; attach a new one."
	}
	if withNext {
		v["next"] = "adb in the box already sees it: run adb devices. Its screen is on the box display, so sandbox_shot shows it. Once your app runs on it, sandbox_review with open: box hands it to the person on this screen."
		if d.Platform == boxes.PlatformIOS {
			v["next"] = "The box has psbx-ios (plus simctl and xcodebuild wrappers) on PATH; run them through sandbox_exec and they forward to the Mac holding this simulator. Write sources in the box and `psbx-ios sync /work/app`: it lands at work/app in the Mac's copy of /work (sync prints the full path), where every psbx-ios verb runs. Build there, e.g. xcodebuild ... -derivedDataPath dd; the products stay on the Mac, so `psbx-ios install dd/Build/Products/Debug-iphonesimulator/<App>.app`, then `launch <bundleId>` / `screenshot`. `psbx-ios help` lists every verb. Once the app runs, sandbox_review with open: box hands it to the person on this screen."
		}
	}
	return v
}
