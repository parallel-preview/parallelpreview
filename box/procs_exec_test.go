package box

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The command must not be on the shell's command line: if it were (bash -lc), pkill -f/pgrep -f in the command would always match the bash running it.
func TestExecCommandIsNotOnTheShellCommandLine(t *testing.T) {
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		t.Skip("no /proc")
	}
	pm := newPM(t)
	marker := "psbx-argv-" + newID()
	r := pm.Exec(context.Background(), ExecRequest{Cmd: "tr '\\0' ' ' </proc/$$/cmdline; echo; echo " + marker})
	lines := strings.Split(strings.TrimSpace(r.Stdout), "\n")
	if r.ExitCode != 0 || len(lines) != 2 || lines[1] != marker {
		t.Fatalf("result: %+v", r)
	}
	if strings.Contains(lines[0], marker) {
		t.Fatalf("the command is on bash's command line: %q", lines[0])
	}
}

func TestExecPkillWithTheCommandsOwnTextDoesNotKillItself(t *testing.T) {
	if _, err := exec.LookPath("pkill"); err != nil {
		t.Skip("no pkill")
	}
	pm := newPM(t)
	// A unique string each run, so it matches no other process in the box.
	marker := "psbx-selfkill-" + newID()
	r := pm.Exec(context.Background(), ExecRequest{Cmd: "pkill -f " + marker + "; pgrep -f " + marker + " || echo none; echo survived " + marker})
	if r.Signal != "" || r.ExitCode != 0 || !strings.Contains(r.Stdout, "none\nsurvived "+marker) {
		t.Fatalf("pkill/pgrep -f matched itself: %+v", r)
	}
	// Same for background commands: the script file is deleted after it runs, nothing left in /work/.sbx/cmd.
	bg, err := pm.Start(ExecRequest{Cmd: "pkill -f " + marker + "; echo survived " + marker})
	if err != nil {
		t.Fatal(err)
	}
	st := waitDone(t, pm, bg.BgID)
	if st.ExitCode != 0 || !strings.Contains(st.LogTail, "survived") {
		t.Fatalf("the background command was killed by its own pkill: %+v", st)
	}
	if left, _ := filepath.Glob(filepath.Join(pm.cmdDir, "*.sh")); len(left) != 0 {
		t.Fatalf("script files were not cleaned up: %v", left)
	}
}

func waitDone(t *testing.T, pm *ProcManager, id string) ProcStatus {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if st, ok := pm.Status(id, 0); ok && !st.Running {
			return st
		}
	}
	t.Fatalf("%s did not finish", id)
	return ProcStatus{}
}

// When a child started with & holds stdout, the call must return without waiting for the timeout or SIGKILLing the child.
func TestExecReturnsWhenABackgroundedChildHoldsTheOutput(t *testing.T) {
	pm := newPM(t)
	for name, cmd := range map[string]string{
		"same group":  "sleep 30 & echo $!; echo started",
		"own session": "setsid sleep 30 & echo $!; echo started",
	} {
		t.Run(name, func(t *testing.T) {
			if strings.HasPrefix(cmd, "setsid") {
				if _, err := exec.LookPath("setsid"); err != nil {
					t.Skip("no setsid")
				}
			}
			start := time.Now()
			r := pm.Exec(context.Background(), ExecRequest{Cmd: cmd, TimeoutSec: 20})
			if pid, err := strconv.Atoi(strings.SplitN(r.Stdout, "\n", 2)[0]); err == nil {
				defer syscall.Kill(pid, syscall.SIGKILL)
			}
			if took := time.Since(start); took > execWaitDelay+3*time.Second {
				t.Fatalf("waited %s; a child holding the output must not make the call wait for the timeout", took)
			}
			if r.TimedOut || r.ExitCode != 0 || r.Signal != "" || !strings.Contains(r.Stdout, "started") {
				t.Fatalf("result: %+v", r)
			}
			if !r.LeftoverChildren {
				t.Fatalf("must flag that children are still running: %+v", r)
			}
		})
	}
	if r := pm.Exec(context.Background(), ExecRequest{Cmd: "echo plain"}); r.LeftoverChildren {
		t.Fatalf("leftoverChildren set with no children: %+v", r)
	}
}

func TestExecStrictStopsAtTheFirstFailure(t *testing.T) {
	pm := newPM(t)
	r := pm.Exec(context.Background(), ExecRequest{Cmd: "false | cat\necho after"})
	if r.ExitCode != 0 || !strings.Contains(r.Stdout, "after") {
		t.Fatalf("without strict the last command decides: %+v", r)
	}
	r = pm.Exec(context.Background(), ExecRequest{Cmd: "false | cat\necho after", Strict: true})
	if r.ExitCode == 0 || strings.Contains(r.Stdout, "after") {
		t.Fatalf("strict must stop when an earlier pipeline stage fails: %+v", r)
	}
	// The added prelude shares the command's first line, so error line numbers match the submitted command.
	r = pm.Exec(context.Background(), ExecRequest{Cmd: "true\npsbx_no_such_command_x", Strict: true})
	if r.ExitCode != 127 || !strings.Contains(r.Stderr, "line 2") {
		t.Fatalf("the line number must be line 2 of the submitted command: %+v", r)
	}
	bg, err := pm.Start(ExecRequest{Cmd: "false | cat\necho after", Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	if st := waitDone(t, pm, bg.BgID); st.ExitCode == 0 || strings.Contains(st.LogTail, "after") {
		t.Fatalf("strict for a background command: %+v", st)
	}
}

const testSecret = "s3cr3t-Value-0123"

func newMaskedPM(t *testing.T, values ...string) *ProcManager {
	pm := newPM(t)
	pm.secrets = func() []maskValue { return secretValues(values...) }
	return pm
}

func secretValues(texts ...string) (out []maskValue) {
	for _, s := range texts {
		out = append(out, maskValue{text: s, secret: true})
	}
	return out
}

func TestExecMasksSecretValuesInWhatItReturns(t *testing.T) {
	pm := newMaskedPM(t, testSecret, "short")
	r := pm.Exec(context.Background(), ExecRequest{Cmd: "echo token=" + testSecret + "; echo short; echo $X >&2; printf 's3cr3t-'; sleep 0.2; printf 'Value-0123\\n'",
		Env: map[string]string{"X": testSecret}})
	if r.Stdout != "token=****\nshort\n****\n" || r.Stderr != "****\n" {
		t.Fatalf("output not fully masked: stdout=%q stderr=%q", r.Stdout, r.Stderr)
	}
	if r.Cmd != "echo token=****; echo short; echo $X >&2; printf 's3cr3t-'; sleep 0.2; printf 'Value-0123\\n'" {
		t.Fatalf("values in the command must be masked before control records the step: %q", r.Cmd)
	}
	if r := pm.Exec(context.Background(), ExecRequest{Cmd: "echo nothing"}); r.Cmd != "" {
		t.Fatalf("cmd must be omitted when nothing was masked: %q", r.Cmd)
	}
}

// When output is truncated, the full output goes straight to the caller (outputUrl), so it is masked too.
func TestExecMasksTheSpilledFullOutput(t *testing.T) {
	pm := newMaskedPM(t, testSecret)
	r := pm.Exec(context.Background(), ExecRequest{Cmd: "echo " + testSecret + "; head -c 400000 /dev/zero | tr '\\0' 'x'; echo; echo $S", Env: map[string]string{"S": testSecret}})
	if !r.Truncated || r.OutputPath == "" {
		t.Fatalf("this output must be truncated: %+v", r.Truncated)
	}
	full, err := os.ReadFile(filepath.Join(pm.workDir, r.OutputPath))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(full), testSecret) || strings.Count(string(full), "****") != 2 {
		t.Fatalf("full output not fully masked (**** appears %d times)", strings.Count(string(full), "****"))
	}
	if strings.Contains(r.Stdout, testSecret) || !strings.HasSuffix(r.Stdout, "\n****\n") {
		t.Fatalf("stdout tail: %q", r.Stdout[len(r.Stdout)-20:])
	}
}

func TestProcStatusMasksTheLogTailButNotTheLogFile(t *testing.T) {
	pm := newMaskedPM(t, testSecret)
	bg, err := pm.Start(ExecRequest{Cmd: "echo key=" + testSecret, Note: "印出 key"})
	if err != nil {
		t.Fatal(err)
	}
	if bg.Cmd != "echo key=****" {
		t.Fatalf("a background command's cmd must be masked too: %q", bg.Cmd)
	}
	st := waitDone(t, pm, bg.BgID)
	if st.LogTail != "key=****\n" || st.Cmd != "echo key=****" || st.Note != "印出 key" {
		t.Fatalf("status: %+v", st)
	}
	raw, _ := os.ReadFile(st.LogPath)
	if string(raw) != "key="+testSecret+"\n" {
		t.Fatalf("the log file itself must be unchanged: %q", raw)
	}
	list := pm.List(-1)
	if len(list) != 1 || list[0].LogTail != "" || list[0].Cmd != "echo key=****" {
		t.Fatalf("List(-1) must omit logTail and mask cmd: %+v", list)
	}
}

// When the tail starts in the middle of a value, the rest of the value must not leak.
func TestReadTailDoesNotLeakAHalfCutValue(t *testing.T) {
	m := newMasker(secretValues(testSecret))
	path := filepath.Join(t.TempDir(), "x.log")
	if err := os.WriteFile(path, []byte("aaaa"+testSecret+"bbbbbbbb"), 0o644); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 30; n++ {
		got := readTail(path, n, m)
		if len(got) > n {
			t.Fatalf("n=%d returned %d bytes", n, len(got))
		}
		// No two consecutive characters of the value can be formed from a, b and *: any match means part of the value leaked.
		for i := 0; i+2 <= len(testSecret); i++ {
			if strings.Contains(got, testSecret[i:i+2]) {
				t.Fatalf("n=%d leaked part of the value %q: %q", n, testSecret[i:i+2], got)
			}
		}
	}
	if got := readTail(path, 0, m); got != "aaaa****bbbbbbbb" {
		t.Fatalf("whole file: %q", got)
	}
	if got := readTail(path, 12, nil); got != "0123bbbbbbbb" {
		t.Fatalf("unchanged when there is nothing to mask: %q", got)
	}
}

func TestEnvFileValuesToMask(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "env")
	err := WriteEnvFiles(dir, map[string]map[string]string{"api": {
		"X_API_KEY":   "abcd1234efgh",
		"API_HOST":    "api.internal.example",
		"NODE_ENV":    "production",
		"AWS_REGION":  "ap-northeast-1",
		"CONNECTOR":   "plain-but-long-value",
		"DB_PASSWORD": "pw",
		"PEM":         "-----BEGIN KEY-----\nAAAABBBBCCCCDDDD\n-----END KEY-----",
		"QUOTED":      "it's-a-secret",
		"SECRET_HOST": "host-but-secret.example",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, v := range envFileValues(dir) {
		got[v.text] = true
	}
	for _, want := range []string{"abcd1234efgh", "plain-but-long-value", "-----BEGIN KEY-----\nAAAABBBBCCCCDDDD\n-----END KEY-----", "it's-a-secret", "host-but-secret.example", "pw"} {
		if !got[want] {
			t.Errorf("%q must be masked (got %v)", want, got)
		}
	}
	for _, not := range []string{"api.internal.example", "production", "ap-northeast-1"} {
		if got[not] {
			t.Errorf("%q is an address or a mode and must not be masked", not)
		}
	}
	m := newMasker(envFileValues(dir))
	out := m.maskString("key abcd1234efgh pw production\nAAAABBBBCCCCDDDD\nit's-a-secret")
	if out != "key **** pw production\n****\n****" {
		t.Fatalf("masked result: %q", out)
	}
}

// user: tester runs as non-root: HOME and GOPATH are its own, it can write root's files under cwd, and other uids' files are left alone.
func TestExecRunsAsTheTesterUser(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("creating users needs root")
	}
	if _, err := exec.LookPath("useradd"); err != nil {
		t.Skip("no useradd")
	}
	name := "psbxt" + newID()[:6]
	t.Cleanup(func() { _ = exec.Command("userdel", "--remove", name).Run() })
	var st0 syscall.Stat_t
	pm := newPM(t)
	pm.users.ensure = func(string) (*execUser, error) { return ensureSystemUser(name) }
	// t.TempDir's parent is 0700, which non-root users cannot enter; open it up.
	for _, d := range []string{pm.workDir, filepath.Dir(pm.workDir)} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	proj := filepath.Join(pm.workDir, "proj")
	if err := os.MkdirAll(filepath.Join(proj, "pgdata"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "a.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(filepath.Join(proj, "pgdata"), 999, 999); err != nil {
		t.Fatal(err)
	}
	r := pm.Exec(context.Background(), ExecRequest{Cmd: "id -u; echo $HOME; echo $GOPATH; touch new && echo y >> a.txt && echo wrote; echo $TMPDIR; mktemp", Cwd: "proj", User: ExecUserTester})
	lines := strings.Split(strings.TrimSpace(r.Stdout), "\n")
	if r.ExitCode != 0 || len(lines) != 6 {
		t.Fatalf("result: %+v", r)
	}
	if lines[0] == "0" || lines[1] != "/home/"+name || lines[2] != "/home/"+name+"/go" || lines[3] != "wrote" {
		t.Fatalf("must run as %s with its own HOME and GOPATH: %q", name, lines)
	}
	// TMPDIR is its own /tmp/u<uid> (0700): another uid creating a uid-named directory in /tmp first cannot collide with it.
	if want := "/tmp/u" + lines[0]; lines[4] != want || !strings.HasPrefix(lines[5], want+"/") {
		t.Fatalf("TMPDIR must be %s and mktemp must create inside it: %q", want, lines[4:])
	}
	t.Cleanup(func() { _ = os.RemoveAll(lines[4]) })
	if err := syscall.Stat(lines[4], &st0); err != nil || strconv.Itoa(int(st0.Uid)) != lines[0] || st0.Mode&0o777 != 0o700 {
		t.Fatalf("%s must be owned by it with mode 0700: uid=%d mode=%o err=%v", lines[4], st0.Uid, st0.Mode&0o777, err)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(filepath.Join(proj, "pgdata"), &st); err != nil || st.Uid != 999 {
		t.Fatalf("another uid's directory must not be changed: uid=%d err=%v", st.Uid, err)
	}
	if err := syscall.Stat(pm.logDir, &st); err != nil || st.Uid != 0 {
		t.Fatalf("/work/.sbx must be unchanged: uid=%d err=%v", st.Uid, err)
	}
	if r := pm.Exec(context.Background(), ExecRequest{Cmd: "id -u"}); strings.TrimSpace(r.Stdout) != "0" {
		t.Fatalf("without user it runs as root: %+v", r)
	}
	if r := pm.Exec(context.Background(), ExecRequest{Cmd: "id -u", User: "nobody"}); r.ExitCode != -1 || !strings.Contains(r.Stderr, "user must be") {
		t.Fatalf("other users are rejected: %+v", r)
	}
}
