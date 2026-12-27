package mcp

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"
)

// waiting.go — sandbox_waiting: the full list and count of what waits for the person, the same list as Ready for
// you on the app's home screen (boxes.Service.WaitingForPerson; the logic is in boxes/waiting.go). It is used when
// the person asks how many things they have to check; clearing uses the same actions as the app: sandbox_stop for
// a box (closing the card), sandbox_design_final (final) or sandbox_design_delete (delete) for a design. It only
// reads the database: no boxd calls, no thawing, no usage recorded.

const waitingDescription = "List everything waiting for the person: the same items, count and order as Ready for you in their app, newest first. " +
	"Boxes with a version handed over with sandbox_review (waiting review: name, goal, the version's reviewId and what, url its review page, at when it was handed over, conversation that handed it, thisConversation when that is you); " +
	"boxes whose AI asked them to take over the screen with sandbox_takeover (waiting takeover: what the AI asked, url the takeover page; takenOver when they are on it and the AI waits for them to hand it back); " +
	"and screen drafts and other designs not final (designId, kind, topic, version, url its page, at when that version was drawn). " +
	"It answers the person asking how many things they have to check (我有幾個要驗收的) or what is waiting for them, and covers every conversation and API key of the account, not only this one. Read-only: listing never wakes a box. " +
	"Clearing an item is the same action as in their app: sandbox_stop on a box closes its waiting version (Close on its card), for boxes other conversations started too; sandbox_design_final marks a design final (decided, the AI builds from it) and sandbox_design_delete deletes it (not wanted). " +
	"When the person only asks to clear them (收掉), boxes are stopped and designs are marked final: a final design leaves the list, stays on its page and can be put back; a design is deleted only when they say they do not want it."

func (s *Server) waiting(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	p, err := principalOf(ctx)
	if err != nil {
		return toolError(err), nil
	}
	if s.svc == nil {
		return mcp.NewToolResultError("boxes are not available on this control plane"), nil
	}
	res, err := s.svc.WaitingForPerson(ctx, p.TenantID)
	if err != nil {
		return toolError(err), nil
	}
	return jsonResult(res), nil
}
