package box

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxOutputBytes = 16 << 10
	defaultExecSec = 600
	maxExecSec     = 3600
	// execWaitDelay: after a foreground command's shell exits, wait at most this long for its output to drain. A child
	// started with & keeps holding stdout; without this the whole call waits until the child exits (for a long-running
	// service that means waiting out the timeout, then being SIGKILLed along with it).
	execWaitDelay = 3 * time.Second
)

// execIDRe is a command id the caller may supply: lowercase alphanumeric, long enough not to collide, and unable to form a path that escapes the log directory.
var execIDRe = regexp.MustCompile(`^[a-z0-9]{6,32}$`)

// ValidExecID reports whether id can be used as a command id (the server checks caller-supplied ids with it first).
func ValidExecID(id string) bool { return execIDRe.MatchString(id) }

type ExecRequest struct {
	Cmd        string            `json:"cmd"`
	Cwd        string            `json:"cwd"`
	Env        map[string]string `json:"env"`
	TimeoutSec int               `json:"timeoutSec"`
	Background bool              `json:"background"`
	// Note is the agent's description of this step, which is what the person sees in the app. It goes with the command and stops being "what is happening now" when the command ends.
	Note string `json:"note"`
	// Capture: record the screen while this step changes it and take a shot at the end (capture.go). Foreground commands only.
	Capture bool `json:"capture,omitempty"`
	// Strict prepends set -eo pipefail so an earlier failure in multiple lines or a pipeline is not hidden by the last command's exit code.
	Strict bool `json:"strict,omitempty"`
	// User is who runs it: empty or root is root; tester is the non-root user (execuser.go).
	User string `json:"user,omitempty"`
	// ID is the id the caller assigned to this command in advance (passed from the adapter through control): if the result
	// is lost on the way, GET /procs/{id} with it shows whether it is still running, or its exit code and output tail once
	// done (procs_state.go). Empty means boxd picks one.
	ID string `json:"id,omitempty"`
	// TailBytes: a foreground command returns the last this-many bytes of stdout and of stderr (default and maximum maxOutputBytes); beyond that it is cut and the full output stays at outputPath.
	TailBytes int `json:"tailBytes,omitempty"`
	// ReadOnly: a foreground command that only looks things up and does not touch the screen: no DISPLAY, no screen recording, and allowed while a person has taken over (server.go).
	ReadOnly bool `json:"readOnly,omitempty"`
	// Owner is the conversation that issued this command (control passes the agent id): when several conversations share a box, it shows who runs what and who is using the CPU.
	Owner string `json:"owner,omitempty"`
	// ReadyPort/ReadyLog are for background commands only: the command counts as ready once ReadyPort on 127.0.0.1 (or ::1)
	// accepts connections, or a log line matches ReadyLog (a regexp) (procs_state.go). No need to sleep or poll for a service to come up.
	ReadyPort int    `json:"readyPort,omitempty"`
	ReadyLog  string `json:"readyLog,omitempty"`
}

type ExecResult struct {
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	ExitCode   int    `json:"exitCode"`
	Truncated  bool   `json:"truncated"`
	DurationMs int64  `json:"durationMs"`
	TimedOut   bool   `json:"timedOut"`
	BgID       string `json:"bgId,omitempty"`
	LogPath    string `json:"logPath,omitempty"`
	// Signal is the name of the signal that ended this command (SIGTERM, SIGKILL...), empty if no signal ended it.
	// Without it, a command killed by a signal shows only exitCode -1 and empty output, indistinguishable from a broken box.
	Signal string `json:"signal,omitempty"`
	// At is the box's own clock (UTC). Box logs and local time often differ by several time zones; use this when matching progress.
	At string `json:"at"`
	// OutputPath is set only when output was cut: the full output stays in this file (relative to /work).
	// Cutting keeps the end and drops the start, and the reason a build failed is usually at the start, so giving only the end would throw the answer away.
	OutputPath string `json:"outputPath,omitempty"`
	// Capture is set only when capture was requested and this step had something on screen: POST /capture/upload with the id.
	Capture *StepCaptureRef `json:"capture,omitempty"`
	// LeftoverChildren: the shell exited but processes it started with & or setsid are still running. The call returns
	// anyway (without waiting for them), but sandbox_procs does not manage them, and any still holding this call's output
	// can no longer write it; long-running ones should use background.
	LeftoverChildren bool `json:"leftoverChildren,omitempty"`
	// Cmd is the command with secret values masked, set only when something was actually masked: control records steps with it instead of the original text.
	Cmd string `json:"cmd,omitempty"`
	// PrivateEndpointErrors lists why connections to environment addresses or links failed while this foreground command ran (the program itself only sees a reset).
	PrivateEndpointErrors []PrivateFailure `json:"privateEndpointErrors,omitempty"`
	// ExecID is this foreground command's id: GET /procs/{execId} finds it, and once done returns this same result.
	ExecID string `json:"execId,omitempty"`
	// EndReason is set only when the command was ended by a signal and not by timeout: it says what ended it (usually running out of memory).
	EndReason string `json:"endReason,omitempty"`
}

type ProcStatus struct {
	User      string `json:"user,omitempty"`
	BgID      string `json:"bgId"`
	Note      string `json:"note,omitempty"`
	Cmd       string `json:"cmd"`
	Cwd       string `json:"cwd"`
	Running   bool   `json:"running"`
	ExitCode  int    `json:"exitCode"`
	StartedAt string `json:"startedAt"`
	LogTail   string `json:"logTail"`
	LogPath   string `json:"logPath"`
	// Foreground: this is a foreground command (an exec without background), and bgId is its execId.
	Foreground bool `json:"foreground,omitempty"`
	// Owner is the conversation that issued this command (ExecRequest.Owner).
	Owner string `json:"owner,omitempty"`
	// Signal is the name of the signal that ended it; EndReason explains why the exit code did not come from the command itself (ended while boxd restarted, stopped, out of memory).
	Signal     string `json:"signal,omitempty"`
	EndReason  string `json:"endReason,omitempty"`
	FinishedAt string `json:"finishedAt,omitempty"`
	// CPU is the sum of %CPU over every process in this process group (ps pcpu; one core is 100); only the list computes it.
	CPU *float64 `json:"cpu,omitempty"`
	// ReadyWhen is the ready condition ("port 5173", "log /Listening/"), Ready is whether it holds, ReadyAt is when it began to hold.
	ReadyWhen string `json:"readyWhen,omitempty"`
	Ready     bool   `json:"ready,omitempty"`
	ReadyAt   string `json:"readyAt,omitempty"`
	// Steps are the steps the command ran with psbx-step (name, exit code, duration), at most the last maxJobSteps.
	Steps []JobStep `json:"steps,omitempty"`
	// Result is set only for a finished foreground command: the result returned to the caller then (used when the caller never received it).
	Result *ExecResult `json:"result,omitempty"`
}

type proc struct {
	user       string
	id         string
	note       string
	cmd        string
	cwd        string
	owner      string
	startedAt  time.Time
	logPath    string
	process    *exec.Cmd
	pgid       int
	foreground bool
	done       chan struct{}
	// The four below are written before close(done) and read only after done.
	exitCode   int
	signal     string
	endReason  string
	finishedAt time.Time
	// oomBefore is oom_kill from /proc/vmstat at start, used on SIGKILL to tell whether memory ran out.
	oomBefore int64

	// saveMu: only one writer of the record file at a time (finishing and setting the ready condition may write at once).
	saveMu sync.Mutex
	mu     sync.Mutex
	// stopping: sandbox_procs stop is ending it (the end reason says "stopped", not out of memory).
	stopping bool
	ready    readyState
}

// ProcManager runs the tenant's commands: foreground (wait for exit, return stdout/stderr) or background (return bgId, write output to a file).
// baseEnv is read on every run so secrets injected after claim reach the command's environment.
type ProcManager struct {
	workDir string
	logDir  string
	// cmdDir holds each command's script file (build): commands run from a file, not on bash's command line.
	cmdDir  string
	baseEnv func() []string
	// secrets returns values to mask in output (redact.go); nil means no masking.
	secrets func() []maskValue
	users   execUsers
	// procDir holds each background command's record (procs_state.go): after a boxd restart it is how still-running commands are recognized.
	procDir string
	bootID  string
	mu      sync.Mutex
	procs   map[string]*proc
	// fg is the foreground commands now running: only the box knows what is happening "now", and the app's status line relies on it.
	fg map[string]*proc
	// fgWrites counts foreground results written; old ones are pruned every fgPruneEvery.
	fgWrites int
}

func NewProcManager(workDir string, baseEnv func() []string) (*ProcManager, error) {
	logDir := filepath.Join(workDir, ".sbx", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return nil, err
	}
	// Scripts left by the previous boxd: bash processes still running already have the file open, so deleting it does not affect them.
	cmdDir := filepath.Join(workDir, ".sbx", "cmd")
	_ = os.RemoveAll(cmdDir)
	if err := os.MkdirAll(cmdDir, 0o755); err != nil {
		return nil, err
	}
	procDir := filepath.Join(workDir, ".sbx", "procs")
	if err := os.MkdirAll(procDir, 0o700); err != nil {
		return nil, err
	}
	if baseEnv == nil {
		baseEnv = os.Environ
	}
	pm := &ProcManager{workDir: workDir, logDir: logDir, cmdDir: cmdDir, procDir: procDir, bootID: currentBootID(), baseEnv: baseEnv,
		procs: map[string]*proc{}, fg: map[string]*proc{}}
	pm.adopt()
	return pm, nil
}

// masker holds the values to mask right now: secrets may be added after claim (AddSecrets), so it is fetched on every use.
func (pm *ProcManager) masker() *masker {
	if pm.secrets == nil {
		return nil
	}
	return newMasker(pm.secrets())
}

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// build writes the command to a script file and runs it with bash -l <file>, returning the exec.Cmd and a cleanup to call when done.
// The command text must not be on bash's command line: a pkill -f or pgrep -f in the command would always match that bash
// itself, the whole call would be taken down by SIGTERM with all output lost, and pgrep wait loops would never finish.
func (pm *ProcManager) build(id string, req ExecRequest) (*exec.Cmd, func(), error) {
	cwd := req.Cwd
	if cwd == "" {
		cwd = pm.workDir
	} else if !filepath.IsAbs(cwd) {
		cwd = filepath.Join(pm.workDir, cwd)
	}
	var as *execUser
	if req.User != "" && req.User != "root" {
		if !ValidExecUser(req.User) {
			return nil, nil, fmt.Errorf("user must be root or %s", ExecUserTester)
		}
		u, err := pm.users.get(req.User)
		if err != nil {
			return nil, nil, err
		}
		if err := u.handOver(cwd, pm.workDir); err != nil {
			return nil, nil, fmt.Errorf("make %s writable for %s: %w", pm.relWork(cwd), u.name, err)
		}
		if err := u.ensureTmpDir(); err != nil {
			return nil, nil, fmt.Errorf("make %s for %s: %w", u.tmpDir(), u.name, err)
		}
		as = u
	}
	// The preamble goes on the same line as the command so error line numbers (line N) match the command as sent.
	var script strings.Builder
	if as != nil {
		script.WriteString(as.scriptPrelude())
	}
	if req.Strict {
		script.WriteString("set -eo pipefail; ")
	}
	// readOnly does not touch the screen: the login shell's profile sets DISPLAY=:99 again, so it is removed in front of the command.
	if req.ReadOnly {
		script.WriteString("unset DISPLAY WAYLAND_DISPLAY; ")
	}
	script.WriteString(req.Cmd)
	script.WriteString("\n")
	path := filepath.Join(pm.cmdDir, id+".sh")
	if err := os.WriteFile(path, []byte(script.String()), 0o600); err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.Remove(path) }
	cmd := exec.Command("bash", "-l", path)
	cmd.Dir = cwd
	cmd.Env = pm.baseEnv()
	// When output goes to a file or pipe, Python buffers it in blocks: background logs stay empty for minutes, and if a timeout SIGKILLs it, what it printed is lost too.
	if !hasEnv(cmd.Env, "PYTHONUNBUFFERED") {
		cmd.Env = append(cmd.Env, "PYTHONUNBUFFERED=1")
	}
	// psbx-step records each step's exit code and duration here; sandbox_procs returns them (procs_state.go).
	steps := pm.stepsPath(id)
	cmd.Env = append(cmd.Env, "PSBX_JOB_ID="+id, "PSBX_STEPS="+steps)
	if req.ReadOnly {
		cmd.Env = dropEnv(cmd.Env, "DISPLAY", "WAYLAND_DISPLAY")
	}
	keys := make([]string, 0, len(req.Env))
	for k := range req.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		cmd.Env = append(cmd.Env, k+"="+req.Env[k])
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if as != nil {
		if err := os.Chown(path, int(as.uid), int(as.gid)); err != nil {
			cleanup()
			return nil, nil, err
		}
		// The log directory belongs to root: create the steps file for tester first so psbx-step can write to it.
		if f, err := os.OpenFile(steps, os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			f.Close()
			_ = os.Chown(steps, int(as.uid), int(as.gid))
		}
		cmd.Env = append(cmd.Env, as.env()...)
		cmd.SysProcAttr.Credential = as.credential()
	}
	return cmd, cleanup, nil
}

// relWork turns an absolute path in the box into one relative to /work: sandbox_get takes relative paths, so returning
// the absolute path would make the caller trim it. An empty string stays empty.
func (pm *ProcManager) relWork(p string) string {
	if p == "" {
		return ""
	}
	rel, err := filepath.Rel(pm.workDir, p)
	if err != nil {
		return p
	}
	return rel
}

// spillFile is the command's full output: stdout and stderr share one file and one lock, so the write order is the order things happened.
// Whether to keep the file is decided only at the end: if nothing was cut it is deleted, leaving no clutter.
type spillFile struct {
	mu   sync.Mutex
	path string
	f    *os.File
	err  error
}

// Write never returns an error: a failed write is noted and the file is not kept at keep, without affecting the command's own output.
func (s *spillFile) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return len(p), nil
	}
	if s.f == nil {
		f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			s.err = err
			return len(p), nil
		}
		s.f = f
	}
	if _, err := s.f.Write(p); err != nil {
		s.err = err
	}
	return len(p), nil
}

// keep finishes up: returns the path if kept, otherwise deletes the file.
func (s *spillFile) keep(want bool) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f != nil {
		_ = s.f.Close()
		s.f = nil
	}
	if want && s.err == nil {
		return s.path
	}
	_ = os.Remove(s.path)
	return ""
}

type tailBuffer struct {
	mu        sync.Mutex
	max       int
	buf       []byte
	truncated bool
	total     int64
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.total += int64(len(p))
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
		t.truncated = true
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// Text is the content shown to the caller (textOf): when it is mostly binary, binary is true and the content is replaced by a note.
func (t *tailBuffer) Text() (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return textOf(t.buf, t.total, "the complete output is in outputUrl")
}

func (t *tailBuffer) Truncated() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.truncated
}

func clampTimeout(sec int) time.Duration {
	if sec <= 0 {
		sec = defaultExecSec
	}
	if sec > maxExecSec {
		sec = maxExecSec
	}
	return time.Duration(sec) * time.Second
}

func (pm *ProcManager) Exec(ctx context.Context, req ExecRequest) ExecResult {
	ctx, cancel := context.WithTimeout(ctx, clampTimeout(req.TimeoutSec))
	defer cancel()
	start := time.Now()
	id := req.ID
	if id == "" {
		id = newID()
	}
	m := pm.masker()
	maskedCmd := maskedCmdOf(m, req.Cmd)
	cmd, cleanup, err := pm.build(id, req)
	if err != nil {
		return ExecResult{ExitCode: -1, Stderr: err.Error(), DurationMs: time.Since(start).Milliseconds(), At: time.Now().UTC().Format(time.RFC3339), Cmd: maskedCmd, ExecID: id}
	}
	defer cleanup()
	// The stdout/stderr returned and the full output kept on truncation (outputUrl goes straight to the caller) are all masked.
	spill := &spillFile{path: filepath.Join(pm.logDir, id+".full.log")}
	keepBytes := maxOutputBytes
	if req.TailBytes > 0 && req.TailBytes < keepBytes {
		keepBytes = req.TailBytes
	}
	stdout := &tailBuffer{max: keepBytes}
	stderr := &tailBuffer{max: keepBytes}
	var flushOut, flushErr func()
	cmd.Stdout, flushOut = maskStream(m, io.MultiWriter(stdout, spill))
	cmd.Stderr, flushErr = maskStream(m, io.MultiWriter(stderr, spill))
	cmd.WaitDelay = execWaitDelay
	oomBefore := oomKills()
	if err := cmd.Start(); err != nil {
		spill.keep(false)
		return ExecResult{ExitCode: -1, Stderr: err.Error(), DurationMs: time.Since(start).Milliseconds(), At: time.Now().UTC().Format(time.RFC3339), Cmd: maskedCmd, ExecID: id}
	}
	// While running, the spill file is the full output so far: the logTail of GET /procs/{id} reads it.
	p := &proc{id: id, note: req.Note, cmd: req.Cmd, cwd: cmd.Dir, owner: req.Owner, startedAt: start, logPath: spill.path,
		process: cmd, pgid: cmd.Process.Pid, foreground: true, done: make(chan struct{}), oomBefore: oomBefore}
	pm.mu.Lock()
	pm.fg[id] = p
	pm.mu.Unlock()
	var res ExecResult
	// Write the result to a file before removing it from fg, so there is never a moment when GET /procs/{id} finds neither.
	defer func() {
		pm.saveForeground(p, res)
		pm.mu.Lock()
		delete(pm.fg, id)
		pm.mu.Unlock()
		p.exitCode, p.signal, p.endReason, p.finishedAt = res.ExitCode, res.Signal, res.EndReason, time.Now()
		close(p.done)
	}()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var waitErr error
	timedOut, callerGone := false, false
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		// Timed out, or the caller left (a command without an id ends with the caller's connection; one with an id has its cancel removed by the server and can only time out).
		timedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		callerGone = !timedOut
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		waitErr = <-done
	}
	// WaitDelay passed and child processes still hold the output: the shell itself exited normally, so the exit code is the shell's.
	leftover := errors.Is(waitErr, exec.ErrWaitDelay)
	if leftover {
		waitErr = nil
	}
	if !timedOut && groupAlive(cmd.Process.Pid) {
		leftover = true
	}
	flushOut()
	flushErr()
	truncated := stdout.Truncated() || stderr.Truncated()
	outText, outBinary := stdout.Text()
	errText, errBinary := stderr.Text()
	sig := signalOf(waitErr)
	res = ExecResult{
		Stdout:     outText,
		Stderr:     errText,
		ExitCode:   exitCodeOf(waitErr),
		Truncated:  truncated,
		DurationMs: time.Since(start).Milliseconds(),
		TimedOut:   timedOut,
		Signal:     sig,
		At:         time.Now().UTC().Format(time.RFC3339),
		// Binary output is not returned as is, so the full output is kept, as with truncation.
		OutputPath:       pm.relWork(spill.keep(truncated || outBinary || errBinary)),
		LeftoverChildren: leftover && !timedOut,
		Cmd:              maskedCmd,
		ExecID:           id,
	}
	switch {
	case callerGone:
		res.EndReason = "killed because the call that ran it was closed before it finished"
	case !timedOut:
		res.EndReason = pm.endReason(p, sig)
	}
	return res
}

// maskedCmdOf returns the masked command, or an empty string if nothing was masked (the caller then uses the original).
func maskedCmdOf(m *masker, cmd string) string {
	if masked := m.maskString(cmd); masked != cmd {
		return masked
	}
	return ""
}

// groupAlive reports whether any process in this process group is still alive (finished ones waiting to be reaped do not count).
func groupAlive(pgid int) bool {
	if syscall.Kill(-pgid, 0) != nil {
		return false
	}
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return true
	}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// pid (comm) state ppid pgrp ...: comm may contain spaces and parentheses, so count from after the last ).
		rp := bytes.LastIndexByte(b, ')')
		if rp < 0 {
			continue
		}
		f := strings.Fields(string(b[rp+1:]))
		if len(f) < 3 || f[0] == "Z" || f[0] == "X" {
			continue
		}
		if pg, _ := strconv.Atoi(f[2]); pg == pgid && pid != pgid {
			return true
		}
	}
	return false
}

// signalOf returns the name of the signal that ended this command, or an empty string if no signal did.
// A common case: a pkill -f in a command matches another sandbox_exec still running (its command line has the same text) and takes it down.
func signalOf(err error) string {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return ""
	}
	ws, ok := ee.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() {
		return ""
	}
	if name, ok := signalNames[ws.Signal()]; ok {
		return name
	}
	return "signal " + strconv.Itoa(int(ws.Signal()))
}

// signalNames: Go's Signal.String() gives a description (terminated, killed), not the signal name, which matches
// neither docs nor logs, so the names are listed here.
var signalNames = map[syscall.Signal]string{
	syscall.SIGHUP:  "SIGHUP",
	syscall.SIGINT:  "SIGINT",
	syscall.SIGQUIT: "SIGQUIT",
	syscall.SIGILL:  "SIGILL",
	syscall.SIGABRT: "SIGABRT",
	syscall.SIGFPE:  "SIGFPE",
	syscall.SIGKILL: "SIGKILL",
	syscall.SIGBUS:  "SIGBUS",
	syscall.SIGSEGV: "SIGSEGV",
	syscall.SIGPIPE: "SIGPIPE",
	syscall.SIGALRM: "SIGALRM",
	syscall.SIGTERM: "SIGTERM",
	syscall.SIGUSR1: "SIGUSR1",
	syscall.SIGUSR2: "SIGUSR2",
	syscall.SIGXCPU: "SIGXCPU",
	syscall.SIGXFSZ: "SIGXFSZ",
}

func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return -1
}

func (pm *ProcManager) Start(req ExecRequest) (ExecResult, error) {
	id := req.ID
	if id == "" {
		id = newID()
	}
	var ready *regexp.Regexp
	if req.ReadyLog != "" {
		re, err := regexp.Compile(req.ReadyLog)
		if err != nil {
			return ExecResult{}, fmt.Errorf("readyLog is not a valid regular expression: %w", err)
		}
		ready = re
	}
	logPath := filepath.Join(pm.logDir, id+".log")
	cmd, cleanup, err := pm.build(id, req)
	if err != nil {
		return ExecResult{}, err
	}
	f, err := os.Create(logPath)
	if err != nil {
		cleanup()
		return ExecResult{}, err
	}
	cmd.Stdout = f
	cmd.Stderr = f
	oomBefore := oomKills()
	if err := cmd.Start(); err != nil {
		f.Close()
		cleanup()
		return ExecResult{}, err
	}
	p := &proc{id: id, note: req.Note, cmd: req.Cmd, cwd: cmd.Dir, user: req.User, owner: req.Owner, startedAt: time.Now(), logPath: logPath,
		process: cmd, pgid: cmd.Process.Pid, done: make(chan struct{}), oomBefore: oomBefore}
	pm.mu.Lock()
	pm.procs[id] = p
	pm.mu.Unlock()
	pm.save(p)
	if req.ReadyPort > 0 || ready != nil {
		pm.setReady(p, req.ReadyPort, ready)
	}
	go func() {
		err := cmd.Wait()
		f.Close()
		cleanup()
		sig := signalOf(err)
		p.exitCode, p.signal, p.endReason, p.finishedAt = exitCodeOf(err), sig, pm.endReason(p, sig), time.Now()
		close(p.done)
		pm.save(p)
	}()
	return ExecResult{BgID: id, LogPath: logPath, Cmd: maskedCmdOf(pm.masker(), req.Cmd)}, nil
}

// Known reports whether a command already uses this id (a caller-supplied id must not collide).
func (pm *ProcManager) Known(id string) bool {
	pm.mu.Lock()
	_, bg := pm.procs[id]
	_, fg := pm.fg[id]
	pm.mu.Unlock()
	if bg || fg {
		return true
	}
	_, err := os.Stat(pm.resultPath(id))
	return err == nil
}

// Status returns a command's status: a background command, or a foreground command looked up by execId (still running, or the result it left).
// tail is how many bytes of logTail to return (0 uses the default 16 KB, negative reads no log). logTail and cmd are masked; the log file itself is untouched.
func (pm *ProcManager) Status(id string, tail int) (ProcStatus, bool) {
	return pm.status(id, tail, pm.masker())
}

func (pm *ProcManager) status(id string, tail int, m *masker) (ProcStatus, bool) {
	pm.mu.Lock()
	p, ok := pm.procs[id]
	if !ok {
		p, ok = pm.fg[id]
	}
	pm.mu.Unlock()
	if !ok {
		if !ValidExecID(id) {
			return ProcStatus{}, false
		}
		return pm.foregroundResult(id, tail, m)
	}
	running, exitCode := true, 0
	select {
	case <-p.done:
		running, exitCode = false, p.exitCode
	default:
	}
	st := ProcStatus{BgID: id, Note: p.note, Cmd: m.maskString(p.cmd), Cwd: p.cwd, User: p.user, Running: running, ExitCode: exitCode,
		StartedAt: p.startedAt.UTC().Format(time.RFC3339), LogPath: p.logPath, Foreground: p.foreground, Owner: p.owner}
	if !running {
		st.Signal, st.EndReason = p.signal, p.endReason
		if !p.finishedAt.IsZero() {
			st.FinishedAt = p.finishedAt.UTC().Format(time.RFC3339)
		}
	}
	st.ReadyWhen, st.Ready, st.ReadyAt = p.readyView()
	if tail >= 0 {
		st.LogTail = readTail(p.logPath, tail, m)
	}
	return st, true
}

// Foreground returns the foreground commands running now (earliest first). The app's "what is happening now" relies only
// on this and background jobs, never matching a finished step's note to another process. bgId is its execId.
func (pm *ProcManager) Foreground() []ProcStatus {
	m := pm.masker()
	pm.mu.Lock()
	out := make([]ProcStatus, 0, len(pm.fg))
	for _, p := range pm.fg {
		out = append(out, ProcStatus{BgID: p.id, Note: p.note, Cmd: m.maskString(p.cmd), Cwd: p.cwd, Running: true,
			StartedAt: p.startedAt.UTC().Format(time.RFC3339), Foreground: true, Owner: p.owner})
	}
	pm.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt < out[j].StartedAt })
	return out
}

// List returns all background commands; tail is as in Status (negative reads no log).
func (pm *ProcManager) List(tail int) []ProcStatus {
	return pm.list(tail, pm.masker())
}

// list with m=nil is for internal callers that only look at status and send nothing out (Summary, KillAll): no need to reread the config file each time.
func (pm *ProcManager) list(tail int, m *masker) []ProcStatus {
	pm.mu.Lock()
	ids := make([]string, 0, len(pm.procs))
	for id := range pm.procs {
		ids = append(ids, id)
	}
	pm.mu.Unlock()
	sort.Strings(ids)
	out := make([]ProcStatus, 0, len(ids))
	for _, id := range ids {
		if st, ok := pm.status(id, tail, m); ok {
			out = append(out, st)
		}
	}
	return out
}

type ProcSummary struct {
	Running int `json:"running"`
	Total   int `json:"total"`
	// Foreground is how many foreground commands have not finished. Background ones are in Running; foreground ones
	// are counted here so a twenty-minute build does not look like nobody is using the box.
	Foreground int `json:"foreground"`
}

func (pm *ProcManager) Summary() ProcSummary {
	var s ProcSummary
	for _, st := range pm.list(-1, nil) {
		s.Total++
		if st.Running {
			s.Running++
		}
	}
	pm.mu.Lock()
	s.Foreground = len(pm.fg)
	pm.mu.Unlock()
	return s
}

// Busy reports whether any command (foreground or background) is running in this box.
// Idle detection uses it: idle means nobody is using the box, not that nobody is calling tools; a long build makes no calls at all.
func (pm *ProcManager) Busy() bool {
	s := pm.Summary()
	return s.Running > 0 || s.Foreground > 0
}

// Kill stops a command (background, or foreground by execId): SIGTERM to the whole process group, then SIGKILL if still there after 5 seconds.
// Commands recognized again after a boxd restart have no *exec.Cmd and are ended by process group.
func (pm *ProcManager) Kill(id string) bool {
	pm.mu.Lock()
	p, ok := pm.procs[id]
	if !ok {
		p, ok = pm.fg[id]
	}
	pm.mu.Unlock()
	if !ok || p.pgid <= 0 {
		return ok
	}
	select {
	case <-p.done:
		return true
	default:
	}
	p.mu.Lock()
	p.stopping = true
	p.mu.Unlock()
	_ = syscall.Kill(-p.pgid, syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		_ = syscall.Kill(-p.pgid, syscall.SIGKILL)
		<-p.done
	}
	return true
}

func (pm *ProcManager) KillAll() {
	for _, st := range pm.list(-1, nil) {
		if st.Running {
			pm.Kill(st.BgID)
		}
	}
}

// readTail returns the last n bytes of the log file (0 uses 16 KB), with secret values masked; when there are values to mask it reads extra leading context (masker.tail).
func readTail(path string, n int, m *masker) string {
	if n <= 0 {
		n = 16 << 10
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	off := st.Size() - int64(n+m.before())
	if off < 0 {
		off = 0
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return ""
	}
	b, _ := io.ReadAll(f)
	text, _ := textOf(m.tail(b, off == 0, n), st.Size(), "read the log file instead")
	return text
}
