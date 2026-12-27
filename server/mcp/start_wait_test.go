package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// sandbox_start's waitForCapacitySec: when there is no room, it waits and retries within this call instead of the
// agent timing its own retries.

func waitingServer(t *testing.T, fails int, kind string) (*Server, *int) {
	t.Helper()
	old := capacityPollEvery
	capacityPollEvery = 20 * time.Millisecond
	t.Cleanup(func() { capacityPollEvery = old })
	calls := 0
	s := &Server{startBox: func(context.Context, boxes.Principal, boxes.StartRequest) (*boxes.Box, error) {
		calls++
		if fails < 0 || calls <= fails {
			return nil, &boxes.StartWaitError{Kind: kind, UserError: &boxes.UserError{Status: 503, Msg: "no box capacity right now: every host is full"}}
		}
		return &boxes.Box{ID: "boxafterwait", Status: boxes.StatusReady}, nil
	}}
	return s, &calls
}

func budgetCtx(header string) context.Context {
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	if header != "" {
		r.Header.Set("X-Psbx-Tool-Wait-Sec", header)
	}
	return requestContext(context.Background(), r)
}

func TestStartWaitsForCapacityThenStarts(t *testing.T) {
	s, calls := waitingServer(t, 2, boxes.WaitCapacity)
	b, waited, err := s.startWaiting(budgetCtx("60"), mcp.CallToolRequest{}, boxes.Principal{TenantID: "t1"}, startArgs{Goal: "g", WaitForCapacitySec: 30})
	if err != nil || b == nil || b.ID != "boxafterwait" || *calls != 3 || waited <= 0 {
		t.Fatalf("should retry until room appears: box=%v calls=%d waited=%s err=%v", b, *calls, waited, err)
	}
}

// Started on the first try: the time spent starting the box doesn't count as waiting for room, so it returns 0
// (the start result doesn't claim it waited for room)
func TestStartThatFitsAtOnceDidNotWait(t *testing.T) {
	s, calls := waitingServer(t, 0, boxes.WaitCapacity)
	b, waited, err := s.startWaiting(budgetCtx("60"), mcp.CallToolRequest{}, boxes.Principal{TenantID: "t1"}, startArgs{Goal: "g", WaitForCapacitySec: 30})
	if err != nil || b == nil || *calls != 1 || waited != 0 {
		t.Fatalf("a box that fits at once did not wait for room: box=%v calls=%d waited=%s err=%v", b, *calls, waited, err)
	}
}

// No ready host can provide what the box needs and the pool is starting one that can: the wait says so, rather
// than claiming every host is full
func TestWaitReasonForAHostThatCanDoIt(t *testing.T) {
	if got := waitReason(boxes.WaitFeature); strings.Contains(got, "every host is full") || !strings.Contains(got, "one that can is starting") {
		t.Fatalf("wait reason for a missing host feature: %q", got)
	}
}

func TestStartWithoutWaitFailsAtOnce(t *testing.T) {
	s, calls := waitingServer(t, 2, boxes.WaitCapacity)
	_, _, err := s.startWaiting(budgetCtx("60"), mcp.CallToolRequest{}, boxes.Principal{}, startArgs{Goal: "g"})
	if err == nil || *calls != 1 || !strings.Contains(err.Error(), "no box capacity") {
		t.Fatalf("without waitForCapacitySec the first error comes back unchanged: calls=%d err=%v", *calls, err)
	}
}

func TestStartWaitIsCappedByTheCallerBudget(t *testing.T) {
	s, _ := waitingServer(t, -1, boxes.WaitCapacity)
	_, _, err := s.startWaiting(budgetCtx("1"), mcp.CallToolRequest{}, boxes.Principal{}, startArgs{Goal: "g", WaitForCapacitySec: 600})
	if err == nil || !strings.Contains(err.Error(), "waited") || !strings.Contains(err.Error(), "capped at the 1 seconds") {
		t.Fatalf("the wait must stop at the client's declared budget and say so: %v", err)
	}
	s, calls := waitingServer(t, -1, boxes.WaitImage)
	_, _, err = s.startWaiting(budgetCtx("0"), mcp.CallToolRequest{}, boxes.Principal{}, startArgs{Goal: "g", WaitForCapacitySec: 600})
	if err == nil || *calls != 1 || !strings.Contains(err.Error(), "did not wait") {
		t.Fatalf("a client that cannot wait gets the error at once, with why: calls=%d %v", *calls, err)
	}
}

// An older adapter without X-Psbx-Tool-Wait-Sec: falls back to the review wait budget (X-Psbx-Review-Wait-Sec).
func TestToolWaitBudgetFallsBackToTheReviewBudget(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("X-Psbx-Review-Wait-Sec", "300")
	if got := toolWaitBudgetOf(requestContext(context.Background(), r)); got != 300 {
		t.Fatalf("fallback budget = %d", got)
	}
	r.Header.Set("X-Psbx-Review-Wait-Sec", "0")
	r.Header.Set("X-Psbx-Tool-Wait-Sec", "900")
	if got := toolWaitBudgetOf(requestContext(context.Background(), r)); got != 900 {
		t.Fatalf("a managed session hands reviews off at once but can still wait for room: %d", got)
	}
}

// sandbox_status fields: returns only the requested top-level fields (id and status are always kept); unknown names
// are listed in unknownFields.
func TestStatusFieldsKeepOnlyWhatWasAsked(t *testing.T) {
	out := map[string]any{"id": "b1", "status": "ready", "goal": "g", "steps": []any{1}, "environment": map[string]any{}, "services": []any{}, "freeze": map[string]any{}}
	pickFields(out, []string{"goal", "steps", "agent", "nope"})
	if len(out) != 5 || out["goal"] != "g" || out["steps"] == nil || out["id"] != "b1" || out["status"] != "ready" {
		t.Fatalf("picked: %v", out)
	}
	if u, _ := out["unknownFields"].([]string); len(u) != 1 || u[0] != "nope" {
		t.Fatalf("agent is a known field even when absent, nope is not: %v", out["unknownFields"])
	}
}

// Only tools that count as use mark usage at the start of the call; sandbox_review, sandbox_device and the like
// don't, so waiting for a review doesn't keep the box alive.
func TestOnlyToolsThatUseTheBoxMarkTheCall(t *testing.T) {
	var marked bool
	h := func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		marked = boxes.IsToolCall(ctx)
		return nil, nil
	}
	call := func(name string, args map[string]any) bool {
		req := mcp.CallToolRequest{}
		req.Params.Name, req.Params.Arguments = name, args
		_, _ = withUse(name, h)(context.Background(), req)
		return marked
	}
	for _, name := range []string{"sandbox_exec", "sandbox_get", "sandbox_scene", "sandbox_wire", "sandbox_build", "sandbox_procs"} {
		if !call(name, map[string]any{"id": "b"}) {
			t.Errorf("%s is use", name)
		}
	}
	for _, name := range []string{"sandbox_review", "sandbox_device", "sandbox_takeover", "sandbox_status"} {
		if call(name, map[string]any{"id": "b"}) {
			t.Errorf("%s is not use", name)
		}
	}
	if !call("sandbox_shot", map[string]any{"id": "b"}) || call("sandbox_shot", map[string]any{"id": "b", "urls": []any{"https://x"}}) {
		t.Error("sandbox_shot is use except with urls")
	}
}
