package boxes

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRestoreBackgroundBeyondExecTail(t *testing.T) {
	now := time.Now().UTC()
	proc := ProcStatus{BgID: "a00001", Note: "web", Cmd: "node serve.js", Cwd: "/work/app", User: "tester", Owner: "owner", ReadyWhen: "port 5323 or log /app/ready or serving//", EndReason: rebootEnded + " (cold)", FinishedAt: now.Format(time.RFC3339Nano)}
	rows := []ProcStatus{proc}
	for i := 0; i < 136; i++ {
		rows = append(rows, ProcStatus{BgID: fmt.Sprintf("z%06d", i), Cmd: strings.Repeat("x", 1400)})
	}
	for _, edit := range []func(*ProcStatus){
		func(p *ProcStatus) { p.Running = true },
		func(p *ProcStatus) { p.Foreground = true },
		func(p *ProcStatus) { p.Cmd = "tool ****" },
		func(p *ProcStatus) { p.User = "unknown" },
		func(p *ProcStatus) { p.FinishedAt = now.Add(-24 * time.Hour).Format(time.RFC3339) },
		func(p *ProcStatus) { p.EndReason = "stopped by sandbox_procs stop" }, func(p *ProcStatus) { p.FinishedAt = "invalid" },
	} {
		bad := proc
		bad.BgID = fmt.Sprintf("bad%04d", len(rows))
		edit(&bad)
		rows = append(rows, bad)
	}
	db := proc
	db.BgID = "zz00002"
	db.Cmd = "start-db"
	db.Note = "db"
	db.StartedAt = "2026-12-15T00:00:00Z"
	db.ReadyWhen = "port 18380"
	rows[0].StartedAt = "2026-12-16T00:00:00Z"
	rows = append(rows, db)
	requests := make(chan ExecRequest, len(rows)+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" {
			http.Error(w, "auth", 403)
			return
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/procs" && r.URL.Query().Get("tail") == "-1":
			json.NewEncoder(w).Encode(map[string]any{"procs": rows, "foreground": []ProcStatus{proc}})
		case r.Method == "POST" && r.URL.Path == "/exec":
			var req ExecRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			requests <- req
			json.NewEncoder(w).Encode(ExecResult{BgID: "started"})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	svc := Service{boxd: NewBoxdClient(srv.Listener.Addr().(*net.TCPAddr).Port, 80)}
	b := &Box{PrivateIP: "127.0.0.1", BoxToken: "test"}
	got := svc.rerunBackground(context.Background(), b, now)
	if len(requests) != 2 || len(got) != 2 {
		t.Fatalf("restarted %d of %d jobs, want only two", len(requests), len(rows))
	}
	a, c := <-requests, <-requests
	if a.Cmd != db.Cmd || a.ReadyPort != 18380 || !c.Background || c.Cwd != proc.Cwd || c.User != "tester" || c.Cmd != proc.Cmd || c.Owner != "owner" || c.ReadyPort != 5323 || c.ReadyLog != "app/ready or serving/" {
		t.Fatalf("unexpected requests: %+v %+v", a, c)
	}
}
