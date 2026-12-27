package box

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type uploadSink struct {
	mu    sync.Mutex
	items map[string]uploaded
}

type uploaded struct {
	contentType string
	length      string
	body        []byte
}

func newUploadSink(t *testing.T) (*uploadSink, *httptest.Server) {
	s := &uploadSink{items: map[string]uploaded{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Query().Get("fail") == "1" {
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		// like an S3 presigned PUT: chunked is not accepted.
		if len(r.TransferEncoding) > 0 {
			http.Error(w, "A header you provided implies functionality that is not implemented: Transfer-Encoding", http.StatusNotImplemented)
			return
		}
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.items[r.URL.Path] = uploaded{contentType: r.Header.Get("Content-Type"), length: r.Header.Get("Content-Length"), body: body}
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return s, srv
}

func (s *uploadSink) get(path string) (uploaded, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.items[path]
	return u, ok
}

func TestPutPresigned(t *testing.T) {
	sink, srv := newUploadSink(t)
	if err := PutPresignedBytes(t.Context(), srv.URL+"/a.png", "image/png", []byte("png-bytes")); err != nil {
		t.Fatal(err)
	}
	u, ok := sink.get("/a.png")
	if !ok || u.contentType != "image/png" || u.length != "9" || string(u.body) != "png-bytes" {
		t.Errorf("uploaded: %+v", u)
	}
	if err := PutPresignedBytes(t.Context(), srv.URL+"/b?fail=1", "text/plain", []byte("x")); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("non-2xx should error: %v", err)
	}
	if err := PutPresignedBytes(t.Context(), "ftp://x", "text/plain", nil); err == nil {
		t.Error("non-http url accepted")
	}
	f := filepath.Join(t.TempDir(), "v.mp4")
	_ = os.WriteFile(f, bytes.Repeat([]byte("m"), 1000), 0o644)
	n, err := PutPresignedFile(t.Context(), srv.URL+"/v.mp4", "video/mp4", f)
	if err != nil || n != 1000 {
		t.Fatalf("file upload: %v %d", err, n)
	}
	if u, _ := sink.get("/v.mp4"); u.length != "1000" || u.contentType != "video/mp4" {
		t.Errorf("file upload headers: %+v", u)
	}
	// a 0-byte file (an empty vet.log, stderr) must not be sent chunked: S3 answers 501.
	empty := filepath.Join(t.TempDir(), "vet.log")
	_ = os.WriteFile(empty, nil, 0o644)
	n, err = PutPresignedFile(t.Context(), srv.URL+"/vet.log", "text/plain", empty)
	if err != nil || n != 0 {
		t.Fatalf("empty file upload: %v %d", err, n)
	}
	if u, ok := sink.get("/vet.log"); !ok || u.length != "0" || len(u.body) != 0 {
		t.Errorf("empty file upload: %+v", u)
	}
}

func TestSafeRel(t *testing.T) {
	env := newTestBox(t)
	b := env.box
	for _, p := range []string{"", "/etc/passwd", "..", "../x", "a/../../b"} {
		if _, err := b.safeRel(p); err == nil {
			t.Errorf("%q should be rejected", p)
		}
	}
	got, err := b.safeRel("repo/./sub/../file.txt")
	if err != nil || got != filepath.Join(b.cfg.WorkDir, "repo", "file.txt") {
		t.Errorf("safeRel: %q %v", got, err)
	}
	// a /work/... copied from sandbox_exec is accepted; absolute paths outside /work, /work's siblings, and escapes via .. are still refused.
	work := b.cfg.WorkDir
	for in, want := range map[string]string{
		work + "/repo/file.txt": filepath.Join(work, "repo", "file.txt"),
		work + "/repo/":         filepath.Join(work, "repo"),
		" " + work + "//shots ": filepath.Join(work, "shots"),
		work:                    work,
		work + "/":              work,
	} {
		if got, err := b.safeRel(in); err != nil || got != want {
			t.Errorf("safeRel(%q) = %q %v, want %q", in, got, err, want)
		}
	}
	for _, p := range []string{work + "x/file", work + "/../etc/passwd", "/tmp/x", "/dev/shm/x"} {
		if _, err := b.safeRel(p); err == nil {
			t.Errorf("%q should be rejected", p)
		}
	}
}

// get (and pull, which goes through it) also accepts absolute paths under /tmp/ and /dev/shm/; other absolute paths and .. are still refused, with an error showing how to copy into /work.
func TestGetPath(t *testing.T) {
	env := newTestBox(t)
	b := env.box
	for in, want := range map[string]string{
		"/tmp/e2e/run1/shot.png": "/tmp/e2e/run1/shot.png",
		"/tmp/a/../b":            "/tmp/b",
		"/dev/shm/out/":          "/dev/shm/out",
		"shots":                  filepath.Join(b.cfg.WorkDir, "shots"),
		b.cfg.WorkDir + "/shots": filepath.Join(b.cfg.WorkDir, "shots"),
	} {
		if got, err := b.getPath(in); err != nil || got != want {
			t.Errorf("getPath(%q) = %q %v, want %q", in, got, err, want)
		}
	}
	for _, p := range []string{"", "/tmp", "/tmp/", "/dev/shm", "/tmp/../etc/passwd", "/tmpx/a", "/etc/passwd", "/root/out", "../x"} {
		_, err := b.getPath(p)
		if err == nil {
			t.Errorf("%q should be rejected", p)
			continue
		}
		if p != "" && !strings.Contains(err.Error(), "cp -rL "+p+" "+b.cfg.WorkDir+"/x") {
			t.Errorf("%q: the error should show how to copy it into /work: %v", p, err)
		}
	}
}

// A directory symlink (/work/evidence → artifacts under os.tmpdir()): the directory it points to is packed, not just the link,
// the top level is still the requested name, symlinks inside stay as they are, and a target outside /work, /tmp and /dev/shm is reported clearly.
func TestGetFollowsDirectorySymlink(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	evidence, err := os.MkdirTemp("/tmp", "sbx-get-evidence-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(evidence) })
	_ = os.MkdirAll(filepath.Join(evidence, "shots"), 0o755)
	_ = os.WriteFile(filepath.Join(evidence, "shots", "a.png"), []byte("png"), 0o644)
	_ = os.WriteFile(filepath.Join(evidence, "report.json"), []byte("{}"), 0o644)
	_ = os.Symlink("shots/a.png", filepath.Join(evidence, "latest.png"))
	work := env.box.cfg.WorkDir
	_ = os.Symlink(evidence, filepath.Join(work, "evidence"))
	_ = os.Symlink("/etc", filepath.Join(work, "etc-link"))

	sink, srv := newUploadSink(t)
	listing := func(key string) string {
		u, _ := sink.get(key)
		list := exec.Command("tar", "-tvzf", "-")
		list.Stdin = bytes.NewReader(u.body)
		out, err := list.Output()
		if err != nil {
			t.Fatalf("tar -t %s: %v", key, err)
		}
		return string(out)
	}
	for _, path := range []string{"evidence", work + "/evidence/"} {
		r := api.json(http.MethodPost, "/get", testBoxToken, getRequest{Path: path, UploadURL: srv.URL + "/ev.tgz"}, http.StatusOK)
		if r["archive"] != true || r["name"] != "evidence.tar.gz" {
			t.Errorf("get %s: %v", path, r)
		}
		got := listing("/ev.tgz")
		for _, want := range []string{"evidence/shots/a.png", "evidence/report.json", "evidence/latest.png -> shots/a.png"} {
			if !strings.Contains(got, want) {
				t.Errorf("get %s: archive is missing %q:\n%s", path, want, got)
			}
		}
	}
	// an absolute path directly under /tmp works too: files as is, directories packed.
	r := api.json(http.MethodPost, "/get", testBoxToken, getRequest{Path: evidence + "/report.json", UploadURL: srv.URL + "/report"}, http.StatusOK)
	if u, _ := sink.get("/report"); r["archive"] != false || string(u.body) != "{}" {
		t.Errorf("get /tmp file: %v %q", r, u.body)
	}
	api.json(http.MethodPost, "/get", testBoxToken, getRequest{Path: evidence, UploadURL: srv.URL + "/abs.tgz"}, http.StatusOK)
	if got := listing("/abs.tgz"); !strings.Contains(got, filepath.Base(evidence)+"/shots/a.png") {
		t.Errorf("get /tmp dir:\n%s", got)
	}
	r = api.json(http.MethodPost, "/get", testBoxToken, getRequest{Path: "etc-link", UploadURL: srv.URL + "/etc"}, http.StatusBadRequest)
	if msg, _ := r["error"].(string); !strings.Contains(msg, "links to /etc") || !strings.Contains(msg, "cp -rL "+work+"/etc-link "+work+"/x") {
		t.Errorf("link outside /work should say so: %v", r)
	}
	if _, ok := sink.get("/etc"); ok {
		t.Error("nothing should be uploaded for a link outside /work")
	}
	api.json(http.MethodPost, "/get", testBoxToken, getRequest{Path: "/etc", UploadURL: srv.URL + "/etc2"}, http.StatusBadRequest)
	// sync's dest is not widened: /tmp is still refused.
	api.json(http.MethodPost, "/sync?dest=/tmp/x", testBoxToken, []byte("x"), http.StatusBadRequest)
}

// sync's dest crosses a symlink onto another filesystem (/work/e2e → /dev/shm/…): the rename from stage fails (EXDEV),
// so a temp is written next to the target and renamed; additions, changes, symlinks and executable bits must all arrive, and no temp may be left.
func TestSyncIntoCrossDeviceSymlink(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	other, err := os.MkdirTemp("/dev/shm", "sbx-sync-*")
	if err != nil {
		t.Skipf("no /dev/shm: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(other) })
	work := env.box.cfg.WorkDir
	if sameDevice(t, other, work) {
		t.Skip("/dev/shm is on the same filesystem as the work dir here")
	}
	_ = os.Symlink(other, filepath.Join(work, "e2e"))

	src := t.TempDir()
	_ = os.MkdirAll(filepath.Join(src, "bin"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "bin", "run.sh"), []byte("#!/bin/sh\necho hi\n"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("one\n"), 0o644)
	_ = os.Symlink("bin/run.sh", filepath.Join(src, "run"))
	syncDir := func() map[string]any {
		var tgz bytes.Buffer
		cmd := exec.Command("tar", "-czf", "-", "-C", src, ".")
		cmd.Stdout = &tgz
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		return api.json(http.MethodPost, "/sync?dest="+work+"/e2e/app", testBoxToken, tgz.Bytes(), http.StatusOK)
	}
	if r := syncDir(); r["dest"] != "e2e/app" || r["changed"] != float64(3) {
		t.Fatalf("sync: %v", r)
	}
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("two\n"), 0o644)
	if r := syncDir(); r["changed"] != float64(1) {
		t.Fatalf("second sync should only write a.txt: %v", r)
	}
	app := filepath.Join(other, "app")
	if data, err := os.ReadFile(filepath.Join(app, "a.txt")); err != nil || string(data) != "two\n" {
		t.Errorf("a.txt: %v %q", err, data)
	}
	if st, err := os.Stat(filepath.Join(app, "bin", "run.sh")); err != nil || st.Mode().Perm()&0o111 == 0 {
		t.Errorf("run.sh lost its executable bit: %v %v", err, st)
	}
	if link, err := os.Readlink(filepath.Join(app, "run")); err != nil || link != "bin/run.sh" {
		t.Errorf("symlink: %q %v", link, err)
	}
	leftovers, _ := filepath.Glob(filepath.Join(app, "*", ".sbx-sync-*"))
	more, _ := filepath.Glob(filepath.Join(app, ".sbx-sync-*"))
	if len(leftovers)+len(more) != 0 {
		t.Errorf("temp files left behind: %v %v", leftovers, more)
	}
}

func sameDevice(t *testing.T, a, b string) bool {
	t.Helper()
	var sa, sb syscall.Stat_t
	if err := syscall.Stat(a, &sa); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Stat(b, &sb); err != nil {
		t.Fatal(err)
	}
	return sa.Dev == sb.Dev
}

func TestSyncAndGet(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	src := t.TempDir()
	_ = os.MkdirAll(filepath.Join(src, "pkg"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "pkg", "main.go"), []byte("package main\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "meta.json"), []byte("{\"hi\":1}\n"), 0o644)
	var tgz bytes.Buffer
	cmd := exec.Command("tar", "-czf", "-", "-C", src, ".")
	cmd.Stdout = &tgz
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, api.url+"/sync?dest=repo", bytes.NewReader(tgz.Bytes()))
	req.Header.Set("Authorization", "Bearer "+testBoxToken)
	req.Header.Set("Content-Type", "application/gzip")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var syncRes map[string]any
	decodeBody(t, resp, &syncRes)
	if resp.StatusCode != http.StatusOK || syncRes["dest"] != "repo" {
		t.Fatalf("sync: HTTP %d %v", resp.StatusCode, syncRes)
	}
	if data, err := os.ReadFile(filepath.Join(env.box.cfg.WorkDir, "repo", "pkg", "main.go")); err != nil || string(data) != "package main\n" {
		t.Fatalf("synced file: %v %q", err, data)
	}

	// send again with only meta.json changed. The unchanged main.go must not be rewritten (the dev server would see it as a change); changed files must update.
	mainGo := filepath.Join(env.box.cfg.WorkDir, "repo", "pkg", "main.go")
	past := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(mainGo, past, past); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(src, "meta.json"), []byte("{\"hi\":2}\n"), 0o644)
	tgz.Reset()
	cmd = exec.Command("tar", "-czf", "-", "-C", src, ".")
	cmd.Stdout = &tgz
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	req, _ = http.NewRequest(http.MethodPost, api.url+"/sync?dest=repo", bytes.NewReader(tgz.Bytes()))
	req.Header.Set("Authorization", "Bearer "+testBoxToken)
	req.Header.Set("Content-Type", "application/gzip")
	if resp, err = http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("second sync: %v %v", err, resp)
	}
	resp.Body.Close()
	if st, err := os.Stat(mainGo); err != nil || !st.ModTime().Equal(past) {
		t.Fatalf("unchanged file was rewritten: %v %v", err, st)
	}
	if data, err := os.ReadFile(filepath.Join(env.box.cfg.WorkDir, "repo", "meta.json")); err != nil || string(data) != "{\"hi\":2}\n" {
		t.Fatalf("changed file not updated: %v %q", err, data)
	}
	if left, _ := os.ReadDir(env.box.tmpDir()); len(left) != 0 {
		t.Fatalf("staging dir left behind: %v", left)
	}
	api.json(http.MethodPost, "/sync?dest=../x", testBoxToken, []byte("x"), http.StatusBadRequest)

	sink, srv := newUploadSink(t)
	r := api.json(http.MethodPost, "/get", testBoxToken, getRequest{Path: "repo/meta.json", UploadURL: srv.URL + "/meta"}, http.StatusOK)
	if r["archive"] != false || r["contentType"] != "application/json" || r["name"] != "meta.json" {
		t.Errorf("get file: %v", r)
	}
	if u, _ := sink.get("/meta"); string(u.body) != "{\"hi\":2}\n" {
		t.Errorf("uploaded file body: %q", u.body)
	}
	r = api.json(http.MethodPost, "/get", testBoxToken, getRequest{Path: "repo", UploadURL: srv.URL + "/repo.tgz"}, http.StatusOK)
	if r["archive"] != true || r["contentType"] != "application/gzip" || r["name"] != "repo.tar.gz" {
		t.Errorf("get dir: %v", r)
	}
	u, _ := sink.get("/repo.tgz")
	list := exec.Command("tar", "-tzf", "-")
	list.Stdin = bytes.NewReader(u.body)
	names, err := list.Output()
	if err != nil || !strings.Contains(string(names), "repo/pkg/main.go") {
		t.Errorf("archive listing: %v %s", err, names)
	}
	api.json(http.MethodPost, "/get", testBoxToken, getRequest{Path: "repo/missing", UploadURL: srv.URL + "/m"}, http.StatusNotFound)
	api.json(http.MethodPost, "/get", testBoxToken, getRequest{Path: "repo"}, http.StatusBadRequest)
	api.json(http.MethodPost, "/get", testBoxToken, getRequest{Path: "/etc/passwd", UploadURL: srv.URL + "/p"}, http.StatusBadRequest)
	api.json(http.MethodPost, "/get", testBoxToken, getRequest{Path: "repo", UploadURL: srv.URL + "/x?fail=1"}, http.StatusBadGateway)
	env.box.Shutdown("end")
}

// Files still being written while packing: GNU tar exits 1 and prints only warnings like file changed as we read it; the archive is complete, so it must be delivered as usual with those files listed;
// other errors (exit code 2, or mixed with other messages) are still errors.
func TestTarReadRace(t *testing.T) {
	run := func(stderr string, code int) ([]byte, error) {
		cmd := exec.Command("sh", "-c", `printf '%s' "$1" >&2; exit "$2"`, "sh", stderr, strconv.Itoa(code))
		return cmd.CombinedOutput()
	}
	out, err := run("tar: shots/run.log: file changed as we read it\ntar: shots/b.png: File shrank by 10 bytes; padding with zeros\n", 1)
	got, err := tarReadRace(out, err)
	if err != nil || strings.Join(got, ",") != "shots/run.log,shots/b.png" {
		t.Fatalf("race only: %v %v", got, err)
	}
	if got, err := tarReadRace(nil, nil); err != nil || got != nil {
		t.Fatalf("success: %v %v", got, err)
	}
	out, err = run("tar: shots/x: Cannot open: Permission denied\ntar: Exiting with failure status due to previous errors\n", 2)
	if _, err := tarReadRace(out, err); err == nil {
		t.Fatal("exit 2 is a real failure")
	}
	out, err = run("tar: shots/run.log: file changed as we read it\ntar: something else went wrong\n", 1)
	if _, err := tarReadRace(out, err); err == nil {
		t.Fatal("other messages with exit 1 are still a failure")
	}
	out, err = run("", 1)
	if _, err := tarReadRace(out, err); err == nil {
		t.Fatal("exit 1 without the race warning is still a failure")
	}
}
