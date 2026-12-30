package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/brand"
)

// wake.go — wakes a frozen box when a person opens it in a browser (an archived box too: control brings it back from its
// cold snapshot and the page says "restoring"), and keeps the waiting page up until the box is ready. Only page loads by a person count (address bar, link, reload): GET/HEAD with
// Sec-Fetch-Mode: navigate; older browsers without Sec-Fetch-Mode are judged by whether Accept includes text/html. Background
// fetch/XHR, images, scripts and WebSockets from an open tab don't wake it and still get 503 JSON: otherwise a forgotten tab
// polling every few seconds would wake the box right after it froze, and it would be billed forever.
// Waking calls control's POST /v1/internal/boxes/:id/wake (X-Internal-Token), at most once per box per edge task every 15
// seconds; other page loads in that window reuse the last result. The page returned to the browser is fixed content, with no
// Host or key in it.
// While the box isn't awake yet, the page says what it's waiting for and roughly how long (the reason control returns): the
// box still going to sleep, all hosts full, a new host starting, or the box moving hosts. Waiting for a new host and moving
// onto it can take about 10 minutes, which looks broken behind a bare "Waking this box…".

var (
	// ErrNoCredits is control answering 402: the account is out of credits and the box stays frozen.
	ErrNoCredits = errors.New("the account is out of credits")
	// ErrNoRoom is control answering 503 reason no_room: no host has room, and the pool is adding one.
	ErrNoRoom = errors.New("no host has room for the box")
	// ErrHostStarting is control answering 503 reason host_starting: a new host is booting, or getting ready for a box this size.
	ErrHostStarting = errors.New("a new host is starting for the box")
	// ErrFreezing is control answering 202 reason freezing: the box was just going to sleep, and is woken once its memory is saved.
	ErrFreezing = errors.New("the box is still going to sleep")
	// ErrMoving is control answering 202 reason moving: still thawing, the box is moving to another host.
	ErrMoving = errors.New("the box is moving to another host")
	// ErrRestoring is control answering 202 reason restoring: an archived box is being restored from its cold snapshot (cold boot).
	ErrRestoring = errors.New("the archived box is being restored")
	// ErrNoCapableHost is control answering 503 reason no_capable_host: the box needs something from its host (a fixed
	// egress IP, restoring from a cold snapshot) that hosts from the current image can't do either, so none is being added.
	ErrNoCapableHost = errors.New("no host can run the box")
)

// Waker wakes a frozen box; implemented by ControlWaker.
type Waker interface {
	Wake(ctx context.Context, boxID string) error
}

// ControlWaker calls control's internal endpoint.
type ControlWaker struct {
	baseURL string
	token   string
	http    *http.Client
}

func NewControlWaker(controlURL, token string) *ControlWaker {
	return &ControlWaker{baseURL: strings.TrimRight(controlURL, "/"), token: token, http: &http.Client{Timeout: 30 * time.Second}}
}

func (c *ControlWaker) Wake(ctx context.Context, boxID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/internal/boxes/"+url.PathEscape(boxID)+"/wake", nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Internal-Token", c.token)
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
	switch res.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusPaymentRequired:
		return ErrNoCredits
	}
	err = fmt.Errorf("control answered %d: %s", res.StatusCode, strings.TrimSpace(string(body)))
	var out struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(body, &out)
	switch {
	case res.StatusCode == http.StatusServiceUnavailable && out.Reason == boxes.WakeNoRoom:
		return fmt.Errorf("%w: %w", ErrNoRoom, err)
	case res.StatusCode == http.StatusServiceUnavailable && out.Reason == boxes.WakeHostStarting:
		return fmt.Errorf("%w: %w", ErrHostStarting, err)
	case res.StatusCode == http.StatusAccepted && out.Reason == boxes.WakeFreezing:
		return fmt.Errorf("%w: %w", ErrFreezing, err)
	case res.StatusCode == http.StatusAccepted && out.Reason == boxes.WakeMoving:
		return fmt.Errorf("%w: %w", ErrMoving, err)
	case res.StatusCode == http.StatusAccepted && out.Reason == boxes.WakeRestoring:
		return fmt.Errorf("%w: %w", ErrRestoring, err)
	case res.StatusCode == http.StatusServiceUnavailable && out.Reason == boxes.WakeNoCapableHost:
		return fmt.Errorf("%w: %w", ErrNoCapableHost, err)
	}
	return err
}

const (
	// wakeEvery: how often at most each edge task wakes the same box. wakeWait: how long to wait for control to thaw it
	// (control itself answers 202 with what the box is waiting for after 8 seconds, and keeps thawing).
	wakeEvery = 15 * time.Second
	wakeWait  = 10 * time.Second
)

// wakeState is the result of a wake, which picks the page to return.
type wakeState int

const (
	wakeWaking        wakeState = iota // woken, still resuming, or no reason given: the "waking" page
	wakeFreezing                       // still going to sleep, woken right after (control answered 202 reason freezing)
	wakeNoCredits                      // account out of credits (402)
	wakeNoRoom                         // all hosts full, the pool is adding one
	wakeHostStarting                   // a new host is starting
	wakeMoving                         // moving hosts (control answered 202 reason moving)
	wakeRestoring                      // archived box being restored from its cold snapshot (control answered 202 reason restoring)
	wakeNoCapableHost                  // no host can do what the box needs, and none is being added (control answered 503 reason no_capable_host)
)

// wakeNote is when this edge task last woke a box, and the result.
type wakeNote struct {
	at    time.Time
	state wakeState
}

// EnableWake makes frozen boxes wake when someone opens a page; call it before serving. Without it (an edge without
// CONTROL_INTERNAL_URL) frozen boxes always get 503 JSON.
func (e *Edge) EnableWake(w Waker) { e.waker = w }

// humanNavigation reports a person opening a page in a browser: GET/HEAD with Sec-Fetch-Mode navigate; without
// Sec-Fetch-Mode (older browsers), whether Accept includes text/html.
func humanNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if r.Header.Get("Upgrade") != "" {
		return false
	}
	if mode := r.Header.Get("Sec-Fetch-Mode"); mode != "" {
		return strings.EqualFold(mode, "navigate")
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

// wake asks control to thaw the box and returns the result. It calls at most once per box per wakeEvery and reuses the last
// result otherwise; while waiting on control, other page loads reuse the previous result if it is under a minute old, so
// during the minutes spent waiting for a new host the page doesn't flash back to "waking" every 15 seconds.
func (e *Edge) wake(ctx context.Context, id string) wakeState {
	now := e.now()
	e.mu.Lock()
	prev, ok := e.wakes[id]
	if ok && now.Sub(prev.at) < wakeEvery {
		e.mu.Unlock()
		return prev.state
	}
	if len(e.wakes) > 10000 {
		e.wakes = map[string]wakeNote{}
	}
	pending := wakeNote{at: now}
	if ok && now.Sub(prev.at) < time.Minute {
		pending.state = prev.state
	}
	e.wakes[id] = pending
	e.mu.Unlock()

	wctx, cancel := context.WithTimeout(ctx, wakeWait)
	err := e.waker.Wake(wctx, id)
	cancel()
	state := wakeWaking
	switch {
	case err == nil:
		// Thawed: drop the cache so a reload sees the ready box right away
		e.mu.Lock()
		delete(e.cache, id)
		e.mu.Unlock()
		e.logf("[edge] woke box=%s for a page load", id)
	case errors.Is(err, ErrNoCredits):
		state = wakeNoCredits
		e.logf("[edge] wake box=%s: out of credits, stays frozen", id)
	case errors.Is(err, ErrNoRoom):
		state = wakeNoRoom
	case errors.Is(err, ErrHostStarting):
		state = wakeHostStarting
	case errors.Is(err, ErrRestoring):
		state = wakeRestoring
	case errors.Is(err, ErrNoCapableHost):
		state = wakeNoCapableHost
	case errors.Is(err, ErrFreezing):
		state = wakeFreezing
	case errors.Is(err, ErrMoving):
		state = wakeMoving
	}
	if err != nil && state != wakeNoCredits {
		e.logf("[edge] wake box=%s: %v", id, err)
	}
	e.mu.Lock()
	if n, ok := e.wakes[id]; ok && n.at.Equal(now) {
		e.wakes[id] = wakeNote{at: now, state: state}
	}
	e.mu.Unlock()
	return state
}

// serveWaiting answers a person opening the page of a box that isn't up yet: ask control for it and, depending on the result,
// return the waking, going to sleep, hosts full, new host starting, moving or restoring page (503, reloading itself after a few seconds); out
// of credits returns 402 without reloading. A box already on its way back (claimed) is asked for too: control answers with
// what it is waiting for and doesn't start it twice.
func (e *Edge) serveWaiting(w http.ResponseWriter, r *http.Request, id string) {
	p := frozenPages[e.wake(r.Context(), id)]
	h := w.Header()
	sceneHeaders(h)
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	if p.refresh > 0 {
		h.Set("Retry-After", strconv.Itoa(p.refresh))
	}
	w.WriteHeader(p.code)
	_, _ = io.WriteString(w, p.body)
}

// serveEnded answers a person opening a stopped box's page (410): the box won't come back and the URL will never serve
// anything else. Usually a review link opened too late; a bare JSON error wouldn't tell them what happened or whom to ask.
func serveEnded(w http.ResponseWriter) {
	h := w.Header()
	sceneHeaders(h)
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusGone)
	_, _ = io.WriteString(w, endedPage)
}

// frozenPage is one frozen-box page: status code, seconds until it reloads itself (0: no reload), and body.
type frozenPage struct {
	code    int
	refresh int
	body    string
}

func newFrozenPage(code, refresh int, title, heading, text string) frozenPage {
	return frozenPage{code: code, refresh: refresh, body: statusPage(title, heading, text, refresh)}
}

// Pages for long waits reload every 5 seconds, which is enough (edge only asks control every 15 seconds) and doesn't keep
// flashing on phones. Durations as measured: the pool starts a new host within a minute, boot takes about 3 minutes, a host
// for the largest size is ready a few minutes later, and export plus import takes about 2 minutes 20 seconds.
var frozenPages = map[wakeState]frozenPage{
	wakeWaking: newFrozenPage(http.StatusServiceUnavailable, 3, "Waking this box", "Waking this box…",
		"This page reloads by itself in a few seconds."),
	wakeFreezing: newFrozenPage(http.StatusServiceUnavailable, 3, "Waking this box", "This box was just going to sleep…",
		"It had not been used for a while, so its state is being saved. That takes well under a minute, and then it wakes right away. "+
			"This page reloads by itself and opens the box when it is ready."),
	wakeNoCredits: newFrozenPage(http.StatusPaymentRequired, 0, "This box is paused", "This box is paused",
		"The account that owns it is out of credits, so the box stays paused. Add credits, then reload this page."),
	wakeNoRoom: newFrozenPage(http.StatusServiceUnavailable, 5, "Waiting for room for this box", "Waiting for room for this box…",
		"No machine has room for this box right now, so a new one is being added for it. Starting it takes about 3 minutes (a few more for a large box), "+
			"then moving the box onto it about 2 to 3 more: expect 5 to 10 minutes in all. This page reloads by itself and opens the box when it is ready."),
	wakeHostStarting: newFrozenPage(http.StatusServiceUnavailable, 5, "Starting a machine for this box", "Starting a new machine for this box…",
		"No machine had room for this box, so a new one is starting up. That takes about 3 minutes (a few more for a large box), "+
			"then moving the box onto it takes about 2 to 3 more. This page reloads by itself and opens the box when it is ready."),
	wakeMoving: newFrozenPage(http.StatusServiceUnavailable, 5, "Moving this box", "Moving this box to another machine…",
		"Its saved state is being copied from the machine it was paused on to one with room for it. "+
			"That takes about 2 to 3 minutes. This page reloads by itself and opens the box when it is ready."),
	// Nothing is being added; this waits for a new host image, so reloading every 30 seconds is enough
	wakeNoCapableHost: newFrozenPage(http.StatusServiceUnavailable, 30, "No machine can run this box", "No machine can run this box right now",
		"It needs something the current machines cannot do (such as its dedicated outgoing IP address), and new machines would not be able to either, "+
			"so none is being added until "+brand.Name+" fixes this. This page reloads by itself every 30 seconds and opens the box once a machine can take it."),
	wakeRestoring: newFrozenPage(http.StatusServiceUnavailable, 5, "Restoring this box", "Restoring this box…",
		"It was archived after a day without use, with its files kept. It is starting again from that copy, which takes about a minute or two, "+
			"and its servers start again after it. This page reloads by itself and opens the box when it is ready."),
}

// statusPage builds a fixed page (all arguments are the constants above, nothing from the request); with refresh > 0 it
// reloads itself after that many seconds.
func statusPage(title, heading, text string, refresh int) string {
	meta := ""
	if refresh > 0 {
		meta = `<meta http-equiv="refresh" content="` + strconv.Itoa(refresh) + `">`
	}
	return `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
` + meta + `<meta name="robots" content="noindex, nofollow"><title>` + title + `</title>` + pageStyle + `</head>
<body><main><h1>` + heading + `</h1><p>` + text + `</p></main></body></html>
`
}

const pageStyle = `<style>body{margin:0;min-height:100vh;display:grid;place-items:center;font:16px/1.5 system-ui,-apple-system,sans-serif;color:#1f2328;background:#f6f8fa}` +
	`main{max-width:32rem;padding:24px 16px;text-align:center}h1{font-size:1.4rem;margin:0 0 .5rem}p{margin:0}` +
	`@media (prefers-color-scheme:dark){body{color:#e6edf3;background:#0d1117}}</style>`

var endedPage = statusPage("This box has ended", "This box has ended",
	"The box behind this link was stopped, so what it was showing, a review included, is over and the link no longer opens anything. Ask whoever sent you this link for a new one.", 0)
