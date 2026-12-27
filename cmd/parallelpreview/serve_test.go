package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDiskFilesSignedPutAndGet(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(nil)
	defer srv.Close()
	files, err := newDiskFiles(t.TempDir(), srv.URL, []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = files

	put, err := files.PresignPut(ctx, "tenants/owner/boxes/b1/shots/a b.png", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPut, put, strings.NewReader("png bytes"))
	req.Header.Set("Content-Type", "image/png")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("put: %v %v", err, resp.Status)
	}

	get, _ := files.PresignGet(ctx, "tenants/owner/boxes/b1/shots/a b.png", time.Minute)
	resp, err = http.Get(get)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "png bytes" || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("get: %s %q %q", resp.Status, body, resp.Header.Get("Content-Type"))
	}

	// A GET URL does not allow PUT; a changed signature is refused.
	req, _ = http.NewRequest(http.MethodPut, get, strings.NewReader("x"))
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("put on a get URL: %s", resp.Status)
	}
	if resp, _ := http.Get(strings.Replace(get, "sig=", "sig=0", 1)); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad signature: %s", resp.Status)
	}

	// Expired.
	files.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if resp, _ := http.Get(get); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expired: %s", resp.Status)
	}
	files.now = time.Now

	if err := files.Put(ctx, "tenants/owner/x.txt", "text/plain", []byte("12345")); err != nil {
		t.Fatal(err)
	}
	if err := files.Put(ctx, "tenants/ownerb/y.txt", "", []byte("1")); err != nil {
		t.Fatal(err)
	}
	if n, _ := files.SizeUnder(ctx, "tenants/owner/"); n != int64(len("png bytes")+5) {
		t.Fatalf("size under owner: %d", n)
	}
	if n, _ := files.SizeUnder(ctx, "tenants/owner"); n != int64(len("png bytes")+6) {
		t.Fatalf("size under the prefix tenants/owner: %d", n)
	}
	if n, size, err := files.DeleteUnder(ctx, "tenants/owner/"); err != nil || n != 2 || size != int64(len("png bytes")+5) {
		t.Fatalf("delete under: %d %d %v", n, size, err)
	}
	if _, err := files.Get(ctx, "tenants/owner/x.txt"); err == nil {
		t.Fatal("deleted file still there")
	}
	if b, err := files.Get(ctx, "tenants/ownerb/y.txt"); err != nil || string(b) != "1" {
		t.Fatalf("other tenant's file: %q %v", b, err)
	}
	if n, _ := files.SizeUnder(ctx, "missing/"); n != 0 {
		t.Fatalf("missing prefix: %d", n)
	}

	for _, bad := range []string{"../etc/passwd", "a/../../b", "/abs", "a//b", ""} {
		if _, err := files.PresignPut(ctx, bad, time.Minute); err == nil {
			t.Errorf("key %q accepted", bad)
		}
	}
	resp, _ = http.Get(srv.URL + localFilesPath + "..%2F..%2Fetc%2Fpasswd?op=get&exp=9999999999&sig=x")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("traversal: %s", resp.Status)
	}
}

func TestPresignGetStableKeepsTheURL(t *testing.T) {
	files, _ := newDiskFiles(t.TempDir(), "http://files", []byte("s"))
	at := time.Date(2026, 1, 1, 10, 1, 0, 0, time.UTC)
	files.now = func() time.Time { return at }
	a, _ := files.PresignGetStable(context.Background(), "k/v", time.Hour)
	at = at.Add(5 * time.Minute)
	b, _ := files.PresignGetStable(context.Background(), "k/v", time.Hour)
	if a != b {
		t.Fatalf("%s != %s", a, b)
	}
}

func TestIsBoxHost(t *testing.T) {
	for host, want := range map[string]bool{
		"abc-key.localhost:8080": true,
		"abc-key.localhost":      true,
		"ABC-KEY.LOCALHOST":      true,
		"localhost:8080":         false,
		"a.b.localhost":          false,
		"example.com":            false,
		".localhost":             false,
	} {
		if got := isBoxHost(host, "localhost"); got != want {
			t.Errorf("%s: %v", host, got)
		}
	}
}
