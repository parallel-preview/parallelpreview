// Package tunnel is the channel format shared by the connector (parallelsandbox-connector, run in the customer's network), control and boxes.
//
// The connector connects to control's /v1/connector over WebSocket and runs yamux on it: control opens streams, the connector accepts them.
// Each stream starts with one JSON line from control (Open); after the connector answers with one JSON line (Reply), TCP bytes are relayed as is.
// When a box reaches into the customer's network, boxd opens one WebSocket to control per TCP connection, and control joins it to a stream
// on that connection's connector.
//
// Half-close follows TCP: when one side finishes (reads EOF) only that direction closes, and the other keeps going until done. On WebSocket an
// empty binary message means "this side sends no more"; on yamux it is the stream's Close (itself a half-close); on real TCP it is CloseWrite.
package tunnel

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

// Open is the first line control writes to the connector on a stream. An empty Type means dial Host:Port; "reconnect" means control is moving
// to another machine and asks the connector to open a new session.
type Open struct {
	Type string `json:"type,omitempty"`
	Host string `json:"host,omitempty"`
	Port int    `json:"port,omitempty"`
}

const OpenReconnect = "reconnect"

// Reply is the connector's answer to Open; after OK the stream is that TCP connection.
type Reply struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

const maxLine = 4096

// WriteLine writes one JSON line.
func WriteLine(w io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(raw, '\n'))
	return err
}

// ReadLine reads one JSON line from r into v; a line over 4 KB means a broken peer.
func ReadLine(r *bufio.Reader, v any) error {
	var line []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return err
		}
		line = append(line, chunk...)
		if len(line) > maxLine {
			return errors.New("tunnel: header line too long")
		}
		if !isPrefix {
			break
		}
	}
	return json.Unmarshal(line, v)
}

// BufConn keeps using the bufio.Reader that read the header line as the connection's read side, so bytes buffered after the header aren't lost.
type BufConn struct {
	net.Conn
	R *bufio.Reader
}

func (c *BufConn) Read(p []byte) (int, error) { return c.R.Read(p) }

// CloseWrite closes the write direction; reads continue.
func (c *BufConn) CloseWrite() error { return closeWrite(c.Conn) }

// Target is the canonical form of a private address (host:port): host lowercased, trailing dot removed.
func Target(host string, port int) string {
	return net.JoinHostPort(NormalizeHost(host), fmt.Sprint(port))
}

func NormalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

// YamuxConfig is the yamux config both ends share: keepalive stops ALBs and NATs from dropping idle sessions and detects a dead end sooner.
func YamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = 20 * time.Second
	cfg.ConnectionWriteTimeout = 30 * time.Second
	cfg.MaxStreamWindowSize = 1 << 20
	cfg.LogOutput = io.Discard
	return cfg
}

// Conn wraps a WebSocket as a net.Conn: Write sends one binary message, Read reads binary message contents in order;
// an empty binary message is the peer's half-close, after which Read always returns io.EOF.
type Conn struct {
	ws   *websocket.Conn
	rmu  sync.Mutex
	r    io.Reader
	got  bool // data has been read from the current message
	eof  bool
	wmu  sync.Mutex
	once sync.Once
	done chan struct{}
}

// NewConn wraps ws; when pingEvery > 0 it pings that often so ALBs and NATs in between don't treat an idle connection as dead.
func NewConn(ws *websocket.Conn, pingEvery time.Duration) *Conn {
	c := &Conn{ws: ws, done: make(chan struct{})}
	if pingEvery > 0 {
		go c.pinger(pingEvery)
	}
	return c
}

func (c *Conn) pinger(every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			c.wmu.Lock()
			err := c.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second))
			c.wmu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

func (c *Conn) Read(p []byte) (int, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	for {
		if c.eof {
			return 0, io.EOF
		}
		if c.r == nil {
			typ, r, err := c.ws.NextReader()
			if err != nil {
				var ce *websocket.CloseError
				if errors.As(err, &ce) && (ce.Code == websocket.CloseNormalClosure || ce.Code == websocket.CloseGoingAway) {
					return 0, io.EOF
				}
				return 0, err
			}
			if typ != websocket.BinaryMessage {
				continue
			}
			c.r, c.got = r, false
		}
		n, err := c.r.Read(p)
		if n > 0 {
			c.got = true
		}
		if errors.Is(err, io.EOF) {
			empty := !c.got
			c.r = nil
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

func (c *Conn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := c.ws.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// CloseWrite sends an empty binary message: the peer's Read returns io.EOF from then on, and this side can still read.
func (c *Conn) CloseWrite() error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.ws.WriteMessage(websocket.BinaryMessage, nil)
}

// Close sends a normal close, then closes the underlying connection.
func (c *Conn) Close() error {
	var err error
	c.once.Do(func() {
		close(c.done)
		c.wmu.Lock()
		_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		c.wmu.Unlock()
		err = c.ws.Close()
	})
	return err
}

func (c *Conn) LocalAddr() net.Addr  { return c.ws.LocalAddr() }
func (c *Conn) RemoteAddr() net.Addr { return c.ws.RemoteAddr() }
func (c *Conn) SetDeadline(t time.Time) error {
	_ = c.ws.SetReadDeadline(t)
	return c.ws.SetWriteDeadline(t)
}
func (c *Conn) SetReadDeadline(t time.Time) error  { return c.ws.SetReadDeadline(t) }
func (c *Conn) SetWriteDeadline(t time.Time) error { return c.ws.SetWriteDeadline(t) }

// Pipe copies both ways: EOF in one direction half-closes the other side, and the whole thing closes once both finish; an error either way closes both.
// It returns the bytes copied in each direction.
func Pipe(a, b io.ReadWriteCloser) (aToB, bToA int64) {
	var wg sync.WaitGroup
	wg.Add(2)
	var once sync.Once
	closeBoth := func() {
		once.Do(func() {
			_ = a.Close()
			_ = b.Close()
		})
	}
	half := func(dst, src io.ReadWriteCloser, n *int64) {
		defer wg.Done()
		var err error
		*n, err = io.Copy(dst, src)
		if err != nil || closeWrite(dst) != nil {
			closeBoth()
		}
	}
	go half(b, a, &aToB)
	go half(a, b, &bToA)
	wg.Wait()
	closeBoth()
	return aToB, bToA
}

// closeWrite closes c's write direction; a yamux stream's Close is a half-close; anything that can't half-close is closed fully.
func closeWrite(c io.Closer) error {
	switch x := c.(type) {
	case interface{ CloseWrite() error }:
		return x.CloseWrite()
	case *yamux.Stream:
		return x.Close()
	}
	return c.Close()
}
