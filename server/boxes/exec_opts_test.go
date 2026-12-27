package boxes

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Older boxd versions silently ignore strict, so control prepends set -eo pipefail itself; the step record still shows the original command.
func TestExecStrictWorksOnOldAndNewBoxd(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "exec-strict", "free", 8911)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	last := func() ExecRequest {
		h.boxd.mu.Lock()
		defer h.boxd.mu.Unlock()
		return h.boxd.execs[len(h.boxd.execs)-1]
	}

	b.BoxdFeatures = nil
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "go test ./... | tee out.txt", Strict: true}); err != nil {
		t.Fatal(err)
	}
	if got := last(); got.Cmd != "set -eo pipefail; go test ./... | tee out.txt" || got.Strict {
		t.Fatalf("on an older boxd, control must prepend pipefail: %+v", got)
	}

	b.BoxdFeatures = []string{FeatureExecStrict}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "go test ./... | tee out.txt", Strict: true}); err != nil {
		t.Fatal(err)
	}
	if got := last(); got.Cmd != "go test ./... | tee out.txt" || !got.Strict {
		t.Fatalf("a newer boxd gets strict directly: %+v", got)
	}

	events, _ := h.store.ListBoxEvents(ctx, b.ID, 10)
	for _, e := range events {
		if e.Kind == EventExec && strings.Contains(e.Summary, "pipefail") {
			t.Fatalf("the step record must hold the command as sent, not the prefixed line: %q", e.Summary)
		}
	}
}

// Older boxd versions do not know user and would silently run as root: reject with a clear error so the caller never assumes it ran as non-root.
func TestExecUserNeedsABoxdThatCanSwitchUsers(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "exec-user", "free", 8912)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	b.BoxdFeatures = nil
	_, err = h.svc.Exec(ctx, b, ExecRequest{Cmd: "go test ./...", User: "tester"})
	var ue *UserError
	if err == nil || !errors.As(err, &ue) || ue.Status != 409 || !strings.Contains(err.Error(), "start a new box") {
		t.Fatalf("an older boxd must reject user: %v", err)
	}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "id -u", User: "root"}); err != nil {
		t.Fatalf("user root is the default and works on older versions too: %v", err)
	}

	b.BoxdFeatures = []string{FeatureExecUser}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "go test ./...", User: "tester"}); err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	got := h.boxd.execs[len(h.boxd.execs)-1]
	h.boxd.mu.Unlock()
	if got.User != "tester" {
		t.Fatalf("user must be passed to boxd: %+v", got)
	}
}

// The command with secret values masked by the box (res.Cmd) is what goes into the step record, since both the app and sandbox_status show it.
func TestExecStepRecordUsesTheMaskedCommand(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "exec-mask", "free", 8913)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	h.boxd.execResult = func(req ExecRequest) *ExecResult {
		return &ExecResult{Stdout: "ok", Cmd: strings.ReplaceAll(req.Cmd, "sk-live-0123456789", "****")}
	}
	h.boxd.mu.Unlock()
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "curl -H 'Authorization: sk-live-0123456789' api"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.ExecHuman(ctx, b, ExecRequest{Cmd: "echo sk-live-0123456789"}); err != nil {
		t.Fatal(err)
	}
	events, _ := h.store.ListBoxEvents(ctx, b.ID, 10)
	n := 0
	for _, e := range events {
		if e.Kind != EventExec {
			continue
		}
		n++
		if strings.Contains(e.Summary, "sk-live") || !strings.Contains(e.Summary, "****") {
			t.Fatalf("the step record must use the masked command: %q", e.Summary)
		}
	}
	if n != 2 {
		t.Fatalf("both steps must be recorded: %d", n)
	}
}
