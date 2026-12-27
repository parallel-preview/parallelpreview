package box

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Replacing boxd: only accepted from inside the box; after returning 202 it ends itself once foreground commands finish, and a repeated request is not scheduled again.
func TestReloadWaitsForForegroundCommands(t *testing.T) {
	pm, err := NewProcManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &Box{procs: pm, cfg: Config{Version: "test-1"}}
	var signals atomic.Int32
	oldSignal, oldPoll, oldGrace := reloadSignal, reloadPoll, reloadGrace
	reloadSignal = func() error { signals.Add(1); return nil }
	reloadPoll, reloadGrace = 10*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { reloadSignal, reloadPoll, reloadGrace = oldSignal, oldPoll, oldGrace })

	post := func(remote string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/admin/reload", nil)
		req.RemoteAddr = remote
		w := httptest.NewRecorder()
		b.handleReload(w, req)
		return w
	}
	if w := post("10.0.3.7:41000"); w.Code != http.StatusForbidden {
		t.Fatalf("requests from outside the box must be refused: %d %s", w.Code, w.Body)
	}

	// A foreground command is still running: wait for it to finish before replacing.
	done := make(chan ExecResult, 1)
	go func() { done <- pm.Exec(t.Context(), ExecRequest{Cmd: "sleep 0.5", TimeoutSec: 10}) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(pm.Foreground()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if w := post("127.0.0.1:41000"); w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"scheduled"`) {
		t.Fatalf("requests from inside the box get 202: %d %s", w.Code, w.Body)
	}
	if w := post("[::1]:41001"); w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), "already scheduled") {
		t.Fatalf("a repeated request must not be scheduled again: %d %s", w.Code, w.Body)
	}
	time.Sleep(200 * time.Millisecond)
	if signals.Load() != 0 {
		t.Fatal("ended itself while a foreground command was still running")
	}
	<-done
	deadline = time.Now().Add(5 * time.Second)
	for signals.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if signals.Load() != 1 {
		t.Fatalf("must end itself once after the foreground command finishes, ended %d times", signals.Load())
	}
}
