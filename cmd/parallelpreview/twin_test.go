package main

import (
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestReorderFlags(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.Bool("desktop", false, "")
	fs.String("lang", "", "")
	got := reorderFlags([]string{"https://x.test", "--desktop", "--lang", "en", "--", "-odd"}, fs)
	want := []string{"--desktop", "--lang", "en", "https://x.test", "-odd"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("reorderFlags = %v", got)
	}
}

func TestLineHereAndMaterials(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shop")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	items := []localItem{
		{Kind: "rule", Text: "short screens", Source: "~/.claude/CLAUDE.md"},
		{Kind: "reply", Text: "old ask", Conversation: "c1", Source: "shop", At: "2026-01-01T00:00:00Z"},
		{Kind: "reply", Text: "drop the banner", RepliedTo: "done", Conversation: "c2", Source: "shop", At: "2026-02-01T00:00:00Z"},
		{Kind: "reply", Text: "make it blue", Conversation: "c2", Source: "shop", At: "2026-02-01T01:00:00Z"},
		{Kind: "reply", Text: "elsewhere", Conversation: "c3", Source: "other", At: "2026-03-01T00:00:00Z"},
	}
	line := lineHere(items)
	if len(line) != 2 || line[0].Text != "drop the banner" || line[0].RepliedTo != "done" || line[1].Text != "make it blue" {
		t.Errorf("lineHere = %+v", line)
	}
	ms := materials(items)
	if len(ms) != 5 || ms[0].ID == ms[1].ID || materials(items[:1])[0].ID != ms[0].ID {
		t.Errorf("materials ids = %v", ms)
	}
}
