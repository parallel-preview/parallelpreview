package box

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

// fullpage.go — URL screenshots (target=url) and the small CDP client they use; target=tab (tab.go) uses the same client.
//
// URL screenshots always go through CDP, not chromium's --screenshot:
//   - --screenshot captures only the window, and there is no command-line flag for "full page": spellings like --full-page-screenshot are silently ignored
//     (it produces the same 800x480 either way). A full page needs Page.captureScreenshot with captureBeyondViewport.
//   - --window-size sets the whole window: a headless window is at least 500 wide, and the browser frame comes off the height. In the box --window-size=390,844
//     gives a page with innerWidth 500 and innerHeight 701, and the PNG is then cropped to 390 wide — the mobile layout is entirely wrong.
//     Emulation.setDeviceMetricsOverride sets the page's viewport directly to the exact width and height; this chromium closes after the shot,
//     so the override never lingers and leaves someone else stuck at a phone size.
//   - Waiting for a condition (waitFor) can only be done by polling over CDP too.

const (
	// chromiumStartMax caps the wait for our own headless chromium's debug port: the first chromium start on a cold box takes 12–30 s.
	chromiumStartMax = 60 * time.Second
	// loadMaxWait: shoot once loaded (the load event). Shoot anyway if it never comes: some pages always hold a connection open and waiting would only time out.
	loadMaxWait = 20 * time.Second
	// waitForMax caps how long the waitFor condition is awaited (from the start of loading or waiting); on timeout the shot is taken anyway and the result says so.
	waitForMax = 30 * time.Second
	// cdpCallMax caps ordinary CDP calls; the screenshot gets its own (a long full-page image takes a while to encode).
	cdpCallMax     = 30 * time.Second
	cdpCaptureMax  = 60 * time.Second
	waitForPoll    = 100 * time.Millisecond
	shotProfileTag = "psbx-shot-" // profile prefix of the headless browsers the platform starts itself: tab.go skips them when looking for debug ports
)

// ShotInfo is a screenshot's metadata: boxd puts it in X-Sbx-Shot (base64 JSON), and control passes it through to the tool response.
type ShotInfo struct {
	// CapturedAt is when this image was actually taken (millisecond precision): it tells whether the shot is the previous one and lines up with logs.
	CapturedAt string `json:"capturedAt,omitempty"`
	// Viewport is the page's CSS viewport and devicePixelRatio for web page shots.
	Viewport *Viewport     `json:"viewport,omitempty"`
	Tab      *TabInfo      `json:"tab,omitempty"`
	WaitFor  *WaitResult   `json:"waitFor,omitempty"`
	Stable   *StableResult `json:"stable,omitempty"`
	// LoadError is chromium's reason when the URL cannot be opened (net::ERR_NAME_NOT_RESOLVED and the like): the image is an error page, not a broken product.
	LoadError string `json:"loadError,omitempty"`
	// Clipped: the target=window window extends off the screen, so only the part on the screen is captured.
	Clipped string `json:"clipped,omitempty"`
	// PageErrors: errors the page itself reported for target=url and tab (pageerrors.go); omitted when there are none.
	PageErrors *PageErrors `json:"pageErrors,omitempty"`
	// Windows: for target=window, every visible window on the screen (display.go), to check at wrap-up that none are left over and which to close.
	Windows []WindowInfo `json:"windows,omitempty"`
	// Takeover: someone was operating this screen during a takeover when the shot was taken, so it shows what they saw.
	Takeover bool `json:"takeover,omitempty"`
	// Path is this image's copy in the box (relative to /work, shotfile.go), reachable with sandbox_pull/sandbox_get.
	Path string `json:"path,omitempty"`
}

func (i *ShotInfo) stamp(t time.Time) {
	i.CapturedAt = t.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

type Viewport struct {
	Width            int     `json:"width"`
	Height           int     `json:"height"`
	DevicePixelRatio float64 `json:"devicePixelRatio,omitempty"`
}

// URLShot is one web page screenshot: the PNG and its metadata.
type URLShot struct {
	PNG  []byte
	Info ShotInfo
}

// viewportMetrics are the parameters of Emulation.setDeviceMetricsOverride. A Width, Height or DPR of 0 means "leave this unchanged" (CDP's semantics).
type viewportMetrics struct {
	Width, Height int
	DPR           float64
	Mobile        bool
}

// urlShotOpts are the shot settings shared by a batch of URLs.
type urlShotOpts struct {
	m        viewportMetrics
	fullPage bool
	waitFor  string
}

// screenshotURLs starts one headless chromium and opens each of urls in turn, taking one shot each.
// A batch shares this one process: restarting the browser for every shot made six shots take five minutes.
func screenshotURLs(tmpDir string, urls []string, o urlShotOpts) ([]URLShot, error) {
	port, err := freeDebugPort()
	if err != nil {
		return nil, err
	}
	profile := filepath.Join(tmpDir, shotProfileTag+newID())
	defer os.RemoveAll(profile)

	// --window-size only keeps the window from being smaller than the wanted viewport; the real size comes from setDeviceMetricsOverride.
	cmd := exec.Command("chromium",
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--hide-scrollbars",
		"--user-data-dir="+profile,
		"--window-size="+fmt.Sprintf("%d,%d", max(o.m.Width, 500), max(o.m.Height, 500)),
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"about:blank")
	cmd.Env = append(os.Environ(), "DISPLAY="+displayNum)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("chromium: %w", err)
	}
	defer func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_, _ = cmd.Process.Wait()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), chromiumStartMax)
	defer cancel()
	wsURL, err := debuggerURL(ctx, port)
	if err != nil {
		return nil, err
	}
	c, err := dialCDP(ctx, wsURL)
	if err != nil {
		return nil, err
	}
	defer c.close()
	if err := c.emulate(o.m); err != nil {
		return nil, err
	}
	if _, err := c.call("Page.enable", nil); err != nil {
		return nil, err
	}
	c.collectPageErrors()
	out := make([]URLShot, 0, len(urls))
	for _, u := range urls {
		shot, err := c.shootURL(u, o)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", u, err)
		}
		out = append(out, shot)
	}
	return out, nil
}

// shootURL opens u in this tab and takes a shot once it has loaded (and waitFor holds).
func (c *cdp) shootURL(u string, o urlShotOpts) (URLShot, error) {
	var info ShotInfo
	c.drainEvents() // a late load event from the previous page must not count for this one
	if l := c.log.Load(); l != nil {
		l.reset() // nor the previous page's errors
	}
	start := time.Now()
	res, err := c.call("Page.navigate", map[string]any{"url": u})
	if err != nil {
		return URLShot{}, err
	}
	var nav struct {
		ErrorText string `json:"errorText"`
	}
	_ = json.Unmarshal(res, &nav)
	info.LoadError = nav.ErrorText
	// Wait for URLs that fail too: the error page is another load, and shooting before it finishes gives Not attached to an active page.
	c.waitEvent("Page.loadEventFired", loadMaxWait)
	if o.waitFor != "" {
		r, err := c.waitCondition(o.waitFor, start.Add(waitForMax))
		if err != nil {
			return URLShot{}, err
		}
		info.WaitFor = &r
	} else {
		c.settle()
	}
	png, at, err := c.capture(o.fullPage)
	if err != nil {
		return URLShot{}, err
	}
	info.stamp(at)
	info.Viewport = c.viewport()
	info.PageErrors = c.pageErrors()
	return URLShot{PNG: png, Info: info}, nil
}

// debuggerURL waits for chromium's debug port to come up and returns its first tab's WebSocket address.
func debuggerURL(ctx context.Context, port int) (string, error) {
	url := fmt.Sprintf("http://127.0.0.1:%d/json/version", port)
	for {
		resp, err := http.Get(url)
		if err == nil {
			var v struct {
				WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
			}
			err = json.NewDecoder(resp.Body).Decode(&v)
			resp.Body.Close()
			if err == nil && v.WebSocketDebuggerURL != "" {
				return browserToPageTarget(ctx, port, v.WebSocketDebuggerURL)
			}
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("chromium's debugging port never came up on %d", port)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// browserToPageTarget returns that tab's WebSocket address: Page.* must be sent to the tab, not the browser.
func browserToPageTarget(ctx context.Context, port int, browserWS string) (string, error) {
	for {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/json/list", port))
		if err == nil {
			var list []struct {
				Type                 string `json:"type"`
				WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
			}
			err = json.NewDecoder(resp.Body).Decode(&list)
			resp.Body.Close()
			if err == nil {
				for _, t := range list {
					if t.Type == "page" && t.WebSocketDebuggerURL != "" {
						return t.WebSocketDebuggerURL, nil
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("chromium never opened a page target")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// cdp is a minimal CDP client. Reads run in their own goroutine: each call waits for its own response, and events go into a bounded queue (dropped when full).
// Waiting never uses read timeouts — one read timeout breaks a gorilla connection for good, and after a missed load event nothing could be captured.
type cdp struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
	mu      sync.Mutex
	id      int
	pending map[int]chan cdpReply
	events  chan string // event names only: all we wait for is "has some event arrived"
	done    chan struct{}
	closed  bool // the reader has stopped (set while holding mu): later calls cannot register, since nobody would answer them
	// log is where page errors are collected once collectPageErrors runs (pageerrors.go); nil means not collecting.
	log atomic.Pointer[pageLog]
	// frames is where Page.screencastFrame is collected while recording this page (tabrecord.go); nil means not recording.
	frames atomic.Pointer[screencastSink]
}

type cdpReply struct {
	Result json.RawMessage
	Err    error
}

var errCDPClosed = errors.New("the browser closed the debugging connection")

func dialCDP(ctx context.Context, wsURL string) (*cdp, error) {
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("connect to the browser's debugging port: %w", err)
	}
	c := &cdp{conn: conn, pending: map[int]chan cdpReply{}, events: make(chan string, 256), done: make(chan struct{})}
	go c.readLoop()
	return c, nil
}

func (c *cdp) readLoop() {
	defer func() {
		c.mu.Lock()
		c.closed = true
		pending := c.pending
		c.pending = map[int]chan cdpReply{}
		c.mu.Unlock()
		for _, ch := range pending {
			ch <- cdpReply{Err: errCDPClosed}
		}
		close(c.done)
	}()
	for {
		var msg struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := c.conn.ReadJSON(&msg); err != nil {
			return
		}
		if msg.ID == 0 {
			if msg.Method == "Page.screencastFrame" {
				if s := c.frames.Load(); s != nil {
					c.onScreencastFrame(s, msg.Params)
				}
				continue
			}
			if l := c.log.Load(); l != nil && l.observe(msg.Method, msg.Params) {
				continue
			}
			if msg.Method != "" {
				select {
				case c.events <- msg.Method:
				default:
				}
			}
			continue
		}
		c.mu.Lock()
		ch := c.pending[msg.ID]
		delete(c.pending, msg.ID)
		c.mu.Unlock()
		if ch == nil {
			continue // a call that already timed out and gave up
		}
		if msg.Error != nil {
			ch <- cdpReply{Err: errors.New(msg.Error.Message)}
		} else {
			ch <- cdpReply{Result: msg.Result}
		}
	}
}

// alive reports whether the connection is still up: Chromium closes it when the tab closes or the browser exits.
func (c *cdp) alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

func (c *cdp) close() {
	_ = c.conn.Close()
	<-c.done
}

func (c *cdp) call(method string, params map[string]any) (json.RawMessage, error) {
	return c.callTimeout(method, params, cdpCallMax)
}

func (c *cdp) callTimeout(method string, params map[string]any, timeout time.Duration) (json.RawMessage, error) {
	ch := make(chan cdpReply, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, fmt.Errorf("%s: %w", method, errCDPClosed)
	}
	c.id++
	id := c.id
	c.pending[id] = ch
	c.mu.Unlock()
	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	c.writeMu.Lock()
	err := c.conn.WriteJSON(msg)
	c.writeMu.Unlock()
	if err != nil {
		c.forget(id)
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case r := <-ch:
		if r.Err != nil {
			return nil, fmt.Errorf("%s: %w", method, r.Err)
		}
		return r.Result, nil
	case <-t.C:
		c.forget(id)
		return nil, fmt.Errorf("%s: no answer from the browser in %s", method, timeout)
	}
}

func (c *cdp) forget(id int) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// waitEvent waits for an event and gives up if it does not come (the shot is taken either way).
func (c *cdp) waitEvent(method string, timeout time.Duration) bool {
	t := time.NewTimer(timeout)
	defer t.Stop()
	for {
		select {
		case m := <-c.events:
			if m == method {
				return true
			}
		case <-t.C:
			return false
		case <-c.done:
			return false
		}
	}
}

func (c *cdp) drainEvents() {
	for {
		select {
		case <-c.events:
		default:
			return
		}
	}
}

// collectPageErrors enables the Runtime and Log domains and starts collecting this page's errors (pageerrors.go). Only once per connection;
// on enabling, the browser first replays the page's messages so far. If enabling fails, never mind: the shot is still taken, just without this part.
func (c *cdp) collectPageErrors() {
	if c.log.Load() != nil {
		return
	}
	c.log.Store(newPageLog())
	_, _ = c.call("Runtime.enable", nil)
	_, _ = c.call("Log.enable", nil)
}

// pageErrors returns the page errors collected so far; nil when not collecting or none.
func (c *cdp) pageErrors() *PageErrors {
	if l := c.log.Load(); l != nil {
		return l.snapshot()
	}
	return nil
}

// emulate sets the page's viewport to m. A phone (Mobile) gets touch as well: 'ontouchstart' in window,
// navigator.maxTouchPoints, and mouse clicks treated as fingers (like DevTools' device mode).
func (c *cdp) emulate(m viewportMetrics) error {
	if _, err := c.call("Emulation.setDeviceMetricsOverride", map[string]any{
		"width": m.Width, "height": m.Height, "deviceScaleFactor": m.DPR, "mobile": m.Mobile,
	}); err != nil {
		return err
	}
	touch := map[string]any{"enabled": m.Mobile}
	if m.Mobile {
		touch["maxTouchPoints"] = 5
	}
	if _, err := c.call("Emulation.setTouchEmulationEnabled", touch); err != nil {
		return err
	}
	_, err := c.call("Emulation.setEmitTouchEventsForMouse", map[string]any{"enabled": m.Mobile, "configuration": "mobile"})
	return err
}

// clearEmulation removes everything emulate set, and the page goes back to the browser window's own size.
func (c *cdp) clearEmulation() {
	_, _ = c.call("Emulation.clearDeviceMetricsOverride", nil)
	_, _ = c.call("Emulation.setTouchEmulationEnabled", map[string]any{"enabled": false})
	_, _ = c.call("Emulation.setEmitTouchEventsForMouse", map[string]any{"enabled": false})
}

// evalResult is the response of Runtime.evaluate.
type evalResult struct {
	Result struct {
		Value json.RawMessage `json:"value"`
	} `json:"result"`
	ExceptionDetails *struct {
		Text      string `json:"text"`
		Exception *struct {
			Description string `json:"description"`
		} `json:"exception"`
	} `json:"exceptionDetails"`
}

// eval evaluates an expression on the page (awaiting promises) and returns the value's JSON and any exception the page threw.
func (c *cdp) eval(expr string, timeout time.Duration) (json.RawMessage, string, error) {
	raw, err := c.callTimeout("Runtime.evaluate", map[string]any{
		"expression": expr, "returnByValue": true, "awaitPromise": true,
	}, timeout)
	if err != nil {
		return nil, "", err
	}
	var r evalResult
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, "", err
	}
	if d := r.ExceptionDetails; d != nil {
		msg := d.Text
		if d.Exception != nil && d.Exception.Description != "" {
			msg = d.Exception.Description
		}
		return nil, firstLine(msg), nil
	}
	return r.Result.Value, "", nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}

// WaitResult is the outcome of waiting for waitFor. The shot is taken even if it never holds: that image is often the answer (stuck loading, an error page).
type WaitResult struct {
	Met      bool  `json:"met"`
	WaitedMs int64 `json:"waitedMs"`
	// Error is the exception the page threw on the last check (variables missing while the app loads is normal; the same one every time means the condition is wrong).
	Error string `json:"error,omitempty"`
}

// waitConditionJS turns waitFor into JS returning true/false. A value starting with js: is an expression (await allowed);
// anything else is a CSS selector, satisfied by a visible element (has a size, not visibility:hidden).
// Each check is capped at 2 seconds (cut off with setTimeout in the page): a promise that never resolves must not hang the whole shot.
func waitConditionJS(waitFor string) string {
	if expr, ok := strings.CutPrefix(waitFor, "js:"); ok {
		return "(async () => { const cond = async () => (" + expr + "\n); " +
			"return !!(await Promise.race([cond(), new Promise(r => setTimeout(() => r(false), 2000))])); })()"
	}
	sel, _ := json.Marshal(waitFor)
	return "(() => { const el = document.querySelector(" + string(sel) + "); if (!el) return false; " +
		"const r = el.getBoundingClientRect(); return r.width > 0 && r.height > 0 && getComputedStyle(el).visibility !== 'hidden'; })()"
}

// waitCondition checks waitFor every 100ms until it holds or the deadline passes. A broken condition (invalid selector, JS syntax error)
// returns the error at once instead of waiting 30 seconds for nothing.
func (c *cdp) waitCondition(waitFor string, deadline time.Time) (WaitResult, error) {
	js := waitConditionJS(waitFor)
	start := time.Now()
	var res WaitResult
	for {
		v, exc, err := c.eval(js, 5*time.Second)
		switch {
		case err != nil && !c.alive():
			return res, err
		case err != nil:
			// mid-navigation (execution context replaced) and the like: look again next round.
			res.Error = err.Error()
		case exc != "":
			if strings.HasPrefix(exc, "SyntaxError") {
				return res, fmt.Errorf("waitFor %q: %s", waitFor, exc)
			}
			res.Error = exc
		case string(v) == "true":
			res.Met, res.Error = true, ""
		}
		res.WaitedMs = time.Since(start).Milliseconds()
		if res.Met || time.Now().After(deadline) {
			break
		}
		time.Sleep(waitForPoll)
	}
	if res.Met {
		c.settle()
	}
	return res, nil
}

// settle waits for the page to paint two more frames: the moment a condition becomes true the screen usually has not been painted yet. Hidden tabs do not run requestAnimationFrame, so wait at most half a second.
func (c *cdp) settle() {
	_, _, _ = c.eval("new Promise(r => { const t = setTimeout(r, 500); requestAnimationFrame(() => requestAnimationFrame(() => { clearTimeout(t); r(); })); })", 3*time.Second)
}

// capture shoots the current viewport (the whole page with fullPage). No scrolling, no mouse movement: states like hover are captured as they are.
func (c *cdp) capture(fullPage bool) ([]byte, time.Time, error) {
	params := map[string]any{"format": "png"}
	if fullPage {
		params["captureBeyondViewport"] = true
	}
	at := time.Now()
	res, err := c.callTimeout("Page.captureScreenshot", params, cdpCaptureMax)
	if err != nil {
		return nil, at, err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, at, err
	}
	png, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		return nil, at, fmt.Errorf("decode screenshot: %w", err)
	}
	if len(png) == 0 {
		return nil, at, fmt.Errorf("the browser returned an empty screenshot")
	}
	return png, at, nil
}

// viewport asks the page for its current CSS viewport and devicePixelRatio; nil if it cannot.
func (c *cdp) viewport() *Viewport {
	v, exc, err := c.eval("({width: innerWidth, height: innerHeight, devicePixelRatio})", 5*time.Second)
	if err != nil || exc != "" {
		return nil
	}
	var vp Viewport
	if json.Unmarshal(v, &vp) != nil || vp.Width == 0 {
		return nil
	}
	return &vp
}

// freeDebugPort picks an unused port for chromium's debug port.
func freeDebugPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}
