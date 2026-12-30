package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// relay.go — takeover relay and the pending-takeover feed; message format follows the app's docs/protocol.md.
// The app only talks to control, and control connects to the box with the claim token:
//   GET  /v1/boxes/{id}/screencast   WebSocket: first a hello (box, takeover, viewer count, screen size, press: whether the box understands press/release), then each binary message is one JPEG
//   GET  /v1/boxes/{id}/input        WebSocket; each text message is one input event JSON, passed to the box as-is; a single event can also be POSTed
//   GET  /v1/takeovers (WebSocket)   first message {type:"auth", token}, then a snapshot and takeover_* events, diffed every 2 seconds
// Identity: ?t=<takeover token> (issued by sandbox_takeover, 30 minutes) or a tenant identity (API key, app session) that owns the box.
// The moment a token connects to the screen, the takeover goes from waiting to active.
// WebSockets always upgrade first and authenticate after; failures tell the app via close code:
// 4401 bad identity, 4404 box missing or reclaimed, 4410 takeover expired, 4412 takeover returned.
// Control runs several tasks and a return request may land on a task other than the one holding the screen: every task's
// Sweep checks the database each second and closes its own connections once a takeover was returned or expired after
// they connected; "how many are watching" is also counted from the database (relay_viewers).

const (
	ScreenWidth  = 1280
	ScreenHeight = 800

	closeUnauthorized = 4401
	closeGone         = 4404
	closeExpired      = 4410
	closeReturned     = 4412
	// closeRestarting closes connections while draining for a deploy. The app reconnects on any non-terminal close code and lands on a new task.
	closeRestarting = websocket.CloseServiceRestart

	// relaySweep is how often to check the database (connections must close within 3 seconds of a return).
	relaySweep = time.Second
	// viewerFresh: a screen connection whose seen_at was not bumped within this long no longer counts as watching; viewerStale: rows older than this are deleted.
	viewerFresh = 5 * time.Second
	viewerStale = time.Minute
	// takeoverTouchEvery is how often to record that someone still has this takeover's screen open (takeovers.viewer_seen_at, used by TakeoverViewerGone to measure how long the person has been gone).
	takeoverTouchEvery = 15 * time.Second
)

type Relay struct {
	svc      *Service
	auth     Authenticator
	upgrader websocket.Upgrader
	// transcription turns speech into text (transcription.go); nil: not connected
	transcription Speech

	mu         sync.Mutex
	streams    map[int]*relayStream
	nextStream int
	// live holds the drain-close function of every WebSocket on this task (screencast, input, takeover feed); once draining, new connections are closed immediately.
	live     map[int]func()
	nextLive int
	draining bool
	// takeoverTouched is when Sweep last recorded takeovers.viewer_seen_at (read and written only by Sweep).
	takeoverTouched time.Time
}

// relayStream is one takeover relay connection (screen or input) on this task.
type relayStream struct {
	boxID string
	// reviewToken keeps a guest stream tied to the still-waiting review, including expiry.
	reviewToken string
	// closed is how many of this box's takeovers were already returned or expired before connecting; a larger number in the database means one ended while connected.
	closed int
	// viewer is the screen connection's id in relay_viewers; empty for input connections.
	viewer string
	close  func()
	fired  bool
}

func NewRelay(svc *Service, auth Authenticator, allowedOrigins []string) *Relay {
	origins := map[string]bool{}
	for _, o := range allowedOrigins {
		origins[strings.TrimRight(o, "/")] = true
	}
	return &Relay{
		svc:     svc,
		auth:    auth,
		streams: map[int]*relayStream{},
		live:    map[int]func(){},
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4 << 10,
			WriteBufferSize: 256 << 10,
			CheckOrigin: func(r *http.Request) bool {
				origin := r.Header.Get("Origin")
				return origin == "" || origins[strings.TrimRight(origin, "/")]
			},
		},
	}
}

// takeoverView is the takeover data sent to the app.
type takeoverView struct {
	ID          string `json:"id"`
	BoxID       string `json:"boxId"`
	Note        string `json:"note"`
	ReturnNote  string `json:"returnNote,omitempty"`
	ByHuman     bool   `json:"byHuman"`
	RequestedAt string `json:"requestedAt"`
	ExpiresAt   string `json:"expiresAt"`
	Status      string `json:"status"`
	TakeoverURL string `json:"takeoverUrl"`
	SceneURL    string `json:"sceneUrl"`
	Viewers     int    `json:"viewers"`
	TakenAt     string `json:"takenAt,omitempty"`
	ReturnedAt  string `json:"returnedAt,omitempty"`
	// Token is the takeover token inside takeoverUrl; AppLink is the app's deep link (parallelsandbox://box/<id>?t=<token>).
	Token   string `json:"token"`
	AppLink string `json:"appLink"`
}

// sceneKey is the box's scene URL key (Store.SceneKeys); empty for boxes opened before migration 048. lang is the account language (TakeoverLink).
func (r *Relay) takeoverView(t *Takeover, sceneKey string, viewers int, lang string) takeoverView {
	b := &Box{ID: t.BoxID, SceneKey: sceneKey}
	token := r.svc.TakeoverToken(t.BoxID, t)
	return takeoverView{
		ID: t.ID, BoxID: t.BoxID, Note: t.Note, ReturnNote: t.ReturnNote, ByHuman: t.ByHuman,
		RequestedAt: t.CreatedAt.UTC().Format(time.RFC3339), ExpiresAt: t.ExpiresAt.UTC().Format(time.RFC3339),
		Status: t.Status, TakeoverURL: withLang(r.svc.TakeoverURL(b, t), lang), SceneURL: r.svc.SceneURL(b), Viewers: viewers,
		Token: token, AppLink: "parallelsandbox://box/" + url.PathEscape(t.BoxID) + "?t=" + url.QueryEscape(token),
		TakenAt: fmtTime(t.TakenAt), ReturnedAt: fmtTime(t.ReturnedAt),
	}
}

// takeoverViews turns a batch of takeovers into app data; the viewer count is the number of screen connections to that box across all tasks.
func (r *Relay) takeoverViews(ctx context.Context, list []*Takeover) ([]takeoverView, error) {
	ids := make([]string, 0, len(list))
	for _, t := range list {
		ids = append(ids, t.BoxID)
	}
	viewers, err := r.svc.store.CountViewers(ctx, ids, viewerFresh)
	if err != nil {
		return nil, err
	}
	keys, err := r.svc.store.SceneKeys(ctx, ids)
	if err != nil {
		return nil, err
	}
	langs := map[string]string{}
	out := make([]takeoverView, 0, len(list))
	for _, t := range list {
		lang, ok := langs[t.TenantID]
		if !ok {
			lang = r.svc.tenantLanguage(ctx, t.TenantID)
			langs[t.TenantID] = lang
		}
		out = append(out, r.takeoverView(t, keys[t.BoxID], viewers[t.BoxID], lang))
	}
	return out, nil
}

func (r *Relay) openTakeoverView(ctx context.Context, boxID string) *takeoverView {
	t, err := r.svc.store.GetOpenTakeoverByBox(ctx, boxID)
	if err != nil {
		return nil
	}
	views, err := r.takeoverViews(ctx, []*Takeover{t})
	if err != nil {
		return nil
	}
	return &views[0]
}

func closeWith(conn *websocket.Conn, code int, reason string) {
	if len(reason) > 120 {
		reason = reason[:120]
	}
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
}

// takeoverCloseCode maps a takeover-token verification error to a close code.
func takeoverCloseCode(err error) int {
	var ue *UserError
	if errors.As(err, &ue) {
		switch {
		case ue.Status == http.StatusGone && strings.Contains(ue.Msg, TakeoverReturned):
			return closeReturned
		case ue.Status == http.StatusGone:
			return closeExpired
		}
	}
	return closeUnauthorized
}

// authorize is for POST: returns an operable box or writes the HTTP status on failure; with a token it also marks the takeover active.
func (r *Relay) authorize(c *gin.Context) *Box {
	ctx := c.Request.Context()
	b, err := r.svc.store.Get(ctx, c.Param("id"))
	if err != nil {
		WriteError(c, err)
		return nil
	}
	if token := c.Query("r"); token != "" {
		if _, _, err := r.svc.AuthorizeReviewAccessToken(ctx, b.ID, token); err != nil {
			WriteError(c, err)
			return nil
		}
	} else if token := c.Query("t"); token != "" {
		t, err := r.svc.AuthorizeTakeoverToken(ctx, b, token)
		if err != nil {
			WriteError(c, err)
			return nil
		}
		if err := r.svc.ActivateTakeover(ctx, t.ID); err != nil {
			log.Printf("[relay] activate takeover %s: %v", t.ID, err)
		}
	} else {
		p, err := r.auth.Authenticate(c.Request)
		if err != nil || p.TenantID != b.TenantID {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return nil
		}
		if t, err := r.svc.store.GetOpenTakeoverByBox(ctx, b.ID); err == nil {
			_ = r.svc.ActivateTakeover(ctx, t.ID)
		}
	}
	if err := r.svc.operable(b); err != nil {
		WriteError(c, err)
		return nil
	}
	return b
}

// authorizeWS is for an upgraded WebSocket: on failure it sends a close code and returns nil. It also returns how many
// takeovers of the box had ended at connect time (see relayStream.closed).
// Frozen boxes: read-only watching (list and box-page live thumbnails) is still refused and does not wake them; a person's
// takeover, review or use still gets the box back, and the caller wakes it (wakeForStream).
func (r *Relay) authorizeWS(c *gin.Context, conn *websocket.Conn) (*Box, int) {
	ctx := c.Request.Context()
	id := c.Param("id")
	// Count before authenticating: a return that happens after authentication is guaranteed to exceed this number.
	closed, err := r.svc.store.ClosedTakeovers(ctx, []string{id})
	if err != nil {
		log.Printf("[relay] closed takeovers of %s: %v", id, err)
		closeWith(conn, websocket.CloseInternalServerErr, "takeover lookup failed")
		return nil, 0
	}
	b, err := r.svc.store.Get(ctx, id)
	if err != nil {
		closeWith(conn, closeGone, "box not found")
		return nil, 0
	}
	watch := c.Query("watch") == "1" || c.Query("v") != ""
	switch {
	case c.Query("r") != "":
		if _, _, err := r.svc.AuthorizeReviewAccessToken(ctx, b.ID, c.Query("r")); err != nil {
			closeWith(conn, closeUnauthorized, "review access expired or unavailable")
			return nil, 0
		}
	case c.Query("v") != "":
		// View token: watch only, does not activate a takeover (the app's live thumbnails use this)
		if err := r.svc.signer.VerifyViewToken(b.ID, c.Query("v"), r.svc.now()); err != nil {
			closeWith(conn, closeUnauthorized, err.Error())
			return nil, 0
		}
	case c.Query("t") != "":
		t, err := r.svc.AuthorizeTakeoverToken(ctx, b, c.Query("t"))
		if err != nil {
			closeWith(conn, takeoverCloseCode(err), err.Error())
			return nil, 0
		}
		if err := r.svc.ActivateTakeover(ctx, t.ID); err != nil {
			log.Printf("[relay] activate takeover %s: %v", t.ID, err)
		}
	default:
		p, err := r.auth.Authenticate(c.Request)
		if err != nil || p.TenantID != b.TenantID {
			closeWith(conn, closeUnauthorized, "unauthorized")
			return nil, 0
		}
		// Read-only watching must not turn a waiting takeover into an active one
		if !watch {
			if t, err := r.svc.store.GetOpenTakeoverByBox(ctx, b.ID); err == nil {
				_ = r.svc.ActivateTakeover(ctx, t.ID)
			}
		}
	}
	// Frozen (including mid-freeze) or archived: wakeForStream wakes it (archived boxes come back from the cold snapshot) and reports progress on the connection
	if (b.Asleep() || b.Archived() || b.RestoringCold()) && !watch {
		return b, closed[id]
	}
	if err := r.svc.operable(b); err != nil {
		closeWith(conn, closeGone, err.Error())
		return nil, 0
	}
	return b, closed[id]
}

// wakeForStream waits on this connection for the box to wake when a person opens a takeover, review or use screen while the
// box is frozen (idle freeze), or was just woken and its frozen phone is still coming back.
// While waiting it sends {type: waking, phase, phone, doing} (WakeProgress) every two seconds so the app can say what it is waiting
// for; older apps ignore the message and keep showing "waking" after the handshake. If every host is full it retries after a
// while with the connection held open (the app need not reconnect). If the box cannot wake (out of credits, reclaimed) it
// sends {type: error} and closes with 4404 (the app stops reconnecting). The screen only opens once the phone is back: the
// box picks its screen source only when the stream opens, so opening early attaches the empty desktop and never switches
// to the phone afterward.
func (r *Relay) wakeForStream(ctx context.Context, w *wsWriter, b *Box) *Box {
	if p, err := r.svc.WakeProgress(ctx, b.ID); err == nil && p.Awake() {
		return b
	}
	if err := r.svc.store.SeePerson(ctx, b.ID); err != nil {
		log.Printf("[relay] person seen on %s: %v", b.ID, err)
	}
	progress := func(p WakeProgress) {
		_ = w.json(gin.H{"type": "waking", "status": p.Status, "phase": p.Phase, "phone": p.Phone, "doing": p.Doing, "restoring": p.Restoring})
	}
	for {
		fresh, err := r.svc.waitAwake(ctx, b, progress)
		if err == nil {
			return fresh
		}
		if ctx.Err() != nil {
			return nil
		}
		var we *ThawWaitError
		if errors.As(err, &we) {
			_ = w.json(gin.H{"type": "waking", "status": StatusFrozen, "phase": WakePhaseBox, "reason": we.Reason})
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(relayWakeRetry):
			}
			continue
		}
		code, msg := "gone", err.Error()
		var ue *UserError
		if errors.As(err, &ue) && ue.Status == http.StatusPaymentRequired {
			code = "no_credits"
		}
		log.Printf("[relay] wake %s for a person's stream: %v", b.ID, err)
		_ = w.json(gin.H{"type": "error", "code": code, "message": msg})
		w.close(closeGone, "box cannot wake")
		return nil
	}
}

// relayWakeRetry is how long a takeover screen connection waits before retrying a wake when every host is full (the pool adds hosts within a minute; boot takes about 3 minutes).
var relayWakeRetry = 15 * time.Second

// wsWriter lets the frame and pong goroutines share one connection.
type wsWriter struct {
	mu   sync.Mutex
	conn *websocket.Conn
}

func (w *wsWriter) json(v any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return w.conn.WriteJSON(v)
}

func (w *wsWriter) binary(b []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return w.conn.WriteMessage(websocket.BinaryMessage, b)
}

func (w *wsWriter) close(code int, reason string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	closeWith(w.conn, code, reason)
}

// readClient reads text messages from the app: answers ping with pong, ignores the rest, and cancels when the connection drops.
func readClient(conn *websocket.Conn, w *wsWriter, cancel context.CancelFunc) {
	defer cancel()
	conn.SetReadLimit(64 << 10)
	for {
		kind, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.TextMessage {
			continue
		}
		var m struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &m) == nil && m.Type == "ping" {
			_ = w.json(gin.H{"type": "pong"})
		}
	}
}

func (r *Relay) Screencast(c *gin.Context) {
	if !websocket.IsWebSocketUpgrade(c.Request) {
		c.JSON(http.StatusUpgradeRequired, gin.H{"error": "screencast is a WebSocket endpoint"})
		return
	}
	conn, err := r.upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	w := &wsWriter{conn: conn}
	b, closed := r.authorizeWS(c, conn)
	if b == nil {
		return
	}
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()
	// Start reading from the app right away: the person may close the page while we wait for the box, and without
	// reading we would never know; the request to the box would hang, the box would think someone is watching and
	// stay in takeover without freezing. (After the WebSocket upgrade, c.Request.Context() does not end when the peer drops.)
	go readClient(conn, w, cancel)
	opts := screencastOptionsFromQuery(c)
	if c.Query("v") != "" {
		opts.Watch = true
	}
	if !opts.Watch {
		// The box's screen is the phone: wake the frozen iPhone the person wants first; wakeForStream waits for it to attach (the app sees phase phone)
		r.svc.wantScreenPhone(ctx, b)
		if b = r.wakeForStream(ctx, w, b); b == nil {
			return
		}
		if err := r.svc.operable(b); err != nil {
			w.close(closeGone, err.Error())
			return
		}
	}
	// The person taking over needs to know whether the tapped element accepts text, so the phone keyboard opens and closes by itself. Read-only watching cannot type, so it is off.
	opts.IME = !opts.Watch
	takeover := r.openTakeoverView(ctx, b.ID)
	if c.Query("r") != "" {
		// A guest cannot exchange review access for a general takeover capability.
		takeover = nil
	}
	// The box's stream may not answer right away: on a fresh machine the first ffmpeg run reads a cold disk and the first
	// frame can take over ten seconds. Send the takeover data first so the person sees "return" immediately and can
	// return even if the work got done elsewhere.
	if err := w.json(gin.H{
		"type":     "status",
		"box":      gin.H{"id": b.ID, "status": b.Status, "sceneUrl": r.svc.SceneURL(b)},
		"takeover": takeover,
	}); err != nil {
		return
	}
	// Register while waiting for the box too: a return or deploy during this time must still close the connection and
	// cancel the request to the box. viewer is filled in only after it is added to relay_viewers (below); Sweep reads it under r.mu.
	stream := &relayStream{boxID: b.ID, closed: closed, reviewToken: c.Query("r"), close: func() {
		_ = w.json(gin.H{"type": "takeover_returned"})
		w.close(closeReturned, "takeover returned")
		cancel()
	}}
	defer r.registerStream(stream)()
	defer r.registerLive(func() {
		w.close(closeRestarting, "server restarting")
		cancel()
	})()
	// The source is not chosen here: the box knows whether a phone is attached and what it can send, and reports its
	// choice in the response headers. Forcing the h264 device path whenever a device exists would leave iPhone boxes
	// with no frames at all, because that path is adb and an iOS serial is a simulator UUID.
	upstream, err := r.svc.boxd.OpenScreencast(ctx, b, b.BoxToken, opts)
	if err != nil {
		if ctx.Err() != nil {
			// Returned, deployed or the page was closed while waiting: the close code for that reason was already sent
			return
		}
		log.Printf("[relay] screencast open %s: %v", b.ID, err)
		w.close(closeGone, "box screencast unavailable")
		return
	}
	defer upstream.Body.Close()
	_, params, err := mime.ParseMediaType(upstream.Header.Get("Content-Type"))
	if err != nil || params["boundary"] == "" {
		w.close(websocket.CloseInternalServerErr, "box screencast is not multipart")
		return
	}
	viewers := map[string]int{}
	viewer := ""
	if !opts.Watch {
		viewer = NewID()
		if err := r.svc.store.AddViewer(ctx, viewer, b.ID); err != nil {
			log.Printf("[relay] add viewer %s: %v", b.ID, err)
			w.close(websocket.CloseInternalServerErr, "viewer bookkeeping failed")
			return
		}
		r.mu.Lock()
		stream.viewer = viewer
		r.mu.Unlock()
		// Clear viewer under r.mu before deleting the row: Sweep's seen_at bump re-creates missing rows, and once
		// cleared it stops, so the deleted row is not re-created as one with nobody connected.
		defer func() {
			r.mu.Lock()
			stream.viewer = ""
			r.mu.Unlock()
			if err := r.svc.store.RemoveViewer(context.WithoutCancel(ctx), viewer); err != nil {
				log.Printf("[relay] remove viewer %s: %v", b.ID, err)
			}
		}()
		_ = r.svc.store.Touch(ctx, b.ID)
		counted, err := r.svc.store.CountViewers(ctx, []string{b.ID}, viewerFresh)
		if err != nil {
			log.Printf("[relay] count viewers %s: %v", b.ID, err)
			w.close(websocket.CloseInternalServerErr, "viewer bookkeeping failed")
			return
		}
		viewers = counted
	}
	if err := w.json(gin.H{
		"type":     "hello",
		"box":      gin.H{"id": b.ID, "status": b.Status, "sceneUrl": r.svc.SceneURL(b)},
		"takeover": takeover,
		"viewers":  viewers[b.ID],
		"watch":    opts.Watch,
		"screen":   gin.H{"width": ScreenWidth, "height": ScreenHeight},
		"codec":    codecName(upstream.Header.Get("X-Sbx-Codec")),
		"source":   sourceName(upstream.Header.Get("X-Sbx-Source")),
		"press":    slices.Contains(b.BoxdFeatures, FeatureInputPress),
	}); err != nil {
		return
	}
	// Read each part by its Content-Length and forward each frame as soon as it is complete (see sbxframe.go).
	frames := newFrameReader(upstream.Body, params["boundary"])
	for {
		frame, contentType, err := frames.next(8 << 20)
		if err != nil {
			if !errors.Is(err, io.EOF) && ctx.Err() == nil {
				log.Printf("[relay] screencast %s: %v", b.ID, err)
			}
			if ctx.Err() == nil {
				r.endOfStream(ctx, w, b)
			}
			return
		}
		if mt, _, _ := mime.ParseMediaType(contentType); mt == "application/json" {
			if err := relayBoxState(w, frame); err != nil {
				return
			}
			continue
		}
		if err := w.binary(frame); err != nil {
			return
		}
	}
}

// relayBoxState forwards box state embedded in the screen stream to the app (text messages; frames are binary).
// The box runs someone else's code, so its content is not copied verbatim: only known types are forwarded, rebuilt in this format.
func relayBoxState(w *wsWriter, raw []byte) error {
	var m struct {
		Type     string `json:"type"`
		Editable bool   `json:"editable"`
	}
	if json.Unmarshal(raw, &m) != nil || m.Type != "ime" {
		return nil
	}
	return w.json(gin.H{"type": "ime", "editable": m.Editable})
}

// registerStream records a relay connection on this task; the returned function unregisters it when the connection ends.
func (r *Relay) registerStream(s *relayStream) func() {
	r.mu.Lock()
	r.nextStream++
	id := r.nextStream
	r.streams[id] = s
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		delete(r.streams, id)
		r.mu.Unlock()
	}
}

// registerLive records a WebSocket's drain-close function; the returned function unregisters it when the connection ends. If already draining, it closes immediately.
func (r *Relay) registerLive(closeFn func()) func() {
	r.mu.Lock()
	if r.draining {
		r.mu.Unlock()
		closeFn()
		return func() {}
	}
	r.nextLive++
	id := r.nextLive
	r.live[id] = closeFn
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		delete(r.live, id)
		r.mu.Unlock()
	}
}

// Drain closes every WebSocket on this task and returns how many. Called during a deploy after the old task leaves the ALB, so apps reconnect to the new task.
func (r *Relay) Drain() int {
	r.mu.Lock()
	r.draining = true
	closers := make([]func(), 0, len(r.live))
	for _, c := range r.live {
		closers = append(closers, c)
	}
	r.mu.Unlock()
	for _, c := range closers {
		c()
	}
	return len(closers)
}

// Run calls Sweep every relaySweep until ctx ends. Every control task must run it; it only handles its own connections.
func (r *Relay) Run(ctx context.Context) {
	t := time.NewTicker(relaySweep)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := r.Sweep(ctx); err != nil {
				log.Printf("[relay] sweep: %v", err)
			}
		}
	}
}

// Sweep bumps seen_at for this task's screen connections (re-creating rows another task deleted as stale); closes every
// connection whose box had a takeover returned or expired after it connected (whichever task received the return); and
// deletes screen connection rows left by killed tasks.
// Closing is required: the relay connects with the boxToken, so boxd cannot tell which takeover a stream belongs to and
// never ends it; left open, the box always has a watcher, stays in takeover and never freezes.
func (r *Relay) Sweep(ctx context.Context) error {
	store := r.svc.store
	var errs []error
	// Recheck live guest streams as well as new handshakes; review completion revokes them.
	r.mu.Lock()
	guests := []*relayStream{}
	for _, s := range r.streams {
		if s.reviewToken != "" && !s.fired {
			guests = append(guests, s)
		}
	}
	r.mu.Unlock()
	for _, s := range guests {
		if _, _, err := r.svc.AuthorizeReviewAccessToken(ctx, s.boxID, s.reviewToken); err != nil {
			r.mu.Lock()
			fire := !s.fired
			s.fired = true
			r.mu.Unlock()
			if fire {
				go s.close()
			}
		}
	}
	// Bumping seen_at re-creates missing rows, so do it under r.mu: a closing connection clears viewer under r.mu before
	// deleting its row (Screencast's defer), so any re-creation finishes first and a just-closed connection is not re-created as an orphan row.
	r.mu.Lock()
	viewers := map[string]string{}
	boxes := map[string]bool{}
	for _, s := range r.streams {
		boxes[s.boxID] = true
		if s.viewer != "" {
			viewers[s.viewer] = s.boxID
		}
	}
	errs = append(errs, store.TouchViewers(ctx, viewers))
	r.mu.Unlock()
	if len(viewers) > 0 && time.Since(r.takeoverTouched) >= takeoverTouchEvery {
		viewed := make([]string, 0, len(viewers))
		for _, boxID := range viewers {
			viewed = append(viewed, boxID)
		}
		errs = append(errs, store.TouchTakeoverViewers(ctx, viewed))
		r.takeoverTouched = time.Now()
	}
	if len(boxes) > 0 {
		ids := make([]string, 0, len(boxes))
		for id := range boxes {
			ids = append(ids, id)
		}
		closed, err := store.ClosedTakeovers(ctx, ids)
		if err != nil {
			errs = append(errs, err)
		} else {
			var fire []func()
			r.mu.Lock()
			for _, s := range r.streams {
				if !s.fired && closed[s.boxID] > s.closed {
					s.fired = true
					fire = append(fire, s.close)
				}
			}
			r.mu.Unlock()
			// Close each separately: a screen connection sends takeover_returned first, and a slow peer would block on the write and hold up the others.
			for _, fn := range fire {
				go fn()
			}
		}
	}
	errs = append(errs, store.DeleteStaleViewers(ctx, viewerStale))
	return errors.Join(errs...)
}

// endOfStream tells the app why the box's stream ended: takeover returned (4412), box frozen (box_frozen), box stopped (box_stopped), or a plain disconnect.
func (r *Relay) endOfStream(ctx context.Context, w *wsWriter, b *Box) {
	cur, err := r.svc.store.Get(ctx, b.ID)
	if err == nil && cur.Asleep() {
		_ = w.json(gin.H{"type": "box_frozen"})
		w.close(websocket.CloseNormalClosure, "box frozen")
		return
	}
	if err == nil && !Operable(cur.Status) {
		_ = w.json(gin.H{"type": "box_stopped"})
		w.close(websocket.CloseNormalClosure, "box stopped")
		return
	}
	if list, err := r.svc.store.ListTakeovers(ctx, b.TenantID); err == nil {
		for _, t := range list {
			if t.BoxID == b.ID && t.Status == TakeoverReturned && t.ReturnedAt != nil && time.Since(*t.ReturnedAt) < 2*time.Minute {
				_ = w.json(gin.H{"type": "takeover_returned", "takeoverId": t.ID})
				w.close(closeReturned, "takeover returned")
				return
			}
		}
	}
	w.close(websocket.CloseNormalClosure, "box stream ended")
}

func (r *Relay) Input(c *gin.Context) {
	ctx := c.Request.Context()
	reviewToken := c.Query("r")
	if !websocket.IsWebSocketUpgrade(c.Request) {
		if c.Request.Method != http.MethodPost {
			c.JSON(http.StatusUpgradeRequired, gin.H{"error": "input takes a WebSocket or a POST with one event"})
			return
		}
		b := r.authorize(c)
		if b == nil {
			return
		}
		raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 64<<10))
		if err != nil || !json.Valid(raw) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "body must be one JSON input event"})
			return
		}
		if err := r.svc.boxd.Input(ctx, b, b.BoxToken, raw, ""); err != nil {
			WriteError(c, r.svc.mapBoxdError(ctx, b, err))
			return
		}
		_ = r.svc.store.Touch(ctx, b.ID)
		c.Status(http.StatusNoContent)
		return
	}
	conn, err := r.upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	b, closed := r.authorizeWS(c, conn)
	if b == nil {
		return
	}
	if b.Asleep() {
		// The screen connection is waking it: ask the app to reconnect later (1013 is not terminal, the app backs off and retries) and attach once awake.
		closeWith(conn, websocket.CloseTryAgainLater, "box is waking up")
		return
	}
	conn.SetReadLimit(64 << 10)
	// Close this one on return too, or the person's keyboard and mouse would still reach the box after returning it.
	defer r.registerStream(&relayStream{boxID: b.ID, closed: closed, reviewToken: reviewToken, close: func() {
		closeWith(conn, closeReturned, "takeover returned")
		_ = conn.Close()
	}})()
	defer r.registerLive(func() {
		closeWith(conn, closeRestarting, "server restarting")
		_ = conn.Close()
	})()
	devs, _ := r.svc.store.ListDevicesForBox(ctx, b.ID)
	queue := newRelayInputQueue(len(devs) > 0)
	inputCtx, cancelInput := context.WithCancel(ctx)
	senderDone := make(chan struct{})
	go func() {
		defer close(senderDone)
		lastTouch := time.Time{}
		for {
			raw, ok := queue.pop(inputCtx)
			if !ok {
				return
			}
			ictx, cancel := context.WithTimeout(inputCtx, 5*time.Second)
			if token := reviewToken; token != "" {
				if _, _, err := r.svc.AuthorizeReviewAccessToken(ictx, b.ID, token); err != nil {
					cancel()
					closeWith(conn, closeUnauthorized, "review access expired or unavailable")
					_ = conn.Close()
					return
				}
			}
			err := r.svc.boxd.Input(ictx, b, b.BoxToken, raw, "")
			cancel()
			if err != nil {
				var be *BoxdError
				if errors.As(err, &be) && be.Status == http.StatusUnauthorized {
					closeWith(conn, closeUnauthorized, "box rejected the session")
					_ = conn.Close()
					return
				}
				if inputCtx.Err() != nil {
					return
				}
				log.Printf("[relay] input %s: %v", b.ID, err)
				continue
			}
			if time.Since(lastTouch) > 15*time.Second {
				lastTouch = time.Now()
				_ = r.svc.store.Touch(inputCtx, b.ID)
			}
		}
	}()
	defer func() { cancelInput(); <-senderDone }()
	// Keep draining the socket while a native gesture runs. Otherwise input floods
	// accumulate in TCP and even a later tap has to wait for every old swipe.
	for {
		kind, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.TextMessage || !json.Valid(raw) {
			continue
		}
		var m struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &m) == nil && m.Type == "ping" {
			_ = conn.WriteJSON(gin.H{"type": "pong"})
			continue
		}
		if !queue.push(raw) {
			closeWith(conn, websocket.CloseTryAgainLater, "input queue is full")
			return
		}
	}
}

// TakeoverFeed pushes the pending-takeover list: the first message is {type:"auth", token} (app session or API key);
// once accepted it sends a snapshot, then diffs every 2 seconds and sends takeover_requested, takeover_updated, takeover_returned, takeover_expired.
func (r *Relay) TakeoverFeed(c *gin.Context) {
	conn, err := r.upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetReadLimit(64 << 10)
	w := &wsWriter{conn: conn}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, raw, err := conn.ReadMessage()
	if err != nil {
		w.close(closeUnauthorized, "auth timeout")
		return
	}
	var first struct {
		Type  string `json:"type"`
		Token string `json:"token"`
	}
	if json.Unmarshal(raw, &first) != nil || first.Type != "auth" || first.Token == "" {
		_ = w.json(gin.H{"type": "error", "code": "unauthorized"})
		w.close(closeUnauthorized, "first message must be auth")
		return
	}
	req := c.Request.Clone(c.Request.Context())
	req.Header.Set("Authorization", "Bearer "+first.Token)
	p, err := r.auth.Authenticate(req)
	if err != nil {
		_ = w.json(gin.H{"type": "error", "code": "unauthorized"})
		w.close(closeUnauthorized, "unauthorized")
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()
	go readClient(conn, w, cancel)
	defer r.registerLive(func() {
		w.close(closeRestarting, "server restarting")
		cancel()
	})()

	load := func() (map[string]takeoverView, []takeoverView, error) {
		list, err := r.svc.store.ListOpenTakeovers(ctx, p.TenantID)
		if err != nil {
			return nil, nil, err
		}
		views, err := r.takeoverViews(ctx, list)
		if err != nil {
			return nil, nil, err
		}
		byID := make(map[string]takeoverView, len(views))
		for _, v := range views {
			byID[v.ID] = v
		}
		return byID, views, nil
	}
	known, views, err := load()
	if err != nil {
		w.close(websocket.CloseInternalServerErr, "list failed")
		return
	}
	if err := w.json(gin.H{"type": "snapshot", "takeovers": views}); err != nil {
		return
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		cur, _, err := load()
		if err != nil {
			continue
		}
		for id, v := range cur {
			old, ok := known[id]
			switch {
			case !ok:
				err = w.json(gin.H{"type": "takeover_requested", "takeover": v})
			case old != v:
				err = w.json(gin.H{"type": "takeover_updated", "takeover": v})
			}
			if err != nil {
				return
			}
		}
		for id := range known {
			if _, ok := cur[id]; ok {
				continue
			}
			kind := "takeover_expired"
			if t, err := r.svc.store.GetTakeover(ctx, id); err == nil && t.Status == TakeoverReturned {
				kind = "takeover_returned"
			}
			if err := w.json(gin.H{"type": kind, "id": id}); err != nil {
				return
			}
		}
		known = cur
	}
}

// screencastOptionsFromQuery reads ?watch=1 (read-only), ?scale= (downscale factor) and ?fps=; boxd clamps the ranges again.
// screencastCodecFromQuery only accepts h264; anything else is an empty string and the box uses its default MJPEG.
// The box only sends H.264 when the client says it can decode it: older apps omit the parameter and still get JPEG.
// sourceName tells the app whether the stream shows the phone or the box's screen.
func sourceName(source string) string {
	if source == "device" {
		return "device"
	}
	return "screen"
}

// codecName tells the app the stream's actual encoding; unspecified means the box's default mjpeg.
func codecName(codec string) string {
	if codec == "h264" {
		return "h264"
	}
	return "mjpeg"
}

func screencastCodecFromQuery(raw string) string {
	if raw == "h264" {
		return "h264"
	}
	return ""
}

func screencastOptionsFromQuery(c *gin.Context) ScreencastOptions {
	opts := ScreencastOptions{Watch: c.Query("watch") == "1", FPS: c.Query("fps"), Codec: screencastCodecFromQuery(c.Query("codec"))}
	if n, err := strconv.Atoi(c.Query("scale")); err == nil {
		opts.Scale = n
	}
	return opts
}
