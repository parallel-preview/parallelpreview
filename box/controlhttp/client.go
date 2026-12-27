// Package controlhttp is the HTTP client boxd, hostd and deviced use to call control.
package controlhttp

import (
	"io"
	"net/http"
	"time"
)

// When nothing arrives on a connection for pingAfter, send an HTTP/2 PING; if no reply comes within pingTimeout, close the connection.
const (
	pingAfter   = 10 * time.Second
	pingTimeout = 5 * time.Second
)

// Client calls control. Control sits behind a public load balancer; over HTTPS it speaks HTTP/2 and all requests share
// one long-lived connection, so the client has to notice a broken connection itself:
//   - The connection is dead but the peer never sent RST (a load balancer node died, NAT state on the path was lost):
//     a request timeout cancels only its own stream and the connection stays in the pool, so every later request times
//     out on it until TCP retransmission gives up (about 15 minutes). So when nothing arrives for pingAfter, send a PING;
//     if no reply comes within pingTimeout, close it, the requests waiting on it fail, and the next request dials anew.
//   - The peer answers, but the request fails or returns 5xx (one load balancer node answering 500 to most requests):
//     keep-alive connections stay pinned to that node, so drop idle connections; the next request re-resolves and
//     redials, which gives it a chance to reach a healthy node.
type Client struct {
	transport *http.Transport
	client    *http.Client
}

// New returns a client for control; timeout caps one request from sending to reading the whole response.
func New(timeout time.Duration) *Client {
	return newClient(timeout, pingAfter, pingTimeout)
}

func newClient(timeout, pingAfter, pingTimeout time.Duration) *Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.HTTP2 = &http.HTTP2Config{SendPingTimeout: pingAfter, PingTimeout: pingTimeout}
	return &Client{transport: t, client: &http.Client{Timeout: timeout, Transport: t}}
}

// Do sends req, reads the response body (at most limit bytes, the rest is not read), closes it and returns the status code and body.
// A dial failure, timeout or error while reading the body returns an error; those cases and 5xx drop idle connections.
func (c *Client) Do(req *http.Request, limit int64) (int, []byte, error) {
	resp, err := c.client.Do(req)
	if err != nil {
		c.transport.CloseIdleConnections()
		return 0, nil, err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode >= 500 {
		c.transport.CloseIdleConnections()
	}
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, body, nil
}
