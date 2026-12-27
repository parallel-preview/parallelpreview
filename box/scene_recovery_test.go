package box

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"
)

func TestSceneRecoveryOnlyForPageLoads(t *testing.T) {
	target, _ := url.Parse("http://127.0.0.1:5323")
	proxy := newProxy(target, injectBridge)
	restartTolerant(proxy, target)
	for _, c := range []struct {
		method, dest, accept string
		page                 bool
	}{
		{"GET", "document", "text/html,application/xhtml+xml", true},
		{"GET", "iframe", "text/html,application/xhtml+xml", true},
		{"GET", "frame", "text/html", true},
		{"GET", "empty", "text/html", false},
		{"GET", "iframe", "application/json", false},
		{"GET", "", "*/*", false},
		{"GET", "script", "*/*", false},
		{"HEAD", "document", "text/html", false},
		{"POST", "iframe", "text/html", false},
	} {
		t.Run(c.method+"_"+c.dest+"_"+c.accept, func(t *testing.T) {
			req := httptest.NewRequest(c.method, "https://example.test/?secret=never-reflect", nil)
			req.Header.Set("Accept", c.accept)
			req.Header.Set("Sec-Fetch-Dest", c.dest)
			rec := httptest.NewRecorder()
			proxy.ErrorHandler(rec, req, syscall.ECONNREFUSED)
			if rec.Code != 503 || rec.Header().Get("Retry-After") != "2" || rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatal(rec.Code, rec.Header())
			}
			body := rec.Body.String()
			if c.page {
				if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") || !strings.Contains(rec.Header().Get("Content-Security-Policy"), reviewFrameAncestors) || !strings.Contains(body, "HTTP 503") || !strings.Contains(body, "重新連線") || strings.Contains(body, "never-reflect") || strings.Contains(body, "127.0.0.1") || strings.Contains(body, "parent.location") {
					t.Fatalf("not a self-contained retry page")
				}
			} else if !json.Valid(rec.Body.Bytes()) || !strings.Contains(body, "5323") {
				t.Fatalf("expected original JSON proxy error")
			}
		})
	}
	rec := httptest.NewRecorder()
	proxy.ErrorHandler(rec, httptest.NewRequest("GET", "/", nil), errors.New("other error"))
	if rec.Code != 502 {
		t.Fatalf("non-restart error changed to %d", rec.Code)
	}
}
