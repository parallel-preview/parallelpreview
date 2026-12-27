package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// A client's CLI worker sends X-Psbx-Origin-Url (an app deep link such as myapp://session/<id>) on every MCP request:
// like X-Psbx-Client it goes into the context, and sandbox_start hands it to boxes to record when opening a box.
// The schemes accepted are the ones the deployment registers in boxes.OriginSchemes.
func TestOriginURLHeaderReachesSandboxStart(t *testing.T) {
	prev := boxes.OriginSchemes
	boxes.OriginSchemes = map[string]bool{"myapp": true, "otherapp": true}
	t.Cleanup(func() { boxes.OriginSchemes = prev })
	for _, c := range []struct {
		name, header, want string
	}{
		{"app scheme with agent", "myapp://session/sess-1?agent=agent-1", "myapp://session/sess-1?agent=agent-1"},
		{"app scheme without agent", "myapp://session/sess-1", "myapp://session/sess-1"},
		{"otherapp", "otherapp://session/sess-2", "otherapp://session/sess-2"},
		{"web URL ignored", "https://example.com/session/sess-1", ""},
		{"other scheme ignored", "vscode://file/etc/passwd", ""},
		{"absent", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			r.Header.Set("X-Psbx-Client", "example-cli-worker")
			if c.header != "" {
				r.Header.Set(boxes.OriginHeader, c.header)
			}
			ctx := requestContext(context.Background(), r)
			if got := originURLOf(ctx); got != c.want {
				t.Fatalf("context origin = %q, want %q", got, c.want)
			}
			req := startArgs{Name: "退款", Goal: "驗退款流程"}.request(ctx)
			if req.OriginURL != c.want || req.ClientName != "example-cli-worker" || req.Goal != "驗退款流程" {
				t.Fatalf("sandbox_start request: origin=%q client=%q goal=%q", req.OriginURL, req.ClientName, req.Goal)
			}
		})
	}
}
