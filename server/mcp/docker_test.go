package mcp

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// On one machine's Docker the AI is told what its box is and offered only what works there: no phones, no Docker in
// the box, no archive to come back from, no credits, no other machines to wait for.
func TestToolsOnDocker(t *testing.T) {
	svc := boxes.NewService(boxes.Deps{DockerArch: "arm64", FreezeAfter: 30 * time.Minute, ReviewFreezeAfter: 30 * time.Minute, BackgroundBusy: 2 * time.Hour, URLBusy: 30 * time.Minute})
	s := New(svc, fakeAuth{}, nil, "test")
	tools := s.MCPServer().ListTools()
	for name := range hostedOnly {
		if tools[name] != nil {
			t.Errorf("%s is offered", name)
		}
	}
	for _, name := range []string{"sandbox_start", "sandbox_exec", "sandbox_review", "sandbox_draft", "sandbox_stop"} {
		if tools[name] == nil {
			t.Fatalf("%s is missing", name)
		}
	}
	untrue := regexp.MustCompile(`(?i)[^.]*(sandbox_(device|environments|publish_version|versions|feedback)|amd64|exec format|archive|credit|billed|EC2|fixed IP|iphone simulator|its phone|attached phone|docker run|172\.17\.0\.1|S3\b)[^.]*`)
	for name, tool := range tools {
		if n := len(utf16.Encode([]rune(tool.Tool.Description))); n > 2048 {
			t.Errorf("%s: %d characters", name, n)
		}
		if !json.Valid(tool.Tool.RawInputSchema) {
			t.Errorf("%s: schema is not JSON", name)
		}
		for _, text := range []string{tool.Tool.Description, string(tool.Tool.RawInputSchema)} {
			for _, m := range untrue.FindAllString(text, -1) {
				t.Errorf("%s says:%s", name, m)
			}
		}
	}
	start := tools["sandbox_start"].Tool
	for _, want := range []string{"Linux container (arm64)", "no Docker in it", "paused after 30 minutes"} {
		if !strings.Contains(start.Description, want) {
			t.Errorf("sandbox_start lacks %q: %s", want, start.Description)
		}
	}
	if strings.Contains(string(start.RawInputSchema), `"egress"`) || !strings.Contains(string(start.RawInputSchema), `"persist"`) {
		t.Error("sandbox_start offers egress, or lost persist")
	}
}
