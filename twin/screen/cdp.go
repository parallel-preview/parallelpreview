package screen

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// cdp.go — the smallest Chrome DevTools Protocol client a tester screen needs.
//
// Reading runs in its own goroutine: every call waits for its own answer, events go into a bounded queue
// (dropped when full). Nothing waits with a read deadline: one read timeout breaks a gorilla connection for good.

const (
	// chromiumStartMax is how long we wait for a fresh headless Chromium's debugging port: a cold machine takes 12–30 s.
	chromiumStartMax = 60 * time.Second
	// loadMaxWait: take the picture once the load event fires, or after this long (some pages never stop loading).
	loadMaxWait   = 20 * time.Second
	cdpCallMax    = 30 * time.Second
	cdpCaptureMax = 60 * time.Second
)

type viewportMetrics struct {
	Width, Height int
	DPR           float64
	Mobile        bool
}

type cdp struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
	mu      sync.Mutex
	id      int
	pending map[int]chan cdpReply
	events  chan string
	done    chan struct{}
	closed  bool
	log     atomic.Pointer[pageLog]
}

type cdpReply struct {
	Result json.RawMessage
	Err    error
}

var errCDPClosed = errors.New("the browser closed the debugging connection")

// debuggerURL waits for Chromium's debugging port and returns the WebSocket address of its first page.
func debuggerURL(ctx context.Context, port int) (string, error) {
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
			return "", fmt.Errorf("chromium's debugging port never opened a page on %d", port)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func dialCDP(ctx context.Context, wsURL string) (*cdp, error) {
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("connect to the browser's debugging port: %w", err)
	}
	conn.SetReadLimit(256 << 20) // screenshots of tall pages are big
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
			continue
		}
		if msg.Error != nil {
			ch <- cdpReply{Err: errors.New(msg.Error.Message)}
		} else {
			ch <- cdpReply{Result: msg.Result}
		}
	}
}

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

// waitEvent waits for one event; giving up is fine (the picture is taken either way).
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

// collectPageErrors turns on the Runtime and Log domains and starts collecting the page's own errors.
func (c *cdp) collectPageErrors() {
	if c.log.Load() != nil {
		return
	}
	c.log.Store(newPageLog())
	_, _ = c.call("Runtime.enable", nil)
	_, _ = c.call("Log.enable", nil)
}

func (c *cdp) pageErrors() *PageErrors {
	if l := c.log.Load(); l != nil {
		return l.snapshot()
	}
	return nil
}

// emulate sets the page's viewport to m; a phone gets touch too.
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
	_, err := c.call("Emulation.setTouchEmulationEnabled", touch)
	return err
}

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

// eval runs an expression in the page (awaiting promises) and returns its JSON value and any exception it threw.
func (c *cdp) eval(expr string, timeout time.Duration) (json.RawMessage, string, error) {
	raw, err := c.callTimeout("Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": true}, timeout)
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

// settle waits for two more frames (at most half a second: hidden pages do not run requestAnimationFrame).
func (c *cdp) settle() {
	_, _, _ = c.eval("new Promise(r => { const t = setTimeout(r, 500); requestAnimationFrame(() => requestAnimationFrame(() => { clearTimeout(t); r(); })); })", 3*time.Second)
}

// capture takes the current viewport as PNG.
func (c *cdp) capture() ([]byte, error) {
	res, err := c.callTimeout("Page.captureScreenshot", map[string]any{"format": "png"}, cdpCaptureMax)
	if err != nil {
		return nil, err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, err
	}
	png, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		return nil, fmt.Errorf("decode screenshot: %w", err)
	}
	if len(png) == 0 {
		return nil, errors.New("the browser returned an empty screenshot")
	}
	return png, nil
}

func freeDebugPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}
