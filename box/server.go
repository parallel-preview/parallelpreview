package box

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// server.go — the API control calls (:9095). Both tokens use Authorization: Bearer:
//   bootToken (from user-data): /health, /claim, /shutdown; machine level, accepted in every state.
//   boxToken (given on claim): every operation of the tenant's session; does not exist before claim.

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func tokenEq(a, b string) bool {
	return a != "" && b != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (b *Box) isBoot(r *http.Request) bool { return tokenEq(bearer(r), b.boot.BootToken) }

func (b *Box) isBox(r *http.Request) bool {
	b.mu.Lock()
	tok := b.boxToken
	b.mu.Unlock()
	return tokenEq(bearer(r), tok)
}

func (b *Box) requireBoot(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !b.isBoot(r) {
			writeErr(w, http.StatusUnauthorized, errors.New("this needs the box's bootToken"))
			return
		}
		next(w, r)
	}
}

func (b *Box) requireBox(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !b.isBox(r) {
			writeErr(w, http.StatusUnauthorized, errors.New("this needs the boxToken issued at claim"))
			return
		}
		next(w, r)
	}
}

func (b *Box) requireAny(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !b.isBoot(r) && !b.isBox(r) {
			writeErr(w, http.StatusUnauthorized, errors.New("this needs the bootToken or the boxToken"))
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func decodeJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4<<20))
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("body is not valid JSON: %w", err)
	}
	return nil
}

func (b *Box) APIHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", b.requireAny(b.handleHealth))
	// Replace boxd: only accepted from inside the box (loopback), no token (reload.go).
	mux.HandleFunc("POST /admin/reload", b.handleReload)
	mux.HandleFunc("POST /claim", b.requireBoot(b.handleClaim))
	mux.HandleFunc("POST /shutdown", b.requireAny(b.handleShutdown))
	mux.HandleFunc("POST /registry", b.requireBox(b.handleRegistry))
	mux.HandleFunc("POST /exec", b.requireBox(b.handleExec))
	mux.HandleFunc("GET /procs", b.requireBox(b.handleProcs))
	mux.HandleFunc("GET /activity", b.requireBox(b.handleActivity))
	mux.HandleFunc("GET /disk", b.requireBox(b.handleDisk))
	mux.HandleFunc("GET /procs/{id}", b.requireBox(b.handleProc))
	mux.HandleFunc("DELETE /procs/{id}", b.requireBox(b.handleProcKill))
	mux.HandleFunc("POST /sync", b.requireBox(b.handleSync))
	mux.HandleFunc("POST /get", b.requireBox(b.handleGet))
	mux.HandleFunc("POST /build/fingerprint", b.requireBox(b.handleBuildFingerprint))
	mux.HandleFunc("POST /build/fetch", b.requireBox(b.handleBuildFetch))
	mux.HandleFunc("POST /build/run", b.requireBox(b.handleBuildRun))
	mux.HandleFunc("GET /wire", b.requireBox(b.handleWireList))
	mux.HandleFunc("POST /wire", b.requireBox(b.handleWire))
	mux.HandleFunc("POST /secrets", b.requireBox(b.handleSecrets))
	mux.HandleFunc("POST /endpoints", b.requireBox(b.handleEndpoints))
	mux.HandleFunc("GET /link", b.requireBox(b.handleLink))
	mux.HandleFunc("POST /scene/action", b.requireBox(b.handleSceneAction))
	mux.HandleFunc("POST /screen/orientation", b.requireBox(b.handleOrientation))
	mux.HandleFunc("POST /shot", b.requireBox(b.handleShot))
	mux.HandleFunc("POST /screens", b.requireBox(b.handleTesterOpen))
	mux.HandleFunc("POST /screens/{id}", b.requireBox(b.handleTesterAct))
	mux.HandleFunc("DELETE /screens/{id}", b.requireBox(b.handleTesterClose))
	mux.HandleFunc("POST /replay/render", b.requireBox(b.handleReplayRender))
	mux.HandleFunc("GET /replay/render/{id}", b.requireBox(b.handleReplayStatus))
	mux.HandleFunc("POST /replay/upload", b.requireBox(b.handleReplayUpload))
	mux.HandleFunc("POST /shot/record", b.requireBox(b.handleShotRecord))
	// psbx-mark: records a self-test step from inside the box; loopback only, no token (recsteps.go)
	mux.HandleFunc("POST /shot/record/step", b.handleRecordStep)
	mux.HandleFunc("POST /capture/upload", b.requireBox(b.handleCaptureUpload))
	mux.HandleFunc("POST /takeover/end", b.requireBox(b.handleTakeoverEnd))
	mux.HandleFunc("POST /device/attach", b.requireBox(b.handleDeviceAttach))
	mux.HandleFunc("POST /device/detach", b.requireBox(b.handleDeviceDetach))
	mux.HandleFunc("GET /device/state", b.requireBox(b.handleDeviceState))
	mux.HandleFunc("POST /device/reconnect", b.requireBox(b.handleDeviceReconnect))
	mux.HandleFunc("POST /device/restart", b.requireBox(b.handleDeviceRestart))
	b.mountTakeover(mux)
	return mux
}

func (b *Box) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, b.Health())
}

func (b *Box) handleClaim(w http.ResponseWriter, r *http.Request) {
	var req ClaimRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	h, err := b.Claim(req)
	if err != nil {
		var ce *ClaimError
		if errors.As(err, &ce) {
			writeErr(w, ce.Status, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, h)
}

func (b *Box) handleShutdown(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength != 0 {
		_ = decodeJSON(r, &req)
	}
	if req.Reason == "" {
		req.Reason = "requested by control"
	}
	go b.Shutdown(req.Reason)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": StateStopping})
}

func (b *Box) handleRegistry(w http.ResponseWriter, r *http.Request) {
	var req RegistryLogin
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.Server == "" || req.Username == "" || req.Password == "" {
		writeErr(w, http.StatusBadRequest, errors.New("server, username and password are required"))
		return
	}
	if err := b.deps.DockerLogin(req.Server, req.Username, req.Password); err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "server": req.Server})
}

// requireReady refuses states that cannot be operated (409). A person on the screen (takeover) does not block: the agent is never blocked by whether a person is watching.
func (b *Box) requireReady(w http.ResponseWriter) bool {
	switch st := b.State(); st {
	case StateReady, StateTakeover:
		return true
	default:
		writeJSON(w, http.StatusConflict, map[string]any{"error": "the box is " + string(st) + " and cannot be operated", "state": st})
		return false
	}
}

func (b *Box) handleExec(w http.ResponseWriter, r *http.Request) {
	if !b.requireReady(w) {
		return
	}
	var req ExecRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// control sends this header for commands a person issued from the app; they are not recorded.
	// readOnly foreground commands get no DISPLAY and are not recorded.
	human := r.Header.Get("X-Psbx-Human") == "1"
	if req.ReadOnly && req.Background {
		writeErr(w, http.StatusBadRequest, errors.New("readOnly is for foreground commands"))
		return
	}
	if strings.TrimSpace(req.Cmd) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("cmd required"))
		return
	}
	for k := range req.Env {
		if !envNameRe.MatchString(k) {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("env name %q is not a valid environment variable name", k))
			return
		}
	}
	if !ValidExecUser(req.User) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("user must be root or %s", ExecUserTester))
		return
	}
	if req.ID != "" {
		if !ValidExecID(req.ID) {
			writeErr(w, http.StatusBadRequest, errors.New("id must be 6 to 32 lowercase letters and digits"))
			return
		}
		if b.procs.Known(req.ID) {
			writeErr(w, http.StatusConflict, fmt.Errorf("id %s is already used by another command", req.ID))
			return
		}
	}
	if req.ReadyLog != "" {
		if _, err := regexp.Compile(req.ReadyLog); err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("readyLog is not a valid regular expression: %v", err))
			return
		}
	}
	if req.ReadyPort < 0 || req.ReadyPort > 65535 {
		writeErr(w, http.StatusBadRequest, errors.New("readyPort must be 1 to 65535"))
		return
	}
	b.touch()
	if req.Background {
		res, err := b.procs.Start(req)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}
	started := time.Now()
	// A foreground command with an id does not end with the caller's connection: if the connection drops on the way (adapter, client timeout), the command runs until it finishes or hits timeoutSec,
	// and the result stays in /work/.sbx/logs/<id>.result.json for GET /procs/{id}. Commands without an id end with the connection.
	ctx := r.Context()
	if req.ID != "" {
		ctx = context.WithoutCancel(ctx)
	}
	// Commands a person runs during takeover are not recorded: that is the person operating, not a step to show them. readOnly commands do not touch the screen and are not recorded either.
	if !req.Capture || human || req.ReadOnly || (!b.cfg.Display && !b.AttachedScreen().ok()) {
		res := b.procs.Exec(ctx, req)
		res.PrivateEndpointErrors = b.privateFailuresSince(started)
		writeJSON(w, http.StatusOK, res)
		return
	}
	c := b.startStepCapture()
	res := b.procs.Exec(ctx, req)
	res.PrivateEndpointErrors = b.privateFailuresSince(started)
	res.Capture = c.finish()
	writeJSON(w, http.StatusOK, res)
}

// privateFailuresSince is the connections to environment addresses and links that failed after since (see PrivateNet.FailuresSince).
func (b *Box) privateFailuresSince(since time.Time) []PrivateFailure {
	if b.private == nil {
		return nil
	}
	return b.private.FailuresSince(since)
}

// handleProcs lists background commands. tail is how many bytes of logTail each entry gets: 16 KB when absent, -1 for no logTail
// (a listing usually only needs to know what is still running, and a hundred 16 KB tails would swamp the caller's response).
// Each running entry has cpu; foreground is the foreground commands running now (with a shared box you can see what other conversations run and how much CPU they use).
// Listing counts as using the box: an agent waiting on a long job with nothing but sandbox_procs must not be treated as idle.
func (b *Box) handleProcs(w http.ResponseWriter, r *http.Request) {
	b.touch()
	tail, _ := strconv.Atoi(r.URL.Query().Get("tail"))
	cpu := groupCPU()
	writeJSON(w, http.StatusOK, map[string]any{
		"procs":      b.procs.withCPU(b.procs.List(tail), cpu),
		"foreground": b.procs.withCPU(b.procs.Foreground(), cpu),
	})
}

// handleProc looks up one command: a background bgId, or a foreground command's execId (still running, or the result it left).
// readyPort/readyLog are readiness conditions given only by sandbox_procs wait: they are set on this background command and used from then on.
func (b *Box) handleProc(w http.ResponseWriter, r *http.Request) {
	b.touch()
	q := r.URL.Query()
	tail, _ := strconv.Atoi(q.Get("tail"))
	id := r.PathValue("id")
	if port, logRe := q.Get("readyPort"), q.Get("readyLog"); port != "" || logRe != "" {
		n, _ := strconv.Atoi(port)
		if n < 0 || n > 65535 {
			writeErr(w, http.StatusBadRequest, errors.New("readyPort must be 1 to 65535"))
			return
		}
		var re *regexp.Regexp
		if logRe != "" {
			var err error
			if re, err = regexp.Compile(logRe); err != nil {
				writeErr(w, http.StatusBadRequest, fmt.Errorf("readyLog is not a valid regular expression: %v", err))
				return
			}
		}
		b.procs.SetReady(id, n, re)
	}
	st, ok := b.procs.StatusWithSteps(id, tail)
	if !ok {
		writeErr(w, http.StatusNotFound, errors.New("bgId not found"))
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (b *Box) handleProcKill(w http.ResponseWriter, r *http.Request) {
	b.touch()
	if !b.procs.Kill(r.PathValue("id")) {
		writeErr(w, http.StatusNotFound, errors.New("bgId not found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"killed": true})
}

type wireRequest struct {
	Service string      `json:"service"`
	Mode    ServiceMode `json:"mode"`
	// Port > 0 means "declare one more service", not switching an existing service; TargetPort is the port it actually listens on in the box.
	Port       int `json:"port,omitempty"`
	TargetPort int `json:"targetPort,omitempty"`
	// TakeOver goes with Port: when name:port is a link or an environment address it is replaced by the service in the box (same address), see Box.TakeOver.
	TakeOver bool `json:"takeOver,omitempty"`
	// ScenePaths, when given (even empty), sets the scene URL paths that go to externalBaseUrl and leaves services alone.
	ScenePaths []string `json:"scenePaths,omitempty"`
	SetPaths   bool     `json:"setScenePaths,omitempty"`
	// Web, when given, marks (true) or unmarks (false) this service as web: marked services get their own scene URL (feature web-mark).
	// With only service and web (no mode, no port) only that changes and routing stays; together with mode or port, that is done first and then the mark.
	Web *bool `json:"web,omitempty"`
}

func (b *Box) handleWire(w http.ResponseWriter, r *http.Request) {
	if !b.requireReady(w) {
		return
	}
	var req wireRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var table WiringTable
	var err error
	if req.SetPaths {
		b.mu.Lock()
		wiring := b.wiring
		b.mu.Unlock()
		if wiring == nil {
			writeErr(w, http.StatusServiceUnavailable, errors.New("the box is not ready yet"))
			return
		}
		if _, err := wiring.SetScenePaths(req.ScenePaths); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "wiring": wiring.Table()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"wiring": wiring.Table(), "dns": b.dns.Entries()})
		return
	}
	webOnly := req.Web != nil && req.Mode == "" && req.Port == 0 && req.TargetPort == 0
	if webOnly {
		table, err = b.SetWeb(req.Service, *req.Web)
	} else if req.Port > 0 && req.TakeOver {
		table, err = b.TakeOver(ServiceSpec{Name: req.Service, Port: req.Port, TargetPort: req.TargetPort})
	} else if req.Port > 0 {
		table, err = b.AddService(ServiceSpec{Name: req.Service, Port: req.Port, TargetPort: req.TargetPort})
	} else if req.TargetPort > 0 {
		err = errors.New("targetPort goes with port: pass both to declare a service, or neither to switch its mode")
	} else {
		table, err = b.Wire(req.Service, req.Mode)
	}
	if err == nil && req.Web != nil && !webOnly {
		table, err = b.SetWeb(req.Service, *req.Web)
	}
	if err != nil {
		status := http.StatusBadRequest
		switch {
		case errors.Is(err, ErrUnknownService):
			status = http.StatusNotFound
		case errors.Is(err, ErrApplyRoutes):
			status = http.StatusInternalServerError
		}
		writeJSON(w, status, map[string]any{"error": err.Error(), "wiring": table})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"wiring": table, "dns": b.dns.Entries()})
}

func (b *Box) handleSecrets(w http.ResponseWriter, r *http.Request) {
	if !b.requireReady(w) {
		return
	}
	var req struct {
		Secrets map[string]string `json:"secrets"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	names, err := b.AddSecrets(req.Secrets)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"secrets": names})
}

// handleEndpoints adds private addresses to a running box (sandbox_wire adding a link). body {endpoints: [{host, port}]}.
func (b *Box) handleEndpoints(w http.ResponseWriter, r *http.Request) {
	if !b.requireReady(w) {
		return
	}
	var req struct {
		Endpoints []PrivateEndpoint `json:"endpoints"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	st, err := b.AddEndpoints(req.Endpoints)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, ErrApplyRoutes) {
			status = http.StatusInternalServerError
		}
		writeErr(w, status, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"privateEndpoints": st, "dns": b.dns.Entries()})
}

func (b *Box) handleWireList(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	wiring := b.wiring
	b.mu.Unlock()
	if wiring == nil {
		writeErr(w, http.StatusConflict, errNotClaimed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"wiring": wiring.Table(), "dns": b.dns.Entries()})
}

type shotRequest struct {
	Target    string `json:"target"`
	URL       string `json:"url"`
	UploadURL string `json:"uploadUrl"`
	// Width, Height: the shot size for target=url (0 means the virtual screen's size on that side); for target=tab the viewport to hold.
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
	// FullPage applies to target=url and tab only: capture the whole page, not just the viewport.
	FullPage bool `json:"fullPage,omitempty"`
	// URLs applies to target=url only: several URLs in one call (shots with the same settings share one browser process).
	// When set, URL is ignored; images go to /work/.sbx/shots and each path is returned.
	URLs []string `json:"urls,omitempty"`
	// DeviceScaleFactor, Mobile: phone emulation for target=url and tab (tab.go).
	DeviceScaleFactor float64 `json:"deviceScaleFactor,omitempty"`
	Mobile            bool    `json:"mobile,omitempty"`
	// WaitFor: what target=url and tab wait for before the shot, a CSS selector or an expression starting with js: (fullpage.go).
	WaitFor string `json:"waitFor,omitempty"`
	// StableMs: target=screen and window wait until the picture has not changed for this long (stable.go).
	StableMs int `json:"stableMs,omitempty"`
	// Tab, Port, Reset apply to target=tab only (tab.go).
	Tab   string `json:"tab,omitempty"`
	Port  int    `json:"port,omitempty"`
	Reset bool   `json:"reset,omitempty"`
}

// handleShot captures the screen, the topmost window (window), a URL (url) or an open tab (tab).
// With uploadUrl it PUTs the image and answers JSON, otherwise it answers the PNG; metadata (capture time, viewport, what it waited for) goes in X-Sbx-Shot.
// Every shot is also kept in /work/.sbx/shots (shotfile.go); the metadata's path points at it, so the agent can sandbox_pull it directly.
func (b *Box) handleShot(w http.ResponseWriter, r *http.Request) {
	var req shotRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if !b.requireReady(w) {
		return
	}
	b.touch()
	var png []byte
	var err error
	var info ShotInfo
	info.Takeover = b.State() == StateTakeover
	switch req.Target {
	case "", "screen":
		// With a phone attached, capture that phone: either it is not on the box's desktop at all (the iOS simulator runs on a Mac),
		// or it is only scrcpy's mirror, which captures as black when scrcpy is not running.
		if dev := b.AttachedScreen(); dev.ok() {
			if req.StableMs > 0 {
				st := waitDeviceStill(dev, req.StableMs)
				info.Stable = &st
			}
			png, err = deviceShot(dev)
			info.stamp(time.Now())
			break
		}
		if !b.displayReady() {
			writeErr(w, http.StatusServiceUnavailable, errors.New("the virtual display :99 is not running, so there is no screen to capture"))
			return
		}
		if req.StableMs > 0 {
			sw, sh := screenDims()
			var at time.Time
			png, at, info.Stable, err = grabArea(WindowGeometry{W: sw, H: sh}, req.StableMs)
			info.stamp(at)
			break
		}
		png, err = ScreenshotScreen()
		info.stamp(time.Now())
	case "window":
		if !b.displayReady() {
			writeErr(w, http.StatusServiceUnavailable, errors.New("the virtual display :99 is not running, so there is no screen to capture"))
			return
		}
		var ws WindowShot
		ws, err = ScreenshotWindow(req.StableMs)
		if err == nil {
			png, info.Stable, info.Windows = ws.PNG, ws.Stable, ws.Windows
			info.stamp(ws.At)
			g := ws.Geometry
			w.Header().Set("X-Sbx-Window", fmt.Sprintf("%d,%d,%d,%d", g.X, g.Y, g.W, g.H))
			if g != ws.Full {
				sw, sh := screenDims()
				info.Clipped = fmt.Sprintf("the window is %dx%d at %d,%d, larger than the %dx%d screen; this is the part on the screen", ws.Full.W, ws.Full.H, ws.Full.X, ws.Full.Y, sw, sh)
			}
		}
	case "url":
		// Several URLs at once: shots with the same settings share one browser process, are written to /work/.sbx/shots, and relative paths are returned.
		// One at a time would restart chromium every shot (six shots took five minutes), and a large batch of images would not fit in the conversation.
		if len(req.URLs) > 0 {
			files, err := b.shotURLs(req)
			if err != nil {
				writeErr(w, http.StatusBadGateway, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"files": files})
			return
		}
		var shot URLShot
		shot, err = ScreenshotURL(b.tmpDir(), req.urlShot(req.URL))
		png, info = shot.PNG, shot.Info
	case "tab":
		var shot URLShot
		shot, err = b.tabs.shot(TabShotRequest{Tab: req.Tab, Port: req.Port, Width: req.Width, Height: req.Height,
			DeviceScaleFactor: req.DeviceScaleFactor, Mobile: req.Mobile, Reset: req.Reset, FullPage: req.FullPage, WaitFor: req.WaitFor})
		png, info = shot.PNG, shot.Info
	default:
		writeErr(w, http.StatusBadRequest, errors.New("target must be screen, window, url or tab"))
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	if path, err := b.keepShot(req.Target, png); err == nil {
		info.Path = path
	} else {
		log.Printf("[shot] keep a copy in /work/.sbx/shots: %v", err)
	}
	if raw, err := json.Marshal(info); err == nil {
		// base64: tab titles and URLs may contain non-ASCII text, and headers only carry ASCII.
		w.Header().Set("X-Sbx-Shot", base64.StdEncoding.EncodeToString(raw))
	}
	if req.UploadURL == "" {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Content-Length", strconv.Itoa(len(png)))
		_, _ = w.Write(png)
		return
	}
	if err := PutPresignedBytes(r.Context(), req.UploadURL, "image/png", png); err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	sw, sh := screenDims()
	writeJSON(w, http.StatusOK, map[string]any{"uploaded": true, "bytes": len(png), "contentType": "image/png", "width": sw, "height": sh})
}

func (req shotRequest) urlShot(u string) URLShotRequest {
	return URLShotRequest{URL: u, Width: req.Width, Height: req.Height, FullPage: req.FullPage,
		DeviceScaleFactor: req.DeviceScaleFactor, Mobile: req.Mobile, WaitFor: req.WaitFor}
}

// shotURLs captures a batch of URLs, writing each to /work/.sbx/shots/<id>.png, and returns {url, path, bytes} (path relative to /work).
func (b *Box) shotURLs(req shotRequest) ([]map[string]any, error) {
	reqs := make([]URLShotRequest, 0, len(req.URLs))
	for _, u := range req.URLs {
		reqs = append(reqs, req.urlShot(u))
	}
	shots, err := ScreenshotURLs(b.tmpDir(), reqs)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(b.cfg.WorkDir, ".sbx", "shots")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(shots))
	for i, shot := range shots {
		path := filepath.Join(dir, newID()+".png")
		if err := os.WriteFile(path, shot.PNG, 0o644); err != nil {
			return nil, err
		}
		one := map[string]any{"url": req.URLs[i], "path": b.relWork(path), "bytes": len(shot.PNG), "capturedAt": shot.Info.CapturedAt}
		if shot.Info.Viewport != nil {
			one["viewport"] = shot.Info.Viewport
		}
		if shot.Info.WaitFor != nil && !shot.Info.WaitFor.Met {
			one["waitFor"] = shot.Info.WaitFor
		}
		if shot.Info.LoadError != "" {
			one["loadError"] = shot.Info.LoadError
		}
		if shot.Info.PageErrors != nil {
			one["pageErrors"] = shot.Info.PageErrors
		}
		out = append(out, one)
	}
	return out, nil
}

type recordRequest struct {
	Action    string `json:"action"`
	UploadURL string `json:"uploadUrl"`
	// Note is what the agent wrote at start about what this segment tests, returned as is on stop (recsteps.go).
	Note string `json:"note,omitempty"`
	// Target is what to record: screen (default) records all of :99; tab records only one page in the browser (tabrecord.go).
	// The fields below match the target=tab screenshot and are only read on start.
	Target            string  `json:"target,omitempty"`
	Tab               string  `json:"tab,omitempty"`
	Port              int     `json:"port,omitempty"`
	Width             int     `json:"width,omitempty"`
	Height            int     `json:"height,omitempty"`
	DeviceScaleFactor float64 `json:"deviceScaleFactor,omitempty"`
	Mobile            bool    `json:"mobile,omitempty"`
}

// handleShotRecord start begins recording :99 (target=tab records only that page); stop finishes, and with uploadUrl PUTs the mp4 and deletes the local file,
// otherwise leaves it in /work/.sbx/rec and returns the relative path. Steps marked with psbx-mark during recording come back on stop (steps); with uploadUrl each step carries the frame from the recording.
func (b *Box) handleShotRecord(w http.ResponseWriter, r *http.Request) {
	if !b.requireReady(w) {
		return
	}
	var req recordRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	b.touch()
	switch req.Action {
	case "start":
		path := b.recPath(fmt.Sprintf("rec-%d.mp4", b.now().Unix()))
		switch req.Target {
		case "tab":
			rec, err := startTabRecording(&b.tabs, b.recorder, path, TabShotRequest{Tab: req.Tab, Port: req.Port,
				Width: req.Width, Height: req.Height, DeviceScaleFactor: req.DeviceScaleFactor, Mobile: req.Mobile})
			if err != nil {
				status := http.StatusBadGateway
				if errors.Is(err, errAlreadyRecording) || errors.Is(err, errAlreadyRecordingTab) {
					status = http.StatusConflict
				}
				writeErr(w, status, err)
				return
			}
			b.recorder.SetNote(req.Note)
			writeJSON(w, http.StatusOK, map[string]any{"recording": true, "file": b.relWork(path),
				"width": rec.Width, "height": rec.Height, "viewport": rec.Viewport, "tab": rec.Tab})
			return
		case "", "screen":
		default:
			writeErr(w, http.StatusBadRequest, errors.New("record target must be screen or tab"))
			return
		}
		// With an iPhone attached, record the simulator itself; Android is mirrored on :99 by scrcpy, so record the desktop as usual.
		if dev := b.AttachedScreen(); dev.ok() && dev.platform == platformIOS {
			if err := b.recorder.StartIOS(path); err != nil {
				writeErr(w, http.StatusConflict, err)
				return
			}
			b.recorder.SetNote(req.Note)
			writeJSON(w, http.StatusOK, map[string]any{"recording": true, "file": b.relWork(path)})
			return
		}
		if !b.displayReady() {
			writeErr(w, http.StatusServiceUnavailable, errors.New("the virtual display :99 is not running, so there is nothing to record"))
			return
		}
		if err := b.recorder.Start(path); err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		b.recorder.SetNote(req.Note)
		writeJSON(w, http.StatusOK, map[string]any{"recording": true, "file": b.relWork(path)})
	case "stop":
		rec, err := b.recorder.StopRecording()
		if err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		out := map[string]any{"durationSec": rec.DurationSec, "contentType": "video/mp4"}
		if rec.Note != "" {
			out["note"] = rec.Note
		}
		if req.UploadURL == "" {
			out["file"] = b.relWork(rec.Path)
			if len(rec.Steps) > 0 {
				out["steps"] = recordedSteps(rec, false)
			}
			writeJSON(w, http.StatusOK, out)
			return
		}
		// Take the frames while the recording file still exists: it is deleted after upload
		steps := recordedSteps(rec, true)
		size, err := PutPresignedFile(r.Context(), req.UploadURL, "video/mp4", rec.Path)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err)
			return
		}
		removeFile(rec.Path)
		out["uploaded"], out["bytes"] = true, size
		if len(steps) > 0 {
			out["steps"] = steps
		}
		writeJSON(w, http.StatusOK, out)
	default:
		writeErr(w, http.StatusBadRequest, errors.New("action must be start or stop"))
	}
}

func (b *Box) handleTakeoverEnd(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	s := b.sessions
	b.mu.Unlock()
	if s != nil {
		s.EndAll()
	}
	// Once handed back it belongs to the AI: the screen goes back to 1280x800 at once, so the AI's next screenshots and clicks use the original size.
	b.restoreScreen("takeover ended")
	log.Printf("[boxd] takeover sessions ended by control")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "takeover": b.Health().Takeover})
}

func (b *Box) handleDeviceAttach(w http.ResponseWriter, r *http.Request) {
	var req DeviceAttachRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	res, err := b.AttachDevice(req)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (b *Box) handleDeviceDetach(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceID string `json:"deviceId"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := b.DetachDevice(req.DeviceID); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deviceId": req.DeviceID, "detached": true})
}

// handleDeviceState serves sandbox_device list: how the attached devices look from the box (feature device-state).
func (b *Box) handleDeviceState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"devices": b.DeviceStates()})
}

// handleDeviceReconnect reconnects an attached device (sandbox_device reconnect, feature device-state).
func (b *Box) handleDeviceReconnect(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceID string `json:"deviceId"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	res, err := b.ReconnectDevice(req.DeviceID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleDeviceRestart restarts an attached phone (sandbox_device restart, feature device-restart). Booting can take a few minutes.
func (b *Box) handleDeviceRestart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceID string `json:"deviceId"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	res, err := b.RestartDevice(req.DeviceID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
