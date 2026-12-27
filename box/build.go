package box

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// build.go — build output reuse.
// For each build, control first calls /build/fingerprint to hash the inputs; if the tenant's artifact store has that
// fingerprint, /build/fetch pulls the previous output back; otherwise /build/run builds for real and packs and uploads
// the output on success. The box has no cloud credentials; downloads and uploads use presigned URLs from control.

// Paths left out of the fingerprint and the package by default: VCS internals, downloaded dependencies, previous outputs.
var buildSkipDefault = []string{".git", ".sbx", "node_modules", "dist", ".next", "target", "vendor"}

const (
	buildMaxFiles = 200_000
	buildMaxBytes = 5 << 30
)

type buildRequest struct {
	Dir        string            `json:"dir"`
	Cmd        string            `json:"cmd"`
	Env        map[string]string `json:"env,omitempty"`
	Out        []string          `json:"out,omitempty"`
	Exclude    []string          `json:"exclude,omitempty"`
	TimeoutSec int               `json:"timeoutSec,omitempty"`
	URL        string            `json:"url,omitempty"`       // fetch: presigned download URL
	UploadURL  string            `json:"uploadUrl,omitempty"` // run: presigned upload URL
	// Go module cache (gomod.go): run restores from GoModURL first, or packs and uploads to GoModUploadURL on success; GoModKey is the goModKey fingerprint returned.
	GoModKey       string `json:"goModKey,omitempty"`
	GoModURL       string `json:"goModUrl,omitempty"`
	GoModUploadURL string `json:"goModUploadUrl,omitempty"`
}

// Toolchain versions are part of the fingerprint: with a different go or node version, the same source builds different output.
var buildToolProbes = []struct {
	token, name string
	args        []string
}{
	{"go", "go", []string{"version"}},
	{"npm", "npm", []string{"-v"}},
	{"npx", "node", []string{"-v"}},
	{"node", "node", []string{"-v"}},
	{"pnpm", "pnpm", []string{"-v"}},
	{"yarn", "yarn", []string{"-v"}},
	{"python3", "python3", []string{"-V"}},
	{"cargo", "cargo", []string{"-V"}},
	{"gradle", "gradle", []string{"-v"}},
}

var (
	toolVersionMu sync.Mutex
	toolVersions  = map[string]string{}
)

func toolVersion(name string, args []string) string {
	toolVersionMu.Lock()
	defer toolVersionMu.Unlock()
	if v, ok := toolVersions[name]; ok {
		return v
	}
	out, err := exec.Command(name, args...).CombinedOutput()
	v := strings.TrimSpace(string(out))
	if err != nil {
		v = "missing"
	}
	toolVersions[name] = v
	return v
}

// cmdTokens returns the command names in a build command (split on whitespace and shell operators, basename taken).
func cmdTokens(cmd string) map[string]bool {
	fields := strings.FieldsFunc(cmd, func(r rune) bool {
		return r == ' ' || r == '\n' || r == '\t' || r == ';' || r == '|' || r == '&' || r == '(' || r == ')'
	})
	seen := map[string]bool{}
	for _, f := range fields {
		seen[filepath.Base(f)] = true
	}
	return seen
}

// buildTools returns the versions of tools the build command uses (tools not mentioned are not asked, or whatever is installed would change the fingerprint).
func buildTools(cmd string) []string {
	seen := cmdTokens(cmd)
	var out []string
	for _, p := range buildToolProbes {
		if seen[p.token] {
			out = append(out, p.name+"="+toolVersion(p.name, p.args))
		}
	}
	sort.Strings(out)
	return out
}

// skipSet returns two sets: names (the default list, skipped at any depth, e.g. renderer/node_modules) and explicit paths
// (the caller's exclude and out). Matching only the top level would let renderer/node_modules into the fingerprint, so
// the same code would fingerprint differently on two boxes and never hit.
func skipSet(req buildRequest) (names map[string]bool, paths map[string]bool) {
	names = map[string]bool{}
	for _, p := range buildSkipDefault {
		names[p] = true
	}
	paths = map[string]bool{}
	for _, p := range append(append([]string{}, req.Exclude...), req.Out...) {
		if c := filepath.Clean(strings.TrimSpace(p)); c != "" && c != "." {
			paths[c] = true
		}
	}
	return names, paths
}

func skipped(names, paths map[string]bool, rel string) bool {
	if names[filepath.Base(rel)] {
		return true
	}
	for p := rel; p != "." && p != string(filepath.Separator) && p != ""; p = filepath.Dir(p) {
		if paths[p] {
			return true
		}
	}
	return false
}

// installCmd matches commands that only install dependencies (npm ci, npm install, pnpm install, yarn, bun install, with optional flags).
var installCmd = regexp.MustCompile(`^(npm (ci|i|install)|pnpm (i|install)|yarn( install)?|bun (i|install))( +-[^;&|<>$` + "`" + `]*)?$`)

var cmdSteps = regexp.MustCompile(`&&|;`)

// installOnly reports whether this build only installs dependencies: every step of cmd joined by && or ; is an
// installCmd, and every out is node_modules. Then the version field of the top-level package.json and
// package-lock.json (npm-shrinkwrap.json) in dir is left out of the fingerprint: bumping the version does not change
// what gets installed, but would force a reinstall on every bump (e.g. 1.10.1904 -> 1.10.1905 missed and cost ~21 s).
// Only the top-level one is dropped: versions of workspace packages affect dependency resolution and still count.
func installOnly(req buildRequest) bool {
	if len(req.Out) == 0 {
		return false
	}
	for _, o := range req.Out {
		if filepath.Base(filepath.Clean(strings.TrimSpace(o))) != "node_modules" {
			return false
		}
	}
	for _, part := range cmdSteps.Split(req.Cmd, -1) {
		if !installCmd.MatchString(strings.Join(strings.Fields(part), " ")) {
			return false
		}
	}
	return true
}

// versionless is package.json/lockfile content without the root version (re-encoded as JSON with sorted keys, so equal
// content always gives equal bytes). It returns nil when parsing fails, and the caller hashes the file as is.
func versionless(p string) []byte {
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	delete(doc, "version")
	if pkgs, ok := doc["packages"].(map[string]any); ok {
		if root, ok := pkgs[""].(map[string]any); ok {
			delete(root, "version")
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return nil
	}
	return out
}

// fingerprint walks the build directory and hashes paths, modes and contents, plus the command, environment variables,
// platform and toolchain versions. Anything outside the fingerprint must not affect the output: when unsure, include
// more (at worst a miss) rather than less (a wrong output).
func (b *Box) fingerprint(dir string, req buildRequest) (string, int, int64, error) {
	h := sha256.New()
	fmt.Fprintf(h, "psbx-build-v1\ncmd:%s\nos:%s/%s\n", req.Cmd, runtime.GOOS, runtime.GOARCH)
	keys := make([]string, 0, len(req.Env))
	for k := range req.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(h, "env:%s=%s\n", k, req.Env[k])
	}
	for _, t := range buildTools(req.Cmd) {
		fmt.Fprintf(h, "tool:%s\n", t)
	}
	skipNames, skipPaths := skipSet(req)
	sansVersion := installOnly(req)
	files, bytes := 0, int64(0)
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
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			fmt.Fprintf(h, "d:%s\n", rel)
			return nil
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "l:%s->%s\n", rel, link)
			return nil
		case !info.Mode().IsRegular():
			return nil
		}
		files++
		bytes += info.Size()
		if files > buildMaxFiles || bytes > buildMaxBytes {
			return fmt.Errorf("the build directory is too large (over %d files or %d GB); narrow dir or add exclude", buildMaxFiles, buildMaxBytes>>30)
		}
		if sansVersion && (rel == "package.json" || rel == "package-lock.json" || rel == "npm-shrinkwrap.json") {
			if body := versionless(p); body != nil {
				fmt.Fprintf(h, "f:%s mode:%o versionless:%d\n", rel, info.Mode().Perm(), len(body))
				h.Write(body)
				return nil
			}
		}
		fmt.Fprintf(h, "f:%s mode:%o size:%d\n", rel, info.Mode().Perm(), info.Size())
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(h, f)
		return err
	})
	if err != nil {
		return "", 0, 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), files, bytes, nil
}

func (b *Box) buildDir(req buildRequest) (string, error) {
	dir, err := b.safeRel(req.Dir)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("dir %q is not a directory", req.Dir)
	}
	return dir, nil
}

func (b *Box) handleBuildFingerprint(w http.ResponseWriter, r *http.Request) {
	if !b.requireReady(w) {
		return
	}
	var req buildRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	b.touch()
	dir, err := b.buildDir(req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	t0 := time.Now()
	fp, files, bytes, err := b.fingerprint(dir, req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out := map[string]any{"fingerprint": fp, "files": files, "bytes": bytes, "ms": time.Since(t0).Milliseconds()}
	if key, err := b.goModKey(dir, req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	} else if key != "" {
		out["goModKey"] = key
	}
	writeJSON(w, http.StatusOK, out)
}

// handleBuildFetch downloads the previous output from a presigned URL and unpacks it into the build directory. It
// unpacks into a temp directory first and applies it after; any tar path escaping the build directory rejects the whole archive.
func (b *Box) handleBuildFetch(w http.ResponseWriter, r *http.Request) {
	if !b.requireReady(w) {
		return
	}
	var req buildRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	b.touch()
	dir, err := b.buildDir(req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.URL == "" {
		writeErr(w, http.StatusBadRequest, errors.New("url is required (the presigned URL from control)"))
		return
	}
	t0 := time.Now()
	if err := os.MkdirAll(b.tmpDir(), 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	tmp, err := os.CreateTemp(b.tmpDir(), "build-*.tgz")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	tmp.Close()
	defer removeFile(tmp.Name())
	size, err := GetPresignedFile(r.Context(), req.URL, tmp.Name())
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	stage, err := os.MkdirTemp(b.tmpDir(), "build-stage-*")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	defer os.RemoveAll(stage)
	if out, err := exec.Command("tar", "-xzf", tmp.Name(), "-C", stage).CombinedOutput(); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("extract: %v: %s", err, strings.TrimSpace(string(out))))
		return
	}
	changed, err := applyTree(stage, dir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, fmt.Errorf("apply: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"restored": true, "bytes": size, "files": changed, "ms": time.Since(t0).Milliseconds(),
	})
}

// handleBuildRun runs the build; on success with an uploadUrl it packs and uploads out. A failed build is neither packed nor uploaded.
func (b *Box) handleBuildRun(w http.ResponseWriter, r *http.Request) {
	if !b.requireReady(w) {
		return
	}
	var req buildRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	b.touch()
	dir, err := b.buildDir(req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(req.Cmd) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("cmd required"))
		return
	}
	for k := range req.Env {
		if !envNameRe.MatchString(k) {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("env name %q is not a valid environment variable name", k))
			return
		}
	}
	t0 := time.Now()
	gm := b.restoreGoMod(r.Context(), req)
	res := b.procs.Exec(r.Context(), ExecRequest{Cmd: req.Cmd, Cwd: b.relWork(dir), Env: req.Env, TimeoutSec: req.TimeoutSec})
	if res.ExitCode == 0 {
		gm = b.saveGoMod(r.Context(), req, gm)
	}
	out := map[string]any{
		"rc": res.ExitCode, "ms": time.Since(t0).Milliseconds(), "stdout": res.Stdout, "stderr": res.Stderr,
		"timedOut": res.TimedOut, "packed": false, "bytes": int64(0),
	}
	gm.into(out)
	if res.ExitCode != 0 || req.UploadURL == "" || len(req.Out) == 0 {
		writeJSON(w, http.StatusOK, out)
		return
	}
	args := []string{"-czf", "", "-C", dir}
	for _, p := range req.Out {
		c := filepath.Clean(strings.TrimSpace(p))
		if c == "" || c == "." || c == ".." || strings.HasPrefix(c, "../") || filepath.IsAbs(c) {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("out %q must be a relative path inside the build directory", p))
			return
		}
		if _, err := os.Stat(filepath.Join(dir, c)); err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("the build finished but its output %q is missing", p))
			return
		}
		args = append(args, c)
	}
	tmp, err := os.CreateTemp(b.tmpDir(), "build-out-*.tgz")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	tmp.Close()
	defer removeFile(tmp.Name())
	args[1] = tmp.Name()
	if o, err := exec.Command("tar", args...).CombinedOutput(); err != nil {
		writeErr(w, http.StatusInternalServerError, fmt.Errorf("tar: %v: %s", err, strings.TrimSpace(string(o))))
		return
	}
	size, err := PutPresignedFile(r.Context(), req.UploadURL, "application/gzip", tmp.Name())
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	out["packed"], out["bytes"] = true, size
	writeJSON(w, http.StatusOK, out)
}
