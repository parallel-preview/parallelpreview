package box

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// dialLink calls the box's GET /link?port=N as control (box token); on failure it returns the HTTP status and error message.
func dialLink(t *testing.T, apiURL, token string, port string) (net.Conn, int, string) {
	t.Helper()
	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	ws, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(apiURL, "http")+"/link?port="+port, h)
	if err != nil {
		if resp == nil {
			t.Fatalf("dial /link: %v", err)
		}
		defer resp.Body.Close()
		var body map[string]string
		decodeBody(t, resp, &body)
		return nil, resp.StatusCode, body["error"]
	}
	return newWSConn(ws), http.StatusSwitchingProtocols, ""
}

// Another box connects through control: the box dials the port first and upgrades only once connected; data flows both
// ways and half-close works. While connected the box counts as busy (not released when idle) and health shows the count;
// closing is not activity, so idle time runs from the moment the link connected.
func TestLinkEchoAndBusy(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	req := claimRequest([]ServiceSpec{{Name: "api", Port: 3000}}, "")
	req.IdleTimeoutMin = 1
	api.json(http.MethodPost, "/claim", testBootToken, req, http.StatusOK)
	echo := startEchoServer(t)
	_, port, _ := net.SplitHostPort(echo)

	before := env.box.Health().IdleSec
	env.advance(10 * time.Minute)
	c, code, msg := dialLink(t, api.url, testBoxToken, port)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("link: %d %s", code, msg)
	}
	if h := env.box.Health(); h.ServedLinks != 1 || h.IdleSec != 0 {
		t.Fatalf("an open link must count and touch the box: servedLinks=%d idleSec=%d (before %d)", h.ServedLinks, h.IdleSec, before)
	}
	env.advance(10 * time.Minute)
	if env.box.CheckIdle() {
		t.Fatal("a box serving a link is not idle")
	}
	if _, err := c.Write([]byte("hello over the link")); err != nil {
		t.Fatal(err)
	}
	_ = c.(interface{ CloseWrite() error }).CloseWrite()
	if got := readAllWithin(t, c); got != "hello over the link" {
		t.Fatalf("echo after half-close: %q", got)
	}
	c.Close()
	waitServedLinks(t, env.box, 0)
	if h := env.box.Health(); h.IdleSec < 600 {
		t.Fatalf("closing a link is not activity: idleSec=%d, want the 10 minutes since it opened", h.IdleSec)
	}
	env.box.Shutdown("end")
}

// Refusals are answered over HTTP before the upgrade, in English; control passes them verbatim to the other box.
func TestLinkRefusals(t *testing.T) {
	env := newTestBox(t)
	srv := httptest.NewServer(env.box.APIHandler())
	defer srv.Close()
	api := &apiClient{t: t, url: srv.URL}
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	free := strconv.Itoa(freePort(t))
	for _, c := range []struct {
		port string
		code int
		want string
	}{
		{"80", http.StatusBadRequest, "boxd's scene entry"},
		{"9095", http.StatusBadRequest, "boxd's API"},
		{"0", http.StatusBadRequest, "1 to 65535"},
		{"http", http.StatusBadRequest, "1 to 65535"},
		{free, http.StatusBadGateway, "nothing listens on port " + free + " in box " + testBoxID},
	} {
		if _, code, msg := dialLink(t, srv.URL, testBoxToken, c.port); code != c.code || !strings.Contains(msg, c.want) {
			t.Errorf("port %s: want %d %q, got %d %q", c.port, c.code, c.want, code, msg)
		}
	}
	if _, code, _ := dialLink(t, srv.URL, "wrong-token-0123456789", "3000"); code != http.StatusUnauthorized {
		t.Errorf("a bad token must be a 401, got %d", code)
	}

	// Full: 503
	echo := startEchoServer(t)
	_, port, _ := net.SplitHostPort(echo)
	old := maxServedLinks
	maxServedLinks = 1
	defer func() { maxServedLinks = old }()
	first, code, msg := dialLink(t, srv.URL, testBoxToken, port)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("first link: %d %s", code, msg)
	}
	if _, code, msg := dialLink(t, srv.URL, testBoxToken, port); code != http.StatusServiceUnavailable || !strings.Contains(msg, "link connections") {
		t.Fatalf("over the cap: %d %s", code, msg)
	}
	// Still served while someone is on the screen
	first.Close()
	waitServedLinks(t, env.box, 0)
	env.box.incViewer()
	if c, code, msg := dialLink(t, srv.URL, testBoxToken, port); code != http.StatusSwitchingProtocols {
		t.Fatalf("links must work during a takeover: %d %s", code, msg)
	} else {
		c.Close()
	}
	env.box.decViewer()

	// Release: connected links close with it, then 409
	waitServedLinks(t, env.box, 0)
	held, code, _ := dialLink(t, srv.URL, testBoxToken, port)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("held link: %d", code)
	}
	env.box.Shutdown("end")
	_ = held.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := held.Read(make([]byte, 1)); err == nil {
		t.Fatal("shutdown must close served links")
	}
	if _, code, _ := dialLink(t, srv.URL, testBoxToken, port); code != http.StatusConflict {
		t.Fatalf("a terminated box must refuse links with 409, got %d", code)
	}
}

func waitServedLinks(t *testing.T, b *Box, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for b.Health().ServedLinks != want && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := b.Health().ServedLinks; n != want {
		t.Fatalf("served links: %d, want %d", n, want)
	}
}

// The post-thaw sweep only closes links opened before the freeze: the one that woke the box (opened after the thaw) stays.
func TestLinkThawKeepsFreshLinks(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	echo := startEchoServer(t)
	_, port, _ := net.SplitHostPort(echo)
	c, code, msg := dialLink(t, api.url, testBoxToken, port)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("link: %d %s", code, msg)
	}
	defer c.Close()
	env.box.afterThaw(5 * time.Minute)
	if _, err := c.Write([]byte("still here")); err != nil {
		t.Fatal(err)
	}
	_ = c.(interface{ CloseWrite() error }).CloseWrite()
	if got := readAllWithin(t, c); got != "still here" {
		t.Fatalf("a link opened after the freeze must survive the thaw sweep: %q", got)
	}
	if n := env.box.links.CloseStale(time.Now().Add(time.Second)); n > 1 {
		t.Fatalf("CloseStale: %d", n)
	}
	env.box.Shutdown("end")
}
