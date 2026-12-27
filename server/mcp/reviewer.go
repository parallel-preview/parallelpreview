package mcp

import (
	"context"
	"net/http"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// reviewerDeviceKey holds, in the context, the reviewer's device sent by the caller (boxes.ReviewerUserAgentHeader,
// ReviewerPlatformHeader).
type reviewerDeviceKey struct{}

func withReviewerDevice(ctx context.Context, r *http.Request) context.Context {
	d := boxes.ReviewerDevice{
		Platform:  boxes.CleanReviewerPlatform(r.Header.Get(boxes.ReviewerPlatformHeader)),
		UserAgent: boxes.CleanReviewerUserAgent(r.Header.Get(boxes.ReviewerUserAgentHeader)),
	}
	return context.WithValue(ctx, reviewerDeviceKey{}, d)
}

// reviewer returns which engine the reviewer views screens with (included by sandbox_start, sandbox_status and
// sandbox_review); nil when it can't be determined.
func (s *Server) reviewer(ctx context.Context, tenantID string) *boxes.ReviewerView {
	if s.svc == nil {
		return nil
	}
	d, _ := ctx.Value(reviewerDeviceKey{}).(boxes.ReviewerDevice)
	return s.svc.Reviewer(ctx, tenantID, d)
}
