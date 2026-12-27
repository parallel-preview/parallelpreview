package box

import (
	"context"
	"strings"
	"testing"
)

// When a pkill in the command matches the bash running it, exitCode -1 and empty output alone cannot tell a broken box from the command killing itself.
func TestExecReportsTheSignalThatKilledTheCommand(t *testing.T) {
	pm, err := NewProcManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	res := pm.Exec(context.Background(), ExecRequest{Cmd: "kill -TERM $$; sleep 5", Note: "kills itself"})
	if res.Signal != "SIGTERM" {
		t.Fatalf("signal = %q, want SIGTERM (exitCode=%d stderr=%q)", res.Signal, res.ExitCode, res.Stderr)
	}
	if res.At == "" || !strings.HasPrefix(res.At, "20") {
		t.Fatalf("at = %q, want the box's own UTC time", res.At)
	}
}

func TestExecLeavesSignalEmptyWhenTheCommandExitsNormally(t *testing.T) {
	pm, err := NewProcManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	res := pm.Exec(context.Background(), ExecRequest{Cmd: "exit 3", Note: "exits normally"})
	if res.Signal != "" || res.ExitCode != 3 {
		t.Fatalf("signal=%q exitCode=%d, a normal exit must have no signal", res.Signal, res.ExitCode)
	}
}
