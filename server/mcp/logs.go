package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// logs.go: logs_search, logs_errors and logs_tail are tools of the log service (LOG_SERVER_URL). Their names, descriptions and
// parameters are only the ones in the log service's /mcp tools/list: control fetches them when listing tools, puts them in its own
// list as they are, and forwards arguments and results unchanged.
// Control has already checked the tenant's API key; calls to the log service carry the service token (X-Log-Service-Token) and the
// owner (X-Owner: the member ID the tenant is linked to).

// logToolNames are the tools forwarded to the log service.
var logToolNames = map[string]bool{"logs_search": true, "logs_errors": true, "logs_tail": true}

const (
	// logToolsTTL is how long the tool list is cached; once stale, the last list is returned while a fresh one is fetched in the background.
	logToolsTTL = 5 * time.Minute
	// logToolsRetry is how long to wait before trying again after the list could not be fetched.
	logToolsRetry = 30 * time.Second
	// logToolsTimeout is the longest one list fetch may take.
	logToolsTimeout = 5 * time.Second
)

// ErrNoLogOwner: the tenant is not linked to a member account, so the log service has no project for it.
var ErrNoLogOwner = errors.New("this account is not linked to a member account, so it has no log projects")

type LogsForwarder struct {
	url     string
	token   string
	version string

	mu        sync.Mutex
	tools     []mcp.Tool
	fetchedAt time.Time
	triedAt   time.Time
	inflight  chan struct{}
	now       func() time.Time
}

func NewLogsForwarder(logServerURL, serviceToken, version string) *LogsForwarder {
	return &LogsForwarder{url: logServerURL, token: serviceToken, version: version, now: time.Now}
}

func (f *LogsForwarder) Enabled() bool { return f != nil && f.url != "" && f.token != "" }

// connect opens an initialized MCP connection to the log service's /mcp.
func (f *LogsForwarder) connect(ctx context.Context, owner string) (*client.Client, error) {
	if !f.Enabled() {
		return nil, errors.New("log service is not configured on this control plane")
	}
	if owner == "" {
		return nil, ErrNoLogOwner
	}
	c, err := client.NewStreamableHttpClient(f.url+"/mcp", transport.WithHTTPHeaders(map[string]string{
		"X-Log-Service-Token": f.token,
		"X-Owner":             owner,
	}))
	if err != nil {
		return nil, err
	}
	if err := c.Start(ctx); err != nil {
		c.Close()
		return nil, fmt.Errorf("log service: %w", err)
	}
	init := mcp.InitializeRequest{}
	init.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	init.Params.ClientInfo = mcp.Implementation{Name: "parallelsandbox-control", Version: f.version}
	if _, err := c.Initialize(ctx, init); err != nil {
		c.Close()
		return nil, fmt.Errorf("log service: %w", err)
	}
	return c, nil
}

// Call calls a log service tool as owner (the member ID the tenant is linked to).
func (f *LogsForwarder) Call(ctx context.Context, owner, name string, args map[string]any) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	c, err := f.connect(ctx, owner)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	req := mcp.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := c.CallTool(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("log service: %w", err)
	}
	return res, nil
}

// Tools returns the logs_* definitions from the log service's tools/list. The list is cached for logToolsTTL: once stale, the last
// list is returned and a fresh one is fetched in the background. If it was never fetched, it is fetched right away (concurrent
// requests wait on the same fetch); on failure it returns nothing (these tools are not listed) and does not retry within logToolsRetry.
// owner is called only when the log service is actually contacted, and returns the member ID linked to the tenant listing tools
// (the log service's /mcp needs an owner on every request).
func (f *LogsForwarder) Tools(ctx context.Context, owner func() string) []mcp.Tool {
	if !f.Enabled() {
		return nil
	}
	f.mu.Lock()
	tools, fetched := f.tools, !f.fetchedAt.IsZero()
	if fetched && f.now().Sub(f.fetchedAt) < logToolsTTL {
		f.mu.Unlock()
		return tools
	}
	wait := f.inflight
	if wait == nil {
		if f.now().Sub(f.triedAt) < logToolsRetry {
			f.mu.Unlock()
			return tools
		}
		o := owner()
		if o == "" {
			f.mu.Unlock()
			return tools
		}
		wait = make(chan struct{})
		f.inflight = wait
		f.triedAt = f.now()
		go f.refresh(o, wait)
	}
	f.mu.Unlock()
	if fetched {
		return tools
	}
	select {
	case <-wait:
	case <-ctx.Done():
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tools
}

func (f *LogsForwarder) refresh(owner string, done chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), logToolsTimeout)
	defer cancel()
	tools, err := f.fetchTools(ctx, owner)
	f.mu.Lock()
	switch {
	case err != nil && f.fetchedAt.IsZero():
		log.Printf("[mcp] could not fetch the log service's tool list, not listing logs_* for now: %v", err)
	case err != nil:
		log.Printf("[mcp] could not fetch the log service's tool list, using the previous one: %v", err)
	default:
		f.tools, f.fetchedAt = tools, f.now()
	}
	f.inflight = nil
	f.mu.Unlock()
	close(done)
}

// fetchTools fetches tools/list from the log service (every page) and keeps only logToolNames; description and parameter JSON are kept as is.
func (f *LogsForwarder) fetchTools(ctx context.Context, owner string) ([]mcp.Tool, error) {
	c, err := f.connect(ctx, owner)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	var out []mcp.Tool
	cursor := ""
	for page := int64(1); ; page++ {
		req := transport.JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(1000 + page), Method: string(mcp.MethodToolsList)}
		if cursor != "" {
			req.Params = map[string]any{"cursor": cursor}
		}
		resp, err := c.GetTransport().SendRequest(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("log service tools/list: %w", err)
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("log service tools/list: %s", resp.Error.Message)
		}
		var result struct {
			Tools []struct {
				Name         string          `json:"name"`
				Description  string          `json:"description"`
				InputSchema  json.RawMessage `json:"inputSchema"`
				OutputSchema json.RawMessage `json:"outputSchema"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(resp.Result, &result); err != nil {
			return nil, fmt.Errorf("log service tools/list: %w", err)
		}
		for _, t := range result.Tools {
			if !logToolNames[t.Name] || len(t.InputSchema) == 0 {
				continue
			}
			tool := mcp.Tool{Name: t.Name, Description: t.Description, RawInputSchema: t.InputSchema}
			if len(t.OutputSchema) > 0 {
				tool.RawOutputSchema = t.OutputSchema
			}
			out = append(out, tool)
		}
		if result.NextCursor == "" || page >= 20 {
			break
		}
		cursor = result.NextCursor
	}
	if out == nil {
		out = []mcp.Tool{}
	}
	return out, nil
}
