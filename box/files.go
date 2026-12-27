package box

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// files.go — sync (a local directory as tar.gz into the box) and get (a file or directory in the box uploaded to a presigned URL). Paths are relative to /work (absolute paths starting with /work/ are accepted too),
// .. is not allowed; get also accepts absolute paths under /tmp/ and /dev/shm/ (see readRoots).

func (b *Box) tmpDir() string             { return filepath.Join(b.cfg.WorkDir, ".sbx", "tmp") }
func (b *Box) recPath(name string) string { return filepath.Join(b.cfg.WorkDir, ".sbx", "rec", name) }

func (b *Box) relWork(p string) string {
	rel, err := filepath.Rel(b.cfg.WorkDir, p)
	if err != nil {
		return p
	}
	return rel
}

func removeFile(p string) { _ = os.Remove(p) }

// safeRel: a path under /work. Agents write absolute paths in sandbox_exec, so a /work/... copied as is is accepted: the prefix is stripped and it is checked as a relative path.
func (b *Box) safeRel(p string) (string, error) {
	p = strings.TrimSpace(p)
	if filepath.IsAbs(p) {
		work, clean := filepath.Clean(b.cfg.WorkDir), filepath.Clean(p)
		if clean == work {
			p = "."
		} else if rest, ok := strings.CutPrefix(clean, work+"/"); ok {
			p = rest
		}
	}
	if p == "" || filepath.IsAbs(p) {
		return "", fmt.Errorf("path must be under %s: relative like shots, or absolute like %s/shots", b.cfg.WorkDir, b.cfg.WorkDir)
	}
	clean := filepath.Clean(p)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("path must stay inside %s", b.cfg.WorkDir)
	}
	return filepath.Join(b.cfg.WorkDir, clean), nil
}

func (b *Box) handleSync(w http.ResponseWriter, r *http.Request) {
	if !b.requireReady(w) {
		return
	}
	b.touch()
	dest, err := b.safeRel(r.URL.Query().Get("dest"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// Extract into a staging directory first, then write only changed files into dest. Extracting straight onto dest rewrites every file on each sync,
	// so a running dev server (vite, webpack, Metro) gets thousands of changes at once, reloads the page several times, and reads half-written files.
	if err := os.MkdirAll(b.tmpDir(), 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	stage, err := os.MkdirTemp(b.tmpDir(), "sync-*")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	defer os.RemoveAll(stage)
	cmd := exec.Command("tar", "-xzf", "-", "-C", stage)
	cmd.Stdin = r.Body
	out, err := cmd.CombinedOutput()
	if err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("extract: %v: %s", err, strings.TrimSpace(string(out))))
		return
	}
	changed, err := applyTree(stage, dest)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, fmt.Errorf("apply: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dest": b.relWork(dest), "changed": changed})
}

// applyTree applies stage onto dest: files with identical content are not touched; new or changed files are renamed over from stage (same filesystem,
// atomic replace, readers never see half a file; when dest crosses a symlink onto another filesystem see moveInto). Anything in dest that is not in stage is left alone.
// Returns the number of files actually written.
func applyTree(stage, dest string) (int, error) {
	changed := 0
	err := filepath.WalkDir(stage, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(stage, p)
		if err != nil || rel == "." {
			return err
		}
		target := filepath.Join(dest, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if cur, err := os.Readlink(target); err == nil && cur == link {
				return nil
			}
			changed++
			return moveInto(p, target, info)
		case info.Mode().IsRegular():
			same, err := sameFile(p, target, info)
			if err != nil || same {
				return err
			}
			changed++
			return moveInto(p, target, info)
		}
		return nil
	})
	return changed, err
}

// moveInto renames one file (or symlink) in stage to target. When dest crosses a symlink onto another filesystem
// (/work/e2e → /tmp/…, and /tmp is not the same filesystem as /work), the rename from stage fails (EXDEV): a temp copy is written next to target instead
// and renamed within that directory, still an atomic replace.
func moveInto(src, target string, info fs.FileInfo) error {
	err := os.Rename(src, target)
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".sbx-sync-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if err := fillTemp(tmp, src, info); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, target); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// fillTemp writes src's content, mode and modification time into an already open temp file; when src is a symlink the temp becomes a link with the same target.
func fillTemp(tmp *os.File, src string, info fs.FileInfo) error {
	if info.Mode()&fs.ModeSymlink != 0 {
		tmp.Close()
		link, err := os.Readlink(src)
		if err != nil {
			return err
		}
		if err := os.Remove(tmp.Name()); err != nil {
			return err
		}
		return os.Symlink(link, tmp.Name())
	}
	in, err := os.Open(src)
	if err != nil {
		tmp.Close()
		return err
	}
	defer in.Close()
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(info.Mode().Perm()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Chtimes(tmp.Name(), info.ModTime(), info.ModTime())
}

// sameFile: dest holds a regular file with the same content and the same executable bit.
func sameFile(src, dst string, srcInfo fs.FileInfo) (bool, error) {
	st, err := os.Lstat(dst)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !st.Mode().IsRegular() || st.Size() != srcInfo.Size() || st.Mode().Perm()&0o111 != srcInfo.Mode().Perm()&0o111 {
		return false, nil
	}
	a, err := os.Open(src)
	if err != nil {
		return false, err
	}
	defer a.Close()
	b, err := os.Open(dst)
	if err != nil {
		return false, err
	}
	defer b.Close()
	bufA, bufB := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		na, errA := io.ReadFull(a, bufA)
		nb, errB := io.ReadFull(b, bufB)
		if na != nb || !bytes.Equal(bufA[:na], bufB[:nb]) {
			return false, nil
		}
		if errA == io.EOF || errA == io.ErrUnexpectedEOF {
			return errB == io.EOF || errB == io.ErrUnexpectedEOF, nil
		}
		if errA != nil {
			return false, errA
		}
		if errB != nil {
			return false, errB
		}
	}
}

// readRoots are the absolute path prefixes outside /work that get (and pull, which goes through it) also accepts: e2e artifacts often live in os.tmpdir() or /dev/shm.
// Read only; not accepted as a sync dest.
var readRoots = []string{"/tmp", "/dev/shm"}

// getPath: under /work (relative, or starting with /work/), or an absolute path under readRoots; anything else is an error that shows how to copy it into /work first.
func (b *Box) getPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", errors.New("path is required")
	}
	if filepath.IsAbs(p) {
		clean := filepath.Clean(p)
		for _, root := range readRoots {
			if strings.HasPrefix(clean, root+"/") {
				return clean, nil
			}
		}
	}
	if got, err := b.safeRel(p); err == nil {
		return got, nil
	}
	return "", fmt.Errorf("cannot fetch %s: %s", p, b.outsideHint(p))
}

func (b *Box) outsideHint(p string) string {
	return fmt.Sprintf("only paths under %s (relative like shots, or %s/shots), /tmp/ and /dev/shm/ can be fetched. "+
		"Copy it into %s first, e.g. sandbox_exec \"cp -rL %s %s/x\", then fetch x", b.cfg.WorkDir, b.cfg.WorkDir, b.cfg.WorkDir, p, b.cfg.WorkDir)
}

// readable: real (with every symlink resolved) is /work itself or under it, or under readRoots. The roots are resolved too so the two sides compare.
func (b *Box) readable(real string) bool {
	if work := resolved(b.cfg.WorkDir); real == work || strings.HasPrefix(real, work+"/") {
		return true
	}
	for _, root := range readRoots {
		if strings.HasPrefix(real, resolved(root)+"/") {
			return true
		}
	}
	return false
}

func resolved(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

type getRequest struct {
	Path      string `json:"path"`
	UploadURL string `json:"uploadUrl"`
}

// handleGet packs a directory as tar.gz, sends a single file as is, and PUTs it to uploadUrl.
func (b *Box) handleGet(w http.ResponseWriter, r *http.Request) {
	if !b.requireReady(w) {
		return
	}
	var req getRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	b.touch()
	if req.UploadURL == "" {
		writeErr(w, http.StatusBadRequest, errors.New("uploadUrl is required (the presigned URL from control)"))
		return
	}
	p, err := b.getPath(req.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	st, err := os.Stat(p)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if st.IsDir() {
		args, err := b.tarArgs(p)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		tmp, err := os.CreateTemp(b.tmpDir(), "get-*.tgz")
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		tmp.Close()
		defer removeFile(tmp.Name())
		cmd := exec.Command("tar", append([]string{"-czf", tmp.Name()}, args...)...)
		out, err := cmd.CombinedOutput()
		changing, err := tarReadRace(out, err)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, fmt.Errorf("tar: %v: %s", err, strings.TrimSpace(string(out))))
			return
		}
		size, err := PutPresignedFile(r.Context(), req.UploadURL, "application/gzip", tmp.Name())
		if err != nil {
			writeErr(w, http.StatusBadGateway, err)
			return
		}
		resp := map[string]any{"uploaded": true, "archive": true, "bytes": size, "contentType": "application/gzip", "name": filepath.Base(p) + ".tar.gz"}
		if len(changing) > 0 {
			resp["changedWhileReading"] = changing
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	ct := detectContentType(p)
	size, err := PutPresignedFile(r.Context(), req.UploadURL, ct, p)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"uploaded": true, "archive": false, "bytes": size, "contentType": ct, "name": filepath.Base(p)})
}

// tarRaceLine: the warnings GNU tar prints when a file is being written while packing (a background process still producing output). These exit with 1 and the archive is complete,
// only those files may be caught half-written.
var tarRaceLine = regexp.MustCompile(`^tar: (.+): (file changed as we read it|File shrank by \d+ bytes; padding with zeros|File removed before we read it)$`)

// maxRaceFiles: at most this many files being written are listed in the report.
const maxRaceFiles = 50

// tarReadRace reads tar's outcome: if files merely changed while packing (exit code 1, every message a tarRaceLine) it counts as success and returns those paths;
// any other failure is returned as is. Otherwise a sandbox_pull of a directory a background process is still writing fails outright with file changed as we read it.
func tarReadRace(out []byte, err error) ([]string, error) {
	if err == nil {
		return nil, nil
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		return nil, err
	}
	var paths []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		m := tarRaceLine.FindStringSubmatch(line)
		if m == nil {
			return nil, err
		}
		if len(paths) < maxRaceFiles {
			paths = append(paths, m[1])
		}
	}
	if len(paths) == 0 {
		return nil, err
	}
	return paths, nil
}

// tarArgs are the tar arguments for packing directory p (after -czf); the top level is always p's own name. When p is itself a symlink to a directory
// (/work/evidence → artifacts under os.tmpdir()), packing it as is would include only the link and extract to nothing: the directory it points to is packed instead,
// with --transform renaming the top level back to p's name (S: symlink targets inside are left alone). The resolved location must be under /work, /tmp/ or /dev/shm/.
func (b *Box) tarArgs(p string) ([]string, error) {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return nil, err
	}
	if !b.readable(real) {
		return nil, fmt.Errorf("cannot fetch %s: it links to %s; %s", p, real, b.outsideHint(p))
	}
	name := filepath.Base(p)
	if lst, err := os.Lstat(p); err != nil || lst.Mode()&fs.ModeSymlink == 0 {
		return []string{"-C", filepath.Dir(p), name}, nil
	}
	rep := strings.NewReplacer(`\`, `\\`, `&`, `\&`, `,`, `\,`).Replace(name)
	return []string{"-C", real, "--transform", `s,^\.,` + rep + `,S`, "."}, nil
}

func detectContentType(p string) string {
	if ct := mime.TypeByExtension(filepath.Ext(p)); ct != "" {
		return ct
	}
	f, err := os.Open(p)
	if err != nil {
		return "application/octet-stream"
	}
	defer f.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	return http.DetectContentType(head[:n])
}
