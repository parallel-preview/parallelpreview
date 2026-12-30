package mcp

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// feedback_pending.go — what the person left for this conversation rides on the result of whatever tool it calls next, so the
// agent sees it without polling and without knowing which tool to ask. It is attached here, once, for every tool: a person who
// writes "look at the feedback I just sent" gets an AI that may answer with any of them (sandbox_waiting, sandbox_list, ...).

// withPendingFeedback wraps every tool: the tool's own result is unchanged, followed by one JSON block with fromHuman and how to
// handle it, then its images in message order. An error result carries nothing, and the feedback waits for the next call.
//   - Reports on what this conversation handed over (designs it drew, versions it put up for review) come with any call.
//   - Messages on the box named in the call go to the conversation holding it; another one checking its status doesn't take them.
//   - Remote clients whose host sends no conversation id get reports on the designs linked to the box they use.
func (s *Server) withPendingFeedback(h server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		res, err := h(ctx, req)
		if err != nil || res == nil || res.IsError || s.svc == nil {
			return res, err
		}
		p, perr := principalOf(ctx)
		if perr != nil {
			return res, nil
		}
		id := strings.TrimSpace(req.GetString("id", ""))
		if id == "" {
			id = strings.TrimSpace(req.GetString("restore", ""))
		}
		res.Content = append(res.Content, s.pendingFeedback(ctx, p.TenantID, id)...)
		return res, nil
	}
}

// pendingFeedback delivers everything waiting for this conversation. Each source is delivered in its own transaction, so one that
// can't be prepared stays pending for the next call without holding back the others.
func (s *Server) pendingFeedback(ctx context.Context, tenantID, boxID string) []mcp.Content {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	type source func(prepare func([]boxes.BoxMessage) error) error
	var sources []source
	if boxID != "" {
		// A box that is gone (sandbox_stop on an archived one deletes it) has nothing left to deliver.
		if b, err := s.svc.Store().GetOwned(ctx, tenantID, boxID); err == nil {
			sources = append(sources,
				func(prepare func([]boxes.BoxMessage) error) error {
					return s.svc.DeliverPendingForAgent(ctx, b, prepare)
				},
				func(prepare func([]boxes.BoxMessage) error) error {
					return s.svc.DeliverPendingBoxDesignFeedback(ctx, b, prepare)
				})
		}
	}
	sources = append(sources, func(prepare func([]boxes.BoxMessage) error) error {
		return s.svc.DeliverPendingConversationFeedback(ctx, tenantID, prepare)
	})
	payload := map[string]any{}
	var lines []string
	var images []mcp.Content
	for _, deliver := range sources {
		var gotLines []string
		var gotImages []mcp.Content
		if err := deliver(func(msgs []boxes.BoxMessage) error {
			var err error
			gotLines, gotImages, err = s.messageContents(ctx, msgs)
			return err
		}); err != nil {
			log.Printf("[mcp] prepare pending feedback for %s box=%s: %v", tenantID, boxID, err)
			payload["humanDeliveryError"] = "Feedback from the person remains pending because its full tool result could not be prepared: " + err.Error()
			continue
		}
		lines, images = append(lines, gotLines...), append(images, gotImages...)
	}
	if len(lines) > 0 {
		attachFromHuman(payload, lines)
	}
	if len(payload) == 0 {
		return nil
	}
	return append(jsonResult(payload).Content, images...)
}
