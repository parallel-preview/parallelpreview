package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// Tool list: remote clients see the card; clients through the local adapter (which have their own hooks) do not.
func TestFeedbackCardOnlyForRemoteClients(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"test_key": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	metas := func(headers map[string]string) map[string]map[string]any {
		t.Helper()
		_, reply := rpcWithHeaders(t, srv, "test_key", list, headers)
		out := map[string]map[string]any{}
		for _, raw := range reply["result"].(map[string]any)["tools"].([]any) {
			tool := raw.(map[string]any)
			if meta, ok := tool["_meta"].(map[string]any); ok {
				out[tool["name"].(string)] = meta
			}
		}
		return out
	}
	remote := metas(nil)
	if len(remote) != len(feedbackCardTools) {
		t.Fatalf("tools with the card: %v", remote)
	}
	for name := range feedbackCardTools {
		meta := remote[name]
		if meta["openai/outputTemplate"] != feedbackCardURI || meta["ui"].(map[string]any)["resourceUri"] != feedbackCardURI {
			t.Fatalf("%s _meta: %v", name, meta)
		}
	}
	if local := metas(map[string]string{boxes.AgentHeader: "agent-1"}); len(local) != 0 {
		t.Fatalf("the local adapter gets no card: %v", local)
	}
}

// Card resource: MCP Apps MIME type, connects only to the control URL registered with the host (not the short download link
// domain), and links open only the app.
func TestFeedbackCardResource(t *testing.T) {
	s := New(boxes.NewService(boxes.Deps{AppURL: "https://app.example.test", FilesBaseURL: "https://api.new.example.test", PublicAPIURL: "https://api.example.test/"}),
		fakeAuth{keys: map[string]boxes.Principal{"test_key": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	_, reply := rpc(t, srv, "test_key", `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"`+feedbackCardURI+`"}}`)
	contents := reply["result"].(map[string]any)["contents"].([]any)
	if len(contents) != 1 {
		t.Fatalf("resources/read: %v", reply)
	}
	item := contents[0].(map[string]any)
	if item["mimeType"] != "text/html;profile=mcp-app" || !strings.Contains(item["text"].(string), "rpc('ui/message'") || strings.Contains(item["text"].(string), "sendFollowUpMessage(") {
		t.Fatalf("card content: %v", item["mimeType"])
	}
	meta := item["_meta"].(map[string]any)
	csp := meta["ui"].(map[string]any)["csp"].(map[string]any)
	if got := csp["connectDomains"].([]any); len(got) != 1 || got[0] != "https://api.example.test" {
		t.Fatalf("the card connects only to control: %v", csp)
	}
	legacy := meta["openai/widgetCSP"].(map[string]any)
	if got := legacy["redirect_domains"].([]any); len(got) != 1 || got[0] != "https://app.example.test" {
		t.Fatalf("links open only the app: %v", legacy)
	}
	_, listed := rpc(t, srv, "test_key", `{"jsonrpc":"2.0","id":2,"method":"resources/list","params":{}}`)
	resources := listed["result"].(map[string]any)["resources"].([]any)
	if len(resources) != 1 || resources[0].(map[string]any)["uri"] != feedbackCardURI {
		t.Fatalf("resources/list: %v", listed)
	}
}

// Handover result: for remote clients _meta carries the token the card needs (not in the text for the model); the local adapter
// gets none; for ChatGPT, which AI it was is recorded.
func TestReviewResultCarriesFeedbackCardAgainstPostgres(t *testing.T) {
	s, pool, b, _ := reportMCP(t)
	ctx := context.Background()
	r := &boxes.Review{ID: "card-round", BoxID: b.ID, TenantID: b.TenantID, What: "請試登入"}
	if _, err := s.svc.Store().InsertReview(ctx, r); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	defer srv.Close()
	const call = `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"_meta":{"openai/session":"s1"},"name":"sandbox_review","arguments":{"id":"reportbox01","reviewId":"card-round","waitSec":0}}}`
	_, remote := rpc(t, srv, "report-key", call)
	result := remote["result"].(map[string]any)
	if result["isError"] == true {
		t.Fatalf("handover: %v", remote)
	}
	card, ok := result["_meta"].(map[string]any)[feedbackCardMetaKey].(map[string]any)
	if !ok || card["kind"] != "review" || card["openUrl"] == "" {
		t.Fatalf("result should carry the card: %v", result["_meta"])
	}
	token := card["token"].(string)
	claims, err := s.svc.Signer().VerifyFeedbackCardToken(token, time.Now())
	if err != nil || claims.BoxID != b.ID || claims.ReviewID != r.ID || claims.TenantID != b.TenantID {
		t.Fatalf("the card token is bound to this round: %+v %v", claims, err)
	}
	if strings.Contains(result["content"].([]any)[0].(map[string]any)["text"].(string), token) {
		t.Fatal("the card token must not be in the text for the model")
	}
	var client string
	if err := pool.QueryRow(`SELECT client FROM feedback_cards WHERE review_id = $1`, r.ID).Scan(&client); err != nil || client != "chatgpt" {
		t.Fatalf("record that this round is ChatGPT: %q %v", client, err)
	}
	_, local := rpcWithHeaders(t, srv, "report-key", call, map[string]string{boxes.AgentHeader: "holder"})
	if _, ok := local["result"].(map[string]any)["_meta"]; ok {
		t.Fatalf("the local adapter gets no card: %v", local)
	}
}

// The ChatGPT phone app often does not show the card, and clients connecting to the URL directly have no card: the handover returns
// at once and really waits when called back with reviewId; web and desktop still return at once and rely on the card.
func TestChatGPTAppReviewWaitsAgainstPostgres(t *testing.T) {
	s, _, b, _ := reportMCP(t)
	ctx := context.Background()
	r := &boxes.Review{ID: "app-wait", BoxID: b.ID, TenantID: b.TenantID, What: "請試登入"}
	if _, err := s.svc.Store().InsertReview(ctx, r); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	defer srv.Close()
	send := func(userAgent, meta string) (map[string]any, time.Duration) {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{` + meta + `"name":"sandbox_review","arguments":{"id":"reportbox01","reviewId":"app-wait"}}}`
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer report-key")
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("X-Psbx-Review-Wait-Sec", "1")
		start := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		// While waiting, the response is an event stream (with progress notifications in between); plain JSON is read too
		var result map[string]any
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 1<<20), 1<<22)
		for scanner.Scan() && result == nil {
			line := strings.TrimPrefix(scanner.Text(), "data: ")
			var event map[string]any
			if json.Unmarshal([]byte(line), &event) == nil && event["result"] != nil {
				result = event["result"].(map[string]any)
			}
		}
		if result == nil {
			t.Fatalf("no result: %v", scanner.Err())
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(result["content"].([]any)[0].(map[string]any)["text"].(string)), &out); err != nil {
			t.Fatal(err)
		}
		return out, time.Since(start)
	}
	call := func(hostUA string) (map[string]any, time.Duration) {
		t.Helper()
		return send("openai-mcp/1.0.0", `"_meta":{"openai/session":"s1","openai/userAgent":"`+hostUA+`"},`)
	}
	app, waited := call("ChatGPT/1.2026.314 (Android 16; RMX5303; build 2631431)")
	if app["outcome"] != "timed_out" || waited < time.Second || !strings.Contains(app["note"].(string), "ChatGPT mobile app") {
		t.Fatalf("the phone app calling back with reviewId should wait and be told to wait again: %v %v", app, waited)
	}
	web, _ := call("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 Safari/605.1.15")
	if _, ok := web["outcome"]; ok || !strings.Contains(web["note"].(string), "finish your reply now") {
		t.Fatalf("web still returns at once and relies on the card: %v", web)
	}
	claude, _ := send("Claude-User", "")
	if _, ok := claude["outcome"]; ok || !strings.Contains(claude["note"].(string), "finish your reply now") {
		t.Fatalf("claude.ai shows the card too: return at once and rely on it: %v", claude)
	}
	plain, waited := send("claude-code/2.1.290", "")
	note, _ := plain["note"].(string)
	if plain["outcome"] != "timed_out" || waited < time.Second || !strings.Contains(note, "only while you wait") || !strings.Contains(note, "npx -y parallelpreview-mcp install") {
		t.Fatalf("direct URL without a card: calling back with reviewId should wait and give the adapter install command: %v %v", plain, waited)
	}
	if tell, _ := plain["tellThePerson"].(string); strings.Contains(tell, "by itself") {
		t.Fatalf("without a card, don't tell the person feedback comes back by itself: %s", tell)
	}
}

func TestChatGPTMobileApp(t *testing.T) {
	for ua, want := range map[string]bool{
		"ChatGPT/1.2026.314 (Android 16; RMX5303; build 2631431)":                     true,
		"ChatGPT/1.2026.188 (iOS 26.1; iPhone17,1; build 18822)":                      true,
		"Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 Chrome/157.0.0.0":      false,
		"Mozilla/5.0 (iPhone; CPU iPhone OS 18_7 like Mac OS X) AppleWebKit/605.1.15": false,
		"Mozilla/5.0 (Macintosh) ChatGPT/26.1111 Electron/40.0":                       false,
		"": false,
	} {
		if got := chatGPTMobileApp(remoteCaller{HostAgent: ua}); got != want {
			t.Errorf("%q: %v", ua, got)
		}
	}
}

func TestWaitHereNote(t *testing.T) {
	why := waitHereWhy(replyCard, remoteCaller{HostAgent: "ChatGPT/1.2026.314 (Android 16)"})
	if n := waitHereNote(why, 90*time.Second); !strings.HasPrefix(n, why) || !strings.Contains(n, "reviewId") || !strings.Contains(n, "90 seconds") {
		t.Fatalf("before 10 minutes, tell it to wait again: %s", n)
	}
	if n := waitHereNote(why, feedbackWaitMax); !strings.Contains(n, "stop waiting") {
		t.Fatalf("at 10 minutes, tell it to stop: %s", n)
	}
}

func TestChatGPTRequest(t *testing.T) {
	var fromChatGPT, plain mcp.CallToolRequest
	if err := json.Unmarshal([]byte(`{"params":{"name":"sandbox_review","_meta":{"openai/session":"s"}}}`), &fromChatGPT); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"params":{"name":"sandbox_review","_meta":{"progressToken":"p"}}}`), &plain); err != nil {
		t.Fatal(err)
	}
	if !chatGPTRequest(fromChatGPT) || chatGPTRequest(plain) || chatGPTRequest(mcp.CallToolRequest{}) {
		t.Fatal("only calls with openai/ fields are ChatGPT")
	}
}

func TestFeedbackCardWhat(t *testing.T) {
	long := strings.Repeat("字", feedbackCardWhatMax+10)
	if got := []rune(feedbackCardWhat(long)); len(got) != feedbackCardWhatMax+1 || got[len(got)-1] != '…' {
		t.Fatalf("too long should be truncated: %d", len(got))
	}
	if feedbackCardWhat("  短的  ") != "短的" {
		t.Fatal("short text stays as is")
	}
}

// Rename and domain change: requests through the old MCP URL (used by the ChatGPT-approved plugin) get the card as approved (old
// resource URI, widgetDomain, old API and app),
// new URLs get the new one; both resources can be read.
func TestFeedbackCardLegacyHostKeepsApprovedCard(t *testing.T) {
	s := New(boxes.NewService(boxes.Deps{AppURL: "https://app.new.example.test", FilesBaseURL: "https://api.new.example.test", PublicAPIURL: "https://api.new.example.test"}),
		fakeAuth{keys: map[string]boxes.Principal{"test_key": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	s.SetLegacyCard([]string{"https://mcp.old.example.test"}, "https://api.old.example.test/", "https://app.old.example.test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	// The tool list reads the account's language (database), so use a Server without a Service to see which card the tools carry
	lists := New(nil, fakeAuth{keys: map[string]boxes.Principal{"test_key": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	lists.SetLegacyCard([]string{"https://mcp.old.example.test"}, "https://api.old.example.test/", "https://app.old.example.test")
	listSrv := httptest.NewServer(lists)
	defer listSrv.Close()
	toolURI := func(host string) string {
		t.Helper()
		_, reply := rpcWithHeaders(t, listSrv, "test_key", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, map[string]string{"Host": host})
		for _, raw := range reply["result"].(map[string]any)["tools"].([]any) {
			tool := raw.(map[string]any)
			if tool["name"] == "sandbox_review" {
				return tool["_meta"].(map[string]any)["openai/outputTemplate"].(string)
			}
		}
		t.Fatalf("no sandbox_review: %v", reply)
		return ""
	}
	if got := toolURI("mcp.old.example.test"); got != legacyCardURI {
		t.Fatalf("old URL's card: %s", got)
	}
	if got := toolURI("mcp.new.example.test"); got != "ui://parallelpreview/feedback-card-v1.html" {
		t.Fatalf("new URL's card: %s", got)
	}
	read := func(uri string) map[string]any {
		t.Helper()
		_, reply := rpc(t, srv, "test_key", `{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"`+uri+`"}}`)
		contents, _ := reply["result"].(map[string]any)["contents"].([]any)
		if len(contents) != 1 {
			t.Fatalf("resources/read %s: %v", uri, reply)
		}
		return contents[0].(map[string]any)["_meta"].(map[string]any)
	}
	old := read(legacyCardURI)
	oldCSP := old["openai/widgetCSP"].(map[string]any)
	if old["openai/widgetDomain"] != "https://parallelsandbox.com" || oldCSP["connect_domains"].([]any)[0] != "https://api.old.example.test" ||
		oldCSP["redirect_domains"].([]any)[0] != "https://app.old.example.test" {
		t.Fatalf("old card's _meta: %v", old)
	}
	cur := read(feedbackCardURI)
	curCSP := cur["openai/widgetCSP"].(map[string]any)
	if cur["openai/widgetDomain"] != "https://parallelpreview.com" || curCSP["connect_domains"].([]any)[0] != "https://api.new.example.test" ||
		curCSP["redirect_domains"].([]any)[0] != "https://app.new.example.test" {
		t.Fatalf("new card's _meta: %v", cur)
	}
}
