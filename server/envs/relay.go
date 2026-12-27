package envs

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/brand"
	"github.com/parallel-preview/parallelpreview/server/tunnel"
)

const (
	sessionFresh  = 60 * time.Second
	sessionStale  = 3 * time.Minute
	openTimeout   = 15 * time.Second
	connTokenPref = "psbx_conn_"
)

var heartbeatEvery = 15 * time.Second

// Relay accepts customers' connectors and opens connections to private addresses on behalf of boxes.
// A connector's session lives only on the control task it connected to; when a box's request lands on another task, it is forwarded
// over the internal port (PeerAddr) using env_connection_sessions.
type Relay struct {
	store         *Store
	selfAddr      string // this control task's internal address (task IP:peer port); empty means a single task, no forwarding
	internalToken string

	mu       sync.Mutex
	local    map[string]*session // session id → session
	draining bool
}

type session struct {
	id     string
	connID string
	mux    *yamux.Session
}

func NewRelay(store *Store, selfAddr, internalToken string) *Relay {
	return &Relay{store: store, selfAddr: selfAddr, internalToken: internalToken, local: map[string]*session{}}
}

func hashToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

var upgrader = websocket.Upgrader{ReadBufferSize: 32 << 10, WriteBufferSize: 32 << 10}

// ConnectorHandler is GET /v1/connector: the connector connects with Bearer psbx_conn_…, upgrades to WebSocket and runs yamux; control opens the streams.
func (r *Relay) ConnectorHandler(c *gin.Context) {
	token := boxes.BearerToken(c.Request)
	if !strings.HasPrefix(token, connTokenPref) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "send Authorization: Bearer psbx_conn_…"})
		return
	}
	conn, err := r.store.ConnectionByTokenHash(c.Request.Context(), hashToken(token))
	if errors.Is(err, ErrNotFound) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unknown connector token"})
		return
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "lookup failed"})
		return
	}
	if r.isDraining() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "restarting, reconnect"})
		return
	}
	ws, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	mux, err := yamux.Client(tunnel.NewConn(ws, 0), tunnel.YamuxConfig())
	if err != nil {
		_ = ws.Close()
		return
	}
	version := strings.TrimSpace(c.GetHeader("X-Psbx-Connector-Version"))
	if len(version) > 40 {
		version = version[:40]
	}
	s := &session{id: boxes.NewID(), connID: conn.ID, mux: mux}
	ctx := context.WithoutCancel(c.Request.Context())
	if err := r.store.InsertSession(ctx, &Session{ID: s.id, ConnectionID: conn.ID, TaskAddr: r.selfAddr, RemoteAddr: c.ClientIP(), ConnectorVersion: version}); err != nil {
		log.Printf("[connector] record session of %s: %v", conn.ID, err)
		_ = mux.Close()
		return
	}
	_ = r.store.TouchConnection(ctx, conn.ID, version)
	r.mu.Lock()
	r.local[s.id] = s
	r.mu.Unlock()
	log.Printf("[connector] %s（%s）connected from %s version=%s session=%s", conn.ID, conn.Name, c.ClientIP(), version, s.id)
	// Measure the round trip right away so rttMs doesn't wait for the next heartbeat.
	go r.measureRTT(ctx, s)
	<-mux.CloseChan()
	r.mu.Lock()
	delete(r.local, s.id)
	r.mu.Unlock()
	if err := r.store.DeleteSession(ctx, s.id); err != nil {
		log.Printf("[connector] drop session %s: %v", s.id, err)
	}
	_ = r.store.TouchConnection(ctx, conn.ID, version)
	log.Printf("[connector] %s session %s closed", conn.ID, s.id)
}

func (r *Relay) isDraining() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.draining
}

// Online reports whether a connector is attached to this connection now (a session with a fresh heartbeat on any control task).
func (r *Relay) Online(ctx context.Context, connID string) (bool, int) {
	online, n, _ := r.Status(ctx, connID)
	return online, n
}

// Status is Online plus the round-trip time: the smallest measured value (ms) among sessions with fresh heartbeats, nil if none measured yet.
// Every box connection through the connector adds at least this much, so performance measurements are only good for ratios.
func (r *Relay) Status(ctx context.Context, connID string) (bool, int, *int) {
	list, err := r.store.LiveSessions(ctx, connID, sessionFresh)
	if err != nil {
		return false, 0, nil
	}
	var rtt *int
	for _, x := range list {
		if x.RTTMs != nil && (rtt == nil || *x.RTTMs < *rtt) {
			rtt = x.RTTMs
		}
	}
	return len(list) > 0, len(list), rtt
}

// pingTimeout is how long one round-trip measurement may wait; on timeout nothing is recorded and the next heartbeat tries again.
const pingTimeout = 5 * time.Second

// measureRTT sends one yamux ping on a local session and records the round trip in ms on the session row (rtt_ms).
func (r *Relay) measureRTT(ctx context.Context, s *session) {
	type pong struct {
		rtt time.Duration
		err error
	}
	ch := make(chan pong, 1)
	go func() {
		rtt, err := s.mux.Ping()
		ch <- pong{rtt, err}
	}()
	var p pong
	select {
	case p = <-ch:
	case <-time.After(pingTimeout):
		return
	case <-ctx.Done():
		return
	}
	if p.err != nil {
		return
	}
	if err := r.store.SetSessionRTT(ctx, s.id, int(p.rtt.Milliseconds())); err != nil {
		log.Printf("[connector] record rtt of session %s: %v", s.id, err)
	}
}

// measureAll measures every local session concurrently; a stuck one doesn't hold up the others, waiting at most pingTimeout.
func (r *Relay) measureAll(ctx context.Context) {
	r.mu.Lock()
	list := make([]*session, 0, len(r.local))
	for _, s := range r.local {
		list = append(list, s)
	}
	r.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.measureRTT(ctx, s)
		}()
	}
	wg.Wait()
}

// DialForBox implements boxes.TunnelDialer: it finds the connection in the environment allowed to reach host:port and dials through its connector.
func (r *Relay) DialForBox(ctx context.Context, tenantID, environmentID, host string, port int) (net.Conn, error) {
	host = tunnel.NormalizeHost(host)
	target := tunnel.Target(host, port)
	conn, err := r.store.ConnectionForEndpoint(ctx, environmentID, host, port)
	if errors.Is(err, ErrNotFound) {
		return nil, &boxes.UserError{Status: http.StatusForbidden, Msg: fmt.Sprintf("%s is not listed in any connection of this environment; add it in the %s app (Environments)", target, brand.Name)}
	}
	if err != nil {
		return nil, err
	}
	if conn.TenantID != tenantID {
		return nil, &boxes.UserError{Status: http.StatusForbidden, Msg: "connection belongs to another tenant"}
	}
	return r.dial(ctx, conn, host, port)
}

// dialError means the connector couldn't reach the target; another session would fail too, so it goes straight back to the box.
type dialError struct{ msg string }

func (e *dialError) Error() string { return e.msg }

func (r *Relay) dial(ctx context.Context, conn *Connection, host string, port int) (net.Conn, error) {
	target := tunnel.Target(host, port)
	// A local session that isn't draining is fastest; then other tasks; a local draining one is last (it still works until the connector moves).
	var localActive, localDraining []*session
	r.mu.Lock()
	for _, s := range r.local {
		if s.connID != conn.ID {
			continue
		}
		if r.draining {
			localDraining = append(localDraining, s)
		} else {
			localActive = append(localActive, s)
		}
	}
	r.mu.Unlock()
	var lastErr error
	try := func(open func() (net.Conn, error)) (net.Conn, bool, error) {
		c, err := open()
		if err == nil {
			return c, true, nil
		}
		var de *dialError
		if errors.As(err, &de) {
			return nil, true, &boxes.UserError{Status: http.StatusBadGateway, Msg: fmt.Sprintf("the connector %q could not reach %s: %s", conn.Name, target, de.msg)}
		}
		lastErr = err
		return nil, false, nil
	}
	for _, s := range localActive {
		if c, done, err := try(func() (net.Conn, error) { return openStream(s.mux, host, port) }); done {
			return c, err
		}
	}
	if r.selfAddr != "" {
		rows, err := r.store.LiveSessions(ctx, conn.ID, sessionFresh)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.TaskAddr == r.selfAddr || row.TaskAddr == "" {
				continue
			}
			row := row
			if c, done, err := try(func() (net.Conn, error) { return r.openPeer(ctx, row, host, port) }); done {
				return c, err
			}
		}
	}
	for _, s := range localDraining {
		if c, done, err := try(func() (net.Conn, error) { return openStream(s.mux, host, port) }); done {
			return c, err
		}
	}
	if lastErr != nil {
		log.Printf("[connector] %s: no usable session for %s: %v", conn.ID, target, lastErr)
	}
	return nil, &boxes.UserError{Status: http.StatusServiceUnavailable, Msg: fmt.Sprintf("the connector %q of this environment is offline; start it in your network (docker run … parallelsandbox connector) and retry", conn.Name)}
}

// openStream opens a stream to host:port on the connector's session and returns it once the connector replies that it connected.
func openStream(mux *yamux.Session, host string, port int) (net.Conn, error) {
	stream, err := mux.OpenStream()
	if err != nil {
		return nil, err
	}
	_ = stream.SetDeadline(time.Now().Add(openTimeout))
	if err := tunnel.WriteLine(stream, tunnel.Open{Host: host, Port: port}); err != nil {
		_ = stream.Close()
		return nil, err
	}
	br := bufio.NewReader(stream)
	var rep tunnel.Reply
	if err := tunnel.ReadLine(br, &rep); err != nil {
		_ = stream.Close()
		return nil, err
	}
	_ = stream.SetDeadline(time.Time{})
	if !rep.OK {
		_ = stream.Close()
		return nil, &dialError{msg: rep.Error}
	}
	return &tunnel.BufConn{Conn: stream, R: br}, nil
}

// peerReply is an error returned by another control task on the internal port (the HTTP body before upgrading).
type peerReply struct {
	Error string `json:"error"`
	Dial  bool   `json:"dial"`
}

func (r *Relay) openPeer(ctx context.Context, row *Session, host string, port int) (net.Conn, error) {
	q := url.Values{"session": {row.ID}, "connection": {row.ConnectionID}, "host": {host}, "port": {strconv.Itoa(port)}}
	u := "ws://" + row.TaskAddr + "/peer/tunnel?" + q.Encode()
	h := http.Header{}
	h.Set("X-Internal-Token", r.internalToken)
	d := websocket.Dialer{HandshakeTimeout: openTimeout}
	ws, resp, err := d.DialContext(ctx, u, h)
	if err != nil {
		if resp != nil {
			defer resp.Body.Close()
			var pr peerReply
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			if json.Unmarshal(raw, &pr) == nil && pr.Dial {
				return nil, &dialError{msg: pr.Error}
			}
			return nil, fmt.Errorf("peer %s: HTTP %d %s", row.TaskAddr, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		return nil, fmt.Errorf("peer %s: %w", row.TaskAddr, err)
	}
	return tunnel.NewConn(ws, 30*time.Second), nil
}

// PeerHandler is GET /peer/tunnel on the internal port: another control task asks, for a box, for a connection through a session on this task.
func (r *Relay) PeerHandler(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path != "/peer/tunnel" {
		http.NotFound(w, req)
		return
	}
	if r.internalToken == "" || !tokenEqual(req.Header.Get("X-Internal-Token"), r.internalToken) {
		http.Error(w, `{"error":"bad internal token"}`, http.StatusUnauthorized)
		return
	}
	q := req.URL.Query()
	port, err := strconv.Atoi(q.Get("port"))
	host := tunnel.NormalizeHost(q.Get("host"))
	if err != nil || host == "" {
		http.Error(w, `{"error":"host and port are required"}`, http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	s := r.local[q.Get("session")]
	if s == nil {
		for _, x := range r.local {
			if x.connID == q.Get("connection") {
				s = x
				break
			}
		}
	}
	r.mu.Unlock()
	writeJSON := func(status int, v peerReply) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	if s == nil {
		writeJSON(http.StatusServiceUnavailable, peerReply{Error: "no session of this connection on this task"})
		return
	}
	up, err := openStream(s.mux, host, port)
	if err != nil {
		var de *dialError
		if errors.As(err, &de) {
			writeJSON(http.StatusBadGateway, peerReply{Error: de.msg, Dial: true})
			return
		}
		writeJSON(http.StatusServiceUnavailable, peerReply{Error: err.Error()})
		return
	}
	ws, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		_ = up.Close()
		return
	}
	tunnel.Pipe(tunnel.NewConn(ws, 30*time.Second), up)
}

// Reset clears session rows left by a previous run at the same address (that task is gone and its connectors disconnected). Call before accepting connections.
func (r *Relay) Reset(ctx context.Context) error {
	if r.selfAddr == "" {
		return nil
	}
	return r.store.DeleteSessionsAt(ctx, r.selfAddr)
}

// Run heartbeats local sessions every heartbeatEvery and clears rows left by dead tasks; sessions whose connection was deleted (rows deleted with it) are closed.
func (r *Relay) Run(ctx context.Context) {
	t := time.NewTicker(heartbeatEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			r.closeAll()
			return
		case <-t.C:
		}
		r.mu.Lock()
		ids := make([]string, 0, len(r.local))
		for id := range r.local {
			ids = append(ids, id)
		}
		r.mu.Unlock()
		if err := r.store.HeartbeatSessions(ctx, ids); err != nil {
			log.Printf("[connector] heartbeat: %v", err)
			continue
		}
		r.measureAll(ctx)
		if len(ids) > 0 {
			alive, err := r.store.ExistingSessions(ctx, ids)
			if err == nil {
				for _, id := range ids {
					if !alive[id] {
						r.closeSession(id, "its connection was deleted")
					}
				}
			}
		}
		if _, err := r.store.DeleteStaleSessions(ctx, sessionStale); err != nil {
			log.Printf("[connector] clean stale sessions: %v", err)
		}
	}
}

func (r *Relay) closeSession(id, why string) {
	r.mu.Lock()
	s := r.local[id]
	r.mu.Unlock()
	if s != nil {
		log.Printf("[connector] closing session %s: %s", id, why)
		_ = s.mux.Close()
	}
}

// Disconnect kicks every connector attached to a connection (used after token rotation): local ones close now, others at their next heartbeat.
func (r *Relay) Disconnect(ctx context.Context, connID string) {
	if err := r.store.DeleteSessionsOf(ctx, connID); err != nil {
		log.Printf("[connector] drop sessions of %s: %v", connID, err)
	}
	r.mu.Lock()
	var list []*session
	for _, s := range r.local {
		if s.connID == connID {
			list = append(list, s)
		}
	}
	r.mu.Unlock()
	for _, s := range list {
		log.Printf("[connector] closing session %s: token of %s was replaced", s.id, connID)
		_ = s.mux.Close()
	}
}

func (r *Relay) closeAll() {
	r.mu.Lock()
	list := make([]*session, 0, len(r.local))
	for _, s := range r.local {
		list = append(list, s)
	}
	r.mu.Unlock()
	for _, s := range list {
		_ = s.mux.Close()
	}
}

// Drain is called when this control task leaves the ALB: new connections prefer other tasks, and each attached connector is asked to open
// another session (which lands on a new task).
// Old sessions stay, so connections already in use run to completion.
func (r *Relay) Drain() int {
	r.mu.Lock()
	r.draining = true
	list := make([]*session, 0, len(r.local))
	ids := make([]string, 0, len(r.local))
	for id, s := range r.local {
		list = append(list, s)
		ids = append(ids, id)
	}
	r.mu.Unlock()
	if err := r.store.MarkSessionsDraining(context.Background(), ids); err != nil {
		log.Printf("[connector] mark draining: %v", err)
	}
	for _, s := range list {
		stream, err := s.mux.OpenStream()
		if err != nil {
			continue
		}
		_ = tunnel.WriteLine(stream, tunnel.Open{Type: tunnel.OpenReconnect})
		_ = stream.Close()
	}
	return len(list)
}

func tokenEqual(a, b string) bool {
	if len(a) != len(b) || a == "" {
		return false
	}
	var v byte
	for i := 0; i < len(a); i++ {
		v |= a[i] ^ b[i]
	}
	return v == 0
}
