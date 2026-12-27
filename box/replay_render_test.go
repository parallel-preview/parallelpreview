package box

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// A box renders one job at a time; resending an id returns the original job; a finished job can be taken only once.
func TestReplayJobsRunOneAtATime(t *testing.T) {
	var jobs replayJobs
	dir := t.TempDir()
	a, fresh, err := jobs.begin("job-aaaaaaaa", filepath.Join(dir, "a"))
	if err != nil || !fresh {
		t.Fatalf("first job: %v %v", fresh, err)
	}
	if _, fresh, err := jobs.begin("job-aaaaaaaa", filepath.Join(dir, "a")); err != nil || fresh {
		t.Fatalf("resending the same id must return the original job: %v %v", fresh, err)
	}
	if _, _, err := jobs.begin("job-bbbbbbbb", filepath.Join(dir, "b")); err == nil {
		t.Fatal("a second job while rendering must error")
	}
	out := filepath.Join(dir, "out.mp4")
	if err := os.WriteFile(out, []byte("mp4"), 0o644); err != nil {
		t.Fatal(err)
	}
	jobs.finish(a, out, 1.5, nil)
	if job, _ := jobs.get("job-aaaaaaaa"); job.State != "done" || job.Bytes != 3 || job.DurationSec != 1.5 {
		t.Fatalf("done: %+v", job)
	}
	if _, ok := jobs.take("job-aaaaaaaa"); !ok {
		t.Fatal("a finished job must be retrievable")
	}
	if _, ok := jobs.take("job-aaaaaaaa"); ok {
		t.Fatal("the same job must not be taken twice")
	}
	if _, fresh, err := jobs.begin("job-bbbbbbbb", filepath.Join(dir, "b")); err != nil || !fresh {
		t.Fatalf("the next job must start once the previous one is done: %v %v", fresh, err)
	}
}

func TestReplayEndpointsCheckTheirInput(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	api.json(http.MethodPost, "/replay/render", testBoxToken, map[string]any{"id": "x"}, http.StatusBadRequest)
	api.json(http.MethodGet, "/replay/render/nothing-here", testBoxToken, nil, http.StatusNotFound)
	api.json(http.MethodPost, "/replay/upload", testBoxToken, map[string]any{"id": "nothing-here", "videoUrl": "https://example.invalid/x"}, http.StatusNotFound)
	api.json(http.MethodPost, "/replay/render", "wrong-token", map[string]any{"id": "job-aaaaaaaa", "replayUrl": "https://example.invalid"}, http.StatusUnauthorized)
	env.box.Shutdown("end")
}
