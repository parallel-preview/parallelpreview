package ai

import (
	"context"
	"fmt"
	"net/http"
	"strings"
)

// DefaultAnthropicModel is used when a request names no Claude model.
const DefaultAnthropicModel = "claude-haiku-5-5"

// Anthropic calls the Anthropic Messages API with the owner's key.
type Anthropic struct {
	APIKey       string
	BaseURL      string // default https://api.anthropic.com
	DefaultModel string
	HTTP         *http.Client
}

type anthropicBlock struct {
	Type   string         `json:"type"`
	Text   string         `json:"text,omitempty"`
	Source map[string]any `json:"source,omitempty"`
}

func (a *Anthropic) Prompt(ctx context.Context, _ string, req Request) (*Result, error) {
	if a == nil || a.APIKey == "" {
		return nil, ErrNotConfigured
	}
	model := req.Model
	if provider(model) != "anthropic" {
		model = a.DefaultModel
	}
	if model == "" {
		model = DefaultAnthropicModel
	}
	var content []anthropicBlock
	for _, img := range req.Images {
		if mt, data, ok := dataURL(img); ok {
			content = append(content, anthropicBlock{Type: "image", Source: map[string]any{"type": "base64", "media_type": mt, "data": data}})
		} else {
			content = append(content, anthropicBlock{Type: "image", Source: map[string]any{"type": "url", "url": img}})
		}
	}
	content = append(content, anthropicBlock{Type: "text", Text: req.Prompt})
	if req.MaxTokens <= 0 {
		req.MaxTokens = 4096 // this provider wants a limit
	}
	body := map[string]any{
		"model":      model,
		"max_tokens": req.ProviderLimit(),
		"messages":   []map[string]any{{"role": "user", "content": content}},
	}
	if req.SystemPrompt != "" {
		body["system"] = req.SystemPrompt
	}
	if len(req.Schema) > 0 {
		body["output_config"] = map[string]any{"format": map[string]any{"type": "json_schema", "schema": req.Schema}}
	}
	base := strings.TrimRight(a.BaseURL, "/")
	if base == "" {
		base = "https://api.anthropic.com"
	}
	var out struct {
		Model   string `json:"model"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
	}
	headers := map[string]string{"x-api-key": a.APIKey, "anthropic-version": "2023-06-01"}
	if err := postJSON(ctx, a.HTTP, base+"/v1/messages", headers, body, &out); err != nil {
		return nil, err
	}
	var text strings.Builder
	for _, b := range out.Content {
		if b.Type == "text" {
			text.WriteString(b.Text)
		}
	}
	if strings.TrimSpace(text.String()) == "" {
		return nil, fmt.Errorf("ai: empty reply (%s)", out.StopReason)
	}
	if out.Model == "" {
		out.Model = model
	}
	return &Result{Content: text.String(), Model: out.Model}, nil
}
