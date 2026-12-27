package box

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// artifactSink is a fake artifact store: PUT stores, GET serves, standing in for control's presigned S3.
type artifactSink struct {
	mu    sync.Mutex
	items map[string][]byte
	srv   *httptest.Server
}

func newArtifactSink(t *testing.T) *artifactSink {
	t.Helper()
	s := &artifactSink{items: map[string][]byte{}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			buf := make([]byte, 0, 1024)
			tmp := make([]byte, 32<<10)
			for {
				n, err := r.Body.Read(tmp)
				buf = append(buf, tmp[:n]...)
				if err != nil {
					break
				}
			}
			s.items[r.URL.Path] = buf
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			data, ok := s.items[r.URL.Path]
			if !ok {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			_, _ = w.Write(data)
		default:
			http.Error(w, "method", http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBuildFingerprintReuseAndSafety(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	sink := newArtifactSink(t)
	repo := filepath.Join(env.box.cfg.WorkDir, "repo")
	writeFile(t, filepath.Join(repo, "main.go"), "package main\n")
	writeFile(t, filepath.Join(repo, "go.mod"), "module x\n")

	req := map[string]any{"dir": "repo", "cmd": "mkdir -p bin && echo built > bin/app", "out": []string{"bin"}}
	fp1 := api.json(http.MethodPost, "/build/fingerprint", testBoxToken, req, http.StatusOK)
	if s, _ := fp1["fingerprint"].(string); len(s) != 64 {
		t.Fatalf("fingerprint must be a sha256: %v", fp1)
	}
	if fp1["files"].(float64) != 2 {
		t.Fatalf("want 2 files counted: %v", fp1)
	}

	// Run the build and pack and upload the output
	run := map[string]any{"dir": "repo", "cmd": req["cmd"], "out": []string{"bin"}, "uploadUrl": sink.srv.URL + "/a.tgz"}
	res := api.json(http.MethodPost, "/build/run", testBoxToken, run, http.StatusOK)
	if res["rc"].(float64) != 0 || res["packed"] != true || res["bytes"].(float64) <= 0 {
		t.Fatalf("build and pack: %v", res)
	}

	// Output is not fingerprinted: the fingerprint must not change once bin/ exists, or a reused build would never hit again
	fp2 := api.json(http.MethodPost, "/build/fingerprint", testBoxToken, req, http.StatusOK)
	if fp2["fingerprint"] != fp1["fingerprint"] {
		t.Fatalf("output must not affect the fingerprint: %v vs %v", fp1["fingerprint"], fp2["fingerprint"])
	}

	// Changing source -> the fingerprint changes
	writeFile(t, filepath.Join(repo, "main.go"), "package main // changed\n")
	fp3 := api.json(http.MethodPost, "/build/fingerprint", testBoxToken, req, http.StatusOK)
	if fp3["fingerprint"] == fp1["fingerprint"] {
		t.Fatal("source changed but the fingerprint did not")
	}
	// A different command also changes it
	fp4 := api.json(http.MethodPost, "/build/fingerprint", testBoxToken,
		map[string]any{"dir": "repo", "cmd": "go build ./...", "out": []string{"bin"}}, http.StatusOK)
	if fp4["fingerprint"] == fp3["fingerprint"] {
		t.Fatal("build command changed but the fingerprint did not")
	}

	// Delete the output and fetch it back from the artifact store
	if err := os.RemoveAll(filepath.Join(repo, "bin")); err != nil {
		t.Fatal(err)
	}
	got := api.json(http.MethodPost, "/build/fetch", testBoxToken,
		map[string]any{"dir": "repo", "url": sink.srv.URL + "/a.tgz"}, http.StatusOK)
	if got["restored"] != true {
		t.Fatalf("fetch output: %v", got)
	}
	if data, err := os.ReadFile(filepath.Join(repo, "bin", "app")); err != nil || string(data) != "built\n" {
		t.Fatalf("fetched output is wrong: %v %q", err, data)
	}

	// Failed build: no pack, no upload
	fail := api.json(http.MethodPost, "/build/run", testBoxToken,
		map[string]any{"dir": "repo", "cmd": "exit 3", "out": []string{"bin"}, "uploadUrl": sink.srv.URL + "/fail.tgz"}, http.StatusOK)
	if fail["rc"].(float64) != 3 || fail["packed"] != false {
		t.Fatalf("a failed build must not leave an artifact: %v", fail)
	}
	sink.mu.Lock()
	_, uploaded := sink.items["/fail.tgz"]
	sink.mu.Unlock()
	if uploaded {
		t.Fatal("a failed build was still uploaded")
	}

	// Paths must not escape /work, output paths included
	api.json(http.MethodPost, "/build/fingerprint", testBoxToken, map[string]any{"dir": "../etc", "cmd": "true"}, http.StatusBadRequest)
	api.json(http.MethodPost, "/build/run", testBoxToken,
		map[string]any{"dir": "repo", "cmd": "true", "out": []string{"../escape"}, "uploadUrl": sink.srv.URL + "/x.tgz"}, http.StatusBadRequest)
	// Declared output is missing -> no upload
	api.json(http.MethodPost, "/build/run", testBoxToken,
		map[string]any{"dir": "repo", "cmd": "true", "out": []string{"nope"}, "uploadUrl": sink.srv.URL + "/y.tgz"}, http.StatusBadRequest)
}

func TestBuildToolsOnlyProbesWhatTheCommandUses(t *testing.T) {
	if got := buildTools("go build ./..."); len(got) != 1 || !strings.HasPrefix(got[0], "go=") {
		t.Fatalf("a go command must only ask for the go version: %v", got)
	}
	if got := buildTools("true"); len(got) != 0 {
		t.Fatalf("tools not mentioned must not be asked: %v", got)
	}
	if got := buildTools("npm ci && npm run build"); len(got) != 1 || !strings.HasPrefix(got[0], "npm=") {
		t.Fatalf("npm command: %v", got)
	}
}

// Nested dependency directories like renderer/node_modules must be skipped, or the same code fingerprints differently
// on a box where they are installed and one where they are not, and never hits across boxes.
func TestFingerprintSkipsNestedDerivedDirs(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	repo := filepath.Join(env.box.cfg.WorkDir, "repo")
	writeFile(t, filepath.Join(repo, "renderer", "src", "main.tsx"), "export default 1\n")
	writeFile(t, filepath.Join(repo, "package.json"), "{}\n")

	req := map[string]any{"dir": "repo", "cmd": "npm ci && npm run build", "out": []string{"renderer/dist"}}
	before := api.json(http.MethodPost, "/build/fingerprint", testBoxToken, req, http.StatusOK)

	// After installing dependencies and building, the fingerprint must not change
	writeFile(t, filepath.Join(repo, "renderer", "node_modules", "vite", "index.js"), "module.exports={}\n")
	writeFile(t, filepath.Join(repo, "node_modules", "react", "index.js"), "module.exports={}\n")
	writeFile(t, filepath.Join(repo, "renderer", "dist", "app.js"), "console.log(1)\n")
	after := api.json(http.MethodPost, "/build/fingerprint", testBoxToken, req, http.StatusOK)
	if after["fingerprint"] != before["fingerprint"] {
		t.Fatalf("dependencies and output must not affect the fingerprint: %v vs %v", before["fingerprint"], after["fingerprint"])
	}

	// A real source change still changes it
	writeFile(t, filepath.Join(repo, "renderer", "src", "main.tsx"), "export default 2\n")
	changed := api.json(http.MethodPost, "/build/fingerprint", testBoxToken, req, http.StatusOK)
	if changed["fingerprint"] == before["fingerprint"] {
		t.Fatal("source changed but the fingerprint did not")
	}
}

// Install-only builds (npm ci, out is only node_modules): bumping the root package.json/lockfile version does not change
// the fingerprint (otherwise every bump costs ~21 s); it still counts when dependencies really change or the command also
// builds something (the output may carry the version).
func TestInstallFingerprintIgnoresRootVersion(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	repo := filepath.Join(env.box.cfg.WorkDir, "app")
	pkg := func(version, express string) string {
		return `{"name":"app","version":"` + version + `","dependencies":{"express":"` + express + `"}}`
	}
	lock := func(version string) string {
		return `{"name":"app","version":"` + version + `","lockfileVersion":3,"packages":{"":{"name":"app","version":"` + version + `"},"node_modules/express":{"version":"4.19.2"}}}`
	}
	writeFile(t, filepath.Join(repo, "package.json"), pkg("1.10.1904", "^4.19.2"))
	writeFile(t, filepath.Join(repo, "package-lock.json"), lock("1.10.1904"))
	writeFile(t, filepath.Join(repo, "packages", "ui", "package.json"), `{"name":"ui","version":"1.0.0"}`)
	install := map[string]any{"dir": "app", "cmd": "npm ci --no-audit --no-fund", "out": []string{"node_modules"}}
	build := map[string]any{"dir": "app", "cmd": "npm ci && npm run build", "out": []string{"dist"}}
	fp := func(req map[string]any) any {
		return api.json(http.MethodPost, "/build/fingerprint", testBoxToken, req, http.StatusOK)["fingerprint"]
	}
	installBefore, buildBefore := fp(install), fp(build)

	writeFile(t, filepath.Join(repo, "package.json"), pkg("1.10.1905", "^4.19.2"))
	writeFile(t, filepath.Join(repo, "package-lock.json"), lock("1.10.1905"))
	if fp(install) != installBefore {
		t.Fatal("bumping the root version must not change an install step's fingerprint")
	}
	if fp(build) == buildBefore {
		t.Fatal("a step that also builds may embed the version, so the bump must count")
	}
	writeFile(t, filepath.Join(repo, "packages", "ui", "package.json"), `{"name":"ui","version":"2.0.0"}`)
	if fp(install) == installBefore {
		t.Fatal("a workspace package's version changes how dependencies resolve, so it must count")
	}
	writeFile(t, filepath.Join(repo, "packages", "ui", "package.json"), `{"name":"ui","version":"1.0.0"}`)
	writeFile(t, filepath.Join(repo, "package.json"), pkg("1.10.1905", "^5.0.0"))
	if fp(install) == installBefore {
		t.Fatal("a dependency change must change the fingerprint")
	}

	for cmd, want := range map[string]bool{"npm ci": true, "yarn": true, "pnpm install --frozen-lockfile": true, "npm ci && npm ci --prefix renderer": true,
		"npm install express": false, "npm ci && npm run build": false, "cd renderer && npm ci": false, "npm ci $(echo x)": false} {
		if got := installOnly(buildRequest{Cmd: cmd, Out: []string{"node_modules", "renderer/node_modules"}}); got != want {
			t.Errorf("installOnly(%q) = %v, want %v", cmd, got, want)
		}
	}
	if installOnly(buildRequest{Cmd: "npm ci", Out: []string{"node_modules", "dist"}}) {
		t.Error("an out other than node_modules is not an install step")
	}
}

// Go module cache: goModKey only looks at go.sum; the saving box packs and uploads, the next box restores before building, and a box that has it does not download again.
func TestBuildGoModCacheSaveAndRestore(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	sink := newArtifactSink(t)
	repo := filepath.Join(env.box.cfg.WorkDir, "svc")
	writeFile(t, filepath.Join(repo, "go.mod"), "module example.com/svc\n")
	writeFile(t, filepath.Join(repo, "go.sum"), "example.com/dep v1.0.0 h1:abc=\n")
	writeFile(t, filepath.Join(repo, "main.go"), "package main\n")
	writeFile(t, filepath.Join(repo, "cmd", "tool", "main.go"), "package main\n")

	// A command without go is not a Go build
	fp := api.json(http.MethodPost, "/build/fingerprint", testBoxToken, map[string]any{"dir": "svc", "cmd": "make", "out": []string{"bin"}}, http.StatusOK)
	if _, ok := fp["goModKey"]; ok {
		t.Fatalf("a command without go must not have a goModKey: %v", fp)
	}
	goReq := map[string]any{"dir": "svc", "cmd": "go build ./...", "out": []string{"bin"}}
	fp1 := api.json(http.MethodPost, "/build/fingerprint", testBoxToken, goReq, http.StatusOK)
	key, _ := fp1["goModKey"].(string)
	if !goModKeyRe.MatchString(key) {
		t.Fatalf("a Go build must return a goModKey: %v", fp1)
	}
	// Changing source changes the build fingerprint but not the module fingerprint; only changing go.sum changes the latter
	writeFile(t, filepath.Join(repo, "main.go"), "package main // changed\n")
	fp2 := api.json(http.MethodPost, "/build/fingerprint", testBoxToken, goReq, http.StatusOK)
	if fp2["goModKey"] != key || fp2["fingerprint"] == fp1["fingerprint"] {
		t.Fatalf("changing source must not change goModKey: %v vs %v", fp1, fp2)
	}
	// dir is a subdirectory of the module: search upward to the same go.sum
	sub := api.json(http.MethodPost, "/build/fingerprint", testBoxToken, map[string]any{"dir": "svc/cmd/tool", "cmd": "go build .", "out": []string{"tool"}}, http.StatusOK)
	if sub["goModKey"] != key {
		t.Fatalf("a subdirectory must use the parent's go.sum: %v", sub)
	}
	writeFile(t, filepath.Join(repo, "go.sum"), "example.com/dep v1.0.1 h1:def=\n")
	fp3 := api.json(http.MethodPost, "/build/fingerprint", testBoxToken, goReq, http.StatusOK)
	if fp3["goModKey"] == key {
		t.Fatal("go.sum changed but goModKey did not")
	}
	key = fp3["goModKey"].(string)

	// First box: pack and upload cache/download after a successful build
	cache1 := t.TempDir()
	download := "cache/download/example.com/dep/@v/v1.0.1.zip"
	fill := `true go && mkdir -p "$(dirname "$GOMODCACHE/` + download + `")" && echo zip > "$GOMODCACHE/` + download + `"`
	saved := api.json(http.MethodPost, "/build/run", testBoxToken, map[string]any{"dir": "svc", "cmd": fill, "env": map[string]string{"GOMODCACHE": cache1},
		"goModKey": key, "goModUploadUrl": sink.srv.URL + "/gomod.tgz"}, http.StatusOK)
	if saved["rc"].(float64) != 0 || saved["goMod"] != "saved" || saved["goModBytes"].(float64) <= 0 {
		t.Fatalf("the module cache must be packed and uploaded: %v", saved)
	}
	if _, err := os.Stat(goModMarker(cache1, key)); err != nil {
		t.Fatalf("a box that saved must keep the marker: %v", err)
	}

	// Next box (empty GOMODCACHE): restore before building; the build command sees the zip
	cache2 := t.TempDir()
	check := `true go && test -f "$GOMODCACHE/` + download + `"`
	run := map[string]any{"dir": "svc", "cmd": check, "env": map[string]string{"GOMODCACHE": cache2},
		"goModKey": key, "goModUrl": sink.srv.URL + "/gomod.tgz"}
	restored := api.json(http.MethodPost, "/build/run", testBoxToken, run, http.StatusOK)
	if restored["rc"].(float64) != 0 || restored["goMod"] != "restored" {
		t.Fatalf("the module cache must be restored before the build: %v", restored)
	}
	// Same box builds again: already present, no download
	again := api.json(http.MethodPost, "/build/run", testBoxToken, run, http.StatusOK)
	if again["goMod"] != "present" {
		t.Fatalf("a box that already restored must not download again: %v", again)
	}

	// Download fails (artifact removed): build as usual, report only in goModError
	missing := api.json(http.MethodPost, "/build/run", testBoxToken, map[string]any{"dir": "svc", "cmd": "true go", "env": map[string]string{"GOMODCACHE": t.TempDir()},
		"goModKey": key, "goModUrl": sink.srv.URL + "/gone.tgz"}, http.StatusOK)
	if missing["rc"].(float64) != 0 || missing["goModError"] == nil || missing["goMod"] != nil {
		t.Fatalf("a failed restore must not block the build: %v", missing)
	}

	// A failed build does not upload
	api.json(http.MethodPost, "/build/run", testBoxToken, map[string]any{"dir": "svc", "cmd": "go_fail=1; exit 2", "env": map[string]string{"GOMODCACHE": cache1},
		"goModKey": key, "goModUploadUrl": sink.srv.URL + "/fail-gomod.tgz"}, http.StatusOK)
	sink.mu.Lock()
	_, uploaded := sink.items["/fail-gomod.tgz"]
	sink.mu.Unlock()
	if uploaded {
		t.Fatal("a failed build must not upload the module cache")
	}
}

// Without GOMODCACHE set, ask go in the box's login environment (the same location the build command sees).
func TestGoModCacheDirAsksGo(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not installed")
	}
	env := newTestBox(t)
	dir, err := env.box.goModCacheDir(context.Background(), nil)
	if err != nil || !filepath.IsAbs(dir) {
		t.Fatalf("go env GOMODCACHE: %q %v", dir, err)
	}
	custom := t.TempDir()
	if got, err := env.box.goModCacheDir(context.Background(), map[string]string{"GOMODCACHE": custom}); err != nil || got != custom {
		t.Fatalf("GOMODCACHE from env must be used: %q %v", got, err)
	}
	if _, err := env.box.goModCacheDir(context.Background(), map[string]string{"GOMODCACHE": "rel/dir"}); err == nil {
		t.Fatal("a relative GOMODCACHE must be an error")
	}
}
