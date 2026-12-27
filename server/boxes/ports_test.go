package boxes

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/parallel-preview/parallelpreview/server/tunnel"
)

// portBoxd is GET /link of the box's boxd: accepts the box token, port 9222 connects to inner (the program in the box), nobody listens
// on other ports (502).
func portBoxd(t *testing.T, token, inner string) *httptest.Server {
	up := websocket.Upgrader{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/link" || r.Header.Get("Authorization") != "Bearer "+token {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("port") != "9222" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(502)
			_, _ = fmt.Fprintf(w, `{"error":"nothing listens on port %s in box"}`, r.URL.Query().Get("port"))
			return
		}
		backend, err := net.Dial("tcp", inner)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			backend.Close()
			return
		}
		c := tunnel.NewConn(ws, 30*time.Second)
		go func() { _, _ = io.Copy(backend, c); _ = backend.(*net.TCPConn).CloseWrite() }()
		_, _ = io.Copy(c, backend)
		_ = c.CloseWrite()
		_ = c.Close()
		_ = backend.Close()
	}))
}

// Connecting from outside to a port in the box: HTTP (Host rewritten to 127.0.0.1:port, path and query kept, no Authorization/Cookie
// sent) and WebSocket both work;
// 80 and 9095 are not allowed; someone else's box is 404; an old image without link is 409; a removed box is 410.
func TestPortProxy(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	t1, key := seedTenant(t, h.pool, "tenant-ports", PlanPro, 8301)
	t2, key2 := seedTenant(t, h.pool, "tenant-ports2", PlanPro, 8302)
	_ = t2
	b := h.readyBox(t1, nil, linkFeatures)

	up := websocket.Upgrader{}
	inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
			ws, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer ws.Close()
			for {
				mt, msg, err := ws.ReadMessage()
				if err != nil {
					return
				}
				_ = ws.WriteMessage(mt, append([]byte("echo "), msg...))
			}
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			w.WriteHeader(500)
			_, _ = w.Write([]byte("credentials leaked into the box"))
			return
		}
		_, _ = fmt.Fprintf(w, "host=%s path=%s q=%s", r.Host, r.URL.Path, r.URL.RawQuery)
	}))
	defer inner.Close()
	boxd := portBoxd(t, b.BoxToken, strings.TrimPrefix(inner.URL, "http://"))
	defer boxd.Close()
	port, _ := strconv.Atoi(boxd.URL[strings.LastIndex(boxd.URL, ":")+1:])
	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, b.ID, port); err != nil {
		t.Fatal(err)
	}
	rest := httptest.NewServer(h.rest)
	defer rest.Close()

	get := func(path, token string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", rest.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Cookie", "psbx_session=secret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	if code, body := get("/v1/boxes/"+b.ID+"/ports/9222/json/version?a=1", key); code != 200 || body != "host=127.0.0.1:9222 path=/json/version q=a=1" {
		t.Fatalf("HTTP through port into the box: %d %s", code, body)
	}

	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+key)
	ws, resp, err := websocket.DefaultDialer.Dial(strings.Replace(rest.URL, "http://", "ws://", 1)+"/v1/boxes/"+b.ID+"/ports/9222/ws", hdr)
	if err != nil {
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		t.Fatalf("WebSocket through port into the box: %v (%d)", err, code)
	}
	for _, msg := range []string{"hello", "CDP"} {
		if err := ws.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
			t.Fatal(err)
		}
		_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, got, err := ws.ReadMessage()
		if err != nil || string(got) != "echo "+msg {
			t.Fatalf("WebSocket round trip: %q %v", got, err)
		}
	}
	_ = ws.Close()

	for _, p := range []string{"80", "9095", "0", "70000", "x"} {
		if code, body := get("/v1/boxes/"+b.ID+"/ports/"+p+"/", key); code != 400 {
			t.Fatalf("port %s should return 400: %d %s", p, code, body)
		}
	}
	if code, body := get("/v1/boxes/"+b.ID+"/ports/5999/", key); code != 502 || !strings.Contains(body, "nothing listens on port 5999") {
		t.Fatalf("port nobody listens on: %d %s", code, body)
	}
	if code, _ := get("/v1/boxes/"+b.ID+"/ports/9222/json/version", key2); code != 404 {
		t.Fatalf("someone else's box should be 404: %d", code)
	}
	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_features = '{targetport}' WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	if code, body := get("/v1/boxes/"+b.ID+"/ports/9222/json/version", key); code != 409 || !strings.Contains(body, "older image") {
		t.Fatalf("old image without link: %d %s", code, body)
	}
	fresh, _ := h.store.Get(ctx, b.ID)
	if err := h.svc.Stop(ctx, fresh, "test stop"); err != nil {
		t.Fatal(err)
	}
	if code, body := get("/v1/boxes/"+b.ID+"/ports/9222/json/version", key); code != 410 || !strings.Contains(body, "test stop") {
		t.Fatalf("removed box: %d %s", code, body)
	}
}
