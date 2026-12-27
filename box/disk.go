package box

import (
	"context"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// disk.go — the disk section of sandbox_status: how much the box's disk and in-memory filesystems use, and
// which /work directory and which cache take the most.
// When several agents share a box and the disk fills up, nobody dares clean anything without seeing how much
// /work, the caches and /dev/shm each use and which working directory it belongs to; package caches also grow
// past estimates until builds hit the box's own resource limits.
// This only reports; it cleans nothing. du walks the whole tree, and a cold-cache /work with large
// node_modules takes over ten seconds: one sandbox_status waits at most 5 seconds, paths not finished are
// listed in notMeasured with measuring set, and du finishes in the background. Results are kept for 30
// seconds so repeated sandbox_status calls don't walk the tree each time.

// FSUsage is one filesystem's usage. SameAs names an earlier path on the same filesystem (usage and free
// space are shared; don't add them up). Entries with SameAs carry no numbers (the fields are pointers so 0 GB
// free still prints, while a sameAs entry omits them entirely).
type FSUsage struct {
	Path   string   `json:"path"`
	SizeGB *float64 `json:"sizeGb,omitempty"`
	UsedGB *float64 `json:"usedGb,omitempty"`
	FreeGB *float64 `json:"freeGb,omitempty"`
	SameAs string   `json:"sameAs,omitempty"`
}

// DirUsage is the space a directory (or file) actually takes.
type DirUsage struct {
	Path string `json:"path"`
	MB   int64  `json:"mb"`
}

// DockerUsage is one row of docker system df: Images, Containers, Local Volumes, Build Cache.
type DockerUsage struct {
	Type        string `json:"type"`
	Size        string `json:"size"`
	Reclaimable string `json:"reclaimable"`
}

type DiskReport struct {
	Filesystems []FSUsage `json:"filesystems"`
	// Work is every entry under /work (including .sbx), largest first: usually one directory per agent or project.
	Work []DirUsage `json:"work"`
	// Caches are package caches, shared browsers and home directories (npm, Go modules and build cache, Gradle, pnpm, ...); only existing ones are listed.
	Caches []DirUsage `json:"caches,omitempty"`
	// Temp is the entries over 1 MB under /dev/shm and /tmp.
	Temp   []DirUsage    `json:"temp,omitempty"`
	Docker []DockerUsage `json:"docker,omitempty"`
	// NotMeasured lists paths not measured yet (their sizes are missing above); Measuring means du is still running in the background and asking again in a few seconds returns them.
	NotMeasured []string `json:"notMeasured,omitempty"`
	Measuring   bool     `json:"measuring,omitempty"`
	MeasuredAt  string   `json:"measuredAt"`
	Note        string   `json:"note"`
}

const diskNote = "Nothing here is cleaned automatically. Each /work entry is usually one project or one agent's directory: ask before deleting one that is not yours. To free space: docker system prune or docker builder prune (Build Cache), npm cache clean --force, go clean -cache or -modcache, or remove your own build output."

// diskProbe decides what to measure; tests swap in temp directories. budget is how long one sandbox_status
// waits at most, limit is how long the full measurement may take: past budget, what is measured so far is
// returned, du continues in the background, and the next call gets the full result.
type diskProbe struct {
	workDir     string
	filesystems []string
	caches      []string
	temps       []string
	budget      time.Duration
	limit       time.Duration
	docker      func(ctx context.Context) []DockerUsage
	du          func(ctx context.Context, path string) (int64, bool)
}

func defaultDiskProbe(workDir string) diskProbe {
	return diskProbe{
		workDir:     workDir,
		filesystems: []string{workDir, "/var/lib/docker", "/", "/tmp", "/dev/shm"},
		caches: []string{
			"/root/.cache", "/root/.npm", "/root/go", "/root/.gradle", "/root/.m2", "/root/.local/share/pnpm",
			"/root/.bun", "/root/.pub-cache", "/root/.cargo", "/root/.android", "/usr/local/share/playwright", "/home",
		},
		temps:  []string{"/dev/shm", "/tmp"},
		budget: 5 * time.Second,
		limit:  2 * time.Minute,
		docker: dockerDF,
		du:     duOne,
	}
}

// diskCache keeps the latest measurement; only one runs at a time, and concurrent calls or calls within 30 seconds share it.
type diskCache struct {
	mu  sync.Mutex
	run *diskRun
}

const diskCacheTTL = 30 * time.Second

func (c *diskCache) get(p diskProbe, now time.Time) DiskReport {
	c.mu.Lock()
	run := c.run
	if run == nil || (run.finished() && now.Sub(run.at) >= diskCacheTTL) {
		run = p.start(now)
		c.run = run
	}
	c.mu.Unlock()
	return run.wait(p.budget)
}

// diskRun is one measurement: filesystems and paths are fixed at the start, and du results fill sizes as they arrive.
type diskRun struct {
	at                  time.Time
	fs                  []FSUsage
	work, caches, temps []string
	done                chan struct{}

	mu     sync.Mutex
	sizes  map[string]int64
	docker []DockerUsage
}

// measure returns only when done (or at limit); for tests.
func (p diskProbe) measure(now time.Time) DiskReport {
	r := p.start(now)
	<-r.done
	return r.report()
}

func (p diskProbe) start(now time.Time) *diskRun {
	r := &diskRun{at: now, fs: fsUsages(p.filesystems), done: make(chan struct{}), sizes: map[string]int64{}}
	// /work entries go first: if time runs out, the most asked-about ones are done.
	if entries, err := os.ReadDir(p.workDir); err == nil {
		for _, e := range entries {
			r.work = append(r.work, filepath.Join(p.workDir, e.Name()))
		}
	}
	for _, c := range p.caches {
		if _, err := os.Lstat(c); err == nil {
			r.caches = append(r.caches, c)
		}
	}
	for _, t := range p.temps {
		entries, err := os.ReadDir(t)
		if err != nil {
			continue
		}
		for _, e := range entries {
			r.temps = append(r.temps, filepath.Join(t, e.Name()))
		}
	}
	du := p.du
	if du == nil {
		du = duOne
	}
	limit := p.limit
	if limit < p.budget {
		limit = p.budget
	}
	go func() {
		defer close(r.done)
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		var wg sync.WaitGroup
		if p.docker != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				d := p.docker(ctx)
				r.mu.Lock()
				r.docker = d
				r.mu.Unlock()
			}()
		}
		all := append(append(append([]string{}, r.work...), r.caches...), r.temps...)
		duSizes(ctx, all, du, func(path string, kb int64) {
			r.mu.Lock()
			r.sizes[path] = kb
			r.mu.Unlock()
		})
		wg.Wait()
	}()
	return r
}

func (r *diskRun) finished() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

// wait waits for the measurement for at most budget, then returns what has been measured so far.
func (r *diskRun) wait(budget time.Duration) DiskReport {
	t := time.NewTimer(budget)
	defer t.Stop()
	select {
	case <-r.done:
	case <-t.C:
	}
	return r.report()
}

func (r *diskRun) report() DiskReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := DiskReport{Filesystems: r.fs, Work: []DirUsage{}, Docker: r.docker, MeasuredAt: r.at.UTC().Format(time.RFC3339), Note: diskNote}
	pick := func(paths []string, minMB int64, limit int) []DirUsage {
		var list []DirUsage
		for _, path := range paths {
			if kb, ok := r.sizes[path]; ok {
				if mb := kb / 1024; mb >= minMB {
					list = append(list, DirUsage{Path: path, MB: mb})
				}
			}
		}
		sort.SliceStable(list, func(i, j int) bool { return list[i].MB > list[j].MB })
		if len(list) > limit {
			list = list[:limit]
		}
		return list
	}
	if w := pick(r.work, 0, 30); w != nil {
		out.Work = w
	}
	out.Caches = pick(r.caches, 1, 20)
	out.Temp = pick(r.temps, 1, 20)
	for _, path := range append(append([]string{}, r.work...), r.caches...) {
		if _, ok := r.sizes[path]; !ok {
			out.NotMeasured = append(out.NotMeasured, path)
		}
	}
	if !r.finished() {
		out.Measuring = true
	}
	return out
}

// tmpfsMagic is the statfs f_type for tmpfs: each tmpfs is separate, even when sizes match.
const tmpfsMagic = 0x01021994

// fsUsages measures each path's filesystem with statfs; a device is measured once and later paths get sameAs.
// The microVM root is an overlay with a different device number from /work but the same disk underneath (df
// shows the same numbers): non-tmpfs filesystems with equal total blocks and free space within 1% also count
// as the same, so agents don't count free space twice.
func fsUsages(paths []string) []FSUsage {
	type seenFS struct {
		path string
		dev  uint64
		fs   syscall.Statfs_t
	}
	var out []FSUsage
	var seen []seenFS
	gb := func(blocks uint64, bsize int64) *float64 {
		v := math.Round(float64(blocks)*float64(bsize)/(1<<30)*10) / 10
		return &v
	}
	same := func(a, b syscall.Statfs_t) bool {
		if a.Type == tmpfsMagic || b.Type == tmpfsMagic || a.Blocks == 0 || a.Blocks != b.Blocks || a.Bsize != b.Bsize {
			return false
		}
		diff := int64(a.Bfree) - int64(b.Bfree)
		if diff < 0 {
			diff = -diff
		}
		return diff <= int64(a.Blocks/100)
	}
	for _, p := range paths {
		var st syscall.Stat_t
		if err := syscall.Stat(p, &st); err != nil {
			continue
		}
		var fs syscall.Statfs_t
		if err := syscall.Statfs(p, &fs); err != nil {
			continue
		}
		first := ""
		for _, s := range seen {
			if s.dev == uint64(st.Dev) || same(s.fs, fs) {
				first = s.path
				break
			}
		}
		if first != "" {
			out = append(out, FSUsage{Path: p, SameAs: first})
			continue
		}
		seen = append(seen, seenFS{path: p, dev: uint64(st.Dev), fs: fs})
		bs := int64(fs.Bsize)
		out = append(out, FSUsage{Path: p, SizeGB: gb(fs.Blocks, bs), UsedGB: gb(fs.Blocks-fs.Bfree, bs), FreeGB: gb(fs.Bavail, bs)})
	}
	return out
}

// duWorkers is how many du processes run at once: walking the tree is mostly syscalls, and on a cold cache one
// du over tens of GB of /work takes several seconds, so measuring in parallel is what fits the time limit (on a
// shared box, a single du covered only 6 directories in 4 seconds).
func duWorkers() int {
	return min(max(runtime.NumCPU(), 2), 8)
}

// duSizes measures each path with its own du (in KB), several at once, starting in paths order, and passes
// each result to got as it finishes. When time is up (ctx done) all are killed; finished ones still count.
func duSizes(ctx context.Context, paths []string, du func(context.Context, string) (int64, bool), got func(string, int64)) {
	next := make(chan string)
	var wg sync.WaitGroup
	for range duWorkers() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range next {
				if kb, ok := du(ctx, p); ok {
					got(p, kb)
				}
			}
		}()
	}
feed:
	for _, p := range paths {
		select {
		case next <- p:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
}

// duOne runs du -sxk: unreadable files or files vanishing mid-walk make du exit non-zero without affecting the printed number.
func duOne(ctx context.Context, path string) (int64, bool) {
	if ctx.Err() != nil {
		return 0, false
	}
	cmd := exec.CommandContext(ctx, "du", "-sxk", "--", path)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	out, _ := cmd.Output()
	if ctx.Err() != nil {
		return 0, false
	}
	kb, _, ok := strings.Cut(strings.TrimSpace(string(out)), "\t")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(kb, 10, 64)
	return n, err == nil
}

// dockerDF runs docker system df; nothing is listed if docker is not running or too slow.
func dockerDF(ctx context.Context) []DockerUsage {
	out, err := exec.CommandContext(ctx, "docker", "system", "df", "--format", "{{.Type}}\t{{.Size}}\t{{.Reclaimable}}").Output()
	if err != nil {
		return nil
	}
	var list []DockerUsage
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, "\t")
		if len(f) == 3 {
			list = append(list, DockerUsage{Type: f[0], Size: f[1], Reclaimable: f[2]})
		}
	}
	return list
}

func (b *Box) handleDisk(w http.ResponseWriter, r *http.Request) {
	if !b.requireReady(w) {
		return
	}
	writeJSON(w, http.StatusOK, b.disk.get(defaultDiskProbe(b.cfg.WorkDir), b.now()))
}
