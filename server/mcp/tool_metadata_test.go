package mcp

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

func TestToolReviewEffects(t *testing.T) {
	for _, tc := range []struct {
		name        string
		readOnly    bool
		destructive bool
		openWorld   bool
	}{
		{"sandbox_exec", false, true, true},
		{"sandbox_list", true, false, false},
		{"sandbox_media", true, false, false},
		{"sandbox_pull", false, true, false},
		{"sandbox_review", false, true, true},
		{"sandbox_say", false, false, true},
		{"sandbox_wire", false, true, true},
		{"sandbox_stop", false, true, false},
		{"sandbox_shot", false, false, true},
		{"sandbox_procs", false, true, false},
		{"sandbox_feedback", false, true, true},
		{"sandbox_publish_version", false, true, false},
		{"sandbox_status", false, false, false},
		{"sandbox_draft", false, false, true},
		{"sandbox_design_final", false, false, false},
		{"sandbox_design_delete", false, true, false},
		{"sandbox_waiting", true, false, false},
		{"sandbox_report", true, false, false},
		{"sandbox_takeover", false, false, true},
		{"future_operation", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			annotations := tool(tc.name, "test", `{"type":"object"}`, tc.readOnly).Annotations
			if annotations.Title == "" || annotations.ReadOnlyHint == nil || annotations.DestructiveHint == nil || annotations.OpenWorldHint == nil {
				t.Fatalf("incomplete review metadata: %+v", annotations)
			}
			if *annotations.ReadOnlyHint != tc.readOnly || *annotations.DestructiveHint != tc.destructive || *annotations.OpenWorldHint != tc.openWorld {
				t.Fatalf("tool effects do not match its operation: %+v", annotations)
			}
		})
	}
}

func TestHTTPDiscoveryIncludesReviewMetadata(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"test_key": {TenantID: "review", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	code, reply := rpc(t, srv, "test_key", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	if code != http.StatusOK {
		t.Fatalf("tools/list HTTP %d", code)
	}
	tools := reply["result"].(map[string]any)["tools"].([]any)
	if len(tools) == 0 {
		t.Fatal("no tools were advertised")
	}
	for _, raw := range tools {
		tool := raw.(map[string]any)
		annotations := tool["annotations"].(map[string]any)
		if annotations["title"] == nil || annotations["title"] == "" {
			t.Errorf("%s has no human-readable title", tool["name"])
		}
		for _, key := range []string{"readOnlyHint", "destructiveHint", "openWorldHint"} {
			if _, ok := annotations[key].(bool); !ok {
				t.Errorf("%s has no explicit %s", tool["name"], key)
			}
		}
		if annotations["readOnlyHint"] == true && annotations["destructiveHint"] == true {
			t.Errorf("%s is both read-only and destructive", tool["name"])
		}
		if tool["name"] == "sandbox_status" && annotations["readOnlyHint"] != false {
			t.Error("status can deliver pending human messages and must not be advertised as read-only")
		}
		if tool["name"] == "sandbox_takeover" && annotations["openWorldHint"] != true {
			t.Error("screen handoff can involve external sign-in and must be advertised as open-world")
		}
	}
}
