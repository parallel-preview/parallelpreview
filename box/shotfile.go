package box

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// shotfile.go: every sandbox_shot also keeps a copy in the box: /work/.sbx/shots/<target>-<time>-<id>.png.
//
// A shot is otherwise only returned as a long presigned URL: passing it to a person means downloading it locally with
// curl first, and since the image is not under /work, sandbox_pull cannot fetch it. Keeping a copy under /work makes the
// path in the attached data point at it, so sandbox_pull/sandbox_get can fetch it directly.
// Only the latest keptShots are kept (batch URL shots named <id>.png do not count and are not deleted): an agent takes
// hundreds of shots a day and must not fill up /work.

const keptShots = 100

// keptShotPrefixes are the filename prefixes keepShot writes; pruning only touches these, never files written by batch URL shots (id only).
var keptShotPrefixes = []string{"screen-", "window-", "url-", "tab-"}

func (b *Box) shotsDir() string { return filepath.Join(b.cfg.WorkDir, ".sbx", "shots") }

// keepShot writes a screenshot to /work/.sbx/shots, returns its path relative to /work, and prunes old files beyond keptShots.
func (b *Box) keepShot(target string, png []byte) (string, error) {
	if target == "" {
		target = "screen"
	}
	dir := b.shotsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := target + "-" + b.now().UTC().Format("20060102-150405") + "-" + newID()[:6] + ".png"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, png, 0o644); err != nil {
		return "", err
	}
	pruneKeptShots(dir, keptShots)
	return b.relWork(path), nil
}

// pruneKeptShots keeps only the newest `keep` files written by keepShot.
func pruneKeptShots(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type kept struct {
		name string
		mod  time.Time
	}
	var files []kept
	for _, e := range entries {
		if e.IsDir() || !isKeptShot(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, kept{e.Name(), info.ModTime()})
	}
	if len(files) <= keep {
		return
	}
	// Newest first; ties are broken by filename (which contains the time)
	sort.Slice(files, func(i, j int) bool {
		if !files[i].mod.Equal(files[j].mod) {
			return files[i].mod.After(files[j].mod)
		}
		return files[i].name > files[j].name
	})
	for _, f := range files[keep:] {
		_ = os.Remove(filepath.Join(dir, f.name))
	}
}

func isKeptShot(name string) bool {
	if !strings.HasSuffix(name, ".png") {
		return false
	}
	for _, p := range keptShotPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}
