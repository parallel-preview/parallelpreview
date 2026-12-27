package box

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestIOSInputReusesOneRemoteProcess(t *testing.T) {
	p := &iosInputPipe{}
	defer func() { p.mu.Lock(); defer p.mu.Unlock(); p.stopLocked() }()
	starts := 0
	newCmd := func() *exec.Cmd {
		starts++
		return exec.Command("sh", "-c", `while IFS= read -r line; do printf '{}\n'; done`)
	}
	for i := 0; i < 8; i++ {
		if e := p.sendWith("device-a", []string{"tap", "20", "40"}, newCmd); e != nil {
			t.Fatal(e)
		}
	}
	if starts != 1 {
		t.Fatalf("started %d SSH channels", starts)
	}
	if e := p.sendWith("device-b", []string{"tap", "20", "40"}, newCmd); e != nil {
		t.Fatal(e)
	}
	if starts != 2 {
		t.Fatal(starts)
	}
}
func TestIOSInputLostReplyIsNotRepeated(t *testing.T) {
	p := &iosInputPipe{}
	file := filepath.Join(t.TempDir(), "events")
	starts := 0
	newCmd := func() *exec.Cmd {
		starts++
		c := exec.Command("sh", "-c", `IFS= read -r line; printf '%s\n' "$line" >> "$EVENT_FILE"`)
		c.Env = append(os.Environ(), "EVENT_FILE="+file)
		return c
	}
	if e := p.sendWith("a", []string{"tap", "20", "40"}, newCmd); e == nil || !strings.Contains(e.Error(), "not replayed") {
		t.Fatalf("expected no replay: %v", e)
	}
	b, _ := os.ReadFile(file)
	if starts != 1 || strings.Count(string(b), "tap") != 1 {
		t.Fatalf("replayed: %d %s", starts, b)
	}
}
