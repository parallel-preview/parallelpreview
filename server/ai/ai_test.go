package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProvider(t *testing.T) {
	for model, want := range map[string]string{"claude-haiku-5-5": "anthropic", "gpt-6-luna": "openai", "o4-mini": "openai", "vision": "", "": ""} {
		if got := provider(model); got != want {
			t.Errorf("provider(%q) = %q, want %q", model, got, want)
		}
	}
}

func TestAnthropic(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "k" {
			t.Errorf("unexpected request %s %q", r.URL.Path, r.Header.Get("x-api-key"))
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"model":"claude-haiku-5-5","content":[{"type":"text","text":"hi"}]}`))
	}))
	defer srv.Close()
	a := &Anthropic{APIKey: "k", BaseURL: srv.URL}
	res, err := a.Prompt(context.Background(), "m", Request{SystemPrompt: "s", Prompt: "p", Model: "vision", Images: []string{"data:image/png;base64,AAAA", "https://x/y.png"}})
	if err != nil || res.Content != "hi" {
		t.Fatalf("Prompt = %+v, %v", res, err)
	}
	if got["model"] != DefaultAnthropicModel || got["system"] != "s" {
		t.Errorf("body = %v", got)
	}
	content := got["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if len(content) != 3 || content[0].(map[string]any)["source"].(map[string]any)["type"] != "base64" {
		t.Errorf("content = %v", content)
	}
}

func TestOpenAI(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"model":"gpt-6-luna","choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()
	o := &OpenAI{APIKey: "k", BaseURL: srv.URL}
	res, err := o.Prompt(context.Background(), "m", Request{Prompt: "p", Model: "gpt-6-luna"})
	if err != nil || res.Content != "ok" || got["model"] != "gpt-6-luna" {
		t.Fatalf("Prompt = %+v, %v, body %v", res, err, got)
	}
}

// A call answered in JSON has the provider write that shape: OpenAI's small model puts broken objects in one answer
// out of three when it is only asked for JSON.
func TestSchemaIsEnforcedByTheProvider(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = nil
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"{}"}],"choices":[{"message":{"content":"{}"}}]}`))
	}))
	defer srv.Close()
	schema := `{"additionalProperties":false,"properties":{},"required":[],"type":"object"}`
	for _, c := range []struct {
		client      Client
		field, sent string
	}{
		{&Anthropic{APIKey: "k", BaseURL: srv.URL}, "output_config", `{"format":{"schema":` + schema + `,"type":"json_schema"}}`},
		{&OpenAI{APIKey: "k", BaseURL: srv.URL}, "response_format", `{"json_schema":{"name":"answer","schema":` + schema + `,"strict":true},"type":"json_schema"}`},
	} {
		if _, err := c.client.Prompt(context.Background(), "m", Request{Prompt: "p", Schema: json.RawMessage(schema)}); err != nil {
			t.Fatal(err)
		}
		if raw, _ := json.Marshal(got[c.field]); string(raw) != c.sent {
			t.Errorf("%T: %s = %s", c.client, c.field, raw)
		}
		if _, err := c.client.Prompt(context.Background(), "m", Request{Prompt: "p"}); err != nil || got[c.field] != nil {
			t.Errorf("%T: a call without a schema sent %v, %v", c.client, got[c.field], err)
		}
	}
}

// Current models answer 400 to a temperature, and what they think counts towards the limit.
func TestRequestsFitModelsThatThink(t *testing.T) {
	var got map[string]any
	reply := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = nil
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(reply))
	}))
	defer srv.Close()
	for _, c := range []struct {
		client             Client
		limit, full, empty string
	}{
		{&Anthropic{APIKey: "k", BaseURL: srv.URL}, "max_tokens",
			`{"content":[{"type":"thinking","thinking":""},{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`,
			`{"content":[{"type":"thinking","thinking":""}],"stop_reason":"max_tokens"}`},
		{&OpenAI{APIKey: "k", BaseURL: srv.URL}, "max_completion_tokens",
			`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`,
			`{"choices":[{"message":{"content":""},"finish_reason":"length"}]}`},
	} {
		reply = c.full
		res, err := c.client.Prompt(context.Background(), "m", Request{Prompt: "p", Temperature: 0.3, MaxTokens: 300})
		if err != nil || res.Content != "ok" {
			t.Fatalf("%T: %+v, %v", c.client, res, err)
		}
		if _, sent := got["temperature"]; sent || got[c.limit] != float64(300+thinkingRoom) {
			t.Errorf("%T: body %v", c.client, got)
		}
		reply = c.empty
		if res, err := c.client.Prompt(context.Background(), "m", Request{Prompt: "p", MaxTokens: 300}); err == nil {
			t.Errorf("%T: a reply without text passed as %+v", c.client, res)
		}
	}
}

func TestFromEnvRouter(t *testing.T) {
	if FromEnv(func(string) string { return "" }) != nil {
		t.Fatal("FromEnv without keys should be nil")
	}
	c := FromEnv(func(k string) string {
		if k == "OPENAI_API_KEY" {
			return "o"
		}
		return ""
	}).(*Router)
	if c.Default != c.OpenAI || c.Anthropic != nil {
		t.Fatalf("router = %+v", c)
	}
}
