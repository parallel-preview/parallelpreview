package boxes

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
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
	t.Cleanup(func() { _ = os.RemoveAll(dir); _ = os.Remove("/persist/.save-" + name + ".lock") })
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

	// A program holding a file in the folder open: on SIGTERM it writes one last entry before exiting, on SIGINT it leaves without writing
	holder := persistHolder(t, filepath.Join(dir, "profile", "log"), "signal.signal(signal.SIGTERM, flush); signal.signal(signal.SIGINT, leave)")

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
		t.Fatalf("the holder must write its last line and exit: %v", err)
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
	if !persistRunning(holder2) {
		t.Fatal("an unchanged save must not stop programs")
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

// persistHolder starts a program holding file open; setup says how it handles signals and what else it does: flush writes one last entry before leaving, leave leaves without writing,
// note only records what it got and keeps running. args go after its command line.
func persistHolder(t *testing.T, file, setup string, args ...string) *exec.Cmd {
	t.Helper()
	return persistStart(t, file, exec.Command("python3", append([]string{persistProgram(t, setup), file}, args...)...))
}

func persistProgram(t *testing.T, setup string) string {
	t.Helper()
	program := filepath.Join(t.TempDir(), "holder.py")
	if err := os.WriteFile(program, []byte(`
import os, select, signal, subprocess, sys, threading, time
f = open(sys.argv[1], "a")
def put(line):
    with open(sys.argv[1], "a") as out: out.write(line + "\n")
def flush(*_):
    put("flushed"); os._exit(0)
def leave(*_):
    os._exit(0)
def note(sig, _):
    put(signal.Signals(sig).name)
`+setup+`
print("up", flush=True)
while True: time.sleep(0.1)
`), 0o600); err != nil {
		t.Fatal(err)
	}
	return program
}

func persistStart(t *testing.T, file string, cmd *exec.Cmd) *exec.Cmd {
	t.Helper()
	up, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	if _, err := io.ReadFull(up, make([]byte, 3)); err != nil {
		t.Fatalf("the holder of %s did not start: %v", file, err)
	}
	return cmd
}

// persistBrowser is a program acting like Chromium on Linux: the main process leaves without writing on SIGTERM (a logout); the zygote it starts forks a network process
// that holds Cookies, with command lines like Chromium's; if they leave first the main process cannot write. The zygote is there from the start, and the main process handles
// signals only a moment later. onINT is what the main process does on SIGINT, setup what else it does.
func persistBrowser(t *testing.T, profile, onINT, setup string) *exec.Cmd {
	t.Helper()
	return persistBrowserIn(t, "", profile, onINT, setup)
}

// persistBrowserIn starts it from workdir; wrap is a program wrapped around it.
func persistBrowserIn(t *testing.T, workdir, profile, onINT, setup string, wrap ...string) *exec.Cmd {
	t.Helper()
	if err := os.MkdirAll(profile, 0o755); err != nil {
		t.Fatal(err)
	}
	cookies := filepath.Join(profile, "Cookies")
	argv := append(wrap, "python3", persistProgram(t, `
network = "import sys; f = open(sys.argv[1], 'a'); open(sys.argv[1] + '-open', 'w').close(); sys.stdin.read()"
zygote = """import subprocess, sys
subprocess.Popen([sys.executable, "-c", sys.argv[1], sys.argv[2], "--type=utility",
    "--utility-sub-type=network.mojom.NetworkService"], pass_fds=[int(sys.argv[3])]).wait()"""
gone, alive = os.pipe()
again = os.path.exists(sys.argv[1] + "-open")
child = subprocess.Popen([sys.executable, "-c", zygote, network, sys.argv[1], str(alive), "--type=zygote"], stdin=subprocess.PIPE, pass_fds=[alive])
os.close(alive)
while not os.path.exists(sys.argv[1] + "-open"): time.sleep(0.01)
if again: time.sleep(0.15)
def close(*_):
    time.sleep(0.3)
    if select.select([gone], [], [], 0)[0]: leave()
    flush()
def answered(*_):
    tab.wait(); flush()
def logout(*_):
    put("logout"); os._exit(0)
signal.signal(signal.SIGINT, `+onINT+`); signal.signal(signal.SIGTERM, logout)
`+setup), cookies)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = workdir
	return persistStart(t, cookies, cmd)
}

// persistRunning: still running; one that exited and was not reaped yet does not count.
func persistRunning(cmd *exec.Cmd) bool {
	b, _ := os.ReadFile("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/stat")
	_, state, _ := strings.Cut(string(b), ") ")
	return state != "" && state[0] != 'Z'
}

func quiesceAndSave(t *testing.T, name string) (map[string]string, time.Duration) {
	t.Helper()
	s3 := &persistS3{objs: map[string][]byte{}}
	srv := httptest.NewServer(s3.handler())
	defer srv.Close()
	began := time.Now()
	out, err := runPersistScript(t, persistSaveScript, map[string]string{"PSBX_PERSIST_NAME": name, "PSBX_PERSIST_URL": srv.URL + "/obj",
		"PSBX_PERSIST_MAX": "1000000", "PSBX_PERSIST_QUIESCE": "1", "PSBX_PERSIST_IF_CHANGED": "1", "PSBX_PERSIST_MANIFEST": "old"})
	took := time.Since(began)
	if err != nil {
		t.Fatalf("save: %v %s", err, out)
	}
	s3.mu.Lock()
	defer s3.mu.Unlock()
	return tarNames(t, s3.objs["/obj"]), took
}

// The half copy a save cut off midway left on the disk is cleared before the next save; other folders' are left alone.
func TestPersistSaveClearsWhatACutOffSaveLeftOnARealBox(t *testing.T) {
	name, dir := persistScriptFolder(t)
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	mine, other := "/persist/.save-"+name+".AbC123", "/persist/.save-"+name+"x.AbC123"
	for _, d := range []string{mine, other} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(d) })
		if err := os.WriteFile(d+"/a.tgz", make([]byte, 4096), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files, _ := quiesceAndSave(t, name)
	if files["a"] != "1" {
		t.Fatalf("saved: %v", files)
	}
	if left, _ := filepath.Glob("/persist/.save-" + name + ".*"); len(left) != 1 || !strings.HasSuffix(left[0], ".lock") {
		t.Fatalf("only the lock stays: %v", left)
	}
	if _, err := os.Stat(other + "/a.tgz"); err != nil {
		t.Fatalf("another folder's save is left alone: %v", err)
	}
}

func persistScriptFolder(t *testing.T) (name, dir string) {
	t.Helper()
	if os.Getenv("PERSIST_SCRIPT_TEST") != "1" || os.Geteuid() != 0 {
		t.Skip("PERSIST_SCRIPT_TEST=1 and root needed (the scripts use /persist)")
	}
	name = "pi" + strconv.FormatInt(time.Now().UnixNano()%1_000_000_000, 10)
	dir = filepath.Join("/persist", name)
	t.Cleanup(func() { _ = os.RemoveAll(dir); _ = os.Remove("/persist/.save-" + name + ".lock") })
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return name, dir
}

// A Chromium browser is asked to end with SIGINT (it takes SIGTERM as a logout and leaves without writing a fresh sign-in's cookies), sent to its main process only;
// other programs holding files or working inside get SIGTERM.
func TestPersistClosesABrowserSoItWritesItsCookiesOnARealBox(t *testing.T) {
	name, dir := persistScriptFolder(t)
	browser := persistBrowser(t, filepath.Join(dir, "profile"), "close", "")
	// the main process holds no file in the folder itself; only the network process does
	linked := persistBrowser(t, filepath.Join(dir, "linked"), "close", "f.close()")
	// a wrapper working in the folder, like timeout or xvfb-run: if it got SIGTERM first it would pass it to the browser
	wrapped := persistBrowserIn(t, dir, filepath.Join(dir, "wrapped"), "close", "", "timeout", "600")
	// --single-process: no network process, the main process holds Cookies itself
	if err := os.Mkdir(filepath.Join(dir, "single"), 0o755); err != nil {
		t.Fatal(err)
	}
	single := persistHolder(t, filepath.Join(dir, "single", "Cookies"), "signal.signal(signal.SIGINT, flush); signal.signal(signal.SIGTERM, leave)", "--single-process")
	// the folder is the profile itself
	root := persistBrowser(t, dir, "close", "")
	// a browser just started: the zygote is there, Cookies not open yet
	fresh := persistHolder(t, filepath.Join(dir, "fresh"), `
subprocess.Popen([sys.executable, "-c", "import sys; sys.stdin.read()", "--type=zygote"], stdin=subprocess.PIPE)
signal.signal(signal.SIGINT, flush); signal.signal(signal.SIGTERM, leave)`)
	const term = "signal.signal(signal.SIGTERM, flush); signal.signal(signal.SIGINT, leave)"
	other := persistHolder(t, filepath.Join(dir, "other"), term)
	inside := persistHolder(t, filepath.Join(dir, "inside"), "f.close(); os.chdir(os.path.dirname(sys.argv[1])); "+term)
	// an app embedding Chromium: its network process is started by another program, with no Chromium main process above it
	if err := os.Mkdir(filepath.Join(dir, "embedded"), 0o755); err != nil {
		t.Fatal(err)
	}
	embedded := persistHolder(t, filepath.Join(dir, "embedded", "Cookies"), term, "--type=utility", "--utility-sub-type=network.mojom.NetworkService")
	// a program reading a browser's Cookies file is not a browser
	if err := os.Mkdir(filepath.Join(dir, "reader"), 0o755); err != nil {
		t.Fatal(err)
	}
	reader := persistHolder(t, filepath.Join(dir, "reader", "Cookies"), term)
	files, took := quiesceAndSave(t, name)
	for _, p := range []struct {
		file, says string
		cmd        *exec.Cmd
	}{
		{"profile/Cookies", "the browser writes its cookies before it goes", browser},
		{"linked/Cookies", "a browser whose main process has no file open here writes its cookies too", linked},
		{"wrapped/Cookies", "a browser started by a program that works in the folder writes its cookies too", wrapped},
		{"single/Cookies", "a browser that runs as one process writes its cookies too", single},
		{"Cookies", "a browser whose profile is the folder itself writes its cookies too", root},
		{"fresh", "a browser that has not opened its cookies yet is closed as a browser too", fresh},
		{"other", "a program with a file open gets SIGTERM", other},
		{"inside", "a program that works in the folder gets SIGTERM", inside},
		{"embedded/Cookies", "a network process without a browser above it gets SIGTERM", embedded},
		{"reader/Cookies", "a program that reads a browser's cookies gets SIGTERM", reader},
	} {
		if files[p.file] != "flushed\n" {
			t.Fatalf("%s: %v", p.says, files)
		}
		if err := p.cmd.Wait(); err != nil {
			t.Fatalf("%s: %v", p.says, err)
		}
	}
	if took > 10*time.Second {
		t.Fatalf("everything exits when asked, nothing is left to wait for: took %s", took)
	}
}

// A wrapping script starts the browser again after it left: the new one is closed as a browser too, not logged out; the wrapper stops restarting it on SIGTERM.
func TestPersistClosesABrowserThatIsStartedAgainOnARealBox(t *testing.T) {
	name, dir := persistScriptFolder(t)
	outer := persistBrowserIn(t, dir, filepath.Join(dir, "profile"), "lambda *_: (time.sleep(0.05), flush())", "",
		"bash", "-c", `while :; do "$0" "$@"; done`)
	files, took := quiesceAndSave(t, name)
	if got := files["profile/Cookies"]; !strings.HasPrefix(got, "flushed\n") || strings.Contains(got, "logout") {
		t.Fatalf("every browser is asked to close as a browser: %q", got)
	}
	if err := outer.Wait(); err == nil || took > 10*time.Second {
		t.Fatalf("the script that starts it again is ended: %v after %s", err, took)
	}
	left := []string{dir}
	for end := time.Now().Add(3 * time.Second); len(left) > 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the browser it started again is closed too, still there: %v", left)
		}
		left = nil
		links, _ := filepath.Glob("/proc/[0-9]*/cwd")
		for _, l := range links {
			if to, _ := os.Readlink(l); to == dir {
				left = append(left, l)
			}
		}
	}
}

// A browser working in one folder with its profile in another: saving either closes it as a browser, so the sign-in is written. Browsers unrelated to the folder are left alone.
func TestPersistClosesABrowserWhoseProfileIsInAnotherFolderOnARealBox(t *testing.T) {
	name, dir := persistScriptFolder(t)
	_, other := persistScriptFolder(t)
	browser := persistBrowserIn(t, dir, filepath.Join(other, "profile"), "close", "f.close()")
	// the same without a zygote or a network process
	if err := os.Mkdir(filepath.Join(other, "single"), 0o755); err != nil {
		t.Fatal(err)
	}
	single := persistHolder(t, filepath.Join(other, "single", "Cookies"),
		"os.chdir("+strconv.Quote(dir)+"); signal.signal(signal.SIGINT, flush); signal.signal(signal.SIGTERM, leave)", "--single-process")
	persistBrowser(t, filepath.Join(other, "unrelated"), "close", "")
	quiesceAndSave(t, name)
	if b, err := os.ReadFile(filepath.Join(other, "unrelated", "Cookies")); err != nil || len(b) > 0 {
		t.Fatalf("a browser that has nothing in this folder is not asked to close: %q %v", b, err)
	}
	for profile, cmd := range map[string]*exec.Cmd{"profile": browser, "single": single} {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("%s: %v", profile, err)
		}
		if b, _ := os.ReadFile(filepath.Join(other, profile, "Cookies")); string(b) != "flushed\n" {
			t.Fatalf("a browser that works in this folder writes its cookies in the other one (%s): %q", profile, b)
		}
	}
}

// A program keeps creating and deleting files (a browser still loading a page): entries vanishing midway are not errors, and the save still succeeds.
func TestPersistSavesWhileFilesComeAndGoOnARealBox(t *testing.T) {
	name, dir := persistScriptFolder(t)
	for i := range 300 {
		if err := os.WriteFile(filepath.Join(dir, "keep"+strconv.Itoa(i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(stop); <-stopped })
	go func() {
		defer close(stopped)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			cache := filepath.Join(dir, "cache"+strconv.Itoa(i%7))
			for j := range 10 {
				_ = os.MkdirAll(filepath.Join(cache, strconv.Itoa(j)), 0o700)
				_ = os.WriteFile(filepath.Join(cache, strconv.Itoa(j), "f"), nil, 0o600)
			}
			_ = os.RemoveAll(cache)
		}
	}()
	s3 := &persistS3{objs: map[string][]byte{}}
	srv := httptest.NewServer(s3.handler())
	defer srv.Close()
	for i := range 20 {
		out, err := runPersistScript(t, persistSaveScript, map[string]string{"PSBX_PERSIST_NAME": name, "PSBX_PERSIST_URL": srv.URL + "/obj",
			"PSBX_PERSIST_MAX": "1000000", "PSBX_PERSIST_IF_CHANGED": "1", "PSBX_PERSIST_MANIFEST": "old"})
		if err != nil {
			t.Fatalf("save %d: %v %s", i, err, out)
		}
	}
	s3.mu.Lock()
	defer s3.mu.Unlock()
	if files := tarNames(t, s3.objs["/obj"]); len(files) < 300 {
		t.Fatalf("the files that stay are all saved: %d", len(files))
	}
}

// The box's find cannot list the folder: fail, rather than save an empty list that would count as unchanged every time and never save again.
func TestPersistSaveFailsWithoutAListingOnARealBox(t *testing.T) {
	name, _ := persistScriptFolder(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "find"), []byte("#!/bin/sh\necho 'find: unrecognized: -printf' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := runPersistScript(t, persistSaveScript, map[string]string{"PSBX_PERSIST_NAME": name, "PSBX_PERSIST_URL": "http://127.0.0.1:1/obj",
		"PSBX_PERSIST_MAX": "1000000", "PSBX_PERSIST_IF_CHANGED": "1", "PSBX_PERSIST_MANIFEST": hex.EncodeToString(sha256.New().Sum(nil)),
		"PATH": bin + ":" + os.Getenv("PATH")})
	if err == nil {
		t.Fatalf("a folder that cannot be listed must not count as unchanged: %s", out)
	}
}

// A page asks whether to leave and the browser waits for an answer: after 5 seconds its tab is ended, it closes properly and the cookies are still written. Other browsers' tabs are left alone.
func TestPersistClosesABrowserThatAPageKeepsOpenOnARealBox(t *testing.T) {
	name, dir := persistScriptFolder(t)
	tab := []string{"-c", "import time; time.sleep(60)", "--type=renderer"}
	elsewhere := exec.Command("python3", tab...)
	if err := elsewhere.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = elsewhere.Process.Kill(); _ = elsewhere.Wait() })
	browser := persistBrowser(t, filepath.Join(dir, "profile"), "answered", `
tab = subprocess.Popen([sys.executable, "`+strings.Join(tab, `", "`)+`"])
`)
	files, took := quiesceAndSave(t, name)
	if err := browser.Wait(); err != nil || files["profile/Cookies"] != "flushed\n" {
		t.Fatalf("the browser writes its cookies once the page is gone: %v %v", err, files)
	}
	if took < 4*time.Second || took > 15*time.Second {
		t.Fatalf("a page has 5 seconds before it is closed: took %s", took)
	}
	if !persistRunning(elsewhere) {
		t.Fatal("a page of another browser is left alone")
	}
}

// A browser that cannot close (asking the person mid-download) is killed only after the 30-second cookie write has passed, with no second signal in between.
func TestPersistWaitsForTheCookiesOfABrowserThatStaysOpenOnARealBox(t *testing.T) {
	name, dir := persistScriptFolder(t)
	t.Parallel()
	browser := persistBrowser(t, filepath.Join(dir, "profile"), "note", "threading.Timer(30, put, ['written']).start()")
	files, took := quiesceAndSave(t, name)
	if browser.Wait() == nil || files["profile/Cookies"] != "SIGINT\nwritten\n" {
		t.Fatalf("a browser that stays open is killed after it wrote its cookies, and was asked once: %v", files)
	}
	if took > 50*time.Second {
		t.Fatalf("a browser gets 35 seconds before it is killed: took %s", took)
	}
}

// A program ignoring SIGTERM is killed after 20 seconds, with no second signal in between.
func TestPersistEndsProgramsThatDoNotExitOnARealBox(t *testing.T) {
	name, dir := persistScriptFolder(t)
	t.Parallel()
	stuck := persistHolder(t, filepath.Join(dir, "stuck"), "signal.signal(signal.SIGTERM, note)")
	files, took := quiesceAndSave(t, name)
	if stuck.Wait() == nil || files["stuck"] != "SIGTERM\n" {
		t.Fatalf("a program that ignores SIGTERM is killed, and was asked once: %v", files)
	}
	if took < 18*time.Second || took > 35*time.Second {
		t.Fatalf("a program gets 20 seconds to exit before it is killed: took %s", took)
	}
}

// Two saves at once (stopped again mid-save, or asked to save just as it freezes): the later one waits until the earlier has packed and uploaded, and both copies are complete.
func TestPersistSavesOneAtATimeOnARealBox(t *testing.T) {
	if os.Getenv("PERSIST_SCRIPT_TEST") != "1" || os.Geteuid() != 0 {
		t.Skip("PERSIST_SCRIPT_TEST=1 and root needed (the scripts use /persist)")
	}
	name := "pw" + strconv.FormatInt(time.Now().UnixNano()%1_000_000, 10)
	dir := filepath.Join("/persist", name)
	t.Cleanup(func() { _ = os.RemoveAll(dir); _ = os.Remove("/persist/.save-" + name + ".lock") })
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// random data does not compress: packing takes a while, so the second save always runs into the first one's packing
	raw := make([]byte, 96<<20)
	_, _ = rand.Read(raw)
	if err := os.WriteFile(filepath.Join(dir, "blob"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s3 := &persistS3{objs: map[string][]byte{}}
	srv := httptest.NewServer(s3.handler())
	defer srv.Close()
	type saved struct {
		object, out string
		err         error
	}
	save := func(object string) <-chan saved {
		done := make(chan saved, 1)
		go func() {
			out, err := runPersistScript(t, persistSaveScript, map[string]string{"PSBX_PERSIST_NAME": name, "PSBX_PERSIST_URL": srv.URL + object,
				"PSBX_PERSIST_MAX": "1000000000", "PSBX_PERSIST_QUIESCE": "1", "PSBX_PERSIST_IF_CHANGED": "1", "PSBX_PERSIST_MANIFEST": "old"})
			done <- saved{object, out, err}
		}()
		return done
	}
	first := save("/first")
	for began := time.Now(); ; time.Sleep(5 * time.Millisecond) {
		if packing, _ := filepath.Glob("/persist/.save-" + name + ".*/a.tgz"); len(packing) == 1 {
			break
		}
		if time.Since(began) > 20*time.Second {
			t.Fatal("the first save never started packing")
		}
	}
	second := save("/second")
	for _, ch := range []<-chan saved{first, second} {
		r := <-ch
		if r.err != nil {
			t.Fatalf("save to %s: %v %s", r.object, r.err, r.out)
		}
		var v struct {
			SHA256 string `json:"sha256"`
		}
		if err := json.Unmarshal([]byte(r.out), &v); err != nil {
			t.Fatalf("save output %q: %v", r.out, err)
		}
		s3.mu.Lock()
		body := s3.objs[r.object]
		s3.mu.Unlock()
		if sum := sha256.Sum256(body); hex.EncodeToString(sum[:]) != v.SHA256 {
			t.Fatalf("%s: the upload does not match what the script reported", r.object)
		}
		if files := tarNames(t, body); files["blob"] != string(raw) {
			t.Fatalf("%s: the saved copy is incomplete", r.object)
		}
	}
}

// A freeze called off midway, on the real scripts: the save is cut off after it asked the programs to end. Going on ends what is left of it, clears its half-packed files, waits for those programs
// to be gone (killing one that does not go), says which command each belonged to, and starts a container that ended with them again. A save of another folder, and its half-packed files, are left alone.
func TestPersistGoesOnAfterASaveThatWasCalledOffOnARealBox(t *testing.T) {
	name, dir := persistScriptFolder(t)
	const term = "signal.signal(signal.SIGTERM, flush)"
	inJob := func(cmd *exec.Cmd, job string) *exec.Cmd {
		cmd.Env = append(os.Environ(), "PSBX_JOB_ID="+job)
		return cmd
	}
	server := persistStart(t, dir, inJob(exec.Command("python3", persistProgram(t, term), filepath.Join(dir, "server")), "a1b2c3"))
	stuck := persistStart(t, dir, inJob(exec.Command("python3", persistProgram(t, "signal.signal(signal.SIGTERM, note)"), filepath.Join(dir, "stuck")), "d4e5f6"))
	loose := persistStart(t, dir, inJob(exec.Command("python3", persistProgram(t, term), filepath.Join(dir, "loose")), ""))
	outside := persistHolder(t, filepath.Join(t.TempDir(), "outside"), term)
	go func() { _ = server.Wait() }()
	go func() { _ = loose.Wait() }()
	go func() { _ = stuck.Wait() }()

	container := ""
	if image := os.Getenv("PERSIST_SCRIPT_IMAGE"); image != "" {
		container = "persist-" + name
		if out, err := exec.Command("docker", "run", "-d", "--name", container, "-v", dir+":"+dir, image, "sh", "-c",
			"exec 3>>"+dir+"/db; trap 'exit 0' TERM; while :; do sleep 0.1; done").CombinedOutput(); err != nil {
			t.Fatalf("container: %v %s", err, out)
		}
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", container).Run() })
	}

	// Another folder is being saved at the same time, by someone else
	other := "/persist/.save-" + name + "x"
	if err := os.MkdirAll(other+".AbC123", 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(other + ".AbC123"); _ = os.Remove(other + ".lock") })
	holding := persistStart(t, other, exec.Command("bash", "-c", "exec 9>"+other+".lock; flock 9; echo up; exec sleep 60"))

	round := "t" + name
	save := exec.Command("bash", "-c", persistSaveScript)
	save.Dir = "/"
	save.Env = append(os.Environ(), "PSBX_PERSIST_NAME="+name, "PSBX_PERSIST_URL=http://127.0.0.1:1/none", "PSBX_PERSIST_MAX=1000000", "PSBX_PERSIST_QUIESCE=1", "PSBX_PERSIST_ROUND="+round)
	if err := save.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = save.Wait() }()
	for began := time.Now(); persistRunning(server) || persistRunning(loose); time.Sleep(20 * time.Millisecond) {
		if time.Since(began) > 15*time.Second {
			t.Fatal("the save never asked the programs to end")
		}
	}
	// What a save cut off while packing leaves
	half := "/persist/.save-" + name + ".AbC123"
	if err := os.MkdirAll(half, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(half) })

	began := time.Now()
	out, err := runPersistScript(t, persistResumeScript, map[string]string{"PSBX_PERSIST_RESUME": round})
	if err != nil {
		t.Fatalf("go on: %v %s", err, out)
	}
	if took := time.Since(began); took > 25*time.Second {
		t.Fatalf("a program that does not go gets the time it was given, no more: took %s", took)
	}
	if persistRunning(save) {
		t.Fatal("the save must not go on")
	}
	if persistRunning(stuck) || !persistRunning(outside) || !persistRunning(holding) {
		t.Fatalf("stopped: the one asked %v, one outside the folder %v, another folder's save %v", !persistRunning(stuck), !persistRunning(outside), !persistRunning(holding))
	}
	var said struct {
		Ended []struct{ Job, Name, Container string } `json:"ended"`
	}
	if err := json.Unmarshal([]byte(out), &said); err != nil || strings.Contains(out, `"name":""`) {
		t.Fatalf("output %q: %v", out, err)
	}
	jobs := map[string]string{}
	restarted := ""
	for _, e := range said.Ended {
		if e.Container != "" {
			restarted = e.Container
			continue
		}
		jobs[e.Job] = e.Name
	}
	if len(jobs) != 3 || jobs["a1b2c3"] == "" || jobs["d4e5f6"] == "" || jobs[""] == "" {
		t.Fatalf("each program with the command it belonged to: %s", out)
	}
	if restarted != container {
		t.Fatalf("restarted container %q, want %q: %s", restarted, container, out)
	}
	if container != "" {
		if state, _ := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", container).Output(); strings.TrimSpace(string(state)) != "true" {
			t.Fatalf("the container runs again: %s", state)
		}
	}
	if left, _ := filepath.Glob("/persist/.save-" + name + ".??????"); len(left) != 0 {
		t.Fatalf("half-packed files left: %v", left)
	}
	if left, _ := filepath.Glob("/persist/.ended-*"); len(left) != 0 {
		t.Fatalf("list left: %v", left)
	}
	if _, err := os.Stat(other + ".AbC123"); err != nil {
		t.Fatalf("another folder's save is left alone: %v", err)
	}

	// A save that stopped nothing: nothing to say, and quick
	began = time.Now()
	if out, err := runPersistScript(t, persistResumeScript, map[string]string{"PSBX_PERSIST_RESUME": round + "b"}); err != nil || out != `{"ended":[]}` || time.Since(began) > 2*time.Second {
		t.Fatalf("nothing was stopped: %q %v after %s", out, err, time.Since(began))
	}
}
