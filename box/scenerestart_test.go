package box

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The scene URL proxies to a service in the box: while the service restarts (vite re-optimizing
// dependencies), a GET waits for it instead of returning 502; if nothing ever listens, answer 503 with
// Retry-After saying the service is not listening. A POST with a body is not resent.
func TestSceneProxyWaitsForARestartingService(t *testing.T) {
	oldWait, oldPoll := sceneRestartWait, sceneRestartPoll
	sceneRestartWait, sceneRestartPoll = 2*time.Second, 50*time.Millisecond
	t.Cleanup(func() { sceneRestartWait, sceneRestartPoll = oldWait, oldPoll })

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close() // nothing listening yet
	target, _ := url.Parse("http://" + addr)
	p := newProxy(target, injectBridge)
	restartTolerant(p, target)
	front := httptest.NewServer(p)
	defer front.Close()

	// the service comes up after 300ms
	up := make(chan *http.Server, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		l, err := net.Listen("tcp", addr)
		if err != nil {
			up <- nil
			return
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "back") })}
		go srv.Serve(l)
		up <- srv
	}()
	start := time.Now()
	resp, err := http.Get(front.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	srv := <-up
	if srv == nil {
		t.Skip("could not listen on the freed port again")
	}
	if resp.StatusCode != http.StatusOK || string(body) != "back" {
		t.Fatalf("a GET during the restart must reach the service once it is back: HTTP %d %s after %s", resp.StatusCode, body, time.Since(start))
	}
	srv.Close()

	// nothing listening: wait up to the limit, answer 503, and don't resend the POST
	start = time.Now()
	resp, err = http.Get(front.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" || !strings.Contains(string(body), "restarting") {
		t.Fatalf("nobody listening: HTTP %d %s", resp.StatusCode, body)
	}
	if waited := time.Since(start); waited < 1500*time.Millisecond {
		t.Fatalf("a GET waits for the service before giving up, waited %s", waited)
	}
	start = time.Now()
	resp, err = http.Post(front.URL+"/", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || time.Since(start) > time.Second {
		t.Fatalf("a POST is not replayed: HTTP %d after %s", resp.StatusCode, time.Since(start))
	}
}
