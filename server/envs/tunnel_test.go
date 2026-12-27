package envs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/connector"
	"github.com/parallel-preview/parallelpreview/server/tunnel"
)

func startEcho(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(c, c)
				_ = c.Close()
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func echoThrough(t *testing.T, c net.Conn, msg string) {
	t.Helper()
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte(msg)); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != msg {
		t.Fatalf("echo: %q %v", buf, err)
	}
}

type testTask struct {
	relay *Relay
	api   *httptest.Server
	peer  *httptest.Server
}

func (tk *testTask) localSessions() int {
	tk.relay.mu.Lock()
	defer tk.relay.mu.Unlock()
	return len(tk.relay.local)
}

func newTestTask(t *testing.T, pool *sql.DB) *testTask {
	t.Helper()
	tk := &testTask{}
	tk.peer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { tk.relay.PeerHandler(w, r) }))
	tk.relay = NewRelay(NewStore(pool), strings.TrimPrefix(tk.peer.URL, "http://"), "internal-token")
	if err := tk.relay.Reset(context.Background()); err != nil {
		t.Fatal(err)
	}
	internal := boxes.NewInternalAPI(boxes.NewService(boxes.Deps{Store: boxes.NewStore(pool)}), nil, "", "internal-token")
	internal.SetTunnels(tk.relay)
	r := gin.New()
	r.GET("/v1/connector", tk.relay.ConnectorHandler)
	internal.Register(r)
	tk.api = httptest.NewServer(r)
	t.Cleanup(tk.api.Close)
	t.Cleanup(tk.peer.Close)
	return tk
}

// Two control tasks, one connector, one box, one private target:
// the connector is attached only to A; a box request hitting B still goes through A; unlisted addresses get 403, unreachable targets 502;
// when A drains for a deploy the connector opens a session on B and later connections skip A; after token rotation the old connector is
// kicked and the box gets 503.
func TestTunnelAcrossTasks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	heartbeatEvery = 100 * time.Millisecond
	pools := openTestDBs(t, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seedTenant(t, pools[0], "t1", 1)
	seedTenant(t, pools[0], "t2", 2)

	a, b := newTestTask(t, pools[0]), newTestTask(t, pools[1])
	go a.relay.Run(ctx)
	go b.relay.Run(ctx)

	// ALB: normally routes to A, to B once A is draining.
	var toB atomic.Bool
	aURL, _ := url.Parse(a.api.URL)
	bURL, _ := url.Parse(b.api.URL)
	lb := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		if toB.Load() {
			pr.SetURL(bURL)
		} else {
			pr.SetURL(aURL)
		}
	}})
	t.Cleanup(lb.Close)

	echo, dead := startEcho(t), closedPort(t)
	svc := NewService(NewStore(pools[0]), testCipher(t), a.relay, nil, Config{})
	env, err := svc.CreateEnvironment(ctx, "t1", "dev", "")
	if err != nil {
		t.Fatal(err)
	}
	conn, token, err := svc.CreateConnection(ctx, "t1", "dev", "office")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetEndpoints(ctx, "t1", "dev", conn.ID, []Endpoint{{"127.0.0.1", echo}, {"127.0.0.1", dead}}); err != nil {
		t.Fatal(err)
	}

	_, err = a.relay.DialForBox(ctx, "t1", env.ID, "127.0.0.1", echo)
	wantStatus(t, err, http.StatusServiceUnavailable)

	connCtx, stopConnector := context.WithCancel(ctx)
	defer stopConnector()
	go func() {
		_ = connector.Run(connCtx, connector.Config{URL: lb.URL, Token: token, Sessions: 1, Version: "test"})
	}()
	waitFor(t, "connector session on A", func() bool { return a.localSessions() == 1 })
	if online, n := a.relay.Online(ctx, conn.ID); !online || n != 1 {
		t.Fatalf("online: %v %d", online, n)
	}
	// The round trip is measured on connect (and at every heartbeat after): connections[].rttMs reads it.
	waitFor(t, "connector rtt recorded", func() bool {
		_, _, rtt := a.relay.Status(ctx, conn.ID)
		return rtt != nil && *rtt >= 0
	})

	c, err := a.relay.DialForBox(ctx, "t1", env.ID, "127.0.0.1", echo)
	if err != nil {
		t.Fatal(err)
	}
	echoThrough(t, c, "via A")
	c, err = b.relay.DialForBox(ctx, "t1", env.ID, "127.0.0.1", echo)
	if err != nil {
		t.Fatal(err)
	}
	echoThrough(t, c, "via B, forwarded to A")

	_, err = b.relay.DialForBox(ctx, "t1", env.ID, "127.0.0.1", 1)
	wantStatus(t, err, http.StatusForbidden)
	_, err = a.relay.DialForBox(ctx, "t2", env.ID, "127.0.0.1", echo)
	wantStatus(t, err, http.StatusForbidden)
	_, err = a.relay.DialForBox(ctx, "t1", env.ID, "127.0.0.1", dead)
	wantStatus(t, err, http.StatusBadGateway)
	_, err = b.relay.DialForBox(ctx, "t1", env.ID, "127.0.0.1", dead)
	wantStatus(t, err, http.StatusBadGateway)

	// Box side: boxd calls B's /v1/internal/boxes/:id/tunnel with its claim token.
	if _, err := pools[0].Exec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, instance_id, scene_host, box_token, environment_id, claimed_at)
		VALUES ('tunnelbox001', 't1', 'ready', 'spare', 'spot', 'i-tunnelbox001', 'tunnelbox001.box.test', 'claim-token', $1, now())`, env.ID); err != nil {
		t.Fatal(err)
	}
	boxDial := func(tok string, port int) (net.Conn, *http.Response, error) {
		h := http.Header{}
		h.Set("Authorization", "Bearer "+tok)
		u := strings.Replace(b.api.URL, "http://", "ws://", 1) + fmt.Sprintf("/v1/internal/boxes/tunnelbox001/tunnel?host=127.0.0.1&port=%d", port)
		ws, resp, err := websocket.DefaultDialer.Dial(u, h)
		if err != nil {
			return nil, resp, err
		}
		return tunnel.NewConn(ws, 0), resp, nil
	}
	bc, _, err := boxDial("claim-token", echo)
	if err != nil {
		t.Fatal(err)
	}
	echoThrough(t, bc, "from the box")
	// Half-close: the box closes its write side after sending the request and must still get the whole reply
	// (box → B → forwarded to A → connector → target, and back the same way).
	halfClose := func(c net.Conn, msg string) {
		t.Helper()
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := c.Write([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		if err := c.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
			t.Fatal(err)
		}
		all, err := io.ReadAll(c)
		if err != nil || string(all) != msg {
			t.Fatalf("the whole reply should arrive after half-close: %q %v", all, err)
		}
	}
	hc, _, err := boxDial("claim-token", echo)
	if err != nil {
		t.Fatal(err)
	}
	halfClose(hc, "request then half-close")
	pc, err := b.relay.DialForBox(ctx, "t1", env.ID, "127.0.0.1", echo)
	if err != nil {
		t.Fatal(err)
	}
	halfClose(pc, "peer half-close")

	if _, resp, err := boxDial("wrong", echo); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a wrong token should get 401: %v %v", resp, err)
	}
	if _, resp, err := boxDial("claim-token", 1); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("an unlisted address should get 403: %v %v", resp, err)
	}

	// Deploy: A leaves the ALB and the connector opens a session on B; the old one stays, and new connections on A prefer B.
	toB.Store(true)
	if n := a.relay.Drain(); n != 1 {
		t.Fatalf("drain %d sessions", n)
	}
	waitFor(t, "connector session on B", func() bool { return b.localSessions() == 1 })
	c, err = a.relay.DialForBox(ctx, "t1", env.ID, "127.0.0.1", echo)
	if err != nil {
		t.Fatal(err)
	}
	echoThrough(t, c, "A draining, via B")
	c, err = b.relay.DialForBox(ctx, "t1", env.ID, "127.0.0.1", echo)
	if err != nil {
		t.Fatal(err)
	}
	echoThrough(t, c, "B local")
	rows, err := NewStore(pools[0]).LiveSessions(ctx, conn.ID, sessionFresh)
	if err != nil || len(rows) != 2 || rows[0].Draining || !rows[1].Draining {
		t.Fatalf("draining sessions should sort last: %+v %v", rows, err)
	}

	// Token rotation: sessions on both tasks are kicked and the old token can't reconnect.
	if _, err := svc.RotateConnectionToken(ctx, "t1", "dev", conn.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "sessions closed on both tasks", func() bool { return a.localSessions() == 0 && b.localSessions() == 0 })
	_, err = b.relay.DialForBox(ctx, "t1", env.ID, "127.0.0.1", echo)
	wantStatus(t, err, http.StatusServiceUnavailable)
	var ue *boxes.UserError
	if errors.As(err, &ue) && !strings.Contains(ue.Msg, "offline") {
		t.Fatalf("should say the connector is offline: %s", ue.Msg)
	}
}

// Account deletion: all of the tenant's environments are deleted (with connections, private addresses and service settings), attached connectors
// are kicked at once, old tokens can't reconnect, and the AWS role is cleared;
// other tenants' environments are untouched; a second run has nothing to do.
func TestDeleteAllForTenantAgainstPostgres(t *testing.T) {
	gin.SetMode(gin.TestMode)
	heartbeatEvery = 100 * time.Millisecond
	pools := openTestDBs(t, 1)
	pool := pools[0]
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seedTenant(t, pool, "t1", 1)
	seedTenant(t, pool, "t2", 2)
	a := newTestTask(t, pool)
	go a.relay.Run(ctx)

	store := NewStore(pool)
	svc := NewService(store, testCipher(t), a.relay, nil, Config{})
	for _, name := range []string{"dev", "staging"} {
		if _, err := svc.CreateEnvironment(ctx, "t1", name, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.CreateEnvironment(ctx, "t2", "dev", ""); err != nil {
		t.Fatal(err)
	}
	conn, token, err := svc.CreateConnection(ctx, "t1", "dev", "office")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetEndpoints(ctx, "t1", "dev", conn.ID, []Endpoint{{"db.internal", 5432}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutDotenv(ctx, "t1", "dev", "api", "DATABASE_URL=postgres://db.internal/app\n"); err != nil {
		t.Fatal(err)
	}
	keep, _, err := svc.CreateConnection(ctx, "t2", "dev", "office")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsureTenantAWS(ctx, "t1", "psbx-ext"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTenantAWSRole(ctx, "t1", "arn:aws:iam::123456789012:role/psbx-readonly", true); err != nil {
		t.Fatal(err)
	}

	connCtx, stopConnector := context.WithCancel(ctx)
	defer stopConnector()
	go func() {
		_ = connector.Run(connCtx, connector.Config{URL: a.api.URL, Token: token, Sessions: 1, Version: "test"})
	}()
	waitFor(t, "connector session", func() bool { return a.localSessions() == 1 })

	for i := 0; i < 2; i++ {
		if err := svc.DeleteAllForTenant(ctx, "t1"); err != nil {
			t.Fatalf("delete run %d: %v", i+1, err)
		}
	}
	waitFor(t, "connector kicked off", func() bool { return a.localSessions() == 0 })
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(`SELECT count(*) FROM environments WHERE tenant_id = 't1'`); n != 0 {
		t.Fatalf("all of t1's environments should be deleted: %d", n)
	}
	if n := count(`SELECT count(*) FROM env_connections WHERE tenant_id = 't1'`) + count(`SELECT count(*) FROM env_connection_endpoints WHERE connection_id = $1`, conn.ID) +
		count(`SELECT count(*) FROM env_connection_sessions WHERE connection_id = $1`, conn.ID) + count(`SELECT count(*) FROM env_services`); n != 0 {
		t.Fatalf("connections, private addresses, sessions and service settings should be deleted too: %d rows", n)
	}
	if aws, err := store.GetTenantAWS(ctx, "t1"); err != nil || aws.RoleARN != "" || aws.VerifiedAt != nil {
		t.Fatalf("the AWS role should be cleared: %+v %v", aws, err)
	}
	if n := count(`SELECT count(*) FROM env_connections WHERE id = $1`, keep.ID) + count(`SELECT count(*) FROM environments WHERE tenant_id = 't2'`); n != 2 {
		t.Fatalf("other tenants' environments and connections must not change: %d", n)
	}
	req, _ := http.NewRequest(http.MethodGet, a.api.URL+"/v1/connector", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a deleted connection's token should not connect: %d", resp.StatusCode)
	}
}
