package mcp

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/brand"
)

// credits.go: every tool call also checks the tenant's credits and, when they are about to run out, appends a warning.
// Without it, a box is taken away "suddenly" when credits hit zero, losing its containers, caches and scripts with no notice.
// The warning goes to whoever is charged credits: staff accounts (Principal.Employee) always get it; direct use (the person's own
// API key, MCP, app) gets it only once direct use is charged (credits.DirectCharge), since it is free before that.
// Work the hosted service does on a member's behalf (Principal.System) is always free and gets no warning.
// The direct-use warning adds how to get credits (the phone app's first sign-in gives 500 credits; plans and credit packs are
// sold on the web) so the AI can pass the links on; an INSUFFICIENT_CREDITS rejection gets the same sentence.
// Whether credits are used up comes from the member service (Credits.UsedUp); ParallelPreview does not compare the balance itself.

// Credits is the tenant's current credits: Remaining is the balance, BurnPerHour is what was actually charged in the last hour,
// and UsedUp means the member service says credits are used up (the wallet response has directUseAllowed false).
type Credits struct {
	Remaining   float64
	BurnPerHour float64
	UsedUp      bool
}

// CreditsSource returns the tenant's current credits.
type CreditsSource func(ctx context.Context, tenantID string) (Credits, error)

// SetCredits wires the credits source; without one, credits are not checked.
func (s *Server) SetCredits(src CreditsSource) { s.credits = src }

// SetDirectCharge wires whether direct use is charged credits now (credits.DirectCharge.Active); without it, charging has not started.
func (s *Server) SetDirectCharge(active func(context.Context) bool) { s.directCharge = active }

// directCharged reports whether direct use is charged credits now.
func (s *Server) directCharged(ctx context.Context) bool {
	return s.directCharge != nil && s.directCharge(ctx)
}

// howToGetCredits is the sentence for direct users on how to get or buy credits; the AI passes the links on as they are.
func (s *Server) howToGetCredits() string {
	buy := brand.SiteURL + "/pricing/"
	if s.svc != nil && s.svc.AppURL() != "" {
		buy = strings.TrimRight(s.svc.AppURL(), "/") + "/billing"
	}
	return fmt.Sprintf("To get more credits: signing in to the %s phone app for the first time adds %d free credits, once per account (Android: %s); "+
		"a plan or a credit pack can be bought at %s. Give the person both links.", brand.Name, brand.AppSignInCredits, brand.AndroidAppURL, buy)
}

// warnBelow is the warning threshold: warn once less than this much time is left at the current burn rate.
const warnBelow = 2 * time.Hour

// creditsCacheTTL: querying the database on every tool call is too much, so each tenant is cached for a minute.
const creditsCacheTTL = time.Minute

type creditsSnapshot struct {
	remaining float64
	burn      float64
	usedUp    bool
	at        time.Time
}

type creditsCache struct {
	mu   sync.Mutex
	seen map[string]creditsSnapshot
}

func (c *creditsCache) get(tenantID string, now time.Time) (creditsSnapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	snap, ok := c.seen[tenantID]
	if !ok || now.Sub(snap.at) > creditsCacheTTL {
		return creditsSnapshot{}, false
	}
	return snap, true
}

func (c *creditsCache) put(tenantID string, snap creditsSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = map[string]creditsSnapshot{}
	}
	c.seen[tenantID] = snap
}

// creditsLine is the paragraph appended to a staff account's results; it is empty when no warning is needed. usedUp means the
// member service says credits are used up; otherwise it estimates the time left from the burn rate and warns only when it is close
// (an estimate only; the member service makes the real call).
func creditsLine(remaining, burnPerHour float64, usedUp bool) string {
	if usedUp {
		return "credits: none left. The current task may go on until the credit limit for one task is reached; then boxes are frozen where they can be, not deleted: /work is kept, and 24 hours after they froze they are archived (kept " + durationText(boxes.ColdRetention) + "; restoring one needs credits). Tell the person their credits are used up; after credits are added, the next call that acts on a frozen box (sandbox_exec, sandbox_shot and the like) thaws it."
	}
	if burnPerHour <= 0 {
		return ""
	}
	left := time.Duration(remaining / burnPerHour * float64(time.Hour))
	if left >= warnBelow {
		return ""
	}
	return fmt.Sprintf("credits: %s left, about %s at the current rate. Tell the person now: when it runs out the box is frozen and you cannot run anything on it.",
		formatCredits(remaining), left.Round(time.Minute))
}

// directCreditsLine is the paragraph appended to a direct user's results once direct use is charged: same timing as creditsLine,
// about this account's credits, followed by how to get credits (howTo). It is empty when no warning is needed.
func directCreditsLine(remaining, burnPerHour float64, usedUp bool, howTo string) string {
	if usedUp {
		return "credits: none left. No new box can start and frozen boxes cannot be woken until credits are added; running boxes go on until the account's credit limit is reached, then they are frozen where they can be, not deleted: /work is kept, and 24 hours after they froze they are archived (kept " + durationText(boxes.ColdRetention) + "; restoring one needs credits). Tell the person their " + brand.Name + " credits are used up. " + howTo + " After credits are added, the next call that acts on a frozen box (sandbox_exec, sandbox_shot and the like) thaws it."
	}
	if burnPerHour <= 0 {
		return ""
	}
	left := time.Duration(remaining / burnPerHour * float64(time.Hour))
	if left >= warnBelow {
		return ""
	}
	return fmt.Sprintf("credits: %s left, about %s at the current rate. Tell the person now: when it runs out the box is frozen and you cannot run anything on it. %s",
		formatCredits(remaining), left.Round(time.Minute), howTo)
}

// insufficientCredits reports a rejection for lack of credits (starting or thawing a box returns 402, with text starting with the
// member service's INSUFFICIENT_CREDITS).
func insufficientCredits(res *mcp.CallToolResult) bool {
	if !res.IsError {
		return false
	}
	for _, c := range res.Content {
		if t, ok := c.(mcp.TextContent); ok && strings.Contains(t.Text, "INSUFFICIENT_CREDITS") {
			return true
		}
	}
	return false
}

func formatCredits(c float64) string {
	if c >= 10 {
		return fmt.Sprintf("%.0f", math.Round(c))
	}
	return fmt.Sprintf("%.1f", c)
}

// withCredits wraps every tool: the result is unchanged, plus a warning when credits are running low. If credits cannot be read, nothing is added.
// A direct user (once charged) who is rejected for lack of credits still gets how to get credits, even if credits cannot be read.
func (s *Server) withCredits(h server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		res, err := h(ctx, req)
		if err != nil || res == nil {
			return res, err
		}
		p, perr := principalOf(ctx)
		if perr != nil {
			return res, nil
		}
		direct := !p.Employee && !p.System && s.directCharged(ctx)
		if !p.Employee && !direct {
			return res, nil
		}
		line := ""
		if snap, ok := s.creditsSnapshot(ctx); ok {
			if direct {
				line = directCreditsLine(snap.remaining, snap.burn, snap.usedUp, s.howToGetCredits())
			} else {
				line = creditsLine(snap.remaining, snap.burn, snap.usedUp)
			}
		}
		if line == "" && direct && insufficientCredits(res) {
			line = s.howToGetCredits()
		}
		if line != "" {
			res.Content = append(res.Content, mcp.NewTextContent(line))
		}
		return res, nil
	}
}

func (s *Server) creditsSnapshot(ctx context.Context) (creditsSnapshot, bool) {
	if s.credits == nil {
		return creditsSnapshot{}, false
	}
	p, err := principalOf(ctx)
	if err != nil {
		return creditsSnapshot{}, false
	}
	now := time.Now()
	if snap, ok := s.creditsCache.get(p.TenantID, now); ok {
		return snap, true
	}
	c, err := s.credits(ctx, p.TenantID)
	if err != nil {
		return creditsSnapshot{}, false
	}
	snap := creditsSnapshot{remaining: c.Remaining, burn: c.BurnPerHour, usedUp: c.UsedUp, at: now}
	s.creditsCache.put(p.TenantID, snap)
	return snap, true
}

// creditsReport is that part of sandbox_status: the balance, how much burned in the last hour, and how long it lasts at that rate.
func creditsReport(snap creditsSnapshot) map[string]any {
	out := map[string]any{
		"remaining":      math.Round(snap.remaining*10) / 10,
		"burnedLastHour": math.Round(snap.burn*10) / 10,
	}
	if snap.burn > 0 && !snap.usedUp {
		out["runsOutIn"] = time.Duration(snap.remaining / snap.burn * float64(time.Hour)).Round(time.Minute).String()
	}
	return out
}
