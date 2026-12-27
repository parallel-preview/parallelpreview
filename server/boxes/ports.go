package boxes

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"slices"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
)

// ports.go — reach a port inside a box from outside: ANY /v1/boxes/:id/ports/:port/*path; HTTP and WebSocket are both
// forwarded to 127.0.0.1:port inside the box.
//
// Example: Chromium runs in the box (--remote-debugging-port=9222) and a client drives it over CDP through this route
// (GET …/ports/9222/json/version, WebSocket …/ports/9222/devtools/browser/<id>). The browser is just a program in the
// box; the platform has no browser-specific API.
//
// Built on boxd's link: control calls boxd's GET /link?port=N with the box token, boxd dials its own 127.0.0.1:N and
// copies bytes through unchanged; while connected, boxd counts the box as busy so the idle rule does not freeze it.
// Only the box owner (account token) may use it; guests on a review link may not.
// Host is rewritten to 127.0.0.1:N (Chromium DevTools and most dev servers accept only a local Host); Authorization
// and Cookie are not forwarded into the box.

// portRequestTimeout bounds how long a plain HTTP request waits for response headers; a WebSocket is unbounded once upgraded.
const portRequestTimeout = 60 * time.Second

// validTenantPort: 80 and 9095 belong to boxd itself (scene and API).
func validTenantPort(port int) bool {
	return port >= 1 && port <= 65535 && port != 80 && port != 9095
}

// portReady checks that the box can accept a port connection: a frozen box, or one being frozen, is thawed first (behind
// the same credit gate as other operations); still booting, already stopped and old images all get a clear error.
func (s *Service) portReady(ctx context.Context, b *Box) (*Box, error) {
	if Final(b.Status) || b.Status == StatusStopping {
		reason := b.StatusReason
		if reason == "" {
			reason = "no reason recorded"
		}
		return nil, userErr(410, "box %s is %s (%s)", b.ID, b.Status, reason)
	}
	if b.Asleep() {
		var err error
		if b, err = s.thawShared(ctx, b); err != nil {
			return nil, err
		}
	}
	if b.Status == StatusClaimed || !b.Reported() {
		return nil, userErr(409, "box %s is still starting; retry once it is ready", b.ID)
	}
	if !Operable(b.Status) {
		return nil, userErr(409, "box %s is %s", b.ID, b.Status)
	}
	if !slices.Contains(b.BoxdFeatures, FeatureLink) {
		return nil, userErr(409, "box %s runs an older image (boxd %s) that cannot open its ports from outside; start a new box", b.ID, b.BoxdVersion)
	}
	return b, nil
}

// dialPort opens a connection to 127.0.0.1:port inside the box.
func (s *Service) dialPort(ctx context.Context, b *Box, port int) (net.Conn, error) {
	conn, err := s.boxd.Link(ctx, b, b.BoxToken, port)
	if err != nil {
		var be *BoxdError
		switch {
		case errors.As(err, &be) && be.Status == 404:
			return nil, userErr(409, "box %s runs an older image that cannot open its ports from outside; start a new box", b.ID)
		case errors.As(err, &be):
			return nil, userErr(be.Status, "%s", be.Message)
		case errors.Is(err, ErrBoxUnreachable):
			return nil, userErr(502, "box %s did not answer (its boxd may be restarting); retry in a moment", b.ID)
		}
		return nil, err
	}
	_ = s.store.Touch(ctx, b.ID)
	return conn, nil
}

func (a *REST) portProxy(c *gin.Context) {
	if _, guest := reviewGuest(c.Request.Context()); guest {
		WriteError(c, userErr(403, "a box's ports are only for its owner"))
		return
	}
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	port, err := strconv.Atoi(c.Param("port"))
	if err != nil || !validTenantPort(port) {
		WriteError(c, userErr(400, "port must be 1-65535 and not 80 or 9095 (the box agent's own)"))
		return
	}
	b, err = a.svc.portReady(c.Request.Context(), b)
	if err != nil {
		WriteError(c, err)
		return
	}
	target := "127.0.0.1:" + strconv.Itoa(port)
	path := c.Param("path")
	if path == "" {
		path = "/"
	}
	var dialErr error
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme = "http"
			r.Out.URL.Host = target
			r.Out.URL.Path = path
			r.Out.URL.RawPath = ""
			r.Out.Host = target
			r.Out.Header.Del("Authorization")
			r.Out.Header.Del("Cookie")
			r.Out.Header.Del("X-Psbx-Agent")
		},
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				conn, err := a.svc.dialPort(ctx, b, port)
				if err != nil {
					dialErr = err
				}
				return conn, err
			},
			DisableKeepAlives:     true,
			ResponseHeaderTimeout: portRequestTimeout,
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if dialErr != nil {
				WriteError(c, dialErr)
				return
			}
			if errors.Is(err, context.Canceled) {
				return
			}
			log.Printf("[boxes] port %d of %s: %v", port, b.ID, err)
			WriteError(c, userErr(502, "port %d in box %s: %v", port, b.ID, err))
		},
	}
	proxy.ServeHTTP(c.Writer, c.Request)
}
