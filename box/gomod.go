package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// gomod.go — the Go module cache for sandbox_build. On every new box the first go build/go test refetches modules
// (43–110 seconds measured), plus a toolchain download when go.mod asks for a newer go than the box has; the artifact
// cache (build.go) only stores out, not GOMODCACHE.
// This computes a fingerprint from go.sum (goModKey) for control to look up in the tenant's artifact store: on a hit,
// GOMODCACHE/cache/download is restored before the build (go unpacks the local zips itself, offline); on a miss, it is
// packed and uploaded after a successful build for the next box.
// Only cache/download is stored: go re-extracts sources from the zips, so there is no need to keep a second copy;
// toolchain zips (golang.org/toolchain) are in there too.

const (
	// Larger than control's per-artifact limit (2 GB): not packed, since the upload could not be stored anyway.
	goModMaxBytes = 2 << 30
	// Marker file under GOMODCACHE/cache: this box already has the modules for this fingerprint (restored, or built successfully here), so no download is needed.
	goModMarkerPrefix = ".psbx-gomod-"
)

var goModKeyRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// goModState is the module cache state /build/run reports: restored (downloaded and unpacked), present (already on this
// box), saved (packed and uploaded). Failures do not block the build; they are only described in goModError.
type goModState struct {
	state string
	bytes int64
	ms    int64
	err   string
}

func (g goModState) into(out map[string]any) {
	if g.state != "" {
		out["goMod"], out["goModBytes"], out["goModMs"] = g.state, g.bytes, g.ms
	}
	if g.err != "" {
		out["goModError"] = g.err
	}
}

// goModKey returns the sha256 of go.sum (and go.work.sum) when the build command uses go and a go.sum is found; for
// non-Go builds it returns "". It searches under the build directory first (skipping per skipSet), then upward to
// /work: dir may be a subdirectory of a module.
func (b *Box) goModKey(dir string, req buildRequest) (string, error) {
	if !cmdTokens(req.Cmd)["go"] {
		return "", nil
	}
	skipNames, skipPaths := skipSet(req)
	var sums []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || rel == "." {
			return err
		}
		if skipped(skipNames, skipPaths, rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && (d.Name() == "go.sum" || d.Name() == "go.work.sum") {
			sums = append(sums, rel)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	base := dir
	if len(sums) == 0 {
		for p := filepath.Dir(dir); p == b.cfg.WorkDir || strings.HasPrefix(p, b.cfg.WorkDir+string(filepath.Separator)); p = filepath.Dir(p) {
			if st, err := os.Stat(filepath.Join(p, "go.sum")); err == nil && st.Mode().IsRegular() {
				base, sums = p, []string{"go.sum"}
				break
			}
			if p == b.cfg.WorkDir {
				break
			}
		}
	}
	if len(sums) == 0 {
		return "", nil
	}
	sort.Strings(sums)
	h := sha256.New()
	fmt.Fprintf(h, "psbx-gomod-v1\n")
	for _, rel := range sums {
		data, err := os.ReadFile(filepath.Join(base, rel))
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s %d\n", filepath.ToSlash(rel), len(data))
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// goModCacheDir returns the GOMODCACHE the build will use: from env if set, otherwise by asking go in the box's login
// environment. It asks from / with GOTOOLCHAIN=local: asking inside the module directory would trigger a toolchain
// download when go.mod wants a newer go, which is exactly what this saves.
func (b *Box) goModCacheDir(ctx context.Context, env map[string]string) (string, error) {
	if v := strings.TrimSpace(env["GOMODCACHE"]); v != "" {
		if !filepath.IsAbs(v) {
			return "", fmt.Errorf("GOMODCACHE %q is not an absolute path", v)
		}
		return v, nil
	}
	res := b.procs.Exec(ctx, ExecRequest{Cmd: "cd / && GOTOOLCHAIN=local go env GOMODCACHE", Env: env, TimeoutSec: 60})
	dir := strings.TrimSpace(res.Stdout)
	if res.ExitCode != 0 || !filepath.IsAbs(dir) {
		return "", fmt.Errorf("go env GOMODCACHE: exit %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return dir, nil
}

func goModMarker(cache, key string) string {
	if !goModKeyRe.MatchString(key) {
		return ""
	}
	return filepath.Join(cache, "cache", goModMarkerPrefix+key)
}

func markGoMod(marker string) {
	if marker == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err == nil {
		_ = os.WriteFile(marker, nil, 0o644)
	}
}

// restoreGoMod unpacks the saved module cache into GOMODCACHE before the build. Existing files are not overwritten
// (--skip-old-files): modules already there match go.sum, so overwriting only wastes time.
func (b *Box) restoreGoMod(ctx context.Context, req buildRequest) goModState {
	if req.GoModURL == "" {
		return goModState{}
	}
	t0 := time.Now()
	cache, err := b.goModCacheDir(ctx, req.Env)
	if err != nil {
		return goModState{err: "restore: " + err.Error()}
	}
	marker := goModMarker(cache, req.GoModKey)
	if marker != "" {
		if _, err := os.Stat(marker); err == nil {
			return goModState{state: "present", ms: time.Since(t0).Milliseconds()}
		}
	}
	if err := os.MkdirAll(b.tmpDir(), 0o755); err != nil {
		return goModState{err: "restore: " + err.Error()}
	}
	tmp, err := os.CreateTemp(b.tmpDir(), "gomod-*.tgz")
	if err != nil {
		return goModState{err: "restore: " + err.Error()}
	}
	tmp.Close()
	defer removeFile(tmp.Name())
	size, err := GetPresignedFile(ctx, req.GoModURL, tmp.Name())
	if err != nil {
		return goModState{err: "restore: " + err.Error()}
	}
	if err := os.MkdirAll(cache, 0o755); err != nil {
		return goModState{err: "restore: " + err.Error()}
	}
	if out, err := exec.CommandContext(ctx, "tar", "-xzf", tmp.Name(), "-C", cache, "--skip-old-files").CombinedOutput(); err != nil {
		return goModState{err: fmt.Sprintf("restore: tar: %v: %s", err, strings.TrimSpace(string(out)))}
	}
	markGoMod(marker)
	return goModState{state: "restored", bytes: size, ms: time.Since(t0).Milliseconds()}
}

// saveGoMod packs and uploads GOMODCACHE/cache/download after a successful build when control gave an upload URL (the
// artifact store does not have this fingerprint yet). The zips are already compressed, so gzip -1 is just for speed.
func (b *Box) saveGoMod(ctx context.Context, req buildRequest, g goModState) goModState {
	if req.GoModUploadURL == "" {
		return g
	}
	t0 := time.Now()
	cache, err := b.goModCacheDir(ctx, req.Env)
	if err != nil {
		g.err = "save: " + err.Error()
		return g
	}
	n, err := treeSize(filepath.Join(cache, "cache", "download"))
	if errors.Is(err, fs.ErrNotExist) || (err == nil && n == 0) {
		return g // No external modules (standard library only): nothing to save
	}
	if err != nil {
		g.err = "save: " + err.Error()
		return g
	}
	if n > goModMaxBytes {
		g.err = fmt.Sprintf("save: the module cache is %d MB, over the %d MB limit; not saved", n>>20, int64(goModMaxBytes)>>20)
		return g
	}
	if err := os.MkdirAll(b.tmpDir(), 0o755); err != nil {
		g.err = "save: " + err.Error()
		return g
	}
	tmp, err := os.CreateTemp(b.tmpDir(), "gomod-out-*.tgz")
	if err != nil {
		g.err = "save: " + err.Error()
		return g
	}
	tmp.Close()
	defer removeFile(tmp.Name())
	if out, err := exec.CommandContext(ctx, "tar", "-I", "gzip -1", "-cf", tmp.Name(), "-C", cache, "cache/download").CombinedOutput(); err != nil {
		g.err = fmt.Sprintf("save: tar: %v: %s", err, strings.TrimSpace(string(out)))
		return g
	}
	size, err := PutPresignedFile(ctx, req.GoModUploadURL, "application/gzip", tmp.Name())
	if err != nil {
		g.err = "save: " + err.Error()
		return g
	}
	markGoMod(goModMarker(cache, req.GoModKey))
	return goModState{state: "saved", bytes: size, ms: time.Since(t0).Milliseconds()}
}

// treeSize returns the total bytes of regular files under dir.
func treeSize(dir string) (int64, error) {
	var n int64
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			n += info.Size()
		}
		return nil
	})
	return n, err
}
