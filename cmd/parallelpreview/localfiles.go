package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// diskFiles keeps the server's files (screenshots, recordings, build caches, persistent folders) in a folder
// instead of S3, and signs URLs the same way S3 presigns them: boxes PUT and GET with the URL alone.
// The URLs point at baseURL: this computer's browser and a box reach the server at different addresses (at).
type diskFiles struct {
	root    string
	baseURL string
	secret  []byte
	now     func() time.Time
}

const localFilesPath = "/v1/local-files/"

// maxLocalFile bounds one PUT (a persistent folder's tar.gz can be several GiB).
const maxLocalFile = 8 << 30

func newDiskFiles(root, baseURL string, secret []byte) (*diskFiles, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	return &diskFiles{root: root, baseURL: strings.TrimRight(baseURL, "/"), secret: secret, now: time.Now}, nil
}

// at is the same store with URLs for a caller that reaches the server at baseURL.
func (d *diskFiles) at(baseURL string) *diskFiles {
	other := *d
	other.baseURL = strings.TrimRight(baseURL, "/")
	return &other
}

// file is where key lives on disk; keys are slash paths without "." or ".." parts.
func (d *diskFiles) file(key string) (string, error) {
	if key == "" || strings.HasPrefix(key, "/") || strings.Contains(key, "\\") {
		return "", fmt.Errorf("bad key %q", key)
	}
	for _, part := range strings.Split(key, "/") {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("bad key %q", key)
		}
	}
	return filepath.Join(d.root, "objects", filepath.FromSlash(key)), nil
}

func (d *diskFiles) typeFile(key string) string {
	return filepath.Join(d.root, "types", filepath.FromSlash(key))
}

func (d *diskFiles) sign(op, key string, exp int64) string {
	m := hmac.New(sha256.New, d.secret)
	fmt.Fprintf(m, "%s\n%s\n%d", op, key, exp)
	return hex.EncodeToString(m.Sum(nil))
}

func (d *diskFiles) url(op, key string, exp time.Time) string {
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	e := exp.Unix()
	return fmt.Sprintf("%s%s%s?op=%s&exp=%d&sig=%s", d.baseURL, localFilesPath, strings.Join(parts, "/"), op, e, d.sign(op, key, e))
}

func (d *diskFiles) PresignPut(_ context.Context, key string, ttl time.Duration) (string, error) {
	if _, err := d.file(key); err != nil {
		return "", err
	}
	return d.url("put", key, d.now().Add(ttl)), nil
}

func (d *diskFiles) PresignGet(_ context.Context, key string, ttl time.Duration) (string, error) {
	if _, err := d.file(key); err != nil {
		return "", err
	}
	return d.url("get", key, d.now().Add(ttl)), nil
}

// PresignGetStable gives the same URL for the same key within a 10-minute window, valid for at least ttl.
func (d *diskFiles) PresignGetStable(_ context.Context, key string, ttl time.Duration) (string, error) {
	if _, err := d.file(key); err != nil {
		return "", err
	}
	const window = 10 * time.Minute
	start := d.now().Truncate(window)
	return d.url("get", key, start.Add(window+ttl)), nil
}

func (d *diskFiles) Put(_ context.Context, key, contentType string, body []byte) error {
	p, err := d.file(key)
	if err != nil {
		return err
	}
	if err := writeAtomic(p, func(w io.Writer) error { _, err := w.Write(body); return err }); err != nil {
		return err
	}
	return d.setType(key, contentType)
}

func (d *diskFiles) setType(key, contentType string) error {
	t := d.typeFile(key)
	if contentType == "" {
		_ = os.Remove(t)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(t), 0o700); err != nil {
		return err
	}
	return os.WriteFile(t, []byte(contentType), 0o600)
}

// errNoSuchKey is a missing object, worded like S3's.
var errNoSuchKey = errors.New("NoSuchKey: the specified key does not exist")

func (d *diskFiles) Get(_ context.Context, key string) ([]byte, error) {
	p, err := d.file(key)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("get %s: %w", key, errNoSuchKey)
	}
	return b, err
}

func (d *diskFiles) Delete(_ context.Context, key string) error {
	p, err := d.file(key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_ = os.Remove(d.typeFile(key))
	return nil
}

// under walks every object whose key starts with prefix (a prefix, not only a folder: "tenants/a" covers "tenants/ab/…").
func (d *diskFiles) under(prefix string, fn func(p string, size int64) error) error {
	objects := filepath.Join(d.root, "objects")
	dir := path.Dir(prefix + "x")
	start := objects
	if dir != "." {
		start = filepath.Join(objects, filepath.FromSlash(dir))
	}
	err := filepath.WalkDir(start, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if e.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(objects, p)
		if err != nil || !strings.HasPrefix(filepath.ToSlash(rel), prefix) {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return nil
		}
		return fn(p, info.Size())
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (d *diskFiles) SizeUnder(_ context.Context, prefix string) (int64, error) {
	var total int64
	err := d.under(prefix, func(_ string, size int64) error { total += size; return nil })
	return total, err
}

func (d *diskFiles) DeleteUnder(_ context.Context, prefix string) (int, int64, error) {
	var n int
	var total int64
	objects := filepath.Join(d.root, "objects")
	err := d.under(prefix, func(p string, size int64) error {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if rel, err := filepath.Rel(objects, p); err == nil {
			_ = os.Remove(d.typeFile(filepath.ToSlash(rel)))
		}
		n++
		total += size
		return nil
	})
	return n, total, err
}

// ServeHTTP answers the signed URLs: PUT stores the body, GET and HEAD return it (with Range).
func (d *diskFiles) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimPrefix(r.URL.EscapedPath(), localFilesPath)
	key, err := url.PathUnescape(raw)
	if err != nil {
		http.Error(w, "bad key", http.StatusBadRequest)
		return
	}
	p, err := d.file(key)
	if err != nil {
		http.Error(w, "bad key", http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	op := q.Get("op")
	exp, _ := strconv.ParseInt(q.Get("exp"), 10, 64)
	want := d.sign(op, key, exp)
	if !hmac.Equal([]byte(want), []byte(q.Get("sig"))) || d.now().Unix() > exp {
		http.Error(w, "signature does not match or has expired", http.StatusForbidden)
		return
	}
	switch {
	case op == "put" && r.Method == http.MethodPut:
		body := http.MaxBytesReader(w, r.Body, maxLocalFile)
		if err := writeAtomic(p, func(out io.Writer) error { _, err := io.Copy(out, body); return err }); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := d.setType(key, r.Header.Get("Content-Type")); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	case op == "get" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		f, err := os.Open(p)
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if t, err := os.ReadFile(d.typeFile(key)); err == nil && len(t) > 0 {
			w.Header().Set("Content-Type", string(t))
		}
		http.ServeContent(w, r, "", info.ModTime(), f)
	default:
		http.Error(w, "method not allowed for this URL", http.StatusMethodNotAllowed)
	}
}

func writeAtomic(p string, write func(io.Writer) error) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := write(tmp); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}
