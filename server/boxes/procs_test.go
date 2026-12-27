package boxes

import (
	"context"
	"strings"
	"testing"
	"time"
)

// procs_test.go — list/wait/stop for background commands. These tools exist because
// without them an agent can only pkill -f, and that pattern also matches the shell running it.

func TestProcsListStopAndWait(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "procs-1", "free", 8901)

	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}

	pl, err := h.svc.ListProcs(ctx, b, ProcListOptions{})
	if err != nil {
		t.Fatalf("list background commands: %v", err)
	}
	list := pl.Procs
	if len(list) != 1 || list[0].BgID != "bg-1" {
		t.Fatalf("should list the fake boxd's entry: %+v", list)
	}

	// Waiting on one still running returns its current state after a while, not an error: the caller reads running and decides whether
	// to wait again.
	st, err := h.svc.WaitProc(ctx, b, "bg-1", ProcWait{Timeout: time.Second})
	if err != nil {
		t.Fatalf("wait for background command: %v", err)
	}
	if !st.Running {
		t.Fatalf("this entry is still running: %+v", st)
	}

	stopped, err := h.svc.StopProc(ctx, b, "bg-1", 0)
	if err != nil {
		t.Fatalf("stop background command: %v", err)
	}
	if stopped.Running {
		t.Fatalf("should no longer be running after stop: %+v", stopped)
	}
	if !h.boxdKilled("bg-1") {
		t.Fatal("should actually call boxd's DELETE /procs/{id}")
	}
}

func TestProcsNeedABgID(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "procs-2", "free", 8902)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []struct {
		name string
		run  func() error
	}{
		{"stop", func() error { _, err := h.svc.StopProc(ctx, b, "", 0); return err }},
		{"wait", func() error { _, err := h.svc.WaitProc(ctx, b, "", ProcWait{Timeout: time.Second}); return err }},
	} {
		err := call.run()
		if err == nil || !strings.Contains(err.Error(), "bgId is required") {
			t.Errorf("%s should say clearly that bgId is missing, got %v", call.name, err)
		}
	}
}

// list by default returns only running commands, sorted by start time, without logTail (a long history with a 16 KB tail each can
// cost tens of thousands of tokens),
// but says how many finished ones were not listed; all, bgId and tailBytes each widen it.
func TestProcsListDefaultsToRunningWithoutTails(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "procs-3", "free", 8903)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 16<<10)
	h.boxd.mu.Lock()
	h.boxd.procs = map[string]ProcStatus{
		"bg-vite":   {BgID: "bg-vite", Note: "vite dev server", Cmd: "npm run dev", StartedAt: "2026-10-05T10:00:02Z", Running: true, LogTail: long},
		"bg-old":    {BgID: "bg-old", Cmd: "npm ci", StartedAt: "2026-10-05T10:00:01Z", Running: false, ExitCode: 1, LogTail: long + "boom"},
		"bg-chrome": {BgID: "bg-chrome", Cmd: "chromium --kiosk", StartedAt: "2026-10-05T10:00:00Z", Running: true, LogTail: long},
	}
	h.boxd.mu.Unlock()

	pl, err := h.svc.ListProcs(ctx, b, ProcListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	list, hidden := pl.Procs, pl.Hidden
	if len(list) != 2 || list[0].BgID != "bg-chrome" || list[1].BgID != "bg-vite" || hidden != 1 {
		t.Fatalf("by default only running ones, oldest first, and how many were not listed: %+v hidden=%d", list, hidden)
	}
	if list[1].Note != "vite dev server" || list[1].Cmd != "npm run dev" || list[1].StartedAt == "" {
		t.Fatalf("should include note, cmd, startedAt: %+v", list[1])
	}
	for _, st := range list {
		if st.LogTail != "" {
			t.Fatalf("no logTail by default: %s has %d bytes", st.BgID, len(st.LogTail))
		}
	}

	pl, _ = h.svc.ListProcs(ctx, b, ProcListOptions{All: true, TailBytes: 4})
	list, hidden = pl.Procs, pl.Hidden
	if len(list) != 3 || list[1].BgID != "bg-old" || hidden != 0 || list[1].LogTail != "boom" {
		t.Fatalf("all also returns finished ones, tailBytes keeps only the last bytes: %+v", list)
	}

	pl, _ = h.svc.ListProcs(ctx, b, ProcListOptions{BgID: "bg-old"})
	list = pl.Procs
	if len(list) != 1 || list[0].BgID != "bg-old" || list[0].LogTail == "" {
		t.Fatalf("a given bgId returns that entry with logTail: %+v", list)
	}
}

// An agent getting "box is terminated" has usually come back hours later: the parameters to start again are in its
// own old conversation and slow to find, while control already has them.
func TestTerminatedBoxSaysHowToStartItAgain(t *testing.T) {
	b := &Box{ID: "bx1", Status: StatusTerminated, StatusReason: "unused for 4h0m0s, over idleTimeoutMin 240",
		Name: "ana: refund flow", Size: 2, EnvironmentID: "env-1", Toolchains: []string{"java-21"}}
	s := &Service{}
	err := s.operable(b)
	if err == nil {
		t.Fatal("a stopped box should not be operable")
	}
	msg := err.Error()
	for _, want := range []string{"sandbox_start", "ana: refund flow", `"size": 2`, "environment", "java-21", "/work went with it"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message should include %q, got: %s", want, msg)
		}
	}
}
