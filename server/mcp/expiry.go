package mcp

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// expiry.go — when a box is about to be stopped for good by the idle rule, every tool result gets a warning
// appended (attached to the result like the credit warning in credits.go). Without it, an agent that set
// idleTimeoutMin or came back a day later would find the box gone and /work lost with no warning beforehand.
// It only covers the box this conversation used last and the box named in this call (boxes.Service.ExpiringSoon):
// teammates' boxes on the account aren't this conversation's business.

// expiryWarnWithin: with this much time left, every tool result starts carrying a reminder.
const expiryWarnWithin = 30 * time.Minute

// withExpiryWarning wraps every tool: the result is unchanged, with a paragraph added when a box is about to be
// stopped. If the lookup fails, nothing is added.
func (s *Server) withExpiryWarning(h server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		res, err := h(ctx, req)
		if err != nil || res == nil || s.svc == nil {
			return res, err
		}
		p, perr := principalOf(ctx)
		if perr != nil {
			return res, nil
		}
		// Check only after the result: the box used by this call has already recorded its use, so a box just used
		// isn't reported as about to stop
		wctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		list, lerr := s.svc.ExpiringSoon(wctx, p.TenantID, boxes.AgentIDFrom(ctx), strings.TrimSpace(req.GetString("id", "")), expiryWarnWithin)
		if lerr != nil {
			log.Printf("[mcp] expiring boxes of %s: %v", p.TenantID, lerr)
			return res, nil
		}
		now := time.Now()
		for _, x := range list {
			res.Content = append(res.Content, mcp.NewTextContent(expiryLine(x, now)))
		}
		return res, nil
	}
}

// expiryLine is the paragraph appended to the result: which box, when, how to push it back, and whether it can
// be recovered after stopping (microVM boxes are archived, EC2 boxes are stopped for good).
func expiryLine(x boxes.ExpiringBox, now time.Time) string {
	name := x.ID
	if x.Name != "" {
		name = fmt.Sprintf("%s (%s)", x.ID, x.Name)
	}
	when := "now"
	if left := x.StopsAt.Sub(now).Round(time.Minute); left >= time.Minute {
		when = "in " + durationText(left)
	}
	if x.Restorable {
		// microVM boxes are archived when stopped (cold.go): the data disk is kept for ColdRetention, and the next call
		// or page visit cold-boots from it; what was in memory is gone
		return fmt.Sprintf("box %s: the idle rules archive it at %s (%s) unless something uses it before then. "+
			"A call that acts on it (sandbox_exec, sandbox_sync, sandbox_get and the like) pushes that back; sandbox_status and sandbox_list do not. "+
			"Archived, its disk is kept %s and the next call restores the same box (about a minute): files stay, memory does not, and its background commands start again.",
			name, x.StopsAt.UTC().Format(time.RFC3339), when, durationText(boxes.ColdRetention))
	}
	return fmt.Sprintf("box %s: the idle rules stop it for good at %s (%s) unless something uses it before then, and /work goes with it. "+
		"A call that acts on it (sandbox_exec, sandbox_sync, sandbox_get and the like) pushes that back; sandbox_status and sandbox_list do not. "+
		"Fetch anything you still need from it first.", name, x.StopsAt.UTC().Format(time.RFC3339), when)
}
