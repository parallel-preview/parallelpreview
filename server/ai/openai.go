package ai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// DefaultOpenAIModel is used when a request names no OpenAI model. It is the review twin's model when only an OpenAI key
// is set: gpt-6-luna costs a tenth of it, but looks at three screens and stops where this one goes through the product.
const DefaultOpenAIModel = "gpt-6.1-terra"

// OpenAI calls the OpenAI Chat Completions API (or a compatible server) with the owner's key.
type OpenAI struct {
	APIKey       string
	BaseURL      string // default https://api.openai.com/v1
	DefaultModel string
	SpeechModel  string // default DefaultSpeechModel
	HTTP         *http.Client
}

func (o *OpenAI) base() string {
	if base := strings.TrimRight(o.BaseURL, "/"); base != "" {
		return base
	}
	return "https://api.openai.com/v1"
}

func (o *OpenAI) Prompt(ctx context.Context, _ string, req Request) (*Result, error) {
	if o == nil || o.APIKey == "" {
		return nil, ErrNotConfigured
	}
	model := req.Model
	if provider(model) != "openai" {
		model = o.DefaultModel
	}
	if model == "" {
		model = DefaultOpenAIModel
	}
	content := []map[string]any{{"type": "text", "text": req.Prompt}}
	for _, img := range req.Images {
		content = append(content, map[string]any{"type": "image_url", "image_url": map[string]any{"url": img}})
	}
	var messages []map[string]any
	if req.SystemPrompt != "" {
		messages = append(messages, map[string]any{"role": "system", "content": req.SystemPrompt})
	}
	messages = append(messages, map[string]any{"role": "user", "content": content})
	body := map[string]any{"model": model, "messages": messages}
	if limit := req.ProviderLimit(); limit > 0 {
		body["max_completion_tokens"] = limit
	}
	if len(req.Schema) > 0 {
		body["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "answer", "strict": true, "schema": req.Schema}}
	}
	var out struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	headers := map[string]string{"Authorization": "Bearer " + o.APIKey}
	if err := postJSON(ctx, o.HTTP, o.base()+"/chat/completions", headers, body, &out); err != nil {
		return nil, err
	}
	if len(out.Choices) == 0 {
		return nil, errors.New("ai: empty reply")
	}
	if strings.TrimSpace(out.Choices[0].Message.Content) == "" {
		return nil, fmt.Errorf("ai: empty reply (%s)", out.Choices[0].FinishReason)
	}
	if out.Model == "" {
		out.Model = model
	}
	return &Result{Content: out.Choices[0].Message.Content, Model: out.Model}, nil
}
