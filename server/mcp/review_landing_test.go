package mcp

import (
	"encoding/base64"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// A new web review result is followed by the picture on the card (taken by the platform cold-opening the review
// page), so the AI can see where the person lands when they open it; reviews of the box screen, or without a
// captured picture, attach nothing.
func TestReviewResultShowsTheLandingShot(t *testing.T) {
	png := []byte("\x89PNG fake")
	res := withLandingShot(jsonResult(map[string]any{"ok": true}), &boxes.Review{URL: "https://bx-key.box.test/orders", ShotPNG: png})
	if len(res.Content) != 3 {
		t.Fatalf("result, note and picture: %+v", res.Content)
	}
	if note, ok := res.Content[1].(mcp.TextContent); !ok || note.Text != landingShotNote {
		t.Fatalf("the picture comes with what to check: %+v", res.Content[1])
	}
	if img, ok := res.Content[2].(mcp.ImageContent); !ok || img.MIMEType != "image/png" || img.Data != base64.StdEncoding.EncodeToString(png) {
		t.Fatalf("the card's picture: %+v", res.Content[2])
	}
	for _, r := range []*boxes.Review{{Screen: true, ShotPNG: png}, {URL: "https://bx-key.box.test/"}, nil} {
		if got := withLandingShot(jsonResult(map[string]any{"ok": true}), r); len(got.Content) != 1 {
			t.Fatalf("no picture for a box screen, a missing shot or a resumed review: %+v", got.Content)
		}
	}
}
