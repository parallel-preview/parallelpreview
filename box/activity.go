package box

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// activity.go: "what is this box running right now".
// The activity record only shows which commands the agent issued; once a command runs in the background (dev server,
// build, tests), the rest is invisible. This adds two views of the present: background jobs boxd manages, and the
// processes using the most CPU on the machine.

type RunningProc struct {
	PID     int     `json:"pid"`
	CPU     float64 `json:"cpu"`
	MemMB   int     `json:"memMb"`
	Elapsed string  `json:"elapsed"`
	Cmd     string  `json:"cmd"`
	Dir     string  `json:"dir,omitempty"` // which project under /work it runs in, so people can tell which package is building
	// BgID/Owner: which boxd-started command this process belongs to (a background bgId or foreground execId) and which
	// conversation issued it; when several conversations share a box, this shows whose build is using the CPU.
	// Processes boxd did not start (containers, system services) have none.
	BgID  string `json:"bgId,omitempty"`
	Owner string `json:"owner,omitempty"`
}

type ActivityReport struct {
	// Foreground is the foreground commands now running (with the agent's note); finished ones are not here.
	Foreground []ProcStatus  `json:"foreground"`
	Background []ProcStatus  `json:"background"`
	Top        []RunningProc `json:"top"`
	Load1      float64       `json:"load1"`
	Cpus       int           `json:"cpus"` // number of cores; load only shows how busy the box is relative to the core count
	At         string        `json:"at"`
	// Containers are the containers running in the box: whether a test database from earlier work is still up and which
	// port it holds, visible without running docker ps (otherwise ports collide and the same Postgres gets started twice).
	Containers []ContainerStatus `json:"containers,omitempty"`
}

type ContainerStatus struct {
	Name   string `json:"name"`
	Image  string `json:"image"`
	Status string `json:"status"`
	Ports  string `json:"ports,omitempty"`
}

// dockerPS lists the containers running in the box; returns empty when docker is not up or there are no containers.
func dockerPS() []ContainerStatus {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "ps", "--format", "{{.Names}}\t{{.Image}}\t{{.Status}}\t{{.Ports}}").Output()
	if err != nil {
		return nil
	}
	var list []ContainerStatus
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "\t", 4)
		if len(f) < 3 {
			continue
		}
		c := ContainerStatus{Name: f[0], Image: f[1], Status: f[2]}
		if len(f) == 4 {
			c.Ports = f[3]
		}
		list = append(list, c)
	}
	return list
}

const activityCmdMax = 120

// topProcs uses ps to get the processes using the most CPU; boxd itself and ps are not listed.
// Command lines are masked for secret values before being shortened (no masking when m is nil): program arguments often carry expanded tokens, and cutting mid-value would leave them unmasked.
func topProcs(limit int, m *masker) []RunningProc {
	out, err := exec.Command("ps", "-eo", "pid=,pcpu=,rss=,etime=,args=", "--sort=-pcpu").Output()
	if err != nil {
		return nil
	}
	var procs []RunningProc
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		cmd := strings.Join(fields[4:], " ")
		if strings.HasPrefix(cmd, "ps -eo") || strings.Contains(cmd, "/usr/local/bin/boxd") {
			continue
		}
		if platformCapture(cmd) {
			continue
		}
		cpu, _ := strconv.ParseFloat(fields[1], 64)
		if cpu < 1 {
			continue // idle ones need not be listed
		}
		rss, _ := strconv.Atoi(fields[2])
		pid, _ := strconv.Atoi(fields[0])
		dir := procDir(pid)
		cmd = m.maskString(cmd)
		if len(cmd) > activityCmdMax {
			cmd = cmd[:activityCmdMax] + "…"
		}
		procs = append(procs, RunningProc{PID: pid, CPU: cpu, MemMB: rss / 1024, Elapsed: fields[3], Cmd: cmd, Dir: dir})
		if len(procs) >= limit {
			break
		}
	}
	return procs
}

// platformCapture recognizes the platform's own screen capture, which is not something the agent is doing; otherwise the
// top entry of "what is running now" would always be "because you are watching".
// Live view, screenshots, recordings and the screen-change sampling (screenwatch.go) of the virtual screen are all ffmpeg x11grab;
// with a phone attached, sampling and iOS burst shots are psbx-ios screenshotjpeg (over ssh to the Mac), and Android sampling without a scrcpy window is adb screencap.
// Per-step automatic recording (capture.go) carries psbx-rec; the headless chromium warmed up at boot (screen.go) carries psbx-warm-chromium.
// An adb screencap the agent runs itself is also treated as a screenshot and not listed; it is momentary and does not hide what the agent is doing.
func platformCapture(cmd string) bool {
	for _, mark := range []string{"x11grab", "screenshotjpeg", "exec-out screencap", stepRecMark, chromiumWarmTag} {
		if strings.Contains(cmd, mark) {
			return true
		}
	}
	return false
}

// procDir returns the first level of the process's working directory under /work (the project name); nothing if it is not under /work.
func procDir(pid int) string {
	cwd, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
	if err != nil || !strings.HasPrefix(cwd, "/work/") {
		return ""
	}
	return strings.SplitN(strings.TrimPrefix(cwd, "/work/"), "/", 2)[0]
}

// labelTop maps the top CPU processes back to the command they belong to and the conversation that issued it.
func (pm *ProcManager) labelTop(top []RunningProc) []RunningProc {
	jobs := pm.jobsByPGID()
	for i := range top {
		if p, ok := jobs[pgidOf(top[i].PID)]; ok {
			top[i].BgID, top[i].Owner = p.id, p.owner
		}
	}
	return top
}

func loadAvg1() float64 {
	out, err := exec.Command("cat", "/proc/loadavg").Output()
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(fields[0], 64)
	return v
}

func (b *Box) handleActivity(w http.ResponseWriter, r *http.Request) {
	if !b.requireReady(w) {
		return
	}
	bg := []ProcStatus{}
	for _, p := range b.procs.List(-1) {
		if p.Running {
			bg = append(bg, p)
		}
	}
	cpu := groupCPU()
	writeJSON(w, http.StatusOK, ActivityReport{
		Foreground: b.procs.withCPU(b.procs.Foreground(), cpu),
		Background: b.procs.withCPU(bg, cpu),
		Top:        b.procs.labelTop(topProcs(5, b.procs.masker())),
		Load1:      loadAvg1(),
		Cpus:       runtime.NumCPU(),
		At:         b.now().UTC().Format(time.RFC3339),
		Containers: dockerPS(),
	})
}
