// Package ai is the one way the server and the review twin call a model.
//
// The hosted service implements Client with its own billing bridge; a self-hosted
// server uses the Anthropic or OpenAI implementation with the owner's own key.
package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Request is one model call. Images are URLs or data: URLs (data:image/png;base64,...).
// Action names what the call is for (used for accounting by hosted implementations).
// Model is a model id ("claude-haiku-5-5", "gpt-6-luna"), or "vision" / "" for the
// implementation's default model.
// MaxTokens bounds the reply itself; an implementation sends the provider ProviderLimit. Temperature is for hosted implementations that run models of their own choice:
// the providers' current models think before they answer and take none.
type Request struct {
	SystemPrompt string   `json:"system_prompt"`
	Prompt       string   `json:"prompt"`
	Action       string   `json:"action"`
	Model        string   `json:"model,omitempty"`
	Temperature  float64  `json:"temperature"`
	MaxTokens    int      `json:"max_tokens,omitempty"`
	Images       []string `json:"images,omitempty"`
	// Schema is the JSON Schema of the reply, for a call that is answered in JSON: the provider then writes that shape
	// and no other. Every property is required and every object closed (additionalProperties false), the part of JSON
	// Schema all providers take; the model fills the properties in the order they are written.
	Schema json.RawMessage `json:"response_schema,omitempty"`
}

// Result is the model's reply and the model that produced it.
type Result struct {
	Content string `json:"content"`
	Model   string `json:"model"`
}

// Client runs one model call on behalf of member (the account the call is for).
type Client interface {
	Prompt(ctx context.Context, member string, req Request) (*Result, error)
}

// ErrNotConfigured is returned when no model is configured for the request.
var ErrNotConfigured = errors.New("ai: no model configured")

// thinkingRoom is what a model may think before it replies.
const thinkingRoom = 12000

// ProviderLimit is the token limit every implementation sends for r: what a model thinks counts towards the provider's
// limit, so one that only fits the reply can be used up before any of it is written. 0: r sets none.
func (r Request) ProviderLimit() int {
	if r.MaxTokens <= 0 {
		return 0
	}
	return r.MaxTokens + thinkingRoom
}

// StatusError is an HTTP error from a model provider.
type StatusError struct {
	Status     int
	RetryAfter time.Duration
	Body       string
}

func (e *StatusError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("ai: HTTP %d", e.Status)
	}
	return fmt.Sprintf("ai: HTTP %d: %s", e.Status, e.Body)
}

// HTTPStatus reports the provider's HTTP status.
func (e *StatusError) HTTPStatus() int { return e.Status }

// Router sends each request to the provider its model belongs to: claude-* to
// Anthropic, gpt-* and o<digit>* to OpenAI. A request without a model, or for a
// provider that is not configured, goes to Default.
type Router struct {
	Anthropic Client
	OpenAI    Client
	Default   Client
}

func (r *Router) Prompt(ctx context.Context, member string, req Request) (*Result, error) {
	var c Client
	switch provider(req.Model) {
	case "anthropic":
		c = r.Anthropic
	case "openai":
		c = r.OpenAI
	}
	if c == nil {
		c = r.Default
		req.Model = ""
	}
	if c == nil {
		return nil, ErrNotConfigured
	}
	return c.Prompt(ctx, member, req)
}

func provider(model string) string {
	m := strings.ToLower(model)
	switch {
	case strings.HasPrefix(m, "claude"):
		return "anthropic"
	case strings.HasPrefix(m, "gpt"), len(m) > 1 && m[0] == 'o' && m[1] >= '0' && m[1] <= '9':
		return "openai"
	}
	return ""
}

// FromEnv builds a Client from ANTHROPIC_API_KEY and OPENAI_API_KEY (either or both).
// PARALLELPREVIEW_AI_MODEL overrides the default model of the first configured provider.
// Each provider's *_BASE_URL points at a server that speaks the same API. It returns nil when neither key is set.
func FromEnv(getenv func(string) string) Client {
	var r Router
	model := getenv("PARALLELPREVIEW_AI_MODEL")
	if k := getenv("ANTHROPIC_API_KEY"); k != "" {
		a := &Anthropic{APIKey: k, BaseURL: getenv("ANTHROPIC_BASE_URL")}
		if provider(model) == "anthropic" {
			a.DefaultModel = model
		}
		r.Anthropic = a
	}
	if k := getenv("OPENAI_API_KEY"); k != "" {
		o := &OpenAI{APIKey: k, BaseURL: getenv("OPENAI_BASE_URL")}
		if provider(model) == "openai" {
			o.DefaultModel = model
		}
		r.OpenAI = o
	}
	switch {
	case r.Anthropic != nil && (provider(model) != "openai" || r.OpenAI == nil):
		r.Default = r.Anthropic
	case r.OpenAI != nil:
		r.Default = r.OpenAI
	default:
		return nil
	}
	return &r
}

// SpeechFromEnv is the speech to text OPENAI_API_KEY gives (OPENAI_BASE_URL for a compatible server,
// PARALLELPREVIEW_SPEECH_MODEL for its model), nil without that key.
func SpeechFromEnv(getenv func(string) string) *OpenAI {
	k := getenv("OPENAI_API_KEY")
	if k == "" {
		return nil
	}
	return &OpenAI{APIKey: k, BaseURL: getenv("OPENAI_BASE_URL"), SpeechModel: getenv("PARALLELPREVIEW_SPEECH_MODEL")}
}
