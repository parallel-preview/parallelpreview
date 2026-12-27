package mcp

import (
	"context"
	"encoding/json"
	"testing"
)

// sandbox_start's project (product line) is an optional string: the schema has the field, it isn't required, and
// whatever arrives is passed to boxes as is (boxes normalizes it).
func TestStartTakesAnOptionalProject(t *testing.T) {
	var s struct {
		Required   []string                  `json:"required"`
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal([]byte(schemaStart), &s); err != nil {
		t.Fatal(err)
	}
	project := s.Properties["project"]
	if project["type"] != "string" || project["maxLength"] != float64(60) {
		t.Fatalf("sandbox_start should have a string project: %v", project)
	}
	if desc, _ := project["description"].(string); desc == "" {
		t.Fatal("project should have a description")
	}
	for _, name := range s.Required {
		if name == "project" {
			t.Fatal("project is optional")
		}
	}
	var args startArgs
	if err := json.Unmarshal([]byte(`{"goal":"照產品線分組","project":"Acme"}`), &args); err != nil {
		t.Fatal(err)
	}
	if req := args.request(context.Background()); req.Project != "Acme" || req.Goal != "照產品線分組" {
		t.Fatalf("sandbox_start request: project=%q goal=%q", req.Project, req.Goal)
	}
}
