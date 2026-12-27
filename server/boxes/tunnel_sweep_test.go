package boxes

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/parallel-preview/parallelpreview/server/tunnel"
)

// Open tunnels (links and environments) of frozen or reclaimed boxes are closed by the sweep: the link's other end A sees the
// connection drop (a real boxd decrements servedLinks then), and only then can A freeze. Tunnels of operable boxes are left alone.
func TestSweepClosesTunnelsOfBoxesThatCannotRun(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	t1, _ := seedTenant(t, h.pool, "tenant-tunnel-sweep", PlanPro, 8202)
	a := h.readyBox(t1, []ServiceSpec{{Name: "api.test.internal", Port: 80, TargetPort: 8080}}, linkFeatures)
	b := h.readyBox(t1, []ServiceSpec{{Name: "api.test.internal", Port: 80, FromBox: a.ID}}, linkFeatures)
	c := h.readyBox(t1, []ServiceSpec{{Name: "api.test.internal", Port: 80, FromBox: a.ID, FromPort: 8081}}, linkFeatures)

	// A's /link echoes back and records which port's connection dropped (B uses 8080, C uses 8081).
	released := make(chan string, 4)
	upgrader := websocket.Upgrader{}
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		conn := tunnel.NewConn(ws, 30*time.Second)
		_, _ = io.Copy(conn, conn)
		_ = conn.Close()
		released <- r.URL.Query().Get("port")
	}))
	defer srvA.Close()
	pa, _ := strconv.Atoi(srvA.URL[strings.LastIndex(srvA.URL, ":")+1:])
	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, a.ID, pa); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(`UPDATE boxes SET environment_id = 'env-1' WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	b, _ = h.store.Get(ctx, b.ID)
	api := NewInternalAPI(h.svc, fakeKeyAuth{}, "event-token", "internal-token")
	api.SetTunnels(&fakeEnvDialer{echo: startTCPEcho(t)})
	g := gin.New()
	api.Register(g)
	internal := httptest.NewServer(g)
	defer internal.Close()

	open := func(box *Box, host string, port int) net.Conn {
		t.Helper()
		conn, code, msg := tunnelDial(t, internal, box, host, port)
		if code != 101 {
			t.Fatalf("tunnel %s %s:%d: %d %s", box.ID, host, port, code, msg)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	bLink, bEnv, cLink := open(b, "api.test.internal", 80), open(b, "db.internal", 5432), open(c, "api.test.internal", 80)
	for _, conn := range []net.Conn{bLink, bEnv, cLink} {
		if err := echoes(conn, "before"); err != nil {
			t.Fatalf("before the sweep: %v", err)
		}
	}

	api.sweepTunnels(ctx)
	for _, conn := range []net.Conn{bLink, bEnv, cLink} {
		if err := echoes(conn, "ready boxes keep theirs"); err != nil {
			t.Fatalf("a sweep over ready boxes must not close anything: %v", err)
		}
	}

	if _, err := h.pool.Exec(`UPDATE boxes SET status = 'frozen', frozen_at = now() WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	api.sweepTunnels(ctx)
	if got := waitReleased(t, released); got != "8080" {
		t.Fatalf("a must see b's link go away, got port %s", got)
	}
	if !closedWithin(bLink, 5*time.Second) || !closedWithin(bEnv, 5*time.Second) {
		t.Fatal("both of the frozen box's tunnels must be closed")
	}
	if err := echoes(cLink, "c is still ready"); err != nil {
		t.Fatalf("c's link must stay open: %v", err)
	}

	fresh, _ := h.store.Get(ctx, c.ID)
	if err := h.svc.Stop(ctx, fresh, "test stop"); err != nil {
		t.Fatal(err)
	}
	api.sweepTunnels(ctx)
	if got := waitReleased(t, released); got != "8081" {
		t.Fatalf("a must see c's link go away once c is stopped, got port %s", got)
	}
	// The upstream released event happens before the local handler's deferred
	// unregister. Wait for that separate completion, with the same bounded deadline.
	deadline := time.Now().Add(5 * time.Second)
	for len(api.open.boxes()) != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := len(api.open.boxes()); n != 0 {
		t.Fatalf("nothing should be registered once every tunnel ended, got %d boxes", n)
	}
}

// echoes sends msg and waits for the peer to echo it back.
func echoes(c net.Conn, msg string) error {
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	defer func() { _ = c.SetDeadline(time.Time{}) }()
	if _, err := c.Write([]byte(msg)); err != nil {
		return err
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(c, got); err != nil {
		return err
	}
	if string(got) != msg {
		return errors.New("echoed " + strconv.Quote(string(got)))
	}
	return nil
}

// closedWithin reports whether the peer closed c within d (EOF or a connection error, not a timeout).
func closedWithin(c net.Conn, d time.Duration) bool {
	_ = c.SetReadDeadline(time.Now().Add(d))
	_, err := io.Copy(io.Discard, c)
	var ne net.Error
	return !(errors.As(err, &ne) && ne.Timeout())
}

func waitReleased(t *testing.T, released <-chan string) string {
	t.Helper()
	select {
	case port := <-released:
		return port
	case <-time.After(5 * time.Second):
		t.Fatal("a's side of the link was never closed")
		return ""
	}
}
