package box

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// bridge.go — the scene bridge: lets the agent act on "the page the person is looking at".
//
// When a person uses the version as a user while the AI works, they open the scene URL (native touch, native momentum
// scrolling, no latency, because the page is rendered on their own device). That page is not on the box's virtual
// display, so xdotool cannot reach it. Here a short script is injected into the HTML the scene proxy returns; it
// connects back to the box, and actions the agent sends run on that page. The person and the AI share one live
// session, with no pixel streaming needed for the AI to act.
//
// It is same-origin: anyone with the scene URL can already see the box, and the bridge exposes nothing more.

const bridgePath = "/_sbx/bridge"

// bridgeScript is the snippet injected into the page: it connects back to the box, runs each eval it receives and
// sends the result back. Deliberately minimal: every action is expressed in JS, with no separate click/type command set.
const bridgeScript = `(function(){
  if (window.__sbxBridge) return;
  window.__sbxBridge = true;
  var url = (location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '` + bridgePath + `';
  var ws, retry = 0;
  function connect(){
    try { ws = new WebSocket(url); } catch (e) { return setTimeout(connect, 2000); }
    ws.onopen = function(){ retry = 0; };
    ws.onclose = function(){ retry = Math.min(retry + 1, 10); setTimeout(connect, 500 * retry); };
    ws.onmessage = function(ev){
      var msg;
      try { msg = JSON.parse(ev.data); } catch (e) { return; }
      if (!msg || !msg.id) return;
      var out = { id: msg.id };
      try {
        var value = (0, eval)(msg.js);
        Promise.resolve(value).then(function(v){
          out.result = v === undefined ? null : v;
          ws.send(JSON.stringify(out));
        }, function(err){
          out.error = String(err && err.message || err);
          ws.send(JSON.stringify(out));
        });
        return;
      } catch (err) {
        out.error = String(err && err.message || err);
      }
      ws.send(JSON.stringify(out));
    };
  }
  connect();
})();`

// bridgeTag is what gets injected into HTML. It uses src rather than inlining the script: when the page's CSP blocks
// inline scripts, an external file still passes as self.
const bridgeTag = `<script src="` + bridgePath + `.js" defer></script>`

type bridgeReply struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// Bridge tracks the connected pages and the pending requests.
type Bridge struct {
	mu      sync.Mutex
	pages   []*bridgePage
	seq     int
	waiting map[string]chan bridgeReply
}

type bridgePage struct {
	ws  *websocket.Conn
	mu  sync.Mutex
	url string
}

func NewBridge() *Bridge {
	return &Bridge{waiting: map[string]chan bridgeReply{}}
}

// Pages returns the number of pages currently connected.
func (b *Bridge) Pages() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pages)
}

func (b *Bridge) add(p *bridgePage) {
	b.mu.Lock()
	b.pages = append(b.pages, p)
	b.mu.Unlock()
}

func (b *Bridge) remove(p *bridgePage) {
	b.mu.Lock()
	for i, x := range b.pages {
		if x == p {
			b.pages = append(b.pages[:i], b.pages[i+1:]...)
			break
		}
	}
	b.mu.Unlock()
}

// newest returns the page that connected last: the tab the person just opened is the one they are looking at.
func (b *Bridge) newest() *bridgePage {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pages) == 0 {
		return nil
	}
	return b.pages[len(b.pages)-1]
}

var errNoPage = errors.New("no page is connected to this box: nobody has one of its pages open (a version handed over with sandbox_review, or Use it in the app)")

// Eval runs JS on the page the person is looking at and waits for the result.
func (b *Bridge) Eval(js string, timeout time.Duration) (json.RawMessage, error) {
	page := b.newest()
	if page == nil {
		return nil, errNoPage
	}
	b.mu.Lock()
	b.seq++
	id := "e" + strconv.Itoa(b.seq)
	ch := make(chan bridgeReply, 1)
	b.waiting[id] = ch
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.waiting, id)
		b.mu.Unlock()
	}()

	payload, _ := json.Marshal(map[string]string{"id": id, "js": js})
	page.mu.Lock()
	err := page.ws.WriteMessage(websocket.TextMessage, payload)
	page.mu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case reply := <-ch:
		if reply.Error != "" {
			return nil, errors.New(reply.Error)
		}
		return reply.Result, nil
	case <-time.After(timeout):
		return nil, errors.New("the page did not answer in time")
	}
}

func (b *Bridge) deliver(id string, reply bridgeReply) {
	b.mu.Lock()
	ch := b.waiting[id]
	b.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- reply:
	default:
	}
}

var bridgeUpgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

// handleBridgeSocket is the end the page connects back to.
func (b *Box) handleBridgeSocket(w http.ResponseWriter, r *http.Request) {
	ws, err := bridgeUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	page := &bridgePage{ws: ws, url: r.Header.Get("Referer")}
	b.bridge.add(page)
	defer b.bridge.remove(page)
	for {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			return
		}
		var msg struct {
			ID     string          `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  string          `json:"error"`
		}
		if json.Unmarshal(raw, &msg) != nil || msg.ID == "" {
			continue
		}
		b.bridge.deliver(msg.ID, bridgeReply{Result: msg.Result, Error: msg.Error})
	}
}

func (b *Box) handleBridgeScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, bridgeScript)
}

// handleSceneAction is called by control: it runs JS on the page the person is looking at.
func (b *Box) handleSceneAction(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JS         string `json:"js"`
		TimeoutSec int    `json:"timeoutSec"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(req.JS) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("js is required"))
		return
	}
	timeout := time.Duration(req.TimeoutSec) * time.Second
	if timeout <= 0 || timeout > 60*time.Second {
		timeout = 15 * time.Second
	}
	result, err := b.bridge.Eval(req.JS, timeout)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, errNoPage) {
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]any{"error": err.Error(), "pages": b.bridge.Pages()})
		return
	}
	b.touch()
	writeJSON(w, http.StatusOK, map[string]any{"result": result, "pages": b.bridge.Pages()})
}

// injectBridge injects the script tags for the bridge and the review toolbar loader (review.go) into HTML responses.
// Only successful text/html responses are touched, and only once; other types (JSON, images, JS) pass through unchanged.
func injectBridge(body []byte, contentType string) ([]byte, bool) {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "text/html") {
		return body, false
	}
	if bytes.Contains(body, []byte(bridgePath+".js")) {
		return body, false
	}
	lower := bytes.ToLower(body)
	tags := []byte(bridgeTag + reviewTag)
	if i := bytes.Index(lower, []byte("</head>")); i >= 0 {
		return append(append(append([]byte{}, body[:i]...), tags...), body[i:]...), true
	}
	if i := bytes.Index(lower, []byte("<body")); i >= 0 {
		// Without </head>, insert before <body>, still ahead of the page's own scripts.
		return append(append(append([]byte{}, body[:i]...), tags...), body[i:]...), true
	}
	return body, false
}
