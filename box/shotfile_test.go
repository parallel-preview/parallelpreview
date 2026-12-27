package box

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Each screenshot keeps a copy in /work/.sbx/shots and returns a path relative to /work; only the newest keptShots are kept, and batch URL shot files are untouched.
func TestKeepShot(t *testing.T) {
	env := newTestBox(t)
	b := env.box
	path, err := b.keepShot("", []byte("png"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(path, ".sbx/shots/screen-") || !strings.HasSuffix(path, ".png") {
		t.Fatalf("path %q", path)
	}
	if raw, err := os.ReadFile(filepath.Join(b.cfg.WorkDir, path)); err != nil || string(raw) != "png" {
		t.Fatalf("the copy: %q %v", raw, err)
	}

	dir := b.shotsDir()
	batch := filepath.Join(dir, "0123456789ab.png") // a file written by a batch URL shot
	if err := os.WriteFile(batch, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	for i := 0; i < keptShots+5; i++ {
		p := filepath.Join(dir, "url-old-"+string(rune('a'+i%26))+strings.Repeat("z", i/26)+".png")
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(p, old, old)
	}
	path, err = b.keepShot("tab", []byte("png"))
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	kept := 0
	for _, e := range entries {
		if isKeptShot(e.Name()) {
			kept++
		}
	}
	if kept != keptShots {
		t.Fatalf("kept %d shots, want %d", kept, keptShots)
	}
	if _, err := os.Stat(filepath.Join(b.cfg.WorkDir, path)); err != nil {
		t.Fatalf("the newest shot must stay: %v", err)
	}
	if _, err := os.Stat(batch); err != nil {
		t.Fatalf("batch files are not pruned: %v", err)
	}
}
