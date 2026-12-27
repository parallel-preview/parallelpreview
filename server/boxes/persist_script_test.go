package boxes

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// persist_script_test.go — runs the two persistent-folder bash scripts on real Linux (root, PERSIST_SCRIPT_TEST=1, e.g. inside a box):
// save (programs holding files open are stopped first, an unchanged folder is neither uploaded nor stops programs, the uploaded content unpacks) and restore (sha256 is checked, the whole folder is swapped, a failed check leaves it untouched).
// Skipped elsewhere: the scripts hard-code /persist and need root.

type persistS3 struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func (f *persistS3) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			f.objs[r.URL.Path] = body
		case http.MethodGet:
			body, ok := f.objs[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(body)
		}
	})
}

func runPersistScript(t *testing.T, script string, env map[string]string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = "/"
	cmd.Env = os.Environ()
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if err != nil {
		t.Logf("stderr: %s", errb.String())
	}
	return strings.TrimSpace(out.String()), err
}

func tarNames(t *testing.T, raw []byte) map[string]string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	out := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		out[strings.TrimPrefix(h.Name, "./")] = string(body)
	}
}

func TestPersistScriptsOnARealBox(t *testing.T) {
	if os.Getenv("PERSIST_SCRIPT_TEST") != "1" || os.Geteuid() != 0 {
		t.Skip("PERSIST_SCRIPT_TEST=1 and root needed (the scripts use /persist)")
	}
	name := "pt" + strconv.FormatInt(time.Now().UnixNano()%1_000_000, 10)
	dir := filepath.Join("/persist", name)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.MkdirAll(filepath.Join(dir, "profile"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "profile", "Cookies"), []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The lock Chromium leaves after it exits: it points at this box and must not follow to the next box
	if err := os.Symlink("thisbox-4242", filepath.Join(dir, "profile", "SingletonLock")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/tmp/org.chromium.Chromium.x/SingletonSocket", filepath.Join(dir, "profile", "SingletonSocket")); err != nil {
		t.Fatal(err)
	}
	s3 := &persistS3{objs: map[string][]byte{}}
	srv := httptest.NewServer(s3.handler())
	defer srv.Close()

	// A program holding a file in the folder open (like Chrome with its profile): on SIGTERM it writes one last entry before exiting
	holder := exec.Command("python3", "-c", `
import signal, sys, time
f = open(sys.argv[1], "a")
def done(*_):
    f.write("flushed\n"); f.close(); sys.exit(0)
signal.signal(signal.SIGTERM, done)
while True: time.sleep(0.1)
`, filepath.Join(dir, "profile", "log"))
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)

	save := func(extra map[string]string) map[string]any {
		env := map[string]string{"PSBX_PERSIST_NAME": name, "PSBX_PERSIST_URL": srv.URL + "/obj1", "PSBX_PERSIST_MAX": "1000000"}
		for k, v := range extra {
			env[k] = v
		}
		out, err := runPersistScript(t, persistSaveScript, env)
		if err != nil {
			t.Fatalf("save: %v %s", err, out)
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("save output %q: %v", out, err)
		}
		return v
	}
	// Saving on box stop: stop the program first (its last write must be in the saved content), then pack and upload
	first := save(map[string]string{"PSBX_PERSIST_QUIESCE": "1", "PSBX_PERSIST_IF_CHANGED": "1", "PSBX_PERSIST_MANIFEST": "old"})
	if err := holder.Wait(); err != nil {
		t.Fatalf("the holder must exit on SIGTERM: %v", err)
	}
	if first["sha256"] == nil || first["manifest"] == nil {
		t.Fatalf("first save: %v", first)
	}
	s3.mu.Lock()
	raw := s3.objs["/obj1"]
	s3.mu.Unlock()
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != first["sha256"] || int(first["bytes"].(float64)) != len(raw) {
		t.Fatalf("reported sha/bytes must match the upload: %v vs %d bytes", first, len(raw))
	}
	files := tarNames(t, raw)
	if files["profile/Cookies"] != "v1" || files["profile/log"] != "flushed\n" {
		t.Fatalf("saved content: %v", files)
	}
	for _, lock := range []string{"profile/SingletonLock", "profile/SingletonSocket"} {
		if _, saved := files[lock]; saved {
			t.Fatalf("Chromium's %s belongs to the box that wrote it and must not be saved: %v", lock, files)
		}
	}

	// Unchanged: no upload, and programs are not stopped (another program holding a file keeps running)
	holder2 := exec.Command("sleep", "30")
	f, _ := os.Open(filepath.Join(dir, "profile", "Cookies"))
	holder2.ExtraFiles = []*os.File{f}
	if err := holder2.Start(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	defer func() { _ = holder2.Process.Kill(); _ = holder2.Wait() }()
	again := save(map[string]string{"PSBX_PERSIST_QUIESCE": "1", "PSBX_PERSIST_IF_CHANGED": "1", "PSBX_PERSIST_MANIFEST": first["manifest"].(string)})
	if again["unchanged"] != true {
		t.Fatalf("unchanged folder: %v", again)
	}
	if err := holder2.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("an unchanged save must not stop programs: %v", err)
	}

	// Restore: a sha256 mismatch fails and leaves the folder untouched; a match replaces it entirely with the saved copy
	if err := os.WriteFile(filepath.Join(dir, "profile", "Cookies"), []byte("local-change"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := runPersistScript(t, persistRestoreScript, map[string]string{"PSBX_PERSIST_NAME": name, "PSBX_PERSIST_URL": srv.URL + "/obj1", "PSBX_PERSIST_SHA256": strings.Repeat("0", 64)}); err == nil {
		t.Fatalf("a wrong sha256 must fail: %s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "profile", "Cookies")); string(b) != "local-change" {
		t.Fatalf("a failed restore must leave the folder as it was: %q", b)
	}
	out, err := runPersistScript(t, persistRestoreScript, map[string]string{"PSBX_PERSIST_NAME": name, "PSBX_PERSIST_URL": srv.URL + "/obj1", "PSBX_PERSIST_SHA256": first["sha256"].(string)})
	if err != nil {
		t.Fatalf("restore: %v %s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "profile", "Cookies")); string(b) != "v1" {
		t.Fatalf("restored content: %q", b)
	}
	if entries, _ := filepath.Glob("/persist/.restore-" + name + ".*"); len(entries) != 0 {
		t.Fatalf("restore leaves no staging behind: %v", entries)
	}
	// A folder that was never saved: restored as empty
	empty := name + "e"
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join("/persist", empty)) })
	if out, err := runPersistScript(t, persistRestoreScript, map[string]string{"PSBX_PERSIST_NAME": empty}); err != nil || !strings.Contains(out, `"bytes"`) {
		t.Fatalf("empty restore: %v %s", err, out)
	}
	if st, err := os.Stat(filepath.Join("/persist", empty)); err != nil || !st.IsDir() {
		t.Fatalf("an unsaved folder is restored as an empty directory: %v", err)
	}
}
