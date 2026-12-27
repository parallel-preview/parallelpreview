package box

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// link.go — box-to-box links. After another box B of the same tenant declares {name, port, fromBox: this box, fromPort},
// B's boxd sends connections to name:port through control's tunnel as a private address; control recognizes a link
// and calls GET /link?port=<fromPort> here with this box's box token:
//   dial 127.0.0.1:<port> first; if that fails, answer with an HTTP error (not yet upgraded; control passes it verbatim
//   to B, which writes it to its private-endpoints.log);
//   only once connected, upgrade to WebSocket and copy bytes in the same format as private addresses (one binary
//   message per chunk, an empty message is a half-close).
// Open connections count as the box being busy (not released when idle, not frozen by control) and are closed on
// release; at most maxServedLinks at once, beyond that 503.

// maxServedLinks is the limit on concurrently served link connections; tests lower it.
var maxServedLinks = 1024

var linkUpgrader = websocket.Upgrader{ReadBufferSize: 32 << 10, WriteBufferSize: 32 << 10}

type linkServer struct {
	mu     sync.Mutex
	conns  map[*servedLink]struct{}
	active int
	opened int
}

// servedLink is a link being served: the WebSocket to control, the TCP connection to the program in the box, and when it opened.
type servedLink struct {
	ws, tcp net.Conn
	opened  time.Time
}

func newLinkServer() *linkServer { return &linkServer{conns: map[*servedLink]struct{}{}} }

// reserve takes a slot; it returns false when full.
func (l *linkServer) reserve() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active >= maxServedLinks {
		return false
	}
	l.active++
	l.opened++
	return true
}

// release returns a slot and, when sl is not nil, stops tracking it.
func (l *linkServer) release(sl *servedLink) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active--
	delete(l.conns, sl)
}

func (l *linkServer) track(sl *servedLink) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.conns[sl] = struct{}{}
}

// Active is the number of links currently connected.
func (l *linkServer) Active() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.active
}

// CloseAll closes every connected link (on release) and returns how many it closed.
func (l *linkServer) CloseAll() int { return l.CloseStale(time.Now().Add(time.Hour)) }

// CloseStale closes links opened before before: after a thaw, the WebSocket to control under links opened before the
// freeze is already gone; links opened after the thaw (such as the one that woke this box) are fine and stay. It returns
// how many it closed.
func (l *linkServer) CloseStale(before time.Time) int {
	l.mu.Lock()
	list := make([]*servedLink, 0, len(l.conns))
	for sl := range l.conns {
		if sl.opened.Before(before) {
			list = append(list, sl)
		}
	}
	l.mu.Unlock()
	for _, sl := range list {
		_ = sl.ws.Close()
		_ = sl.tcp.Close()
	}
	return len(list)
}

func (b *Box) handleLink(w http.ResponseWriter, r *http.Request) {
	if !b.requireReady(w) {
		return
	}
	port, err := strconv.Atoi(r.URL.Query().Get("port"))
	if err != nil || port < 1 || port > 65535 {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("port must be 1 to 65535, got %q", r.URL.Query().Get("port")))
		return
	}
	if what, own := boxdPorts[port]; own {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("port %d in box %s is %s; point the link's fromPort at the port your process listens on", port, b.boot.BoxID, what))
		return
	}
	if !websocket.IsWebSocketUpgrade(r) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("GET /link needs a WebSocket upgrade"))
		return
	}
	if !b.links.reserve() {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("box %s already serves %d link connections; close some and retry", b.boot.BoxID, maxServedLinks))
		return
	}
	up, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 5*time.Second)
	if err != nil {
		b.links.release(nil)
		writeErr(w, http.StatusBadGateway, fmt.Errorf("nothing listens on port %d in box %s", port, b.boot.BoxID))
		return
	}
	// Connecting counts as one activity; while connected, links.Active keeps the box busy; closing does not count as activity.
	b.touch()
	ws, err := linkUpgrader.Upgrade(w, r, nil)
	if err != nil {
		_ = up.Close()
		b.links.release(nil)
		return
	}
	sl := &servedLink{ws: newWSConn(ws), tcp: up, opened: time.Now()}
	b.links.track(sl)
	pipe(up, sl.ws)
	b.links.release(sl)
}
