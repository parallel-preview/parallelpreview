// Package connector is the connector customers run inside their own network. It dials out to ParallelPreview
// (/v1/connector) and runs yamux over that WebSocket; control opens a stream asking it to reach a private address,
// and once connected it relays the bytes unchanged.
package connector

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"

	"github.com/parallel-preview/parallelpreview/server/brand"
	"github.com/parallel-preview/parallelpreview/server/tunnel"
)

const dialTimeout = 10 * time.Second

type Config struct {
	// URL is the ParallelPreview API (https://api.parallelsandbox.com); it becomes wss://…/v1/connector when dialing.
	URL      string
	Token    string
	Sessions int
	Allow    Allow
	Version  string
}

// Run opens cfg.Sessions self-reconnecting sessions and, once ctx ends, returns after they have all shut down.
func Run(ctx context.Context, cfg Config) error {
	if !strings.HasPrefix(cfg.Token, "psbx_conn_") {
		return errors.New("token must start with psbx_conn_ (create a connection in the " + brand.Name + " app: Environments)")
	}
	wsURL, err := ConnectorURL(cfg.URL)
	if err != nil {
		return err
	}
	if cfg.Sessions < 1 {
		cfg.Sessions = 1
	}
	m := &manager{url: wsURL, token: cfg.Token, allow: cfg.Allow, version: cfg.Version}
	for i := range cfg.Sessions {
		m.start(ctx, i)
	}
	<-ctx.Done()
	m.wg.Wait()
	return nil
}

// ConnectorURL turns the API URL into the WebSocket URL the connector dials.
func ConnectorURL(base string) (string, error) {
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("not a URL: %q", base)
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("must be http(s): %q", base)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/v1/connector"
	return u.String(), nil
}

type manager struct {
	url     string
	token   string
	allow   Allow
	version string
	wg      sync.WaitGroup
	next    int
	mu      sync.Mutex
}

// start opens a self-reconnecting session. When control moves to another machine (Open reconnect), a new session
// is opened first, and the old one stops reconnecting once the other side closes it.
func (m *manager) start(ctx context.Context, n int) {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		backoff := time.Second
		for ctx.Err() == nil {
			replaced, connected, err := m.serve(ctx, n)
			if replaced || ctx.Err() != nil {
				return
			}
			if connected {
				backoff = time.Second
			}
			wait := backoff + time.Duration(rand.Int64N(int64(backoff/2)+1))
			log.Printf("[connector] session %d: %v; reconnecting in %s", n, err, wait.Round(time.Second))
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
		}
	}()
}

func (m *manager) serve(ctx context.Context, n int) (replaced, connected bool, err error) {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+m.token)
	h.Set("X-Psbx-Connector-Version", m.version)
	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second, Proxy: http.ProxyFromEnvironment}
	ws, resp, err := dialer.DialContext(ctx, m.url, h)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return false, false, errors.New("token rejected (was the connection deleted or the token rotated?)")
		}
		return false, false, err
	}
	conn := tunnel.NewConn(ws, 0)
	sess, err := yamux.Server(conn, tunnel.YamuxConfig())
	if err != nil {
		_ = conn.Close()
		return false, false, err
	}
	log.Printf("[connector] session %d connected", n)
	go func() {
		<-ctx.Done()
		_ = sess.Close()
	}()
	var once sync.Once
	var wasReplaced atomic.Bool
	for {
		stream, err := sess.Accept()
		if err != nil {
			_ = sess.Close()
			if wasReplaced.Load() {
				log.Printf("[connector] session %d closed after being replaced", n)
			}
			return wasReplaced.Load(), true, fmt.Errorf("session closed: %w", err)
		}
		go m.handle(ctx, stream, func() {
			once.Do(func() {
				wasReplaced.Store(true)
				m.mu.Lock()
				m.next++
				id := 100 + m.next
				m.mu.Unlock()
				log.Printf("[connector] session %d: %s asked to reconnect; opening session %d", n, brand.Name, id)
				m.start(ctx, id)
			})
		})
	}
}

func (m *manager) handle(ctx context.Context, stream net.Conn, reconnect func()) {
	r := bufio.NewReader(stream)
	_ = stream.SetReadDeadline(time.Now().Add(30 * time.Second))
	var open tunnel.Open
	if err := tunnel.ReadLine(r, &open); err != nil {
		_ = stream.Close()
		return
	}
	_ = stream.SetReadDeadline(time.Time{})
	if open.Type == tunnel.OpenReconnect {
		_ = stream.Close()
		reconnect()
		return
	}
	target := net.JoinHostPort(open.Host, strconv.Itoa(open.Port))
	if !m.allow.Permits(open.Host, open.Port) {
		log.Printf("[connector] refused %s: not in PSBX_ALLOW", target)
		_ = tunnel.WriteLine(stream, tunnel.Reply{Error: "refused by PSBX_ALLOW on the connector"})
		_ = stream.Close()
		return
	}
	d := net.Dialer{Timeout: dialTimeout}
	up, err := d.DialContext(ctx, "tcp", target)
	if err != nil {
		log.Printf("[connector] dial %s: %v", target, err)
		_ = tunnel.WriteLine(stream, tunnel.Reply{Error: err.Error()})
		_ = stream.Close()
		return
	}
	if err := tunnel.WriteLine(stream, tunnel.Reply{OK: true}); err != nil {
		_ = up.Close()
		_ = stream.Close()
		return
	}
	start := time.Now()
	out, in := tunnel.Pipe(&tunnel.BufConn{Conn: stream, R: r}, up)
	log.Printf("[connector] %s closed after %s (%d bytes out, %d bytes in)", target, time.Since(start).Round(time.Millisecond), out, in)
}

// Allow is the parsed PSBX_ALLOW rules; empty means allow the targets listed on the ParallelPreview side.
type Allow []allowRule

type allowRule struct {
	host string // path.Match pattern, e.g. *.svc.cluster.local
	cidr *net.IPNet
	port int // 0 means any port
}

func ParseAllow(raw string) (Allow, error) {
	var out Allow
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		i := strings.LastIndex(item, ":")
		if i <= 0 || i == len(item)-1 {
			return nil, fmt.Errorf("%q: want host:port, host:* or cidr:port", item)
		}
		host, portStr := item[:i], item[i+1:]
		rule := allowRule{}
		if portStr != "*" {
			p, err := strconv.Atoi(portStr)
			if err != nil || p < 1 || p > 65535 {
				return nil, fmt.Errorf("%q: bad port", item)
			}
			rule.port = p
		}
		if strings.Contains(host, "/") {
			_, n, err := net.ParseCIDR(host)
			if err != nil {
				return nil, fmt.Errorf("%q: %v", item, err)
			}
			rule.cidr = n
		} else {
			if _, err := path.Match(tunnel.NormalizeHost(host), "x"); err != nil {
				return nil, fmt.Errorf("%q: bad host pattern", item)
			}
			rule.host = tunnel.NormalizeHost(host)
		}
		out = append(out, rule)
	}
	return out, nil
}

func (a Allow) String() string {
	if len(a) == 0 {
		return "(targets listed in the " + brand.Name + " app)"
	}
	var parts []string
	for _, r := range a {
		h := r.host
		if r.cidr != nil {
			h = r.cidr.String()
		}
		p := "*"
		if r.port != 0 {
			p = strconv.Itoa(r.port)
		}
		parts = append(parts, h+":"+p)
	}
	return strings.Join(parts, ",")
}

func (a Allow) Permits(host string, port int) bool {
	if len(a) == 0 {
		return true
	}
	host = tunnel.NormalizeHost(host)
	ip := net.ParseIP(host)
	for _, r := range a {
		if r.port != 0 && r.port != port {
			continue
		}
		if r.cidr != nil {
			if ip != nil && r.cidr.Contains(ip) {
				return true
			}
			continue
		}
		if ok, _ := path.Match(r.host, host); ok {
			return true
		}
	}
	return false
}
