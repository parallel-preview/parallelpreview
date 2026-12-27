package edge

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// edge.go — the forwarding layer for <id>-<key>.box.<domain> (box URLs on both the current and legacy domains; see New).
// It takes the box id and the URL's scene key from Host, looks up the box's private IP in the boxes table and forwards the
// request (WebSocket included) as-is to the box's scene port. A box that isn't ready gets 503; a missing box or a wrong key
// gets 404 (identical in both cases).
// A frozen box is woken when a person opens a page in a browser (wake.go); other requests still get 503. A stopped box
// opened as a page gets the "ended" page (410).
// Other web services in the box live at <id>-<key>-<port>: edge still only looks at id and key and passes Host through
// unchanged; the box picks the service by port.
// Lookup results are cached per box id for a few seconds and the key is compared after the lookup.
// When the account has a box URL IP allowlist, a correct key also needs the source IP on the list (ipallow.go); the list is
// cached together with the lookup result.
// Takeover screens are authenticated by the box (one-time token) and control (relay); edge doesn't look at tokens.

// sceneLabelRe matches the single label left after removing the suffix from a scene host: <id>-<key>, <id>-<key>-<port>
// for other web services in the box, or <id> for boxes opened before scene keys existed. The port always follows a key (a URL
// without a key only reaches the first service) and has no leading zeros, so each service has exactly one URL.
var sceneLabelRe = regexp.MustCompile(`^([a-z0-9]{6,32})(?:-([a-z0-9]{8,32})(?:-([1-9][0-9]{0,4}))?)?$`)

// Resolver looks up the fields edge needs by box id; implemented by boxes.Store.
type Resolver interface {
	EdgeTarget(ctx context.Context, boxID string) (boxes.EdgeTarget, error)
}

type Edge struct {
	resolver Resolver
	// domains are the accepted box domain suffixes: the first is used to build URLs (BOX_DOMAIN_SUFFIX), the rest are aliases (BOX_DOMAIN_ALIASES).
	domains   []string
	scenePort int
	// legacyHosts is the transition switch SCENE_LEGACY_HOSTS: when on, boxes with a key also answer on the old URL <id>.<suffix>.
	legacyHosts bool
	ttl         time.Duration
	now         func() time.Time
	logf        func(format string, args ...any)

	mu     sync.Mutex
	cache  map[string]cached
	legacy map[string]time.Time // box id → last time a legacy-URL use was logged
	waker  Waker                // nil: frozen boxes are not woken (see wake.go)
	wakes  map[string]wakeNote  // box id → when this task last woke it, and the result
	// blocked maps "box id and source IP" → last time an off-list IP was logged (see ipallow.go)
	blocked map[string]time.Time
	// transport is the connection pool to all boxes, one shared by the whole edge (see newSceneTransport)
	transport http.RoundTripper
}

type cached struct {
	target  boxes.EdgeTarget
	err     error
	expires time.Time
}

// New: domain is the box domain suffix (BOX_DOMAIN_SUFFIX); aliases are additional accepted suffixes (when the current and
// legacy domains point at the same services, the same box and key work under the other domain too).
func New(resolver Resolver, domain string, scenePort int, legacyHosts bool, aliases ...string) *Edge {
	domains := []string{strings.ToLower(domain)}
	for _, a := range aliases {
		if a = strings.ToLower(strings.TrimSpace(a)); a != "" && !slices.Contains(domains, a) {
			domains = append(domains, a)
		}
	}
	return &Edge{resolver: resolver, domains: domains, scenePort: scenePort, legacyHosts: legacyHosts, ttl: 3 * time.Second, now: time.Now,
		logf: log.Printf, cache: map[string]cached{}, legacy: map[string]time.Time{}, wakes: map[string]wakeNote{}, blocked: map[string]time.Time{}, transport: newSceneTransport()}
}

// sceneFromHost tries SceneFromHost with each accepted suffix.
func (e *Edge) sceneFromHost(host string) (id, key string, ok bool) {
	for _, d := range e.domains {
		if id, key, ok = SceneFromHost(host, d); ok {
			return id, key, true
		}
	}
	return "", "", false
}

// sceneIdlePerBox is the most idle connections kept per box (IP plus port); more concurrent requests still open connections,
// which are closed after use.
const sceneIdlePerBox = 32

// newSceneTransport builds the connection pool to boxes. An edge must have exactly one, not one per request: a Transport keeps
// used connections until the idle timeout, so one per request leaves an extra connection, two goroutines and about 30 KB
// behind for every request. A single box page reloading nonstop (about 20,000 requests a minute) is enough to exhaust two
// 512 MB edge tasks and take every box URL down.
// One connection can carry URLs for different ports of the same box: boxd picks the service from Host on every request;
// different boxes differ in IP or port, so they never share a connection. MaxIdleConns caps the whole task, so idle
// connections take at most a dozen or so MB.
func newSceneTransport() *http.Transport {
	return &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		ResponseHeaderTimeout: 10 * time.Minute,
		IdleConnTimeout:       30 * time.Second,
		MaxIdleConns:          512,
		MaxIdleConnsPerHost:   sceneIdlePerBox,
	}
}

// SceneFromHost takes the box id and the URL's scene key from Host: strip the port, lowercase, strip the suffix; the one label
// left must be <id>-<key>, <id>-<key>-<port> (port 1–65535) or <id>. A legacy <id> URL returns an empty key. The service port
// isn't used here: Host is passed through to the box unchanged.
func SceneFromHost(host, domain string) (id, key string, ok bool) {
	host = strings.ToLower(strings.TrimSpace(host))
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(host, ".")
	suffix := "." + strings.ToLower(domain)
	if !strings.HasSuffix(host, suffix) {
		return "", "", false
	}
	m := sceneLabelRe.FindStringSubmatch(strings.TrimSuffix(host, suffix))
	if m == nil {
		return "", "", false
	}
	if m[3] != "" {
		if port, err := strconv.Atoi(m[3]); err != nil || port > 65535 {
			return "", "", false
		}
	}
	return m[1], m[2], true
}

func (e *Edge) lookup(ctx context.Context, id string) (boxes.EdgeTarget, error) {
	e.mu.Lock()
	if c, ok := e.cache[id]; ok && e.now().Before(c.expires) {
		e.mu.Unlock()
		return c.target, c.err
	}
	e.mu.Unlock()
	t, err := e.resolver.EdgeTarget(ctx, id)
	if err != nil && !errors.Is(err, boxes.ErrNotFound) {
		return t, err
	}
	e.mu.Lock()
	e.cache[id] = cached{target: t, err: err, expires: e.now().Add(e.ttl)}
	if len(e.cache) > 10000 {
		e.cache = map[string]cached{}
	}
	e.mu.Unlock()
	return t, err
}

// keyOK decides whether the key in the URL is accepted:
//   - Box has a key: the URL key must match (constant-time compare); a legacy URL (no key) is only accepted while
//     SCENE_LEGACY_HOSTS is on, and is logged.
//   - Box has no key (opened before scene keys existed): only the legacy URL is accepted.
func (e *Edge) keyOK(t boxes.EdgeTarget, key string) bool {
	switch {
	case t.SceneKey == "":
		return key == ""
	case key == "":
		if !e.legacyHosts {
			return false
		}
		e.noteLegacy(t.BoxID)
		return true
	default:
		return subtle.ConstantTimeCompare([]byte(key), []byte(t.SceneKey)) == 1
	}
}

// noteLegacy logs a line when someone opens a box that has a key via the legacy URL, at most once an hour per box, to see
// who still uses it during the transition and decide when to turn the switch off.
func (e *Edge) noteLegacy(id string) {
	now := e.now()
	e.mu.Lock()
	if last, ok := e.legacy[id]; ok && now.Sub(last) < time.Hour {
		e.mu.Unlock()
		return
	}
	if len(e.legacy) > 10000 {
		e.legacy = map[string]time.Time{}
	}
	e.legacy[id] = now
	e.mu.Unlock()
	e.logf("[edge] legacy scene host box=%s", id)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// sceneHeaders is set on every scene response, overriding same-named headers from the box: the scene URL's origin itself
// contains the key, so it must not leak to other sites via Referer, and search engines must not index it. same-origin rather
// than no-referrer: no-referrer makes same-site form POSTs send Origin: null, which Rails and Django CSRF checks reject, so a
// customer app's sign-in form would break on the scene URL; same-origin still sends nothing to other sites.
func sceneHeaders(h http.Header) {
	h.Set("Referrer-Policy", "same-origin")
	h.Set("X-Robots-Tag", "noindex, nofollow")
}

// sceneError is a scene response edge answers itself (404, 503, 502), with the same headers as forwarded ones.
func sceneError(w http.ResponseWriter, status int, v any) {
	sceneHeaders(w.Header())
	writeJSON(w, status, v)
}

func (e *Edge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id, key, ok := e.sceneFromHost(r.Host)
	if r.URL.Path == "/healthz" && !ok {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "domain": e.domains[0], "domains": e.domains})
		return
	}
	if !ok {
		sceneError(w, http.StatusNotFound, map[string]string{"error": "unknown host"})
		return
	}
	target, err := e.lookup(r.Context(), id)
	if err != nil && !errors.Is(err, boxes.ErrNotFound) {
		log.Printf("[edge] lookup %s: %v", id, err)
		sceneError(w, http.StatusBadGateway, map[string]string{"error": "lookup failed"})
		return
	}
	// A wrong key and a missing box get the identical 404, so the response doesn't tell which one it was
	if err != nil || !e.keyOK(target, key) {
		sceneError(w, http.StatusNotFound, map[string]string{"error": "no such box"})
		return
	}
	// The account has a box URL IP allowlist: a source IP not on it gets 403, with no forwarding and no wake-up (see
	// ipallow.go). This comes after the key check, so a wrong key is still 404 and a 403 never reveals that a box exists
	if len(target.AllowedIPs) > 0 {
		if ip, known := clientIP(r); !known || !ipAllowed(ip, target.AllowedIPs) {
			e.serveIPNotAllowed(w, r, target.BoxID, ip, known)
			return
		}
	}
	// Frozen box: a person opening a page wakes it and gets the "waking up" page; an archived box likewise is brought back
	// from its cold snapshot with a "restoring" page. Background requests still get 503 JSON and don't wake it (see wake.go)
	if (target.Status == boxes.StatusFrozen || target.Status == boxes.StatusArchived) && e.waker != nil && humanNavigation(r) {
		e.serveFrozen(w, r, target.BoxID)
		return
	}
	// Stopped (or interrupted, or stopping) box: a person opening a page gets the "ended" page instead of JSON; usually a
	// review link opened too late. Background requests still get JSON
	if (boxes.Final(target.Status) || target.Status == boxes.StatusStopping) && humanNavigation(r) {
		serveEnded(w)
		return
	}
	if !boxes.Operable(target.Status) || target.PrivateIP == "" {
		sceneError(w, http.StatusServiceUnavailable, map[string]string{"error": "box is " + target.Status, "status": target.Status})
		return
	}
	port := target.ScenePort
	if port == 0 {
		port = e.scenePort
	}
	e.proxyFor(target.PrivateIP, port).ServeHTTP(w, r)
}

// proxyFor builds the proxy to the box's scene port: it keeps the original Host (the box and its dev server route on Host),
// adds X-Forwarded-* and keeps the ALB's X-Forwarded-Proto; ReverseProxy handles WebSocket natively. Scene headers are set
// in ModifyResponse (writing them to w first would stack with the box's same-named headers into two values, and a 1xx
// response also clears w's headers).
func (e *Edge) proxyFor(ip string, port int) *httputil.ReverseProxy {
	target := &url.URL{Scheme: "http", Host: net.JoinHostPort(ip, strconv.Itoa(port))}
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			proto := pr.In.Header.Get("X-Forwarded-Proto")
			pr.Out.Header["X-Forwarded-For"] = pr.In.Header["X-Forwarded-For"]
			pr.SetURL(target)
			pr.SetXForwarded()
			pr.Out.Host = pr.In.Host
			if proto != "" {
				pr.Out.Header.Set("X-Forwarded-Proto", proto)
			}
		},
		ModifyResponse: func(res *http.Response) error {
			sceneHeaders(res.Header)
			return nil
		},
		FlushInterval: -1,
		Transport:     e.transport,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			sceneError(w, http.StatusBadGateway, map[string]string{"error": "box unreachable: " + err.Error()})
		},
	}
}
