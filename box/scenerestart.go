package box

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// scenerestart.go — the scene URL proxies to a service in the box; don't answer 502 just because the
// service is restarting.
//
// On first page load vite re-optimizes dependencies, and for those few seconds a plain proxy returns 502,
// which looks like the service is broken. Dev server restarts and watcher reloads take only seconds, so a
// request without a body (GET, HEAD: sending it twice gives the same result) that cannot connect is retried
// every sceneRestartPoll for up to sceneRestartWait; if it still cannot connect, answer 503 with Retry-After,
// saying the service is not listening. This applies only in box mode (127.0.0.1:<targetPort> in the box);
// in external mode the upstream is an outside site and errors stay 502.

var (
	sceneRestartWait = 3 * time.Second
	sceneRestartPoll = 250 * time.Millisecond
)

// restartTolerant makes the proxy retry while the service in the box is unreachable, and answer 503 at the end.
func restartTolerant(p *httputil.ReverseProxy, target *url.URL) {
	next := p.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	p.Transport = retryWhileDown{next: next}
	plain := p.ErrorHandler
	p.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if !upstreamDown(err) {
			plain(w, r, err)
			return
		}
		w.Header().Set("Retry-After", "2")
		w.Header().Set("Cache-Control", "no-store")
		// Only page navigations get the self-retrying page. API calls, assets and form posts still get the JSON.
		if sceneNavigation(r) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Content-Security-Policy", reviewFrameAncestors+"; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, sceneRecoveryHTML)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf(
			"nothing answered on port %s in this box (%v): the service is not running, or it is restarting "+
				"(a dev server re-optimizing its dependencies, a watcher reloading). Reload in a moment; if it keeps failing, check that the process is still running",
			target.Port(), err)})
	}
}

// upstreamDown reports a refused connection (nothing listening) or one cut before the response (the service is restarting).
func upstreamDown(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

type retryWhileDown struct {
	next http.RoundTripper
}

func (t retryWhileDown) RoundTrip(r *http.Request) (*http.Response, error) {
	deadline := time.Now().Add(sceneRestartWait)
	for {
		res, err := t.next.RoundTrip(r)
		if err == nil || !upstreamDown(err) || !replayable(r) || time.Now().Add(sceneRestartPoll).After(deadline) {
			return res, err
		}
		select {
		case <-r.Context().Done():
			return nil, err
		case <-time.After(sceneRestartPoll):
		}
	}
}

// replayable reports whether a request can be resent: no body and idempotent (a body has already been read, and we can't know whether the upstream got it).
func replayable(r *http.Request) bool {
	if r.Body != nil && r.Body != http.NoBody {
		return false
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

//go:embed scene_recovery.html
var sceneRecoveryHTML string

func sceneNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet || !replayable(r) || !strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html") {
		return false
	}
	switch r.Header.Get("Sec-Fetch-Dest") {
	case "document", "frame", "iframe":
		return true
	default:
		return false
	}
}
