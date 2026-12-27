package mcp

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"
)

// list.go — sandbox_list: lists this account's boxes (the fromBox that link needs, boxes teammates opened). It
// only reads the database: no boxd calls, no thawing, no usage recorded (see boxes.Service.ListBoxes).

const schemaList = `{"type":"object","properties":{"all":{"type":"boolean","description":"Also list stopped boxes (terminated or interrupted). Default false: only live boxes (starting, ready, taken over, frozen or stopping) and archived ones"}}}`

const listDescription = "List the environments of this account's pieces of work, its boxes, most recently used first (at most 100): id, name, goal, status, agent (whether the conversation that last used it is still at it: state working, away, left or idle; thisConversation when that is you; untracked when it was last used without a conversation id, by an API-key script or REST), placement, size, sceneUrl, webUrl, services (each web service's url; a link shows its fromBox), linkedFrom (live boxes linked to this one), recentNotes (the notes of its last 3 steps, oldest first: what it is doing and with which test accounts or resources, without a sandbox_status per box), stopsAt (when the idle rules archive it unless it is used before then) and restorableUntil (until when an archived box keeps its disk; any call on it restores it). " +
	"Every API key of the account sees the same list, so it includes boxes your teammates started. Use it to find the id of a box to link to with services[].fromBox, or to pick a box back up. " +
	"Live and archived boxes by default; all: true adds stopped ones. Read-only: listing never wakes a frozen or archived box or counts as using it. " +
	"A running box uses credits until it is stopped."

func (s *Server) list(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	p, err := principalOf(ctx)
	if err != nil {
		return toolError(err), nil
	}
	if s.svc == nil {
		return mcp.NewToolResultError("boxes are not available on this control plane"), nil
	}
	res, err := s.svc.ListBoxes(ctx, p.TenantID, req.GetBool("all", false))
	if err != nil {
		return toolError(err), nil
	}
	return jsonResult(res), nil
}
