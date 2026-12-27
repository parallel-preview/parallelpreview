package box

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func writeBytes(t *testing.T, path string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, n), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Size of each directory under /work, largest first; only existing caches are listed; paths on the same filesystem get sameAs and are not counted twice.
func TestDiskReportListsWorkDirsLargestFirst(t *testing.T) {
	if _, err := exec.LookPath("du"); err != nil {
		t.Skip("du not found")
	}
	root := t.TempDir()
	work := filepath.Join(root, "work")
	writeBytes(t, filepath.Join(work, "small", "a"), 1<<20)
	writeBytes(t, filepath.Join(work, "big", "node_modules", "b"), 5<<20)
	writeBytes(t, filepath.Join(root, "cache", "go-build", "c"), 3<<20)
	writeBytes(t, filepath.Join(root, "shm", "blob"), 2<<20)
	writeBytes(t, filepath.Join(root, "shm", "tiny"), 10)
	called := false
	p := diskProbe{
		workDir:     work,
		filesystems: []string{work, root},
		caches:      []string{filepath.Join(root, "cache"), filepath.Join(root, "missing")},
		temps:       []string{filepath.Join(root, "shm")},
		budget:      10 * time.Second,
		limit:       10 * time.Second,
		docker: func(context.Context) []DockerUsage {
			called = true
			return []DockerUsage{{Type: "Build Cache", Size: "1.2GB", Reclaimable: "1.2GB"}}
		},
	}
	r := p.measure(time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC))
	if len(r.Work) != 2 || r.Work[0].Path != filepath.Join(work, "big") || r.Work[0].MB < 5 || r.Work[1].Path != filepath.Join(work, "small") {
		t.Fatalf("work should be largest first: %+v", r.Work)
	}
	if len(r.Caches) != 1 || r.Caches[0].Path != filepath.Join(root, "cache") || r.Caches[0].MB < 3 {
		t.Fatalf("only existing caches should be listed: %+v", r.Caches)
	}
	if len(r.Temp) != 1 || r.Temp[0].Path != filepath.Join(root, "shm", "blob") {
		t.Fatalf("temp should list only entries of 1 MB or more: %+v", r.Temp)
	}
	if !called || len(r.Docker) != 1 {
		t.Fatalf("docker system df should be included: %+v", r.Docker)
	}
	if len(r.Filesystems) != 2 || r.Filesystems[0].SizeGB == nil || *r.Filesystems[0].SizeGB <= 0 || r.Filesystems[1].SameAs != work || r.Filesystems[1].FreeGB != nil {
		t.Fatalf("the same filesystem should be marked sameAs: %+v", r.Filesystems)
	}
	if len(r.NotMeasured) != 0 || r.MeasuredAt != "2026-10-06T00:00:00Z" || r.Note == "" {
		t.Fatalf("report: %+v", r)
	}
}

// Past the budget, return what is measured: unmeasured paths go in notMeasured with measuring set, du continues in
// the background, and the next call gets the full result (so sandbox_status never hangs).
func TestDiskReportReturnsWhatIsMeasuredAndKeepsGoing(t *testing.T) {
	work := filepath.Join(t.TempDir(), "work")
	writeBytes(t, filepath.Join(work, "fast", "x"), 10)
	writeBytes(t, filepath.Join(work, "slow", "x"), 10)
	release := make(chan struct{})
	p := diskProbe{workDir: work, budget: 50 * time.Millisecond, limit: 10 * time.Second,
		du: func(ctx context.Context, path string) (int64, bool) {
			if filepath.Base(path) == "slow" {
				select {
				case <-release:
				case <-ctx.Done():
					return 0, false
				}
			}
			return 2048, true
		}}
	var c diskCache
	t0 := time.Now()
	first := c.get(p, t0)
	if len(first.Work) != 1 || first.Work[0].Path != filepath.Join(work, "fast") || !first.Measuring ||
		len(first.NotMeasured) != 1 || first.NotMeasured[0] != filepath.Join(work, "slow") {
		t.Fatalf("should return what is measured, with measuring set: %+v", first)
	}
	close(release)
	<-c.run.done
	again := c.get(p, t0.Add(time.Second))
	if len(again.Work) != 2 || again.Measuring || len(again.NotMeasured) != 0 || again.MeasuredAt != first.MeasuredAt {
		t.Fatalf("after the background run, the next call should get the same, complete report: %+v", again)
	}
}

// At the limit every du is stopped, and unmeasured paths stay in notMeasured.
func TestDiskReportGivesUpAtTheLimit(t *testing.T) {
	if _, err := exec.LookPath("du"); err != nil {
		t.Skip("du not found")
	}
	work := filepath.Join(t.TempDir(), "work")
	writeBytes(t, filepath.Join(work, "a", "x"), 10)
	p := diskProbe{workDir: work, budget: time.Nanosecond, limit: time.Nanosecond}
	start := time.Now()
	r := p.measure(time.Now())
	if time.Since(start) > 3*time.Second {
		t.Fatalf("still measuring past the limit")
	}
	if len(r.Work) != 0 || len(r.NotMeasured) != 1 || r.NotMeasured[0] != filepath.Join(work, "a") || r.Measuring {
		t.Fatalf("unmeasured paths should be listed in notMeasured: %+v", r)
	}
}

// Asking again within 30 seconds reuses the last result; after that it measures again.
func TestDiskCacheReusesTheLastReport(t *testing.T) {
	work := t.TempDir()
	p := diskProbe{workDir: work, budget: 5 * time.Second, limit: 5 * time.Second}
	var c diskCache
	t0 := time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC)
	first := c.get(p, t0)
	writeBytes(t, filepath.Join(work, "later", "x"), 10)
	if again := c.get(p, t0.Add(10*time.Second)); again.MeasuredAt != first.MeasuredAt || len(again.Work) != 0 {
		t.Fatalf("within 30 seconds the cache should be used: %+v", again)
	}
	if fresh := c.get(p, t0.Add(31*time.Second)); len(fresh.Work) != 1 {
		t.Fatalf("an expired report should be measured again: %+v", fresh)
	}
}
