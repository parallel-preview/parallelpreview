package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// private.go: the environment's private addresses. On claim, control sends endpoints[{host, port}] (the ones
// the customer listed in the environment's connection). boxd makes connections to these addresses from inside
// the box (containers included) land on itself, then opens one WebSocket per connection to control's
// /v1/internal/boxes/:id/tunnel, and control reaches the real address through the customer's connector.
//   Hostnames: each name gets its own address (routes.go, 198.18.0.0/15), and dnsmasq resolves the name to it.
//   IPs: also get an address for boxd to listen on; connections to the original IP:port are redirected by rule.
// The tunnel entry boxd opens for each host:port listens on a random port at that address, not the real port:
// an environment's ALB is usually host:80, but :80 is boxd's own scene entry, and the tenant's program may also
// listen on the same port as an environment address. Rules redirect connections for host:port to the entry.
// When a connection fails (not listed, connector offline, connector cannot reach it), the reason control
// returns is written to /work/.sbx/logs/private-endpoints.log.

type PrivateEndpoint struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

type PrivateEndpointStatus struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	// LocalIP:LocalPort is the tunnel entry boxd opened inside the box for this address.
	LocalIP   string `json:"localIp"`
	LocalPort int    `json:"localPort"`
	Active    int    `json:"active"`
	Opened    int    `json:"opened"`
	Failed    int    `json:"failed"`
	LastError string `json:"lastError,omitempty"`
}

const maxPrivate = 200

// PrivateFailure summarizes failed connections to one address over a period. Programs in the box only see
// connection reset; the real reason (connector offline, connector side cannot resolve or reach it) is here,
// and sandbox_exec results carry the ones from the command's run.
type PrivateFailure struct {
	Target string `json:"target"`
	Error  string `json:"error"`
	Count  int    `json:"count"`
}

type privateFailureAt struct {
	at          time.Time
	target, err string
}

// maxRecentFailures is how many recent failures are kept; they are only matched against a foreground
// command's run, so few are needed.
const maxRecentFailures = 200

// PrivateTunnel opens a connection to a private address (in practice a WebSocket to control).
type PrivateTunnel func(ctx context.Context, host string, port int) (net.Conn, error)

func validPrivateHost(h string) bool {
	if net.ParseIP(h) != nil {
		return net.ParseIP(h).To4() != nil
	}
	return serviceNameRe.MatchString(h) && len(h) <= 253
}

func ValidatePrivateEndpoints(eps []PrivateEndpoint, services []ServiceSpec) error {
	if len(eps) > maxPrivate {
		return fmt.Errorf("at most %d endpoints", maxPrivate)
	}
	names := map[string]bool{}
	type addrService struct {
		rng  *net.IPNet
		port int
		name string
	}
	var addrServices []addrService
	for _, s := range services {
		names[s.Name] = true
		if rng, _, _ := ParseServiceAddrRange(s.Name); rng != nil {
			addrServices = append(addrServices, addrService{rng: rng, port: s.Port, name: s.Name})
		}
	}
	seen := map[string]bool{}
	for i, e := range eps {
		if !validPrivateHost(e.Host) {
			return fmt.Errorf("endpoints[%d].host %q is neither a hostname nor an IPv4 address", i, e.Host)
		}
		if e.Port < 1 || e.Port > 65535 {
			return fmt.Errorf("endpoints[%d].port %d is outside 1 to 65535", i, e.Port)
		}
		if names[e.Host] {
			return fmt.Errorf("%q is both a service in the box and an address of the environment", e.Host)
		}
		if ip := net.ParseIP(e.Host); ip != nil {
			for _, as := range addrServices {
				if as.port == e.Port && as.rng.Contains(ip) {
					return fmt.Errorf("environment address %s:%d falls inside the range of service %q in the box", e.Host, e.Port, as.name)
				}
			}
		}
		k := net.JoinHostPort(e.Host, strconv.Itoa(e.Port))
		if seen[k] {
			return fmt.Errorf("endpoints lists %s twice", k)
		}
		seen[k] = true
	}
	return nil
}

type privateListener struct {
	ep        PrivateEndpoint
	localIP   string
	localPort int
	ln        net.Listener

	mu        sync.Mutex
	active    int
	opened    int
	failed    int
	lastError string
}

type PrivateNet struct {
	dial    PrivateTunnel
	logPath string
	addMu   sync.Mutex // one Add batch at a time

	mu        sync.Mutex
	router    *Router
	ctx       context.Context
	listeners []*privateListener
	ipOf      map[string]string // address assigned to each host (name or IP)
	hosts     map[string]string // hostname -> its address (for dnsmasq)
	rules     []DNATRule
	conns     map[net.Conn]time.Time // open connections and when each started
	recent    []privateFailureAt     // recent failed connections, oldest first
	cancel    context.CancelFunc
	wg        sync.WaitGroup
}

func NewPrivateNet(dial PrivateTunnel, logPath string) *PrivateNet {
	return &PrivateNet{dial: dial, logPath: logPath, hosts: map[string]string{}, conns: map[net.Conn]time.Time{}}
}

// track remembers open connections so Stop closes them too; returns false if already stopped.
func (p *PrivateNet) track(cs ...net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancel == nil {
		return false
	}
	now := time.Now()
	for _, c := range cs {
		p.conns[c] = now
	}
	return true
}

func (p *PrivateNet) untrack(cs ...net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range cs {
		delete(p.conns, c)
	}
}

// DropStale closes private connections opened before `before` and returns how many it closed.
// Used after freeze/thaw: each private connection sits on a WebSocket to control, whose far end broke
// while frozen, but programs in the box still hold the same socket after thaw. Writes go in and no reply
// ever comes, which looks like the program is broken. The connection cannot be recovered; the best we can
// do is make it fail at once so the caller reconnects. Connections opened after thaw (such as the one that
// woke the box) are fine and left alone.
func (p *PrivateNet) DropStale(before time.Time) int {
	p.mu.Lock()
	conns := make([]net.Conn, 0, len(p.conns))
	for c, opened := range p.conns {
		if opened.Before(before) {
			conns = append(conns, c)
		}
	}
	p.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	if len(conns) > 0 {
		p.logf("closed %d private connections that broke while the box was frozen; reconnect and they work again", len(conns))
	}
	return len(conns)
}

// Start assigns each host an address (router binds it on lo), opens a tunnel entry on a random port at that
// address for each host:port, and redirects connections to "host:port" (hostnames via their address, IPs via
// the original IP) to the entry. Returns hostname -> address, for DNS.
// Call it even with no endpoints: a later Add (a running box gaining a link) uses the router recorded here.
// On failure the entries already opened are closed; the caller runs router.Reset for assigned addresses and rules.
func (p *PrivateNet) Start(eps []PrivateEndpoint, r *Router) (map[string]string, error) {
	ctx, cancel := context.WithCancel(context.Background())
	p.mu.Lock()
	p.router, p.ctx, p.cancel = r, ctx, cancel
	p.ipOf, p.hosts, p.rules = map[string]string{}, map[string]string{}, nil
	p.mu.Unlock()
	hosts, err := p.Add(eps)
	if err != nil {
		p.Stop()
		return nil, err
	}
	return hosts, nil
}

// Add adds private addresses (a running box gaining a link, which is also a host:port). Existing host:port
// pairs are untouched; new hosts get new addresses and tunnel entries, and the rules are reapplied as a whole.
// On failure the entries and addresses opened in this batch are released and the old ones stay. Returns all
// hostname -> address, for DNS. Addresses are assigned in hostname order (the same config always gets the same addresses).
func (p *PrivateNet) Add(eps []PrivateEndpoint) (map[string]string, error) {
	p.addMu.Lock()
	defer p.addMu.Unlock()
	p.mu.Lock()
	r, ctx := p.router, p.ctx
	have := make(map[string]bool, len(p.listeners))
	for _, pl := range p.listeners {
		have[net.JoinHostPort(pl.ep.Host, strconv.Itoa(pl.ep.Port))] = true
	}
	ipOf := make(map[string]string, len(p.ipOf))
	for k, v := range p.ipOf {
		ipOf[k] = v
	}
	hosts := make(map[string]string, len(p.hosts))
	for k, v := range p.hosts {
		hosts[k] = v
	}
	rules := append([]DNATRule(nil), p.rules...)
	p.mu.Unlock()
	if r == nil || ctx == nil {
		return nil, errNotClaimed
	}
	sorted := append([]PrivateEndpoint(nil), eps...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Host != sorted[j].Host {
			return sorted[i].Host < sorted[j].Host
		}
		return sorted[i].Port < sorted[j].Port
	})
	var added []*privateListener
	var newIPs []string
	undo := func(err error) (map[string]string, error) {
		for _, pl := range added {
			_ = pl.ln.Close()
		}
		for _, ip := range newIPs {
			r.Release(ip)
		}
		return nil, err
	}
	for _, e := range sorted {
		if _, ok := ipOf[e.Host]; ok || have[net.JoinHostPort(e.Host, strconv.Itoa(e.Port))] {
			continue
		}
		ip, err := r.Alloc()
		if err != nil {
			return undo(fmt.Errorf("address for %s: %w", e.Host, err))
		}
		ipOf[e.Host] = ip
		newIPs = append(newIPs, ip)
	}
	for _, e := range sorted {
		k := net.JoinHostPort(e.Host, strconv.Itoa(e.Port))
		if have[k] {
			continue
		}
		have[k] = true
		ip := ipOf[e.Host]
		ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
		if err != nil {
			return undo(fmt.Errorf("listen for %s:%d on %s: %w", e.Host, e.Port, ip, err))
		}
		port := ln.Addr().(*net.TCPAddr).Port
		added = append(added, &privateListener{ep: e, localIP: ip, localPort: port, ln: ln})
		dest := ip + "/32"
		if net.ParseIP(e.Host) != nil {
			dest = e.Host + "/32"
		} else {
			hosts[e.Host] = ip
		}
		rules = append(rules, DNATRule{Dest: dest, Port: e.Port, ToIP: ip, ToPort: port})
	}
	if len(added) == 0 {
		return hosts, nil
	}
	if err := r.Set("private", rules); err != nil {
		return undo(err)
	}
	p.mu.Lock()
	p.listeners = append(p.listeners, added...)
	p.ipOf, p.hosts, p.rules = ipOf, hosts, rules
	p.mu.Unlock()
	for _, pl := range added {
		p.wg.Add(1)
		go p.serve(ctx, pl)
	}
	return hosts, nil
}

// ErrNoPrivateEndpoint means the host:port to take over is not a private address of this box (a link or environment address).
var ErrNoPrivateEndpoint = errors.New("not a private endpoint of this box")

// Has returns which ports of this host are private addresses.
func (p *PrivateNet) Has(host string) []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	var ports []int
	for _, pl := range p.listeners {
		if pl.ep.Host == host {
			ports = append(ports, pl.ep.Port)
		}
	}
	sort.Ints(ports)
	return ports
}

// Detach removes one private address (host:port): reapplies the rules as a whole, closes its tunnel entry,
// and closes the open connections going through it. The address is not returned to the router but to the
// caller: TakeOver lets the service of the same name keep using it, so programs with cached DNS still connect.
// If another port of the same host is also a private address, nothing is detached (a name cannot be a service
// on one port and go through the connector or a link on another). Returns the detached address and the
// remaining hostname -> address (for DNS).
func (p *PrivateNet) Detach(host string, port int) (string, map[string]string, error) {
	p.addMu.Lock()
	defer p.addMu.Unlock()
	p.mu.Lock()
	r := p.router
	var target *privateListener
	var others []int
	for _, pl := range p.listeners {
		switch {
		case pl.ep.Host != host:
		case pl.ep.Port == port:
			target = pl
		default:
			others = append(others, pl.ep.Port)
		}
	}
	switch {
	case r == nil:
		p.mu.Unlock()
		return "", nil, errNotClaimed
	case target == nil:
		p.mu.Unlock()
		return "", nil, fmt.Errorf("%s:%d is %w", host, port, ErrNoPrivateEndpoint)
	case len(others) > 0:
		p.mu.Unlock()
		return "", nil, fmt.Errorf("%s is also reached through the connector or a link on port %v; a name cannot be a service in the box on one port and go out on another", host, others)
	}
	listeners := make([]*privateListener, 0, len(p.listeners))
	for _, pl := range p.listeners {
		if pl != target {
			listeners = append(listeners, pl)
		}
	}
	rules := make([]DNATRule, 0, len(p.rules))
	for _, rule := range p.rules {
		if rule.ToIP == target.localIP && rule.ToPort == target.localPort {
			continue
		}
		rules = append(rules, rule)
	}
	hosts := make(map[string]string, len(p.hosts))
	for k, v := range p.hosts {
		if k != host {
			hosts[k] = v
		}
	}
	ipOf := make(map[string]string, len(p.ipOf))
	for k, v := range p.ipOf {
		if k != host {
			ipOf[k] = v
		}
	}
	p.mu.Unlock()
	if err := r.Set("private", rules); err != nil {
		return "", nil, err
	}
	p.mu.Lock()
	p.listeners, p.rules, p.hosts, p.ipOf = listeners, rules, hosts, ipOf
	local := target.ln.Addr().String()
	var drop []net.Conn
	for c := range p.conns {
		if la := c.LocalAddr(); la != nil && la.String() == local {
			drop = append(drop, c)
		}
	}
	out := make(map[string]string, len(hosts))
	for k, v := range hosts {
		out[k] = v
	}
	p.mu.Unlock()
	_ = target.ln.Close()
	for _, c := range drop {
		_ = c.Close()
	}
	p.logf("%s:%d is no longer reached through a tunnel: a service in the box took it over (%d open connections closed)", host, port, len(drop))
	return target.localIP, out, nil
}

// Endpoints returns every host:port currently connected (those from opening plus those added later).
func (p *PrivateNet) Endpoints() []PrivateEndpoint {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]PrivateEndpoint, 0, len(p.listeners))
	for _, pl := range p.listeners {
		out = append(out, pl.ep)
	}
	return out
}

func (p *PrivateNet) serve(ctx context.Context, pl *privateListener) {
	defer p.wg.Done()
	for {
		c, err := pl.ln.Accept()
		if err != nil {
			return
		}
		go p.handle(ctx, pl, c)
	}
}

func (p *PrivateNet) handle(ctx context.Context, pl *privateListener, c net.Conn) {
	defer c.Close()
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	up, err := p.dial(dctx, pl.ep.Host, pl.ep.Port)
	cancel()
	target := net.JoinHostPort(pl.ep.Host, strconv.Itoa(pl.ep.Port))
	pl.mu.Lock()
	if err != nil {
		pl.failed++
		pl.lastError = err.Error()
	} else {
		pl.opened++
		pl.active++
	}
	pl.mu.Unlock()
	if err != nil {
		// Record the reason before closing: by the time the program gets the reset, this command's result is sure to include it.
		p.noteFailure(target, err.Error())
		p.logf("%s: %v", target, err)
		return
	}
	defer func() {
		pl.mu.Lock()
		pl.active--
		pl.mu.Unlock()
	}()
	if !p.track(c, up) {
		_ = up.Close()
		return
	}
	defer p.untrack(c, up)
	pipe(c, up)
}

// pipe copies both ways: when one direction reads EOF it half-closes the other side, and the whole thing
// closes once both directions finish; an error in either direction closes both. Same rules as control's
// tunnel.Pipe; a half-close on the WebSocket is an empty binary message.
func pipe(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	var once sync.Once
	closeBoth := func() {
		once.Do(func() {
			_ = a.Close()
			_ = b.Close()
		})
	}
	half := func(dst, src net.Conn) {
		defer wg.Done()
		_, err := io.Copy(dst, src)
		if err == nil {
			if cw, ok := dst.(interface{ CloseWrite() error }); ok {
				err = cw.CloseWrite()
			} else {
				err = dst.Close()
			}
		}
		if err != nil {
			closeBoth()
		}
	}
	go half(a, b)
	go half(b, a)
	wg.Wait()
	closeBoth()
}

func (p *PrivateNet) logf(format string, a ...any) {
	line := time.Now().UTC().Format(time.RFC3339) + " " + fmt.Sprintf(format, a...) + "\n"
	log.Printf("[boxd] private endpoint %s", strings.TrimSpace(line))
	if p.logPath == "" {
		return
	}
	f, err := os.OpenFile(p.logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

func (p *PrivateNet) noteFailure(target, msg string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.recent = append(p.recent, privateFailureAt{at: time.Now(), target: target, err: msg})
	if n := len(p.recent); n > maxRecentFailures {
		p.recent = append([]privateFailureAt(nil), p.recent[n-maxRecentFailures:]...)
	}
}

// FailuresSince summarizes failed connections since `since`: one entry per address, ordered by first failure,
// keeping the latest reason and the count.
func (p *PrivateNet) FailuresSince(since time.Time) []PrivateFailure {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []PrivateFailure
	at := map[string]int{}
	for _, f := range p.recent {
		if f.at.Before(since) {
			continue
		}
		if i, ok := at[f.target]; ok {
			out[i].Error = f.err
			out[i].Count++
			continue
		}
		at[f.target] = len(out)
		out = append(out, PrivateFailure{Target: f.target, Error: f.err, Count: 1})
	}
	return out
}

func (p *PrivateNet) Status() []PrivateEndpointStatus {
	p.mu.Lock()
	list := append([]*privateListener(nil), p.listeners...)
	p.mu.Unlock()
	out := make([]PrivateEndpointStatus, 0, len(list))
	for _, pl := range list {
		pl.mu.Lock()
		out = append(out, PrivateEndpointStatus{Host: pl.ep.Host, Port: pl.ep.Port, LocalIP: pl.localIP, LocalPort: pl.localPort, Active: pl.active, Opened: pl.opened, Failed: pl.failed, LastError: pl.lastError})
		pl.mu.Unlock()
	}
	return out
}

// Stop closes the tunnel entries; open connections close with them. Addresses and rules live in the router; the caller runs Reset.
func (p *PrivateNet) Stop() {
	p.mu.Lock()
	list := p.listeners
	cancel := p.cancel
	conns := p.conns
	p.listeners, p.cancel, p.router, p.ctx = nil, nil, nil, nil
	p.hosts, p.ipOf, p.rules = map[string]string{}, map[string]string{}, nil
	p.conns = map[net.Conn]time.Time{}
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, pl := range list {
		_ = pl.ln.Close()
	}
	for c := range conns {
		_ = c.Close()
	}
	p.wg.Wait()
}

// ---- Tunnel to control ----

// ControlTunnel returns a PrivateTunnel that opens one WebSocket to control per connection, carrying the claim token.
// When control cannot connect, it explains why with an HTTP status and {"error": …} before the upgrade; this turns it into an error message.
func ControlTunnel(controlURL, boxID string, token func() string) PrivateTunnel {
	base := strings.Replace(strings.Replace(controlURL, "https://", "wss://", 1), "http://", "ws://", 1)
	d := websocket.Dialer{HandshakeTimeout: 30 * time.Second, Proxy: http.ProxyFromEnvironment, ReadBufferSize: 32 << 10, WriteBufferSize: 32 << 10}
	return func(ctx context.Context, host string, port int) (net.Conn, error) {
		q := url.Values{"host": {host}, "port": {strconv.Itoa(port)}}
		h := http.Header{}
		h.Set("Authorization", "Bearer "+token())
		ws, resp, err := d.DialContext(ctx, base+"/v1/internal/boxes/"+boxID+"/tunnel?"+q.Encode(), h)
		if err != nil {
			if resp != nil {
				defer resp.Body.Close()
				raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
				return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, errorText(raw))
			}
			return nil, err
		}
		return newWSConn(ws), nil
	}
}

func errorText(raw []byte) string {
	var body struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &body) == nil && body.Error != "" {
		return body.Error
	}
	return strings.TrimSpace(string(raw))
}

const (
	// wsPingEvery: send a ping this often so the ALB in between does not treat an idle tunnel as dead, and the peer always has something to answer.
	wsPingEvery = 30 * time.Second
	// wsPongWait: while waiting on the peer, if nothing arrives for this long (no data, pong, or peer ping), treat the connection as broken.
	wsPongWait = 60 * time.Second
)

// wsConn wraps a WebSocket as a net.Conn: one binary message is a chunk of bytes, and an empty one means the peer half-closed.
// When the connection dies without an RST from the peer (a failed ALB node in between, lost NAT state on the path),
// it does not wait for TCP retransmits to give up (about 15 minutes): it pings every pingEvery, and a read that
// receives nothing within pongWait times out, so pipe closes both sides and the program using the connection reconnects.
// The wait counts from when reading starts; time while this side is not reading (received data piling up) does not count.
type wsConn struct {
	ws       *websocket.Conn
	pongWait time.Duration
	reader   io.Reader
	got      bool
	eof      bool
	readMu   sync.Mutex
	writeMu  sync.Mutex
	stop     chan struct{}
	once     sync.Once
	// deadline is the read deadline the caller set with SetReadDeadline; the earlier of it and the peer wait applies.
	deadlineMu sync.Mutex
	deadline   time.Time
}

func newWSConn(ws *websocket.Conn) *wsConn {
	return newWSConnTimed(ws, wsPingEvery, wsPongWait)
}

func newWSConnTimed(ws *websocket.Conn, pingEvery, pongWait time.Duration) *wsConn {
	c := &wsConn{ws: ws, pongWait: pongWait, stop: make(chan struct{})}
	ws.SetPongHandler(func(string) error { return c.waitPeer() })
	// A ping from the peer also counts as hearing from it; answer with a pong as WebSocket requires (if that fails, the peer handles the missing pong itself).
	ws.SetPingHandler(func(data string) error {
		_ = ws.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(time.Second))
		return c.waitPeer()
	})
	go func() {
		t := time.NewTicker(pingEvery)
		defer t.Stop()
		for {
			select {
			case <-c.stop:
				return
			case <-t.C:
				// A failed send (partly written data stuck, connection broken) needs no handling here: the peer cannot pong, so the reading side times out.
				_ = ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second))
			}
		}
	}()
	return c
}

// waitPeer sets the read deadline to pongWait from now, or to the caller's own deadline if that is earlier.
func (c *wsConn) waitPeer() error {
	d := time.Now().Add(c.pongWait)
	c.deadlineMu.Lock()
	if !c.deadline.IsZero() && c.deadline.Before(d) {
		d = c.deadline
	}
	c.deadlineMu.Unlock()
	return c.ws.SetReadDeadline(d)
}

func (c *wsConn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	// Start waiting on the peer now. If the deadline cannot be set (connection already closed), the read below returns the error itself.
	_ = c.waitPeer()
	for {
		if c.eof {
			return 0, io.EOF
		}
		if c.reader == nil {
			kind, r, err := c.ws.NextReader()
			if err != nil {
				var ce *websocket.CloseError
				if errors.As(err, &ce) && (ce.Code == websocket.CloseNormalClosure || ce.Code == websocket.CloseGoingAway) {
					return 0, io.EOF
				}
				return 0, err
			}
			if kind != websocket.BinaryMessage {
				continue
			}
			c.reader, c.got = r, false
		}
		n, err := c.reader.Read(p)
		if n > 0 {
			c.got = true
		}
		if err == io.EOF {
			empty := !c.got
			c.reader = nil
			if n > 0 {
				return n, nil
			}
			if empty {
				c.eof = true
				return 0, io.EOF
			}
			continue
		}
		return n, err
	}
}

func (c *wsConn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.ws.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// CloseWrite sends an empty binary message: the peer's reads hit EOF from then on, while this side can keep reading until the peer finishes.
func (c *wsConn) CloseWrite() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.ws.WriteMessage(websocket.BinaryMessage, nil)
}

// Close sends a normal close first, then closes the underlying connection. If partly written data is stuck
// (the peer is not reading), the close message is dropped after at most one second, the underlying connection
// closes anyway, and the stuck write returns an error.
func (c *wsConn) Close() error {
	var err error
	c.once.Do(func() {
		close(c.stop)
		_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		err = c.ws.Close()
	})
	return err
}

func (c *wsConn) LocalAddr() net.Addr  { return c.ws.LocalAddr() }
func (c *wsConn) RemoteAddr() net.Addr { return c.ws.RemoteAddr() }
func (c *wsConn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	return c.ws.SetWriteDeadline(t)
}
func (c *wsConn) SetReadDeadline(t time.Time) error {
	c.deadlineMu.Lock()
	c.deadline = t
	c.deadlineMu.Unlock()
	return c.waitPeer()
}
func (c *wsConn) SetWriteDeadline(t time.Time) error { return c.ws.SetWriteDeadline(t) }
