package boxes

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// ai_complete_test.go — POST /v1/ai/complete: a fake OpenAI confirms it only forwards (model, reasoning_effort, JSON mode, system/user as-is),
// requires sign-in, rejects review share links, caps input length, allows 30 calls per account per minute, and returns 502 on OpenAI failure
// without leaking details; with DeepSeek configured it calls DeepSeek first (deepseek-flash, reasoning off, Anthropic format) and also
// calls OpenAI only when DeepSeek fails or is slow. No database.

// fakeChat is a fake OpenAI chat completions: it records the body and Authorization it receives and returns reply (an error if status is not 200).
type fakeChat struct {
	mu     sync.Mutex
	bodies []map[string]any
	auth   string
	status int
	reply  string
}

func (f *fakeChat) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		f.auth = r.Header.Get("Authorization")
		status, reply := f.status, f.reply
		f.mu.Unlock()
		if status != 0 && status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"message":"secret upstream detail"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": reply}}}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeChat) last() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.bodies) == 0 {
		return nil
	}
	return f.bodies[len(f.bodies)-1]
}

func (f *fakeChat) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

// aiTestAuth: Bearer tenant-<x> is tenant t-<x>; anything else is rejected.
type aiTestAuth struct{}

func (aiTestAuth) Authenticate(r *http.Request) (Principal, error) {
	token := BearerToken(r)
	if !strings.HasPrefix(token, "tenant-") {
		return Principal{}, ErrUnauthorized
	}
	return Principal{TenantID: "t-" + strings.TrimPrefix(token, "tenant-")}, nil
}

func aiRouter(t *testing.T, completer *Completer) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	rest := NewREST(nil, aiTestAuth{}, nil)
	if completer != nil {
		rest.SetCompleter(completer)
	}
	rest.Register(r)
	return r
}

func postAI(t *testing.T, r http.Handler, token string, body any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/v1/ai/complete", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func newTestCompleter(t *testing.T, chat *fakeChat) *Completer {
	t.Helper()
	c, err := NewCompleter("sk-test", chat.server(t).URL)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAICompleteForwardsPromptAsIs(t *testing.T) {
	chat := &fakeChat{reply: `{"mode":"insert","text":"幫我把側欄的間距調小一點。","goal":"","app":"","message":""}`}
	r := aiRouter(t, newTestCompleter(t, chat))
	code, out := postAI(t, r, "tenant-a", map[string]any{"system": "你是語音輸入的編輯器。", "user": "<transcript>幫我把側欄的間距調小一點</transcript>", "json": true})
	if code != http.StatusOK || out["content"] != chat.reply {
		t.Fatalf("must return the model text as-is: %d %v", code, out)
	}
	if chat.auth != "Bearer sk-test" {
		t.Fatalf("must send the platform OpenAI key: %q", chat.auth)
	}
	body := chat.last()
	if body["model"] != "gpt-6-luna" || body["reasoning_effort"] != "none" {
		t.Fatalf("wrong model or reasoning_effort: %v", body)
	}
	if rf, _ := body["response_format"].(map[string]any); rf["type"] != "json_object" {
		t.Fatalf("json:true must send response_format json_object: %v", body["response_format"])
	}
	msgs, _ := body["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("want two messages (system, user): %v", msgs)
	}
	sys, user := msgs[0].(map[string]any), msgs[1].(map[string]any)
	if sys["role"] != "system" || sys["content"] != "你是語音輸入的編輯器。" || user["role"] != "user" || user["content"] != "<transcript>幫我把側欄的間距調小一點</transcript>" {
		t.Fatalf("system and user must be forwarded as-is, with no added rules: %v", msgs)
	}
}

func TestAICompleteWithoutJSONModeOmitsResponseFormat(t *testing.T) {
	chat := &fakeChat{reply: "好"}
	r := aiRouter(t, newTestCompleter(t, chat))
	code, out := postAI(t, r, "tenant-a", map[string]any{"user": "說好"})
	if code != http.StatusOK || out["content"] != "好" {
		t.Fatalf("%d %v", code, out)
	}
	body := chat.last()
	if _, ok := body["response_format"]; ok {
		t.Fatalf("no response_format without json: %v", body)
	}
	if msgs, _ := body["messages"].([]any); len(msgs) != 1 {
		t.Fatalf("without system only user is sent: %v", msgs)
	}
}

func TestAICompleteRequiresMemberLogin(t *testing.T) {
	chat := &fakeChat{reply: "x"}
	r := aiRouter(t, newTestCompleter(t, chat))
	if code, _ := postAI(t, r, "", map[string]any{"user": "hi"}); code != http.StatusUnauthorized {
		t.Fatalf("not signed in must be 401: %d", code)
	}
	if code, _ := postAI(t, r, "not-a-member", map[string]any{"user": "hi"}); code != http.StatusUnauthorized {
		t.Fatalf("unrecognized token must be 401: %d", code)
	}
	// review share links (review token) only open a few endpoints, and this is not one of them
	if code, _ := postAI(t, r, reviewAccessTokenVersion+".bx_1.rv_1.123.sig", map[string]any{"user": "hi"}); code != http.StatusForbidden {
		t.Fatalf("review token must be 403: %d", code)
	}
	if chat.count() != 0 {
		t.Fatalf("unauthenticated calls must not reach OpenAI: %d calls", chat.count())
	}
}

func TestAICompleteChecksInput(t *testing.T) {
	chat := &fakeChat{reply: "x"}
	r := aiRouter(t, newTestCompleter(t, chat))
	if code, _ := postAI(t, r, "tenant-a", map[string]any{"system": "規則", "user": "  "}); code != http.StatusBadRequest {
		t.Fatalf("missing user must be 400: %d", code)
	}
	// each CJK character counts as one: exactly 20,000 passes, one more is 413
	system := strings.Repeat("字", 15000)
	if code, _ := postAI(t, r, "tenant-a", map[string]any{"system": system, "user": strings.Repeat("話", 5000)}); code != http.StatusOK {
		t.Fatalf("exactly 20,000 characters must pass: %d", code)
	}
	code, out := postAI(t, r, "tenant-a", map[string]any{"system": system, "user": strings.Repeat("話", 5001)})
	if code != http.StatusRequestEntityTooLarge || !strings.Contains(out["error"].(string), "20000") {
		t.Fatalf("over 20,000 characters must be 413: %d %v", code, out)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/ai/complete", strings.NewReader("{not json"))
	req.Header.Set("Authorization", "Bearer tenant-a")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("malformed JSON must be 400: %d", w.Code)
	}
	if chat.count() != 1 {
		t.Fatalf("only the valid request should reach OpenAI: %d calls", chat.count())
	}
}

func TestAICompleteRateLimitsPerMember(t *testing.T) {
	chat := &fakeChat{reply: "x"}
	r := aiRouter(t, newTestCompleter(t, chat))
	for i := 0; i < aiCompletePerMinute; i++ {
		if code, _ := postAI(t, r, "tenant-a", map[string]any{"user": "hi"}); code != http.StatusOK {
			t.Fatalf("blocked at call %d: %d", i+1, code)
		}
	}
	code, out := postAI(t, r, "tenant-a", map[string]any{"user": "hi"})
	if code != http.StatusTooManyRequests || out["error"] != "rate_limited" {
		t.Fatalf("the 31st call from the same account must be 429: %d %v", code, out)
	}
	if code, _ := postAI(t, r, "tenant-b", map[string]any{"user": "hi"}); code != http.StatusOK {
		t.Fatalf("other accounts are unaffected: %d", code)
	}
	if chat.count() != aiCompletePerMinute+1 {
		t.Fatalf("the blocked call must not reach OpenAI: %d calls", chat.count())
	}
}

func TestAICompleteUpstreamFailureIs502WithoutDetail(t *testing.T) {
	chat := &fakeChat{status: http.StatusInternalServerError}
	completer := newTestCompleter(t, chat)
	r := aiRouter(t, completer)
	code, out := postAI(t, r, "tenant-a", map[string]any{"user": "hi"})
	if code != http.StatusBadGateway || out["error"] != "ai_unavailable" {
		t.Fatalf("OpenAI failure must be 502 ai_unavailable: %d %v", code, out)
	}
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), "secret upstream detail") {
		t.Fatalf("OpenAI error details must not reach the app: %s", raw)
	}
	if _, err := completer.Complete(t.Context(), AICompleteRequest{User: "hi"}); !errors.Is(err, ErrAIUnavailable) {
		t.Fatalf("want ErrAIUnavailable: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"choices":[]}`)) }))
	t.Cleanup(srv.Close)
	empty, _ := NewCompleter("sk-test", srv.URL)
	if _, err := empty.Complete(t.Context(), AICompleteRequest{User: "hi"}); !errors.Is(err, ErrAIUnavailable) {
		t.Fatalf("no choices must be ErrAIUnavailable: %v", err)
	}
}

func TestAICompleteNotConfigured(t *testing.T) {
	r := aiRouter(t, nil)
	if code, _ := postAI(t, r, "tenant-a", map[string]any{"user": "hi"}); code != http.StatusServiceUnavailable {
		t.Fatalf("no model configured must be 503: %d", code)
	}
	if _, err := NewCompleter("", OpenAIChatURL); err == nil {
		t.Fatal("missing OPENAI_API_KEY must error")
	}
}

// fakeMessages is a fake DeepSeek (Anthropic-format /v1/messages): it records body and headers and returns reply after delay (an error if
// status is not 200); if the caller cancels while waiting it counts canceled.
type fakeMessages struct {
	mu       sync.Mutex
	bodies   []map[string]any
	header   http.Header
	status   int
	reply    string
	delay    time.Duration
	canceled int
}

func (f *fakeMessages) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		f.header = r.Header.Clone()
		status, reply, delay := f.status, f.reply, f.delay
		f.mu.Unlock()
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			f.mu.Lock()
			f.canceled++
			f.mu.Unlock()
			return
		}
		if status != 0 && status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"message":"secret deepseek detail"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": reply}}, "stop_reason": "end_turn"})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeMessages) snapshot() ([]map[string]any, http.Header, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.bodies...), f.header, f.canceled
}

func newDeepSeekCompleter(t *testing.T, chat *fakeChat, ds *fakeMessages, backupAfter time.Duration) *Completer {
	t.Helper()
	c := newTestCompleter(t, chat)
	c.UseDeepSeek("ds-test", ds.server(t).URL)
	c.backupAfter = backupAfter
	return c
}

func TestAICompleteUsesDeepSeekFirst(t *testing.T) {
	chat := &fakeChat{reply: "openai"}
	ds := &fakeMessages{reply: `{"mode":"insert","text":"我們明天下午 4 點開會。"}`}
	r := aiRouter(t, newDeepSeekCompleter(t, chat, ds, time.Minute))
	code, out := postAI(t, r, "tenant-a", map[string]any{"system": "你是語音輸入的編輯器。", "user": "<transcript>我們明天下午四點開會</transcript>", "json": true})
	if code != http.StatusOK || out["content"] != ds.reply {
		t.Fatalf("must return the DeepSeek text: %d %v", code, out)
	}
	if chat.count() != 0 {
		t.Fatalf("OpenAI must not be called when DeepSeek works: %d calls", chat.count())
	}
	bodies, header, _ := ds.snapshot()
	if len(bodies) != 1 {
		t.Fatalf("DeepSeek called once: %d", len(bodies))
	}
	if header.Get("x-api-key") != "ds-test" || header.Get("anthropic-version") == "" {
		t.Fatalf("must send the DeepSeek key and anthropic-version: %v", header)
	}
	body := bodies[0]
	if body["model"] != "deepseek-flash" || body["temperature"] != 0.2 {
		t.Fatalf("want deepseek-flash with temperature 0.2: %v", body)
	}
	if th, _ := body["thinking"].(map[string]any); th["type"] != "disabled" {
		t.Fatalf("thinking must be disabled: %v", body["thinking"])
	}
	if _, ok := body["response_format"]; ok {
		t.Fatalf("Anthropic format carries no response_format: %v", body)
	}
	msgs, _ := body["messages"].([]any)
	if body["system"] != "你是語音輸入的編輯器。" || len(msgs) != 1 {
		t.Fatalf("system at top level, messages only user: %v", body)
	}
	if user := msgs[0].(map[string]any); user["role"] != "user" || user["content"] != "<transcript>我們明天下午四點開會</transcript>" {
		t.Fatalf("user must be forwarded as-is: %v", user)
	}
}

func TestAICompleteFallsBackToOpenAIWhenDeepSeekFails(t *testing.T) {
	chat := &fakeChat{reply: `{"mode":"insert","text":"好"}`}
	ds := &fakeMessages{status: http.StatusServiceUnavailable}
	completer := newDeepSeekCompleter(t, chat, ds, time.Minute)
	r := aiRouter(t, completer)
	code, out := postAI(t, r, "tenant-a", map[string]any{"user": "好", "json": true})
	if code != http.StatusOK || out["content"] != chat.reply {
		t.Fatalf("DeepSeek failure must switch to OpenAI immediately (without waiting for backupAfter): %d %v", code, out)
	}
	if rf, _ := chat.last()["response_format"].(map[string]any); rf["type"] != "json_object" {
		t.Fatalf("the OpenAI fallback keeps JSON mode: %v", chat.last())
	}
	got, err := completer.Complete(t.Context(), AICompleteRequest{User: "好"})
	if err != nil || got.Model != "gpt-6-luna" {
		t.Fatalf("want the answer from OpenAI: %v %v", got, err)
	}
}

func TestAICompleteStartsOpenAIWhenDeepSeekIsSlow(t *testing.T) {
	chat := &fakeChat{reply: "openai 先回"}
	ds := &fakeMessages{reply: "deepseek 太慢", delay: 5 * time.Second}
	r := aiRouter(t, newDeepSeekCompleter(t, chat, ds, 20*time.Millisecond))
	started := time.Now()
	code, out := postAI(t, r, "tenant-a", map[string]any{"user": "hi"})
	if code != http.StatusOK || out["content"] != "openai 先回" {
		t.Fatalf("past backupAfter OpenAI must also be called and the first answer used: %d %v", code, out)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Fatalf("must not wait for DeepSeek: %s", took)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, _, canceled := ds.snapshot(); canceled == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("DeepSeek must be canceled after OpenAI answers first")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAICompleteKeepsDeepSeekWhenItFinishesFirst(t *testing.T) {
	// the backup started but DeepSeek still answers first (a long cleanup): use DeepSeek's answer; starting first does not mean losing
	chat := &fakeChat{reply: "openai"}
	openAICanceled := make(chan struct{}, 1)
	slowChat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // read the whole body so the server can detect the client disconnecting
		select {
		case <-time.After(5 * time.Second):
		case <-r.Context().Done():
			openAICanceled <- struct{}{}
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": "openai 太慢"}}}})
	}))
	t.Cleanup(slowChat.Close)
	ds := &fakeMessages{reply: "deepseek 長的整理", delay: 100 * time.Millisecond}
	completer := newDeepSeekCompleter(t, chat, ds, 20*time.Millisecond)
	completer.url = slowChat.URL
	got, err := completer.Complete(t.Context(), AICompleteRequest{User: "很長的一段話"})
	if err != nil || got.Content != "deepseek 長的整理" || got.Model != "deepseek-flash" {
		t.Fatalf("must use DeepSeek, which answered first: %v %v", got, err)
	}
	select {
	case <-openAICanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("OpenAI must be canceled after DeepSeek answers first")
	}
}

func TestAICompleteBothFailIs502WithoutDetail(t *testing.T) {
	chat := &fakeChat{status: http.StatusInternalServerError}
	ds := &fakeMessages{status: http.StatusTooManyRequests}
	completer := newDeepSeekCompleter(t, chat, ds, time.Minute)
	r := aiRouter(t, completer)
	code, out := postAI(t, r, "tenant-a", map[string]any{"user": "hi"})
	if code != http.StatusBadGateway || out["error"] != "ai_unavailable" {
		t.Fatalf("both failing must be 502 ai_unavailable: %d %v", code, out)
	}
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), "secret") {
		t.Fatalf("model error details must not reach the app: %s", raw)
	}
	if _, err := completer.Complete(t.Context(), AICompleteRequest{User: "hi"}); !errors.Is(err, ErrAIUnavailable) {
		t.Fatalf("want ErrAIUnavailable: %v", err)
	}
	// DeepSeek answering 200 without a text block also counts as failure and falls back to OpenAI
	noText := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"content":[]}`)) }))
	t.Cleanup(noText.Close)
	okChat := &fakeChat{reply: "openai"}
	c := newTestCompleter(t, okChat)
	c.UseDeepSeek("ds-test", noText.URL)
	if got, err := c.Complete(t.Context(), AICompleteRequest{User: "hi"}); err != nil || got.Content != "openai" {
		t.Fatalf("DeepSeek with no text must fall back to OpenAI: %v %v", got, err)
	}
}
