package edge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/brand"
)

// fakeWaker counts wakes per box and returns the configured error. When hold is non-nil, Wake blocks until it is closed
// (control still thawing).
type fakeWaker struct {
	mu    sync.Mutex
	calls map[string]int
	err   error
	hold  chan struct{}
}

func (f *fakeWaker) Wake(ctx context.Context, id string) error {
	f.mu.Lock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[id]++
	hold := f.hold
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

func (f *fakeWaker) set(err error, hold chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err, f.hold = err, hold
}

func (f *fakeWaker) count(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[id]
}

const (
	frozenID   = "frozenbox001"
	stoppingID = "stoppingbox1"
	goneID     = "terminated01"
)

// frozenEdge starts an edge with one frozen box, one stopping and one terminated. A nil waker means this edge doesn't wake boxes.
func frozenEdge(t *testing.T, w Waker) (*clock, *testLog, string) {
	t.Helper()
	targets := map[string]boxes.EdgeTarget{
		frozenID:   {BoxID: frozenID, Status: boxes.StatusFrozen, PrivateIP: "10.9.9.9", SceneKey: sceneKey},
		stoppingID: {BoxID: stoppingID, Status: boxes.StatusStopping, PrivateIP: "10.9.9.9", SceneKey: sceneKey},
		goneID:     {BoxID: goneID, Status: boxes.StatusTerminated, SceneKey: sceneKey},
	}
	e := New(&fakeResolver{targets: targets}, "box.test", 80, false)
	clk := &clock{t: time.Unix(1_700_000_000, 0)}
	e.now = clk.now
	logged := &testLog{}
	e.logf = logged.logf
	if w != nil {
		e.EnableWake(w)
	}
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	return clk, logged, srv.URL
}

func send(t *testing.T, edgeURL, method, host, path string, header map[string]string) response {
	t.Helper()
	req, _ := http.NewRequest(method, edgeURL+path, nil)
	req.Host = host
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return response{code: resp.StatusCode, header: resp.Header, body: string(body)}
}

var (
	navigation  = map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document", "Accept": "text/html,application/xhtml+xml,*/*;q=0.8"}
	oldBrowser  = map[string]string{"Accept": "text/html,application/xhtml+xml,*/*;q=0.8"}
	frozenHost  = frozenID + "-" + sceneKey + ".box.test"
	servicePort = frozenID + "-" + sceneKey + "-3000.box.test"
)

func assertWakingPage(t *testing.T, what string, r response) {
	t.Helper()
	if r.code != http.StatusServiceUnavailable {
		t.Fatalf("%s: want 503, got %d %s", what, r.code, r.body)
	}
	if r.header.Get("Retry-After") != "3" || r.header.Get("Cache-Control") != "no-store" || !strings.HasPrefix(r.header.Get("Content-Type"), "text/html") {
		t.Fatalf("%s: headers %v", what, r.header)
	}
	assertSceneHeaders(t, what, r.header)
	for _, want := range []string{`<meta http-equiv="refresh" content="3">`, "Waking this box…", "This page reloads by itself"} {
		if !strings.Contains(r.body, want) {
			t.Fatalf("%s: page lacks %q:\n%s", what, want, r.body)
		}
	}
	assertNoEcho(t, what, r.body)
}

// Pages returned to the browser are fixed content: no Host, box id or key, and no external resources.
func assertNoEcho(t *testing.T, what, body string) {
	t.Helper()
	for _, leak := range []string{frozenID, sceneKey, "box.test", "http://", "https://", "src="} {
		if strings.Contains(body, leak) {
			t.Fatalf("%s: page contains %q:\n%s", what, leak, body)
		}
	}
}

// A person opening a frozen box's page: wake once and return the 503 "waking" page; opening it again within 15 seconds
// doesn't wake again, after that it does. Older browsers (no Sec-Fetch-Mode, Accept with text/html) and HEAD count too, as
// do URLs of other services in the box.
func TestNavigationWakesFrozenBoxOncePerWindow(t *testing.T) {
	w := &fakeWaker{}
	clk, logged, url := frozenEdge(t, w)

	assertWakingPage(t, "first page load", send(t, url, http.MethodGet, frozenHost, "/", navigation))
	if n := w.count(frozenID); n != 1 {
		t.Fatalf("first page load should wake once, woke %d", n)
	}
	assertWakingPage(t, "reload", send(t, url, http.MethodGet, frozenHost, "/dashboard", navigation))
	clk.add(14 * time.Second)
	assertWakingPage(t, "reload after 14s", send(t, url, http.MethodGet, servicePort, "/", navigation))
	if n := w.count(frozenID); n != 1 {
		t.Fatalf("at most one wake per box per 15 s, woke %d", n)
	}
	clk.add(2 * time.Second)
	assertWakingPage(t, "reload after 16s", send(t, url, http.MethodGet, frozenHost, "/", navigation))
	if n := w.count(frozenID); n != 2 {
		t.Fatalf("after 15 s the next page load wakes again, woke %d", n)
	}
	clk.add(16 * time.Second)
	assertWakingPage(t, "browser without Sec-Fetch-Mode", send(t, url, http.MethodGet, frozenHost, "/", oldBrowser))
	clk.add(16 * time.Second)
	head := send(t, url, http.MethodHead, frozenHost, "/", navigation)
	if head.code != http.StatusServiceUnavailable || head.header.Get("Retry-After") != "3" || head.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("HEAD navigation: %d %v", head.code, head.header)
	}
	if n := w.count(frozenID); n != 4 {
		t.Fatalf("old browsers and HEAD count as page loads, woke %d", n)
	}
	if !strings.Contains(logged.String(), "[edge] woke box="+frozenID+" for a page load") {
		t.Fatalf("wakes should be logged: %s", logged)
	}
}

// waitPage is one of the pages for a box not awake yet with minutes to wait: control says all hosts are full, a new host
// is starting, or the box is moving.
type waitPage struct {
	what    string
	err     error
	heading string
	wait    string // the sentence on the page saying how long to wait
}

var waitPages = []waitPage{
	{"no room", fmt.Errorf("%w: control answered 503: {}", ErrNoRoom), "Waiting for room for this box…", "expect 5 to 10 minutes"},
	{"host starting", fmt.Errorf("%w: control answered 503: {}", ErrHostStarting), "Starting a new machine for this box…", "takes about 3 minutes"},
	{"moving", fmt.Errorf("%w: control answered 202: {}", ErrMoving), "Moving this box to another machine…", "takes about 2 to 3 minutes"},
}

func assertWaitPage(t *testing.T, what string, r response, p waitPage) {
	t.Helper()
	if r.code != http.StatusServiceUnavailable {
		t.Fatalf("%s: want 503, got %d %s", what, r.code, r.body)
	}
	if r.header.Get("Retry-After") != "5" || r.header.Get("Cache-Control") != "no-store" || !strings.HasPrefix(r.header.Get("Content-Type"), "text/html") {
		t.Fatalf("%s: headers %v", what, r.header)
	}
	assertSceneHeaders(t, what, r.header)
	for _, want := range []string{`<meta http-equiv="refresh" content="5">`, p.heading, p.wait, "This page reloads by itself"} {
		if !strings.Contains(r.body, want) {
			t.Fatalf("%s: page lacks %q:\n%s", what, want, r.body)
		}
	}
	if strings.Contains(r.body, "Waking this box") {
		t.Fatalf("%s: the page should say what the box is waiting for, not just that it is waking:\n%s", what, r.body)
	}
	assertNoEcho(t, what, r.body)
}

// While the wake isn't done, the page says what it's waiting for and roughly how long (a bare "Waking this box…" for
// minutes looks broken): one page each for hosts full, new host starting and moving, reloading every 5 seconds; opening it
// again within 15 seconds reuses the same page without calling control.
func TestFrozenPageSaysWhatTheBoxIsWaitingFor(t *testing.T) {
	for _, p := range waitPages {
		w := &fakeWaker{err: p.err}
		clk, logged, url := frozenEdge(t, w)
		assertWaitPage(t, p.what, send(t, url, http.MethodGet, frozenHost, "/", navigation), p)
		clk.add(14 * time.Second)
		assertWaitPage(t, p.what+" reload", send(t, url, http.MethodGet, servicePort, "/", navigation), p)
		if n := w.count(frozenID); n != 1 {
			t.Fatalf("%s: one call per 15 s, woke %d", p.what, n)
		}
		if !strings.Contains(logged.String(), "wake box="+frozenID+": ") {
			t.Fatalf("%s: should be logged: %s", p.what, logged)
		}
	}
}

// The box needs something (a fixed egress IP) that hosts from the current image can't do either: the page says plainly that
// none is being added, reloads only every 30 seconds, and doesn't say "waking".
func TestFrozenPageSaysNoMachineCanRunTheBox(t *testing.T) {
	w := &fakeWaker{err: fmt.Errorf("%w: control answered 503: {}", ErrNoCapableHost)}
	_, _, url := frozenEdge(t, w)
	r := send(t, url, http.MethodGet, frozenHost, "/", navigation)
	if r.code != http.StatusServiceUnavailable || r.header.Get("Retry-After") != "30" || r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("want 503 reloading every 30 s: %d %v", r.code, r.header)
	}
	for _, want := range []string{`<meta http-equiv="refresh" content="30">`, "No machine can run this box right now", "none is being added until " + brand.Name + " fixes this"} {
		if !strings.Contains(r.body, want) {
			t.Fatalf("page lacks %q:\n%s", want, r.body)
		}
	}
	for _, wrong := range []string{"Waking this box", "a new one is being added"} {
		if strings.Contains(r.body, wrong) {
			t.Fatalf("page must not say %q:\n%s", wrong, r.body)
		}
	}
	assertSceneHeaders(t, "no capable host", r.header)
	assertNoEcho(t, "no capable host", r.body)
}

// Only a box that is moving is said to move: one still going to sleep has a page of its own, and one that is resuming, or whose
// wake has no answer within the edge's own wait, has the plain "waking" page. All of them reload themselves.
func TestFrozenPageSaysMovingOnlyWhenItMoves(t *testing.T) {
	for _, c := range []struct {
		what, heading string
		err           error
	}{
		{"still going to sleep", "This box was just going to sleep…", fmt.Errorf("%w: control answered 202: {}", ErrFreezing)},
		{"resuming", "Waking this box…", errors.New("control answered 202: {\"status\":\"frozen\",\"reason\":\"thawing\"}")},
		{"no answer yet", "Waking this box…", fmt.Errorf("Post \"http://control/v1/internal/boxes/x/wake\": %w", context.DeadlineExceeded)},
	} {
		_, _, url := frozenEdge(t, &fakeWaker{err: c.err})
		r := send(t, url, http.MethodGet, frozenHost, "/", navigation)
		if r.code != http.StatusServiceUnavailable || r.header.Get("Retry-After") != "3" || !strings.Contains(r.body, `<meta http-equiv="refresh" content="3">`) {
			t.Fatalf("%s: %d %v\n%s", c.what, r.code, r.header, r.body)
		}
		if !strings.Contains(r.body, c.heading) || strings.Contains(r.body, "another machine") {
			t.Fatalf("%s: the page should say %q and nothing about moving:\n%s", c.what, c.heading, r.body)
		}
		assertSceneHeaders(t, c.what, r.header)
		assertNoEcho(t, c.what, r.body)
	}
}

// Waiting all the way through: hosts full → new host starting → moving → woken (the "waking" page, cache dropped). While
// waiting on control, other page loads reuse the previous page instead of flashing back to "waking"; a previous result more
// than a minute old isn't reused.
func TestFrozenPageFollowsTheWake(t *testing.T) {
	w := &fakeWaker{err: waitPages[0].err}
	clk, _, url := frozenEdge(t, w)
	load := func() response { return send(t, url, http.MethodGet, frozenHost, "/", navigation) }
	assertWaitPage(t, "no room", load(), waitPages[0])

	clk.add(16 * time.Second)
	hold := make(chan struct{})
	w.set(waitPages[1].err, hold)
	slow := make(chan response, 1)
	go func() { slow <- load() }()
	for w.count(frozenID) < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	assertWaitPage(t, "while control is still answering", load(), waitPages[0])
	close(hold)
	assertWaitPage(t, "host starting", <-slow, waitPages[1])
	assertWaitPage(t, "host starting, reload", load(), waitPages[1])

	clk.add(16 * time.Second)
	w.set(waitPages[2].err, nil)
	assertWaitPage(t, "moving", load(), waitPages[2])

	clk.add(16 * time.Second)
	w.set(nil, nil)
	assertWakingPage(t, "woke", load())
	if n := w.count(frozenID); n != 4 {
		t.Fatalf("woke %d", n)
	}

	// The previous result is two minutes old: while waiting on control, return the plain "waking" page, not the old reason
	w.set(waitPages[0].err, nil)
	clk.add(2 * time.Minute)
	assertWaitPage(t, "no room again", load(), waitPages[0])
	clk.add(2 * time.Minute)
	hold = make(chan struct{})
	w.set(waitPages[2].err, hold)
	go func() { slow <- load() }()
	for w.count(frozenID) < 6 {
		time.Sleep(5 * time.Millisecond)
	}
	assertWakingPage(t, "an old result is not reused", load())
	close(hold)
	assertWaitPage(t, "moving after a long gap", <-slow, waitPages[2])
}

// Background requests from an open tab (fetch, images, scripts, WebSocket), form POSTs and curl's default Accept don't wake
// the box and still get 503 JSON; a wrong key is still 404.
func TestBackgroundRequestsToFrozenBoxDoNotWake(t *testing.T) {
	w := &fakeWaker{}
	_, _, url := frozenEdge(t, w)
	for _, c := range []struct {
		what   string
		method string
		header map[string]string
	}{
		{"fetch", http.MethodGet, map[string]string{"Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": "empty", "Accept": "*/*"}},
		{"fetch asking for html", http.MethodGet, map[string]string{"Sec-Fetch-Mode": "cors", "Accept": "text/html"}},
		{"image", http.MethodGet, map[string]string{"Sec-Fetch-Mode": "no-cors", "Sec-Fetch-Dest": "image", "Accept": "image/avif,image/webp,*/*"}},
		{"same-origin script", http.MethodGet, map[string]string{"Sec-Fetch-Mode": "same-origin", "Sec-Fetch-Dest": "script", "Accept": "*/*"}},
		{"websocket", http.MethodGet, map[string]string{"Sec-Fetch-Mode": "websocket", "Upgrade": "websocket", "Connection": "Upgrade", "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ=="}},
		{"websocket from an old client", http.MethodGet, map[string]string{"Upgrade": "websocket", "Connection": "Upgrade", "Accept": "text/html"}},
		{"curl", http.MethodGet, map[string]string{"Accept": "*/*"}},
		{"no headers", http.MethodGet, nil},
		{"form post", http.MethodPost, navigation},
	} {
		r := send(t, url, c.method, frozenHost, "/api/poll", c.header)
		if r.code != http.StatusServiceUnavailable || r.json()["error"] != "box is frozen" || r.json()["status"] != boxes.StatusFrozen {
			t.Fatalf("%s: want the 503 JSON, got %d %s", c.what, r.code, r.body)
		}
		assertSceneHeaders(t, c.what, r.header)
	}
	if r := send(t, url, http.MethodGet, frozenID+"-wrongkey99.box.test", "/", navigation); r.code != http.StatusNotFound {
		t.Fatalf("wrong key: %d %s", r.code, r.body)
	}
	if n := w.count(frozenID); n != 0 {
		t.Fatalf("background requests and wrong keys must not wake the box, woke %d", n)
	}
}

// control answers 402 (out of credits): the 402 page without self-reload; opening again within 15 seconds reuses this result
// without calling control.
func TestOutOfCreditsPageDoesNotRefresh(t *testing.T) {
	w := &fakeWaker{err: ErrNoCredits}
	clk, _, url := frozenEdge(t, w)
	for i := range 2 {
		r := send(t, url, http.MethodGet, frozenHost, "/", navigation)
		if r.code != http.StatusPaymentRequired || r.header.Get("Cache-Control") != "no-store" || r.header.Get("Retry-After") != "" {
			t.Fatalf("load %d: %d %v", i, r.code, r.header)
		}
		assertSceneHeaders(t, "out of credits", r.header)
		if !strings.Contains(r.body, "out of credits") || !strings.Contains(r.body, "stays paused") || strings.Contains(r.body, "refresh") {
			t.Fatalf("load %d: page:\n%s", i, r.body)
		}
		assertNoEcho(t, "out of credits", r.body)
		clk.add(5 * time.Second)
	}
	if n := w.count(frozenID); n != 1 {
		t.Fatalf("one call per 15 s even when out of credits, woke %d", n)
	}
}

// control call failed (timeout, 5xx): still the "waking" page, one log line, and a page load after 15 seconds tries again.
func TestFailedWakeStillShowsTheWakingPage(t *testing.T) {
	w := &fakeWaker{err: errors.New("control answered 500: internal error")}
	_, logged, url := frozenEdge(t, w)
	assertWakingPage(t, "failed wake", send(t, url, http.MethodGet, frozenHost, "/", navigation))
	if !strings.Contains(logged.String(), "wake box="+frozenID+": control answered 500") {
		t.Fatalf("failed wake should be logged: %s", logged)
	}
}

// An edge without CONTROL_INTERNAL_URL doesn't wake boxes; stopping and terminated boxes are never woken, waker or not: a
// page load gets the 410 "ended" page (a review link opened too late), background requests still get 503 JSON.
func TestOnlyFrozenBoxesAreWoken(t *testing.T) {
	_, _, plain := frozenEdge(t, nil)
	if r := send(t, plain, http.MethodGet, frozenHost, "/", navigation); r.code != http.StatusServiceUnavailable || r.json()["status"] != boxes.StatusFrozen {
		t.Fatalf("edge without a waker: %d %s", r.code, r.body)
	}
	w := &fakeWaker{}
	_, _, url := frozenEdge(t, w)
	for id, status := range map[string]string{stoppingID: boxes.StatusStopping, goneID: boxes.StatusTerminated} {
		host := id + "-" + sceneKey + ".box.test"
		for what, header := range map[string]map[string]string{"navigation": navigation, "old browser": oldBrowser} {
			r := send(t, url, http.MethodGet, host, "/", header)
			if r.code != http.StatusGone || r.header.Get("Cache-Control") != "no-store" || !strings.HasPrefix(r.header.Get("Content-Type"), "text/html") ||
				!strings.Contains(r.body, "This box has ended") || !strings.Contains(r.body, "a review included") {
				t.Fatalf("%s %s: want the ended page, got %d %v %s", status, what, r.code, r.header, r.body)
			}
			assertSceneHeaders(t, status+" "+what, r.header)
			assertNoEcho(t, status+" "+what, r.body)
		}
		r := send(t, url, http.MethodGet, host, "/api/poll", map[string]string{"Sec-Fetch-Mode": "cors", "Accept": "application/json"})
		if r.code != http.StatusServiceUnavailable || r.json()["error"] != "box is "+status {
			t.Fatalf("%s fetch: %d %s", status, r.code, r.body)
		}
		if n := w.count(id); n != 0 {
			t.Fatalf("%s box must not be woken", status)
		}
	}
}

// A person opens an archived box and leaves the page to reload by itself: it stays a waiting page in every state the box goes
// through on its way back (claimed until it is ready), then shows the box. A box that is just starting gets one too.
// Background requests keep getting JSON.
func TestWaitingPageStaysUntilTheBoxIsReady(t *testing.T) {
	const id = "backsoonbox1"
	box := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(rw, "the product") }))
	defer box.Close()
	boxURL, _ := url.Parse(box.URL)
	port, _ := strconv.Atoi(boxURL.Port())
	res := &mutableResolver{target: boxes.EdgeTarget{BoxID: id, Status: boxes.StatusArchived, SceneKey: sceneKey}}
	w := &fakeWaker{err: ErrRestoring}
	e := New(res, "box.test", 80, false)
	clk := &clock{t: time.Unix(1_700_000_000, 0)}
	e.now = clk.now
	e.logf = (&testLog{}).logf
	e.EnableWake(w)
	srv := httptest.NewServer(e)
	defer srv.Close()
	host := id + "-" + sceneKey + ".box.test"
	become := func(target boxes.EdgeTarget) {
		res.mu.Lock()
		target.BoxID, target.SceneKey = id, sceneKey
		res.target = target
		res.mu.Unlock()
		clk.add(5 * time.Second) // the page's own reload
	}
	waiting := func(what, heading string, header map[string]string) {
		t.Helper()
		r := send(t, srv.URL, http.MethodGet, host, "/", header)
		if r.code != http.StatusServiceUnavailable || !strings.HasPrefix(r.header.Get("Content-Type"), "text/html") || r.header.Get("Retry-After") == "" ||
			!strings.Contains(r.body, `<meta http-equiv="refresh"`) || !strings.Contains(r.body, heading) {
			t.Fatalf("%s: want a page that reloads itself saying %q, got %d %v %s", what, heading, r.code, r.header, r.body)
		}
		assertSceneHeaders(t, what, r.header)
		assertNoEcho(t, what, r.body)
	}

	waiting("archived", "Restoring this box…", navigation)
	for range 4 { // 20 seconds: past wakeEvery, so control is asked again
		become(boxes.EdgeTarget{Status: boxes.StatusClaimed})
		waiting("on its way back", "Restoring this box…", navigation)
		waiting("on its way back, older browser", "Restoring this box…", oldBrowser)
	}
	if n := w.count(id); n != 2 {
		t.Fatalf("control is asked once per window: %d", n)
	}
	r := send(t, srv.URL, http.MethodGet, host, "/api/poll", map[string]string{"Sec-Fetch-Mode": "cors", "Accept": "application/json"})
	if r.code != http.StatusServiceUnavailable || r.json()["error"] != "box is claimed" || w.count(id) != 2 {
		t.Fatalf("background fetch meanwhile: %d %s (wakes %d)", r.code, r.body, w.count(id))
	}
	become(boxes.EdgeTarget{Status: boxes.StatusReady, PrivateIP: boxURL.Hostname(), ScenePort: port})
	if r := send(t, srv.URL, http.MethodGet, host, "/", navigation); r.code != http.StatusOK || r.body != "the product" {
		t.Fatalf("the next reload shows the box: %d %s", r.code, r.body)
	}

	// Never woken before: control answers that it is still starting, which is no reason of its own
	w.set(errors.New("control answered 409: box is still starting"), nil)
	clk.add(time.Hour)
	become(boxes.EdgeTarget{Status: boxes.StatusClaimed})
	waiting("starting", "Waking this box…", navigation)
}

// ControlWaker calls control's POST /v1/internal/boxes/:id/wake with X-Internal-Token; 200 is success, 402 is ErrNoCredits;
// 503 reason no_room/host_starting/no_capable_host is ErrNoRoom/ErrHostStarting/ErrNoCapableHost, 202 reason moving is
// ErrMoving and freezing is ErrFreezing; anything else is an error.
func TestControlWakerCallsTheInternalEndpoint(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("X-Internal-Token"))
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/internal/boxes/okbox/wake":
			_, _ = io.WriteString(w, `{"status":"ready"}`)
		case "/v1/internal/boxes/brokebox/wake":
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, `{"error":"box brokebox stays frozen with /work intact. no credits left: ..."}`)
		case "/v1/internal/boxes/fullbox/wake":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"box fullbox is frozen and no host has room to resume it right now; more capacity is being started. Try again in about 5 minutes.","reason":"no_room"}`)
		case "/v1/internal/boxes/newhostbox/wake":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"box newhostbox is frozen and no host has room to resume it right now; more capacity is being started. Try again in about 5 minutes.","reason":"host_starting"}`)
		case "/v1/internal/boxes/movingbox/wake":
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"status":"frozen","reason":"moving"}`)
		case "/v1/internal/boxes/sleepybox/wake":
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"status":"frozen","reason":"freezing"}`)
		case "/v1/internal/boxes/resumingbox/wake":
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"status":"frozen","reason":"thawing"}`)
		case "/v1/internal/boxes/nohostbox/wake":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"box nohostbox is frozen and no host can resume it right now: this box needs a host that can give it a dedicated egress IP (egress: dedicated). …","reason":"no_capable_host"}`)
		case "/v1/internal/boxes/oldcontrolbox/wake":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"box oldcontrolbox is frozen and no host has room to resume it right now"}`)
		default:
			w.WriteHeader(http.StatusGone)
			_, _ = io.WriteString(w, `{"error":"box is terminated","status":"terminated"}`)
		}
	}))
	defer srv.Close()
	c := NewControlWaker(srv.URL+"/", "tok")
	ctx := context.Background()
	if err := c.Wake(ctx, "okbox"); err != nil {
		t.Fatalf("200: %v", err)
	}
	if err := c.Wake(ctx, "brokebox"); !errors.Is(err, ErrNoCredits) {
		t.Fatalf("402: %v", err)
	}
	if err := c.Wake(ctx, "gonebox"); err == nil || !strings.Contains(err.Error(), "410") {
		t.Fatalf("410: %v", err)
	}
	for id, want := range map[string]error{"fullbox": ErrNoRoom, "newhostbox": ErrHostStarting, "movingbox": ErrMoving, "sleepybox": ErrFreezing, "nohostbox": ErrNoCapableHost} {
		if err := c.Wake(ctx, id); !errors.Is(err, want) || !strings.Contains(err.Error(), "control answered") {
			t.Fatalf("%s: want %v with control's answer, got %v", id, want, err)
		}
	}
	for id, status := range map[string]string{"oldcontrolbox": "503", "resumingbox": "202"} {
		err := c.Wake(ctx, id)
		if err == nil || !strings.Contains(err.Error(), status) {
			t.Fatalf("%s: %v", id, err)
		}
		for _, known := range []error{ErrNoRoom, ErrHostStarting, ErrFreezing, ErrMoving, ErrRestoring, ErrNoCredits, ErrNoCapableHost} {
			if errors.Is(err, known) {
				t.Fatalf("%s must not be read as %v", id, known)
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 10 || seen[0] != "POST /v1/internal/boxes/okbox/wake tok" {
		t.Fatalf("requests: %q", seen)
	}
}

// An archived box (cold snapshot kept, control's cold.go): a page load likewise asks control to bring it back; if control
// says it is still restoring, return the "restoring" page that reloads every 5 seconds. Background requests still get 503
// JSON and don't wake it. ControlWaker maps 202 reason restoring to ErrRestoring.
func TestArchivedBoxPageRestoresIt(t *testing.T) {
	const archivedID = "archivedbox1"
	w := &fakeWaker{err: ErrRestoring}
	e := New(&fakeResolver{targets: map[string]boxes.EdgeTarget{
		archivedID: {BoxID: archivedID, Status: boxes.StatusArchived, SceneKey: sceneKey},
	}}, "box.test", 80, false)
	e.logf = (&testLog{}).logf
	e.EnableWake(w)
	srv := httptest.NewServer(e)
	defer srv.Close()
	host := archivedID + "-" + sceneKey + ".box.test"
	r := send(t, srv.URL, http.MethodGet, host, "/", navigation)
	if r.code != http.StatusServiceUnavailable || r.header.Get("Retry-After") != "5" || !strings.Contains(r.body, "Restoring this box…") ||
		!strings.Contains(r.body, `<meta http-equiv="refresh" content="5">`) || strings.Contains(r.body, "has ended") {
		t.Fatalf("archived box page: %d %v %s", r.code, r.header, r.body)
	}
	if strings.Contains(r.body, archivedID) || strings.Contains(r.body, sceneKey) {
		t.Fatalf("page echoes the box: %s", r.body)
	}
	if n := w.count(archivedID); n != 1 {
		t.Fatalf("opening an archived box asks control to restore it once: %d", n)
	}
	r = send(t, srv.URL, http.MethodGet, host, "/api/poll", map[string]string{"Sec-Fetch-Mode": "cors", "Accept": "application/json"})
	if r.code != http.StatusServiceUnavailable || r.json()["error"] != "box is archived" || w.count(archivedID) != 1 {
		t.Fatalf("background fetch of an archived box: %d %s (wakes %d)", r.code, r.body, w.count(archivedID))
	}

	ctl := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(rw, `{"status":"archived","reason":"restoring"}`)
	}))
	defer ctl.Close()
	if err := NewControlWaker(ctl.URL, "tok").Wake(context.Background(), archivedID); !errors.Is(err, ErrRestoring) {
		t.Fatalf("202 restoring: %v", err)
	}
}
