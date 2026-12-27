package mcp

import (
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
)

type reviewMetadata struct {
	title       string
	destructive bool
	openWorld   bool
}

// Tool annotations describe the complete operation, including arbitrary shell
// commands, URL screenshots and stop/release modes. They never grant access.
// The design tools are open world: each version is published on a page anyone
// with its link can open and shows up in the person's app (OpenAI scan 11/09).
var toolReviewMetadata = map[string]reviewMetadata{
	"logs_errors":             {"Read error logs", false, false},
	"logs_search":             {"Search client logs", false, false},
	"logs_tail":               {"Follow client logs", false, false},
	"sandbox_build":           {"Build with reusable outputs", true, true},
	"sandbox_device":          {"Manage a sandbox phone", true, false},
	"sandbox_draft":           {"Draw a screen blueprint or draft to share", false, true},
	"sandbox_environments":    {"List connected environments", false, false},
	"sandbox_exec":            {"Run a sandbox command", true, true},
	"sandbox_feedback":        {"Send product feedback", true, true},
	"sandbox_get":             {"Download sandbox files", false, false},
	"sandbox_list":            {"List sandboxes", false, false},
	"sandbox_design_final":    {"Mark a design final", false, false},
	"sandbox_design_delete":   {"Delete a design", true, false},
	"sandbox_media":           {"List screenshots across sandboxes", false, false},
	"sandbox_procs":           {"Manage background processes", true, false},
	"sandbox_publish_version": {"Publish a runnable version", true, false},
	"sandbox_pull":            {"Pull files through the local adapter", true, false},
	"sandbox_report":          {"Read a review report", false, false},
	"sandbox_review":          {"Hand over a working version for people to try", true, true},
	"sandbox_say":             {"Post a sandbox status message", false, true},
	"sandbox_scene":           {"Run JavaScript in an open preview", true, true},
	"sandbox_secrets":         {"List or inject named secrets", false, false},
	"sandbox_shot":            {"Capture a screenshot or recording", false, true},
	"sandbox_start":           {"Start a remote sandbox", false, true},
	"sandbox_status":          {"Read sandbox status", false, false},
	"sandbox_stop":            {"Stop and remove a sandbox", true, false},
	"sandbox_sync":            {"Sync files through the local adapter", true, false},
	"sandbox_takeover":        {"Hand over the sandbox screen", false, true},
	"sandbox_versions":        {"List published versions", false, false},
	"sandbox_waiting":         {"List what waits for the person", false, false},
	"sandbox_wire":            {"Configure sandbox service routes", true, true},
}

func setToolReviewMetadata(t *mcp.Tool, readOnly bool) {
	metadata, known := toolReviewMetadata[t.Name]
	if !known {
		// A future tool keeps conservative MCP defaults until its actual effects
		// have been classified for publication.
		metadata = reviewMetadata{strings.ReplaceAll(t.Name, "_", " "), !readOnly, true}
	}
	t.Annotations.Title = metadata.title
	t.Annotations.ReadOnlyHint = mcp.ToBoolPtr(readOnly)
	t.Annotations.DestructiveHint = mcp.ToBoolPtr(metadata.destructive)
	t.Annotations.OpenWorldHint = mcp.ToBoolPtr(metadata.openWorld)
}
