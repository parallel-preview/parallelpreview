package boxes

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// exec_return_test.go — long-running foreground commands: when the caller leaves first, the step is recorded as the call closing
// first, not as the box not responding;
// for callers that cannot wait that long in one call (ReturnBy), once the command is delivered, "still running" and execId are
// returned at the deadline while the command keeps running on the box.

func waitStarted(t *testing.T, started chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("exec never reached the box")
	}
}

// A caller cancellation keeps the cancellation error chain; a cancellation because the box will not respond again (errBoxGone), or a
// failure to connect, is still ErrBoxUnreachable.
func TestBoxdExecTellsTheCallerLeavingFromTheBoxGone(t *testing.T) {
	port, started := blockingBoxd(t)
	c := NewBoxdClient(port, port)
	b := &Box{ID: "b1", PrivateIP: "127.0.0.1", BoxdPort: port}
	exec := func(ctx context.Context) chan error {
		errc := make(chan error, 1)
		go func() {
			_, err := c.Exec(ctx, b, "tok", ExecRequest{Cmd: "cargo build", ID: "leave00001"})
			errc <- err
		}()
		return errc
	}

	ctx, cancel := context.WithCancel(context.Background())
	errc := exec(ctx)
	waitStarted(t, started)
	cancel()
	err := <-errc
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrBoxUnreachable) {
		t.Fatalf("the caller leaving is not the box failing to respond: %v", err)
	}
	if got := stepError(err, "leave00001"); !strings.HasPrefix(got, "the call was closed before the command finished") || !strings.Contains(got, "bgId leave00001") {
		t.Fatalf("the step should be recorded as the call closing first, pointing to sandbox_procs: %q", got)
	}

	gone := make(chan context.CancelCauseFunc, 1)
	c.watch = func(ctx context.Context, _ string) (context.Context, func()) {
		cctx, cancel := context.WithCancelCause(ctx)
		gone <- cancel
		return cctx, func() { cancel(nil) }
	}
	errc = exec(context.Background())
	waitStarted(t, started)
	(<-gone)(errBoxGone)
	err = <-errc
	if !errors.Is(err, ErrBoxUnreachable) {
		t.Fatalf("a box that will not respond again is still ErrBoxUnreachable: %v", err)
	}
	if got := stepError(err, "leave00001"); got != "the box did not respond" {
		t.Fatalf("the step for a gone box is unchanged: %q", got)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	c.watch = nil
	if _, err := c.Exec(context.Background(), &Box{ID: "b2", PrivateIP: "127.0.0.1", BoxdPort: closed}, "tok", ExecRequest{Cmd: "ls"}); !errors.Is(err, ErrBoxUnreachable) {
		t.Fatalf("a failure to connect is still ErrBoxUnreachable: %v", err)
	}
}

// startHeld starts a box whose exec goes to a boxd that accepts and never answers (the command keeps running).
func startHeld(t *testing.T, h *harness, login string, github int64) (*Box, chan struct{}) {
	t.Helper()
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, login, "free", github)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	port, started := blockingBoxd(t)
	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, b.ID, port); err != nil {
		t.Fatal(err)
	}
	if b, err = h.store.Get(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	b.BoxdFeatures = []string{FeatureExecID}
	return b, started
}

func stepOf(t *testing.T, h *harness, b *Box, summary string) BoxEvent {
	t.Helper()
	for _, e := range h.svc.Steps(context.Background(), b) {
		if e.Summary == summary {
			return e
		}
	}
	t.Fatalf("no step %q", summary)
	return BoxEvent{}
}

// The caller left first (ChatGPT gives up after about 300 seconds and the connection drops): the step is recorded as the call closing
// first, pointing to sandbox_procs, and counts as OK; the error returned to the caller is unchanged.
func TestExecCallerLeavingIsRecordedAsTheCallClosing(t *testing.T) {
	h := newHarness(t)
	b, started := startHeld(t, h, "exec-leave", 9311)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "cargo build --release", Note: "build", ID: "leave00002"})
		done <- err
	}()
	waitStarted(t, started)
	cancel()
	err := <-done
	unreachable := h.svc.mapBoxdError(context.Background(), b, fmt.Errorf("%w: connection reset", ErrBoxUnreachable))
	if err == nil || err.Error() != unreachable.Error() {
		t.Fatalf("the error returned to the caller is unchanged: %v (expected %v)", err, unreachable)
	}
	e := stepOf(t, h, b, "cargo build --release")
	if !e.OK || !strings.HasPrefix(e.Error, "the call was closed before the command finished") || !strings.Contains(e.Error, "bgId leave00002") || e.ExitCode != nil {
		t.Fatalf("step: %+v", e)
	}
}

// ReturnBy: once the command is delivered, "still running" and execId are returned at the deadline, and the step is recorded as the
// command still running (not an error); if the deadline passed before sending, it is still delivered first, then returns.
// A command the box rejects immediately returns the error; one without an id (old image, the result cannot be fetched later) still
// waits until the end.
func TestExecReturnsStillRunningAtReturnBy(t *testing.T) {
	old := execSentGrace
	execSentGrace = 100 * time.Millisecond
	t.Cleanup(func() { execSentGrace = old })
	h := newHarness(t)
	ctx := context.Background()
	b, started := startHeld(t, h, "exec-return", 9312)

	begin := time.Now()
	res, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "./gradlew test", Note: "run the tests", ID: "late000001", ReturnBy: time.Now().Add(400 * time.Millisecond)})
	if err != nil || !res.StillRunning || res.ExecID != "late000001" {
		t.Fatalf("returns still running at the deadline: %+v %v", res, err)
	}
	if took := time.Since(begin); took < 350*time.Millisecond || took > 5*time.Second {
		t.Fatalf("returns per ReturnBy: %v", took)
	}
	waitStarted(t, started)
	e := stepOf(t, h, b, "./gradlew test")
	if !e.OK || !strings.Contains(e.Error, "kept running on the box") || !strings.Contains(e.Error, "bgId late000001") || strings.Contains(e.Error, "did not respond") || e.ExitCode != nil {
		t.Fatalf("step recorded as the command still running: %+v", e)
	}

	res, err = h.svc.Exec(ctx, b, ExecRequest{Cmd: "sleep 900", Note: "wait", ID: "late000002", ReturnBy: time.Now().Add(-time.Minute)})
	if err != nil || !res.StillRunning || res.ExecID != "late000002" {
		t.Fatalf("deadline already passed: still delivered first, then returns: %+v %v", res, err)
	}
	waitStarted(t, started)

	b.BoxdFeatures = nil
	callCtx, cancel := context.WithCancel(ctx)
	done := make(chan ExecResult, 1)
	go func() {
		res, _ := h.svc.Exec(callCtx, b, ExecRequest{Cmd: "make", Note: "build", ReturnBy: time.Now().Add(100 * time.Millisecond)})
		done <- res
	}()
	waitStarted(t, started)
	select {
	case res := <-done:
		t.Fatalf("an old image cannot fetch the result later, so it must not return early: %+v", res)
	case <-time.After(600 * time.Millisecond):
	}
	cancel()
	if res := <-done; res.StillRunning {
		t.Fatalf("old image: %+v", res)
	}

	execSentGrace = 2 * time.Second
	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, b.ID, h.port); err != nil {
		t.Fatal(err)
	}
	b, _ = h.store.Get(ctx, b.ID)
	b.BoxdFeatures = []string{FeatureExecID}
	if res, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "go vet ./...", Note: "vet", ReturnBy: time.Now().Add(time.Minute)}); err != nil || res.StillRunning || res.Stdout != "ran: go vet ./..." {
		t.Fatalf("a command finishing in time returns its result as usual: %+v %v", res, err)
	}
	h.boxd.mu.Lock()
	h.boxd.viewers = 1
	h.boxd.mu.Unlock()
	if res, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "ls", Note: "look", ReturnBy: time.Now().Add(-time.Minute)}); err == nil || res.StillRunning || !strings.Contains(err.Error(), "operated by a person") {
		t.Fatalf("a command the box rejects immediately returns the error: %+v %v", res, err)
	}
}

// sandbox_procs wait with ReturnBy: if it comes before the timeout it wins, and the current state (still running) is returned, not an
// error; if it has already passed, it still looks once.
func TestWaitProcStopsAtReturnBy(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "procs-return", "free", 9313)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	st, err := h.svc.WaitProc(ctx, b, "bg-1", ProcWait{Timeout: ProcWaitMax, ReturnBy: time.Now().Add(500 * time.Millisecond)})
	if err != nil || !st.Running {
		t.Fatalf("returns the current state at the deadline: %+v %v", st, err)
	}
	if took := time.Since(begin); took < 450*time.Millisecond || took > 5*time.Second {
		t.Fatalf("returns per ReturnBy: %v", took)
	}
	begin = time.Now()
	if st, err := h.svc.WaitProc(ctx, b, "bg-1", ProcWait{ReturnBy: time.Now().Add(-time.Second)}); err != nil || !st.Running || time.Since(begin) > time.Second {
		t.Fatalf("already passed: looks once and returns: %+v %v %v", st, err, time.Since(begin))
	}
}
