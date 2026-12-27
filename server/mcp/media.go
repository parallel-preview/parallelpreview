package mcp

import (
	"context"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// media.go — sandbox_media: fetches, by time, the screenshots and recordings left by all of this account's boxes
// (stopped ones included; see boxes.Service.AccountMedia). It only reads the database: no boxd calls, no thawing,
// no usage recorded.

const schemaMedia = `{"type":"object","properties":{
		"since":{"type":"string","description":"RFC3339 time, such as 2026-09-28T00:00:00+08:00: steps at or after it. Default: 30 days ago, the oldest that is kept"},
		"until":{"type":"string","description":"RFC3339 time: steps before it. Default: now"},
		"query":{"type":"string","description":"Only steps whose box name or goal, or whose own note or summary, contains this text (case-insensitive)"},
		"cursor":{"type":"string","description":"nextCursor from the previous page; pass the same since, until and query with it"},
		"limit":{"type":"integer","minimum":1,"maximum":50,"description":"Steps per page. Default 20, at most 50"}
	}}`

const mediaDescription = "List the screenshots and recordings that building and checking versions left across this account's environments, stopped ones included, oldest first. No box id is needed, and it is not limited to the 100 boxes sandbox_list shows. " +
	"Each step gives at, boxId, the box's boxName and goal, the step's kind (exec, shot and so on), summary and note, and media[]: kind image or video, bytes, and a download url valid for one hour. " +
	"Screenshots are kept 30 days. Recordings are kept 7 days: after that a step keeps only its screenshot, and a step that had only a recording is gone. " +
	"Use it to gather what was built and checked over a period, such as last week's changes for a release note: since and until pick the period, query narrows it to a box or a feature. " +
	"A page holds limit steps (default 20, at most 50); pass nextCursor back as cursor, with the same since, until and query, for the next page. Read-only: it never wakes or uses a box."

func (s *Server) media(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	p, err := principalOf(ctx)
	if err != nil {
		return toolError(err), nil
	}
	if s.svc == nil {
		return mcp.NewToolResultError("boxes are not available on this control plane"), nil
	}
	var args struct {
		Since  string `json:"since"`
		Until  string `json:"until"`
		Query  string `json:"query"`
		Cursor string `json:"cursor"`
		Limit  int    `json:"limit"`
	}
	if err := req.BindArguments(&args); err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	q := boxes.AccountMediaQuery{Query: args.Query, Cursor: strings.TrimSpace(args.Cursor), Limit: args.Limit}
	for _, f := range []struct {
		name, value string
		to          *time.Time
	}{{"since", args.Since, &q.Since}, {"until", args.Until, &q.Until}} {
		if v := strings.TrimSpace(f.value); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				return mcp.NewToolResultError(f.name + " must be an RFC3339 time, such as 2026-09-28T00:00:00+08:00: " + v), nil
			}
			*f.to = t
		}
	}
	page, err := s.svc.AccountMedia(ctx, p.TenantID, q)
	if err != nil {
		return toolError(err), nil
	}
	return jsonResult(page), nil
}
