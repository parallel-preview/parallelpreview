package boxes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/parallel-preview/parallelpreview/server/ratelimit"
)

// ai_complete.go — POST /v1/ai/complete: a plain model endpoint. The app's voice input "second-pass AI cleanup" (editSegment in the
// JarvisVoice shared core) sends a prepared prompt (system, user); control forwards it to the model and returns the model's text.
// With DEEPSEEK_API_KEY set it calls DeepSeek first (deepseek-flash, reasoning off, Anthropic-format endpoint); if DeepSeek fails or
// has not answered within aiCompleteBackupAfter, it also calls OpenAI and uses whichever answers first. Otherwise it calls OpenAI only.
// This only forwards and holds no prompt rules: the rules live in the JarvisVoice core, shared by all the apps.
// Requires sign-in (the same member auth as /v1/boxes); people who came in through a review share link (review token) cannot use it.
// Each account gets at most aiCompletePerMinute calls per minute; system + user at most aiCompleteMaxChars characters. The platform pays; no credits are charged.

// OpenAIChatURL is OpenAI's chat completions endpoint.
const OpenAIChatURL = "https://api.openai.com/v1/chat/completions"

// DeepSeekMessagesURL is DeepSeek's Anthropic-format endpoint (the OpenAI-format one has a separate concurrency limit and returns 429).
const DeepSeekMessagesURL = "https://api.deepseek.com/anthropic/v1/messages"

const (
	// gpt-6-luna is a reasoning model: reasoning_effort is none, since cleaning up a sentence needs no thinking (median ~1.1s).
	aiCompleteModel = "gpt-6-luna"
	// deepseek-flash runs with thinking disabled and temperature 0.2: median ~0.7s, p90 ~0.8s, versus ~1.1s and ~1.3s for gpt-6-luna.
	aiCompleteDeepSeekModel = "deepseek-flash"
	aiCompleteTemperature   = 0.2
	// aiCompleteBackupAfter: if DeepSeek has not answered by then, also call OpenAI (DeepSeek is not canceled; first answer wins).
	// A normal sentence takes under 1.5s and never hits it; when DeepSeek stalls, OpenAI can still finish a short sentence before the app gives up (6s).
	aiCompleteBackupAfter = 2500 * time.Millisecond
	// aiCompleteMaxChars: limit on system + user length in runes. The core's rules are ~3,000 characters, leaving ample room for on-screen text (last 1,500 characters) and the transcript.
	aiCompleteMaxChars = 20000
	// aiCompleteMaxOutput: max tokens the model may output. Cleaned-up text is not much longer than the transcript; enough for ten minutes of dictation.
	aiCompleteMaxOutput = 8000
	aiCompletePerMinute = 30
	// aiCompleteTimeout: max wait for the model (per call). The app gives up after 6s and uses the transcript; this only keeps connections from hanging.
	aiCompleteTimeout = 30 * time.Second
	// aiCompleteMaxResponse: max bytes read from a model response.
	aiCompleteMaxResponse = 1 << 20
)

// ErrAIUnavailable means the model side failed (unreachable, non-2xx, or malformed response).
var ErrAIUnavailable = errors.New("ai unavailable")

// Completer forwards system + user to the model (DeepSeek first if configured, OpenAI as backup) and rate-limits per account.
type Completer struct {
	apiKey      string
	url         string
	deepSeekKey string
	deepSeekURL string
	backupAfter time.Duration
	client      *http.Client
	limiter     *ratelimit.Limiter
}

func NewCompleter(apiKey, url string) (*Completer, error) {
	if apiKey == "" {
		return nil, errors.New("OPENAI_API_KEY is required for /v1/ai/complete")
	}
	return &Completer{
		apiKey:      apiKey,
		url:         url,
		backupAfter: aiCompleteBackupAfter,
		client:      &http.Client{Timeout: aiCompleteTimeout},
		// one bucket per account: refills 30 per minute, bursts up to 30
		limiter: ratelimit.New(ratelimit.Config{IP: []ratelimit.Rule{{PerMinute: aiCompletePerMinute, Burst: aiCompletePerMinute}}}),
	}, nil
}

// UseDeepSeek makes cleanup call DeepSeek first (OpenAI becomes the backup); an empty key keeps OpenAI only.
func (c *Completer) UseDeepSeek(key, url string) {
	c.deepSeekKey, c.deepSeekURL = key, url
}

// AICompleteRequest is what the app sends: json=true asks the model for JSON only (OpenAI gets response_format json_object;
// DeepSeek's Anthropic format has no such parameter, and the core's parseResult extracts JSON from the text anyway).
type AICompleteRequest struct {
	System string `json:"system"`
	User   string `json:"user"`
	JSON   bool   `json:"json"`
}

func (r AICompleteRequest) validate() error {
	if strings.TrimSpace(r.User) == "" {
		return userErr(http.StatusBadRequest, "user is required")
	}
	if n := utf8.RuneCountInString(r.System) + utf8.RuneCountInString(r.User); n > aiCompleteMaxChars {
		return userErr(http.StatusRequestEntityTooLarge, "system and user together must be at most %d characters (got %d)", aiCompleteMaxChars, n)
	}
	return nil
}

// Allow consumes one unit of this account's quota; returns false when exhausted.
func (c *Completer) Allow(tenantID string) bool {
	return c.limiter.AllowKey(tenantID, "/v1/ai/complete")
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model               string            `json:"model"`
	Messages            []chatMessage     `json:"messages"`
	ReasoningEffort     string            `json:"reasoning_effort"`
	MaxCompletionTokens int               `json:"max_completion_tokens"`
	ResponseFormat      map[string]string `json:"response_format,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

type messagesRequest struct {
	Model       string            `json:"model"`
	System      string            `json:"system,omitempty"`
	Messages    []chatMessage     `json:"messages"`
	MaxTokens   int               `json:"max_tokens"`
	Temperature float64           `json:"temperature"`
	Thinking    map[string]string `json:"thinking"`
}

type messagesResponse struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

// AICompletion is the model's text and which model actually answered (for logs).
type AICompletion struct {
	Content string
	Model   string
}

// Complete forwards once and returns the model's text. With DeepSeek configured it calls DeepSeek first; it also calls OpenAI immediately
// if DeepSeek fails, or once backupAfter passes without an answer. The first success wins and the other is canceled; it errors only if
// both fail. Model error details go to the log only, never to the app.
func (c *Completer) Complete(ctx context.Context, req AICompleteRequest) (AICompletion, error) {
	if c.deepSeekKey == "" {
		content, err := c.completeOpenAI(ctx, req)
		return AICompletion{Content: content, Model: aiCompleteModel}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // stop the call still running once we return
	type result struct {
		AICompletion
		err error
	}
	results := make(chan result, 2)
	run := func(model string, call func(context.Context, AICompleteRequest) (string, error)) {
		go func() {
			content, err := call(ctx, req)
			results <- result{AICompletion{Content: content, Model: model}, err}
		}()
	}
	run(aiCompleteDeepSeekModel, c.completeDeepSeek)
	backup := time.NewTimer(c.backupAfter)
	defer backup.Stop()
	pending, backupStarted := 1, false
	startBackup := func() {
		if !backupStarted {
			backupStarted = true
			pending++
			run(aiCompleteModel, c.completeOpenAI)
		}
	}
	var errs []error
	for {
		select {
		case <-backup.C:
			startBackup()
		case r := <-results:
			pending--
			if r.err == nil {
				return r.AICompletion, nil
			}
			errs = append(errs, fmt.Errorf("%s: %w", r.Model, r.err))
			if ctx.Err() == nil {
				log.Printf("[ai-complete] %s failed: %v", r.Model, r.err)
				startBackup()
			}
			if pending == 0 {
				return AICompletion{}, errors.Join(errs...)
			}
		}
	}
}

// completeDeepSeek calls DeepSeek's Anthropic-format endpoint once and returns the concatenated text blocks.
func (c *Completer) completeDeepSeek(ctx context.Context, req AICompleteRequest) (string, error) {
	body := messagesRequest{
		Model:       aiCompleteDeepSeekModel,
		System:      req.System,
		Messages:    []chatMessage{{Role: "user", Content: req.User}},
		MaxTokens:   aiCompleteMaxOutput,
		Temperature: aiCompleteTemperature,
		Thinking:    map[string]string{"type": "disabled"},
	}
	data, err := c.post(ctx, c.deepSeekURL, body, map[string]string{"x-api-key": c.deepSeekKey, "anthropic-version": "2023-06-01"})
	if err != nil {
		return "", err
	}
	var out messagesResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return "", fmt.Errorf("%w: unexpected response: %s", ErrAIUnavailable, aiLogSnippet(data))
	}
	var text strings.Builder
	found := false
	for _, block := range out.Content {
		if block.Type == "text" {
			text.WriteString(block.Text)
			found = true
		}
	}
	if !found {
		return "", fmt.Errorf("%w: unexpected response: %s", ErrAIUnavailable, aiLogSnippet(data))
	}
	return text.String(), nil
}

// completeOpenAI calls OpenAI chat completions once.
func (c *Completer) completeOpenAI(ctx context.Context, req AICompleteRequest) (string, error) {
	body := chatRequest{
		Model:               aiCompleteModel,
		ReasoningEffort:     "none",
		MaxCompletionTokens: aiCompleteMaxOutput,
	}
	if req.System != "" {
		body.Messages = append(body.Messages, chatMessage{Role: "system", Content: req.System})
	}
	body.Messages = append(body.Messages, chatMessage{Role: "user", Content: req.User})
	if req.JSON {
		body.ResponseFormat = map[string]string{"type": "json_object"}
	}
	data, err := c.post(ctx, c.url, body, map[string]string{"Authorization": "Bearer " + c.apiKey})
	if err != nil {
		return "", err
	}
	var out chatResponse
	if err := json.Unmarshal(data, &out); err != nil || len(out.Choices) == 0 {
		return "", fmt.Errorf("%w: unexpected response: %s", ErrAIUnavailable, aiLogSnippet(data))
	}
	return out.Choices[0].Message.Content, nil
}

// post sends one JSON request and returns the 2xx body; unreachable, failed reads and non-2xx are all ErrAIUnavailable.
func (c *Completer) post(ctx context.Context, url string, body any, headers map[string]string) ([]byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}
	resp, err := c.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAIUnavailable, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, aiCompleteMaxResponse))
	if err != nil {
		return nil, fmt.Errorf("%w: read: %v", ErrAIUnavailable, err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%w: HTTP %d: %s", ErrAIUnavailable, resp.StatusCode, aiLogSnippet(data))
	}
	return data, nil
}

// aiLogSnippet is the first 300 characters of a model response, for logs only.
func aiLogSnippet(data []byte) string {
	s := []rune(string(data))
	if len(s) <= 300 {
		return string(s)
	}
	return string(s[:300]) + "…"
}

// SetCompleter attaches the AI cleanup model endpoint; without it /v1/ai/complete returns 503.
func (a *REST) SetCompleter(c *Completer) { a.completer = c }

// aiComplete is POST /v1/ai/complete {system, user, json} → {content}.
func (a *REST) aiComplete(c *gin.Context) {
	if a.completer == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "ai complete is not configured"})
		return
	}
	p := principal(c)
	if p.TenantID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	var req AICompleteRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": fmt.Sprintf("request body is over %d bytes", tooLarge.Limit)})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json body"})
		return
	}
	if err := req.validate(); err != nil {
		WriteError(c, err)
		return
	}
	if !a.completer.Allow(p.TenantID) {
		c.Header("Retry-After", "2")
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "rate_limited"})
		return
	}
	started := time.Now()
	out, err := a.completer.Complete(c.Request.Context(), req)
	chars := utf8.RuneCountInString(req.System) + utf8.RuneCountInString(req.User)
	if err != nil {
		// the app gave up after 6s (disconnected): not a model error
		if c.Request.Context().Err() != nil {
			log.Printf("[ai-complete] tenant=%s chars=%d canceled after %s", p.TenantID, chars, time.Since(started).Round(time.Millisecond))
			return
		}
		log.Printf("[ai-complete] tenant=%s chars=%d: %v", p.TenantID, chars, err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "ai_unavailable"})
		return
	}
	log.Printf("[ai-complete] tenant=%s chars=%d json=%t model=%s %s", p.TenantID, chars, req.JSON, out.Model, time.Since(started).Round(time.Millisecond))
	c.JSON(http.StatusOK, gin.H{"content": out.Content})
}
