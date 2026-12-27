package box

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

// scene.go — the scene entry (:80). edge routes requests for <id>-<key>.box.<domain> here by host, Host unchanged:
//   /_sbx/*                   takeover page, MJPEG stream, input, scene bridge, review toolbar loader; handled by the box.
//   <id>-<key>-<port>.<suffix> the own URL of the web service (or the first service) whose targetPort is port (see sceneTarget).
//   anything else             goes to the first service: the in-box targetPort or the external URL, per its current wire mode.

func (b *Box) SceneHandler() http.Handler {
	mux := http.NewServeMux()
	b.mountTakeover(mux)
	mux.HandleFunc(bridgePath, b.handleBridgeSocket)
	mux.HandleFunc(bridgePath+".js", b.handleBridgeScript)
	mux.HandleFunc(reviewPath, b.handleReviewScript)
	mux.HandleFunc("/", b.handleScene)
	return nameAddrGuard(mux)
}

// nameAddrs is the range of addresses given to names (routed to the shared forwarder by routeFirst in routes.go, 198.18.0.0/15).
var nameAddrs = func() *net.IPNet {
	_, n, _ := net.ParseCIDR("198.18.0.0/15")
	return n
}()

// nameAddrGuard: the scene entry listens on :80 on every address, including each name's address (declared services,
// environment hosts). When a name is declared on port 80, rules send name:80 straight to its targetPort and it never gets
// here; anything that does is a connection to a name not declared on port 80. Without this guard the caller would get the
// first service's page (e.g. billing declared on 8080, billing:80 returns the site's home page), which looks like the wrong
// service with no clue why. Always answer 502 and say how to fix it. Traffic from edge (the box IP), localhost and the
// docker bridge passes through.
func nameAddrGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if la, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); ok && nameAddrs.Contains(la.IP) {
			host := r.Host
			if h, _, err := net.SplitHostPort(host); err == nil {
				host = h
			}
			writeErr(w, http.StatusBadGateway, fmt.Errorf("nothing listens on %s:80 in this box: that name is declared on another port. "+
				"Dial the port it is declared on, or declare it on port 80 with targetPort, the port your process listens on", host))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (b *Box) handleScene(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/_sbx/") {
		http.NotFound(w, r)
		return
	}
	// The bridge script must load before the page's own scripts, so HTML has to arrive uncompressed to inject it.
	r.Header.Set("Accept-Encoding", "identity")
	b.mu.Lock()
	wiring := b.wiring
	st := b.stateLocked()
	sceneHost := ""
	if b.claim != nil {
		sceneHost = b.claim.SceneHost
	}
	b.mu.Unlock()
	if wiring == nil || (st != StateReady && st != StateTakeover) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "the box is not ready yet", "state": st})
		return
	}
	// Declared paths go to externalBaseUrl: the page calls the environment's API from the scene URL same-origin, with no CORS allowlist changes.
	if ext := wiring.ScenePathTarget(r.URL.Path); ext != nil {
		b.proxyFor(ext, ModeExternal).ServeHTTP(w, r)
		return
	}
	target, mode, err := sceneTarget(wiring, r.Host, sceneHost, b.boot.BoxID)
	if err != nil {
		b.sceneErrs.note(nil, http.StatusBadGateway, "scene URL "+r.Host+": "+err.Error())
		switch {
		case errors.Is(err, ErrNoEntry):
			writeErr(w, http.StatusServiceUnavailable, err)
		case errors.Is(err, ErrNoSceneService):
			writeErr(w, http.StatusNotFound, err)
		default:
			writeErr(w, http.StatusBadGateway, err)
		}
		return
	}
	// A request to the box's URLs (scene URL, a web service's URL) means the box is in use: count it as activity so idling
	// does not freeze it. A WebSocket counts once, at upgrade. /_sbx/ (screen stream, takeover page, bridge) does not come
	// through here: the app's thumbnails and screen viewing must not keep the box awake.
	b.touch()
	b.proxyFor(target, mode).ServeHTTP(w, r)
}

// sceneTarget picks where a request goes from its Host (without :port, lowercased). sceneLabel is the first label of
// the scene host name given at claim (<id>-<key>):
//   - the scene host name itself, the legacy <id>.<suffix>, or a Host not starting with <sceneLabel>-: the entry (first service).
//   - <sceneLabel>-<port>.<suffix>, port 1–65535 with no leading zero: the service whose targetPort is port and that is marked web or is the entry.
//   - starts with <sceneLabel>- but matches neither, or no openable service on that port: ErrNoSceneService (404).
func sceneTarget(w *Wiring, host, sceneHost, boxID string) (*url.URL, ServiceMode, error) {
	host = strings.ToLower(strings.TrimSpace(host))
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	sceneHost = strings.ToLower(sceneHost)
	label, suffix, _ := strings.Cut(sceneHost, ".")
	if host == sceneHost || host == boxID+"."+suffix || label == "" || !strings.HasPrefix(host, label+"-") {
		return w.EntryTarget()
	}
	rest, domain, ok := strings.Cut(strings.TrimPrefix(host, label+"-"), ".")
	port, valid := scenePort(rest)
	if !ok || domain != suffix || !valid {
		return nil, "", fmt.Errorf("%w: %s is not a scene URL of this box; a service's own scene URL is %s-<port>.%s", ErrNoSceneService, host, label, suffix)
	}
	return w.ServiceTarget(port)
}

// scenePort parses the port in a scene URL: decimal, 1–65535, no leading zero (one URL per service).
func scenePort(s string) (int, bool) {
	if s == "" || len(s) > 5 || s[0] == '0' {
		return 0, false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, false
	}
	return n, true
}

var proxyMu sync.Mutex

func (b *Box) proxyFor(target *url.URL, mode ServiceMode) http.Handler {
	key := string(mode) + " " + target.String()
	proxyMu.Lock()
	defer proxyMu.Unlock()
	if p, ok := b.proxies[key]; ok {
		return p
	}
	p := newProxy(target, injectBridge)
	if mode == ModeBox {
		restartTolerant(p, target) // While an in-box service restarts: retry, then answer 503 (scenerestart.go)
	}
	// Proxy failures and 5xx from the service are recorded for sandbox_status (sceneerrors.go); the browser gets the response unchanged.
	// A box-mode service that is not listening gets 503 from restartTolerant, and 503 is recorded.
	errs := b.sceneErrs
	handle := p.ErrorHandler
	p.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		status := http.StatusBadGateway
		if mode == ModeBox && upstreamDown(err) {
			status = http.StatusServiceUnavailable
		}
		errs.note(target, status, err.Error())
		handle(w, r, err)
	}
	modify := p.ModifyResponse
	p.ModifyResponse = func(res *http.Response) error {
		errs.noteResponse(target, res.StatusCode)
		if modify != nil {
			return modify(res)
		}
		return nil
	}
	b.proxies[key] = p
	return p
}
