package mcp

import (
	"strings"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// toolchains naming languages already on PATH (go, node...) doesn't fail box start: they are dropped, and the
// result explains it.
func TestDropAlwaysOnToolchains(t *testing.T) {
	keep, note := dropAlwaysOnToolchains([]string{"go", "java-21", "Node"})
	if strings.Join(keep, ",") != "java-21" {
		t.Fatalf("keep = %v", keep)
	}
	if !strings.HasPrefix(note, "go, Node: already on PATH") || !strings.Contains(note, "python-3.13") {
		t.Fatalf("note = %q", note)
	}
	keep, note = dropAlwaysOnToolchains([]string{"android"})
	if strings.Join(keep, ",") != "android" || note != "" {
		t.Fatalf("nothing to drop: %v %q", keep, note)
	}
	if keep, note := dropAlwaysOnToolchains([]string{"go"}); len(keep) != 0 || note == "" {
		t.Fatalf("only go: %v %q", keep, note)
	}
}

// Facts about the box image must be visible to the agent: what to do when Playwright versions differ, that
// starting IBus yourself needs IBUS_ADDRESS unset first, the preinstalled database clients and psbx-testdb, and
// disk in sandbox_status.
func TestToolTextsStateTheImageFacts(t *testing.T) {
	for _, want := range []string{"npx playwright install chromium", "env -u IBUS_ADDRESS"} {
		if !strings.Contains(boxRuntimeFacts, want) {
			t.Errorf("box runtime facts lack %q", want)
		}
	}
	opening := strings.SplitN(startDescription(boxes.IdlePolicy{FreezeAfter: 10 * time.Minute}), ". ", 3)
	for _, want := range []string{"psql", "redis-cli", "mysql"} {
		if len(opening) < 3 || !strings.Contains(opening[1], want) {
			t.Errorf("sandbox_start's second sentence, right after what the tool is for, lacks %q: %q", want, opening)
		}
	}
	for _, want := range []string{"python-3.13", "ImageMagick", "psbx-testdb", "S3"} {
		if !strings.Contains(schemaStart, want) {
			t.Errorf("sandbox_start's toolchains lack %q", want)
		}
	}
	if !strings.Contains(schemaExec, "TMPDIR (/tmp/u<uid>)") {
		t.Error("sandbox_exec's user lacks the per-user TMPDIR")
	}
}
