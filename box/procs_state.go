package box

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// procs_state.go — what commands leave outside boxd's memory, and the states sandbox_procs needs:
//
//   - Background command records (/work/.sbx/procs/<bgId>.json): boxd can restart (update, crash, OOM kill).
//     Records are read back at startup, and commands from the same boot whose process group is still alive
//     are adopted and managed again (boxd.service uses KillMode=process, so a restart doesn't kill them).
//     Without this, sandbox_procs would answer bgId not found and a still-running Chromium or dev server
//     could only be found with ps and killed by pgid.
//   - Foreground command results (/work/.sbx/logs/<execId>.result.json): if the caller's connection drops
//     (the adapter got no data for 75 seconds, or the client timed out), the command still finishes in the
//     box, and GET /procs/{execId} returns its result.
//   - Readiness: a background service takes a while to come up, and checking too early shows nothing. Given
//     readyPort/readyLog, boxd watches it itself and sandbox_procs wait returns once it is ready.
//   - Steps recorded by psbx-step (/work/.sbx/logs/<id>.steps.jsonl): even when a background test's log is
//     empty, they show which step it reached, which step failed and how long each took.

const (
	// fgResultsKept is how many foreground result files are kept (the newest); pruning runs every fgPruneEvery writes.
	fgResultsKept = 200
	fgPruneEvery  = 20
	// procRecordKeep is how long records of finished background commands are kept.
	procRecordKeep = 7 * 24 * time.Hour
	// adoptedPollEvery: an adopted command is not boxd's child and can't be waited on, so its process group is polled.
	adoptedPollEvery = time.Second
	readyPollEvery   = 500 * time.Millisecond
	// readyLogChunk is the most log read per readiness check.
	readyLogChunk = 1 << 20
	maxJobSteps   = 50
)

// ---- Environment variables ----

func hasEnv(env []string, name string) bool {
	for _, kv := range env {
		if strings.HasPrefix(kv, name+"=") {
			return true
		}
	}
	return false
}

func dropEnv(env []string, names ...string) []string {
	out := env[:0:0]
	for _, kv := range env {
		keep := true
		for _, n := range names {
			if strings.HasPrefix(kv, n+"=") {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, kv)
		}
	}
	return out
}

// ---- End reasons ----

// currentBootID is this boot's id: only process groups from the same boot are adopted (when a spot rescue moves /work to another machine, the pids are unrelated).
func currentBootID() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// oomKills is how many processes the OOM killer has killed since boot (oom_kill in /proc/vmstat), or -1 if unreadable.
func oomKills() int64 {
	b, err := os.ReadFile("/proc/vmstat")
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "oom_kill "); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return -1
			}
			return n
		}
	}
	return -1
}

// endReason explains why a signal ended the command, so exitCode -1 or 137 is more than a number. Timeouts are reported by the caller, not here.
func (pm *ProcManager) endReason(p *proc, sig string) string {
	p.mu.Lock()
	stopping := p.stopping
	p.mu.Unlock()
	switch {
	case sig == "":
		return ""
	case stopping:
		return "stopped by sandbox_procs stop"
	case sig == "SIGKILL" && p.oomBefore >= 0 && oomKills() > p.oomBefore:
		return "killed by the kernel's out-of-memory killer while it ran: the box most likely ran out of memory. Run fewer heavy jobs at once (go build -p, GOMAXPROCS, jest -w) or start a larger box"
	default:
		return sig + " from another process (kill, pkill, or a program's own watchdog)"
	}
}

// ---- Foreground command results ----

type fgRecord struct {
	ID        string     `json:"id"`
	Note      string     `json:"note,omitempty"`
	Cmd       string     `json:"cmd"`
	Cwd       string     `json:"cwd"`
	Owner     string     `json:"owner,omitempty"`
	StartedAt time.Time  `json:"startedAt"`
	Result    ExecResult `json:"result"`
}

func (pm *ProcManager) resultPath(id string) string {
	return filepath.Join(pm.logDir, id+".result.json")
}

func (pm *ProcManager) stepsPath(id string) string {
	return filepath.Join(pm.logDir, id+".steps.jsonl")
}

// saveForeground writes a foreground command's result to a file (stdout/stderr are already masked; cmd is raw and masked on read; only root can read the file).
func (pm *ProcManager) saveForeground(p *proc, res ExecResult) {
	raw, err := json.Marshal(fgRecord{ID: p.id, Note: p.note, Cmd: p.cmd, Cwd: p.cwd, Owner: p.owner, StartedAt: p.startedAt, Result: res})
	if err != nil {
		return
	}
	if err := writeFileAtomic(pm.resultPath(p.id), raw, 0o600); err != nil {
		log.Printf("[procs] write foreground result %s: %v", p.id, err)
		return
	}
	pm.mu.Lock()
	pm.fgWrites++
	prune := pm.fgWrites%fgPruneEvery == 0
	pm.mu.Unlock()
	if prune {
		pm.pruneResults()
	}
}

// pruneResults keeps only the newest fgResultsKept foreground results (with their step files).
func (pm *ProcManager) pruneResults() {
	ents, err := os.ReadDir(pm.logDir)
	if err != nil {
		return
	}
	type aged struct {
		id string
		at time.Time
	}
	var all []aged
	for _, e := range ents {
		id, ok := strings.CutSuffix(e.Name(), ".result.json")
		if !ok {
			continue
		}
		if info, err := e.Info(); err == nil {
			all = append(all, aged{id, info.ModTime()})
		}
	}
	if len(all) <= fgResultsKept {
		return
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.After(all[j].at) })
	for _, a := range all[fgResultsKept:] {
		_ = os.Remove(pm.resultPath(a.id))
		_ = os.Remove(pm.stepsPath(a.id))
	}
}

// foregroundResult returns a finished foreground command (GET /procs/{execId}); logTail is its stdout tail followed by its stderr tail.
func (pm *ProcManager) foregroundResult(id string, tail int, m *masker) (ProcStatus, bool) {
	raw, err := os.ReadFile(pm.resultPath(id))
	if err != nil {
		return ProcStatus{}, false
	}
	var rec fgRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return ProcStatus{}, false
	}
	res := rec.Result
	st := ProcStatus{BgID: id, Note: rec.Note, Cmd: m.maskString(rec.Cmd), Cwd: rec.Cwd, ExitCode: res.ExitCode,
		StartedAt: rec.StartedAt.UTC().Format(time.RFC3339), Foreground: true, Owner: rec.Owner, Signal: res.Signal,
		EndReason: res.EndReason, FinishedAt: res.At, Result: &res}
	if res.TimedOut {
		st.EndReason = "timed out: timeoutSec ran out and the whole process group got SIGKILL"
	}
	if res.OutputPath != "" {
		st.LogPath = filepath.Join(pm.workDir, res.OutputPath)
	}
	if tail >= 0 {
		if tail == 0 {
			tail = 16 << 10
		}
		both := res.Stdout
		if res.Stderr != "" {
			if both != "" && !strings.HasSuffix(both, "\n") {
				both += "\n"
			}
			both += res.Stderr
		}
		if len(both) > tail {
			both = strings.ToValidUTF8(both[len(both)-tail:], "")
		}
		st.LogTail = both
	}
	return st, true
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ---- Background command records and adoption after restart ----

type procRecord struct {
	User       string     `json:"user,omitempty"`
	ID         string     `json:"id"`
	Note       string     `json:"note,omitempty"`
	Cmd        string     `json:"cmd"`
	Cwd        string     `json:"cwd"`
	Owner      string     `json:"owner,omitempty"`
	LogPath    string     `json:"logPath"`
	StartedAt  time.Time  `json:"startedAt"`
	PGID       int        `json:"pgid"`
	BootID     string     `json:"bootId"`
	ReadyPort  int        `json:"readyPort,omitempty"`
	ReadyLog   string     `json:"readyLog,omitempty"`
	ReadyAt    *time.Time `json:"readyAt,omitempty"`
	Done       bool       `json:"done,omitempty"`
	ExitCode   int        `json:"exitCode"`
	Signal     string     `json:"signal,omitempty"`
	EndReason  string     `json:"endReason,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// save writes a background command's current state to procDir; a write failure is only logged and the command keeps running.
func (pm *ProcManager) save(p *proc) {
	// Lock from reading state through writing the file, or an older snapshot could overwrite a newer one (e.g. "running" over "finished").
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	rec := procRecord{ID: p.id, Note: p.note, Cmd: p.cmd, Cwd: p.cwd, User: p.user, Owner: p.owner, LogPath: p.logPath, StartedAt: p.startedAt,
		PGID: p.pgid, BootID: pm.bootID}
	p.mu.Lock()
	rec.ReadyPort = p.ready.port
	if p.ready.re != nil {
		rec.ReadyLog = p.ready.re.String()
	}
	if !p.ready.at.IsZero() {
		at := p.ready.at
		rec.ReadyAt = &at
	}
	p.mu.Unlock()
	select {
	case <-p.done:
		rec.Done, rec.ExitCode, rec.Signal, rec.EndReason = true, p.exitCode, p.signal, p.endReason
		if !p.finishedAt.IsZero() {
			at := p.finishedAt
			rec.FinishedAt = &at
		}
	default:
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if err := writeFileAtomic(filepath.Join(pm.procDir, p.id+".json"), raw, 0o600); err != nil {
		log.Printf("[procs] write background command record %s: %v", p.id, err)
	}
}

// adopt reads back background commands left by the previous boxd: finished ones are listed as recorded,
// ones from the same boot whose process group is still alive are adopted, and the rest (ended while boxd was
// down, or /work moved from another machine) are marked finished with an unknown exit code.
func (pm *ProcManager) adopt() {
	ents, err := os.ReadDir(pm.procDir)
	if err != nil {
		return
	}
	now := time.Now()
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(pm.procDir, e.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var rec procRecord
		if json.Unmarshal(raw, &rec) != nil || !ValidExecID(rec.ID) {
			_ = os.Remove(path)
			continue
		}
		if rec.Done && rec.FinishedAt != nil && now.Sub(*rec.FinishedAt) > procRecordKeep {
			_ = os.Remove(path)
			continue
		}
		p := &proc{id: rec.ID, note: rec.Note, cmd: rec.Cmd, cwd: rec.Cwd, user: rec.User, owner: rec.Owner, startedAt: rec.StartedAt,
			logPath: rec.LogPath, pgid: rec.PGID, done: make(chan struct{}), oomBefore: -1}
		if rec.ReadyAt != nil {
			p.ready.at = *rec.ReadyAt
		}
		p.ready.port = rec.ReadyPort
		if rec.ReadyLog != "" {
			p.ready.re, _ = regexp.Compile(rec.ReadyLog)
		}
		switch {
		case rec.Done:
			p.exitCode, p.signal, p.endReason = rec.ExitCode, rec.Signal, rec.EndReason
			if rec.FinishedAt != nil {
				p.finishedAt = *rec.FinishedAt
			}
			close(p.done)
		case rec.PGID > 0 && rec.BootID != "" && rec.BootID == pm.bootID && groupLive(rec.PGID):
			// Same boot and the group still has a live process: the group holds the pgid so no other process can reuse it, so this is the same command.
			pm.procs[rec.ID] = p
			go pm.watchAdopted(p)
			if p.ready.wanted() && p.ready.at.IsZero() {
				pm.startReadyWatch(p)
			}
			log.Printf("[procs] adopted background command %s from before the boxd restart (pgid %d)", rec.ID, rec.PGID)
			continue
		default:
			p.exitCode, p.finishedAt = -1, now
			p.endReason = "ended while boxd was restarting, so its exit code is unknown"
			if rec.BootID != pm.bootID {
				p.endReason = "the box restarted (or its /work was moved to another machine), which ended it; its exit code is unknown"
			}
			close(p.done)
			pm.save(p)
		}
		pm.procs[rec.ID] = p
	}
}

// watchAdopted waits for an adopted command to end: it is not this boxd's child, so its exit code is unavailable.
func (pm *ProcManager) watchAdopted(p *proc) {
	for groupLive(p.pgid) {
		time.Sleep(adoptedPollEvery)
	}
	p.exitCode, p.finishedAt = -1, time.Now()
	p.mu.Lock()
	stopping := p.stopping
	p.mu.Unlock()
	if stopping {
		p.endReason = "stopped by sandbox_procs stop"
	} else {
		p.endReason = "ended after boxd restarted, so its exit code is unknown"
	}
	close(p.done)
	pm.save(p)
}

// groupLive reports whether the process group has any live process, including the leader (groupAlive only checks the others).
func groupLive(pgid int) bool {
	if syscall.Kill(-pgid, 0) != nil {
		return false
	}
	if st := procState(pgid); st != "" && st != "Z" && st != "X" {
		return true
	}
	return groupAlive(pgid)
}

// procState returns the state letter from /proc/<pid>/stat, or "" if the process is gone.
func procState(pid int) string {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return ""
	}
	rp := bytes.LastIndexByte(b, ')')
	if rp < 0 {
		return ""
	}
	f := strings.Fields(string(b[rp+1:]))
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

// ---- Readiness ----

type readyState struct {
	port     int
	re       *regexp.Regexp
	at       time.Time
	gen      int // bumped when the condition changes: log scanning restarts from the beginning
	watching bool
}

func (r readyState) wanted() bool { return r.port > 0 || r.re != nil }

func (r readyState) describe() string {
	var parts []string
	if r.port > 0 {
		parts = append(parts, "port "+strconv.Itoa(r.port))
	}
	if r.re != nil {
		parts = append(parts, "log /"+r.re.String()+"/")
	}
	return strings.Join(parts, " or ")
}

func (p *proc) readyView() (string, bool, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.ready.wanted() {
		return "", false, ""
	}
	if p.ready.at.IsZero() {
		return p.ready.describe(), false, ""
	}
	return p.ready.describe(), true, p.ready.at.UTC().Format(time.RFC3339)
}

// SetReady sets (or replaces) a background command's readiness condition; it can be given as late as sandbox_procs wait. An identical condition is a no-op.
func (pm *ProcManager) SetReady(id string, port int, re *regexp.Regexp) bool {
	pm.mu.Lock()
	p, ok := pm.procs[id]
	pm.mu.Unlock()
	if !ok {
		return false
	}
	pm.setReady(p, port, re)
	return true
}

func (pm *ProcManager) setReady(p *proc, port int, re *regexp.Regexp) {
	p.mu.Lock()
	same := p.ready.port == port && ((p.ready.re == nil) == (re == nil)) && (re == nil || p.ready.re.String() == re.String())
	if !same {
		p.ready.port, p.ready.re, p.ready.at = port, re, time.Time{}
		p.ready.gen++
	}
	p.mu.Unlock()
	if !same {
		pm.save(p)
	}
	pm.startReadyWatch(p)
}

func (pm *ProcManager) startReadyWatch(p *proc) {
	p.mu.Lock()
	if p.ready.watching || !p.ready.wanted() {
		p.mu.Unlock()
		return
	}
	p.ready.watching = true
	p.mu.Unlock()
	go pm.watchReady(p)
}

// watchReady checks every readyPollEvery: once the port accepts connections or a new log line matches, it records the ready time. It stops when the command ends.
func (pm *ProcManager) watchReady(p *proc) {
	defer func() {
		p.mu.Lock()
		p.ready.watching = false
		p.mu.Unlock()
	}()
	gen := -1
	var off int64
	var partial []byte
	for {
		p.mu.Lock()
		cond := p.ready
		p.mu.Unlock()
		if !cond.wanted() || !cond.at.IsZero() {
			return
		}
		if cond.gen != gen {
			gen, off, partial = cond.gen, 0, nil
		}
		hit := cond.port > 0 && portOpen(cond.port)
		if !hit && cond.re != nil {
			hit, off, partial = logMatches(p.logPath, cond.re, off, partial)
		}
		if hit {
			p.mu.Lock()
			if p.ready.gen == gen {
				p.ready.at = time.Now()
			}
			p.mu.Unlock()
			pm.save(p)
			return
		}
		select {
		case <-p.done:
			return
		case <-time.After(readyPollEvery):
		}
	}
}

func portOpen(port int) bool {
	for _, host := range []string{"127.0.0.1", "::1"} {
		c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 300*time.Millisecond)
		if err == nil {
			c.Close()
			return true
		}
	}
	return false
}

// logMatches reads the log from off and matches line by line (including a final unterminated line, since prompts often lack a newline); it returns whether it matched, where to read next, and the leftover partial line.
func logMatches(path string, re *regexp.Regexp, off int64, partial []byte) (bool, int64, []byte) {
	f, err := os.Open(path)
	if err != nil {
		return false, off, partial
	}
	defer f.Close()
	if _, err := f.Seek(off, 0); err != nil {
		return false, off, partial
	}
	buf := make([]byte, readyLogChunk)
	n, _ := f.Read(buf)
	off += int64(n)
	data := append(partial, buf[:n]...)
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64<<10), len(data)+1)
	var lines [][]byte
	for sc.Scan() {
		lines = append(lines, append([]byte(nil), sc.Bytes()...))
	}
	rest := []byte(nil)
	if len(data) > 0 && data[len(data)-1] != '\n' && len(lines) > 0 {
		rest = lines[len(lines)-1]
	}
	for _, l := range lines {
		if re.Match(l) {
			return true, off, nil
		}
	}
	if len(rest) > 64<<10 {
		rest = rest[len(rest)-64<<10:]
	}
	return false, off, rest
}

// ---- Steps recorded by psbx-step ----

// JobStep is one step run by psbx-step; a running step has no exitCode.
type JobStep struct {
	Name      string `json:"name"`
	Running   bool   `json:"running,omitempty"`
	ExitCode  *int   `json:"exitCode,omitempty"`
	Ms        int64  `json:"ms,omitempty"`
	StartedAt string `json:"startedAt,omitempty"`
}

// readSteps reads the start/end lines psbx-step writes, pairs them into one entry per step, and returns only the last maxJobSteps.
func readSteps(path string) []JobStep {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return nil
	}
	var steps []JobStep
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var ev struct {
			Event    string `json:"event"`
			Name     string `json:"name"`
			At       string `json:"at"`
			ExitCode int    `json:"exitCode"`
			Ms       int64  `json:"ms"`
		}
		if len(bytes.TrimSpace(line)) == 0 || json.Unmarshal(line, &ev) != nil {
			continue
		}
		switch ev.Event {
		case "start":
			steps = append(steps, JobStep{Name: ev.Name, Running: true, StartedAt: ev.At})
		case "end":
			code := ev.ExitCode
			matched := false
			for i := len(steps) - 1; i >= 0; i-- {
				if steps[i].Running && steps[i].Name == ev.Name {
					steps[i].Running, steps[i].ExitCode, steps[i].Ms = false, &code, ev.Ms
					matched = true
					break
				}
			}
			if !matched {
				steps = append(steps, JobStep{Name: ev.Name, ExitCode: &code, Ms: ev.Ms})
			}
		}
	}
	if len(steps) > maxJobSteps {
		steps = steps[len(steps)-maxJobSteps:]
	}
	return steps
}

// StatusWithSteps looks up one command (GET /procs/{id}) and adds the steps recorded by psbx-step. Lists leave them out to avoid reading a file per entry.
func (pm *ProcManager) StatusWithSteps(id string, tail int) (ProcStatus, bool) {
	st, ok := pm.Status(id, tail)
	if ok {
		st.Steps = readSteps(pm.stepsPath(id))
	}
	return st, ok
}

// ---- CPU ----

// groupCPU returns the summed %CPU of all processes in each process group (ps pcpu; one core is 100).
func groupCPU() map[int]float64 {
	out, err := exec.Command("ps", "-eo", "pgid=,pcpu=").Output()
	if err != nil {
		return nil
	}
	sum := map[int]float64{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		pg, err1 := strconv.Atoi(f[0])
		c, err2 := strconv.ParseFloat(f[1], 64)
		if err1 == nil && err2 == nil {
			sum[pg] += c
		}
	}
	return sum
}

// withCPU fills in the process group's CPU for every running entry.
func (pm *ProcManager) withCPU(list []ProcStatus, cpu map[int]float64) []ProcStatus {
	if cpu == nil {
		return list
	}
	pm.mu.Lock()
	defer pm.mu.Unlock()
	for i := range list {
		if !list[i].Running {
			continue
		}
		p, ok := pm.procs[list[i].BgID]
		if !ok {
			p, ok = pm.fg[list[i].BgID]
		}
		if !ok || p.pgid <= 0 {
			continue
		}
		v := float64(int(cpu[p.pgid]*10+0.5)) / 10
		list[i].CPU = &v
	}
	return list
}

// jobsByPGID maps the process group of every running command (background and foreground), so a CPU-heavy process can be traced back to its command and the conversation that ran it.
func (pm *ProcManager) jobsByPGID() map[int]*proc {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	out := map[int]*proc{}
	for _, m := range []map[string]*proc{pm.procs, pm.fg} {
		for _, p := range m {
			select {
			case <-p.done:
				continue
			default:
			}
			if p.pgid > 0 {
				out[p.pgid] = p
			}
		}
	}
	return out
}

// pgidOf returns a process's process group.
func pgidOf(pid int) int {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	rp := bytes.LastIndexByte(b, ')')
	if rp < 0 {
		return 0
	}
	f := strings.Fields(string(b[rp+1:]))
	if len(f) < 3 {
		return 0
	}
	pg, _ := strconv.Atoi(f[2])
	return pg
}

// ---- Output for people and AI ----

// textOf turns output into readable text that fits in JSON. Mostly-binary output (NUL, control characters,
// invalid UTF-8) is not returned; only its size and where the full copy is (where; binary is true, so a
// foreground command keeps the full output at outputPath). In text with scattered NULs, runs of NUL collapse
// into a marker and invalid UTF-8 becomes U+FFFD, so heading an all-NUL file doesn't return thousands of
// \u0000. total is the stream's total byte count.
func textOf(b []byte, total int64, where string) (string, bool) {
	if len(b) == 0 {
		return "", false
	}
	bad := 0
	for i := 0; i < len(b); {
		c := b[i]
		if c < utf8.RuneSelf {
			if c == 0 || (c < 0x20 && c != '\t' && c != '\n' && c != '\r' && c != '\f' && c != '\b' && c != 0x1b) || c == 0x7f {
				bad++
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && size <= 1 {
			bad++
		}
		i += max(size, 1)
	}
	if bad >= 16 && bad*10 > len(b) {
		return fmt.Sprintf("[binary output: %d bytes, not shown; %s]", total, where), true
	}
	if bytes.IndexByte(b, 0) < 0 && utf8.Valid(b) {
		return string(b), false
	}
	var out strings.Builder
	for i := 0; i < len(b); {
		if b[i] != 0 {
			j := i
			for j < len(b) && b[j] != 0 {
				j++
			}
			out.WriteString(strings.ToValidUTF8(string(b[i:j]), "�"))
			i = j
			continue
		}
		j := i
		for j < len(b) && b[j] == 0 {
			j++
		}
		if n := j - i; n < 4 {
			out.WriteString(strings.Repeat("␀", n))
		} else {
			fmt.Fprintf(&out, "[%d NUL bytes]", n)
		}
		i = j
	}
	return out.String(), false
}
