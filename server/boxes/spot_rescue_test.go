package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// spot_rescue_test.go — a host reclaimed by spot: boxes hostd rescues (frozen and exported) are recorded as frozen in control and survive the host
// disappearing, resuming on another host at the next operation; boxes that could not be rescued are interrupted, but the /work saved before the
// spot reclaim can still be fetched; long calls waiting on the box return an error right away.
// Needs a real Postgres (skipped when TEST_POSTGRES_URI is unset).

// savedWorkArtifacts is fake artifacts plus LatestUnder (the /work saved before spot can be found with its save time).
type savedWorkArtifacts struct {
	*fakeArtifacts
	at time.Time
}

func (a savedWorkArtifacts) LatestUnder(_ context.Context, prefix string) (ObjectInfo, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, v := range a.puts {
		if strings.HasPrefix(k, prefix) {
			return ObjectInfo{Key: k, Size: int64(len(v)), LastModified: a.at}, true, nil
		}
	}
	return ObjectInfo{}, false, nil
}

// spotHeartbeat sends one host heartbeat carrying a spot notice (hostd sends one after each step of the rescue).
func (f *parkHostd) spotHeartbeat(t *testing.T, hostID string, vms []HostVMReport) {
	t.Helper()
	rep := HostReportBody{HostID: hostID, InstanceID: "i-" + hostID, InstanceType: "r8id.4xlarge", AZ: "ap-northeast-1a", IP: "127.0.0.1",
		Features: []string{HostFeatureParkFrozen, HostFeatureExportFrozen, "spotRescue"}, VMs: vms, Draining: true,
		At: time.Now().Add(time.Second).UTC().Format(time.RFC3339)}
	rep.Slots.Total = 5
	rep.Spot = &struct {
		Action string `json:"action"`
		Time   string `json:"time"`
	}{Action: "terminate", Time: time.Now().Add(time.Minute).UTC().Format(time.RFC3339)}
	rep.Images = append(rep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1, 2, 4}})
	raw, _ := json.Marshal(rep)
	if code, body := f.h.call(f.h.internal, "POST", "/v1/internal/hosts/"+hostID+"/heartbeat", f.h.signer.HostToken(hostID), raw, nil); code != 200 {
		t.Fatalf("spot heartbeat %s: %d %s", hostID, code, body)
	}
}

// hostd rescue: one box is frozen and exported (control records it as frozen with the export location; it is not interrupted when the host
// disappears and resumes from S3 on another host at the next operation); the other did not make it and only saved /work: it is interrupted
// after the host disappears, the interruption error says /work was saved, and sandbox_get /work returns that copy.
func TestSpotRescuedBoxResumesElsewhereAndTheRestKeepWork(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	saved := savedWorkArtifacts{fakeArtifacts: &fakeArtifacts{}, at: time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)}
	h.svc.artifacts = saved
	f := setupParkHosts(t, h, "h1", "h2")
	f.mu.Lock()
	f.hosts["h2"].full = true // start everything on h1 first
	f.mu.Unlock()
	tenant, _ := seedTenant(t, h.pool, "tenant-spot1", PlanPro, 3301)
	moved, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	lost, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || !strings.HasPrefix(lost.PlacementRef, "h1/") || !strings.HasPrefix(moved.PlacementRef, "h1/") {
		t.Fatalf("both boxes should start on h1: %v %v %v", moved.PlacementRef, lost, err)
	}
	// Heartbeat during the rescue: moved is parked but not exported yet; lost is still running
	f.mu.Lock()
	delete(f.hosts["h1"].running, moved.ID)
	f.hosts["h1"].parked[moved.ID] = true
	f.mu.Unlock()
	f.spotHeartbeat(t, "h1", []HostVMReport{{VMID: moved.ID, State: "frozen", Parked: true}, {VMID: lost.ID, State: "running"}})
	got, _ := h.store.Get(ctx, moved.ID)
	if got.Status != StatusFrozen || got.StatusReason != spotRescueReason || got.ParkedURI != "" {
		t.Fatalf("a box hostd parked during the rescue is frozen: %s %q %q", got.Status, got.StatusReason, got.ParkedURI)
	}
	if other, _ := h.store.Get(ctx, lost.ID); other.Status != StatusReady {
		t.Fatalf("a box still running stays ready: %s", other.Status)
	}
	// Export done: the next heartbeat carries the export location
	uri := "s3://parallelsandbox-artifacts-dev/frozen/" + moved.ID + "/20261005T090000Z/"
	f.mu.Lock()
	f.hosts["h1"].exported[moved.ID] = uri
	f.s3[uri] = moved.ID
	f.mu.Unlock()
	f.spotHeartbeat(t, "h1", []HostVMReport{{VMID: moved.ID, State: "frozen", Parked: true, Exported: uri}, {VMID: lost.ID, State: "running"}})
	if got, _ = h.store.Get(ctx, moved.ID); got.ParkedURI != uri {
		t.Fatalf("the export must be recorded: %q", got.ParkedURI)
	}
	if host, _ := h.store.GetHost(ctx, "h1"); host.State != HostDraining {
		t.Fatalf("a host with a spot notice takes no new boxes: %s", host.State)
	}
	// lost's /work was saved before spot
	_ = saved.Put(ctx, SavedWorkKey(lost.ID), "application/gzip", []byte("tar.gz bytes"))

	// The machine is gone: neither hostd nor its boxes answer
	f.mu.Lock()
	f.hosts["h1"].dead = true
	f.hosts["h2"].full = false
	f.mu.Unlock()
	h.boxd.mu.Lock()
	h.boxd.down = true
	h.boxd.mu.Unlock()
	if _, err := h.pool.Exec(`UPDATE hosts SET last_heartbeat_at = now() - interval '10 minutes' WHERE host_id = 'h1'`); err != nil {
		t.Fatal(err)
	}
	NewReaper(h.svc).checkHosts(ctx)
	h.boxd.mu.Lock()
	h.boxd.down = false
	h.boxd.mu.Unlock()
	if got, _ = h.store.Get(ctx, moved.ID); got.Status != StatusFrozen {
		t.Fatalf("the rescued box survives its host: %s", got.Status)
	}
	gone, _ := h.store.Get(ctx, lost.ID)
	if gone.Status != StatusInterrupted {
		t.Fatalf("the box that was not moved is interrupted: %s", gone.Status)
	}

	// The rescued one: the next operation resumes it from S3 on h2
	if err := h.svc.Wake(ctx, got); err != nil {
		t.Fatalf("wake the rescued box: %v", err)
	}
	if got, _ = h.store.Get(ctx, moved.ID); got.Status != StatusReady || !strings.HasPrefix(got.PlacementRef, "h2/") {
		t.Fatalf("the rescued box resumes on h2: %s %s", got.Status, got.PlacementRef)
	}

	// The one not rescued: the interruption error says /work was saved, and fetching /work returns the saved copy
	_, err = h.svc.Exec(ctx, gone, ExecRequest{Cmd: "ls"})
	var ie *InterruptedError
	if !errors.As(err, &ie) || ie.WorkSavedAt == nil || !strings.Contains(err.Error(), "/work was saved at 2026-10-05T09:00:00Z") {
		t.Fatalf("interrupted error should point at the saved /work: %v", err)
	}
	d, err := h.svc.Get(ctx, gone, "/work")
	if err != nil || !d.Archive || d.Name != "work.tar.gz" || !strings.Contains(d.URL, SavedWorkKey(lost.ID)) || d.Bytes != int64(len("tar.gz bytes")) {
		t.Fatalf("sandbox_get /work of an interrupted box returns the saved copy: %+v %v", d, err)
	}
	if _, err := h.svc.Get(ctx, gone, "/work/app/main.go"); !errors.As(err, &ie) {
		t.Fatalf("other paths of an interrupted box are still interrupted: %v", err)
	}
}

// blockingBoxd is a box that takes a request and never answers (packets just vanish when the machine is taken away); it is released only when the caller disconnects or the test ends.
func blockingBoxd(t *testing.T) (port int, started chan struct{}) {
	t.Helper()
	started = make(chan struct{}, 4)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // read the whole body so the server can see the caller disconnect
		started <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	u, _ := url.Parse(srv.URL)
	port, _ = strconv.Atoi(u.Port())
	return port, started
}

// When a box is marked interrupted, a sandbox_sync waiting on it returns INTERRUPTED at once: marked by the same task it is cancelled on the spot, by another task it is cancelled via the table.
func TestInterruptEndsCallsInFlight(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.svc.calls.mu.Lock()
	h.svc.calls.every = 50 * time.Millisecond
	h.svc.calls.mu.Unlock()
	tenant, _ := seedTenant(t, h.pool, "tenant-spot2", PlanPro, 3302)
	port, started := blockingBoxd(t)

	for _, tc := range []struct {
		name  string
		other bool
	}{{"same task", false}, {"another task", true}} {
		h.spare()
		b, err := h.svc.Start(ctx, tenant, StartRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.pool.Exec(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, b.ID, port); err != nil {
			t.Fatal(err)
		}
		b, _ = h.store.Get(ctx, b.ID)
		done := make(chan error, 1)
		go func() {
			_, err := h.svc.Sync(ctx, b, "app", "", strings.NewReader("archive"))
			done <- err
		}()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: sync never reached the box", tc.name)
		}
		marker := h.svc
		if tc.other {
			marker = h.task().svc
		}
		if err := marker.MarkInterrupted(ctx, b, "spot: spot terminate"); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			var ie *InterruptedError
			if !errors.As(err, &ie) {
				t.Fatalf("%s: sync should end with INTERRUPTED: %v", tc.name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: sync still waits for a box that is gone", tc.name)
		}
	}
	h.svc.calls.mu.Lock()
	left := len(h.svc.calls.byBox)
	h.svc.calls.mu.Unlock()
	if left != 0 {
		t.Fatalf("finished calls must be forgotten: %d", left)
	}
}

// hostd freezes the box mid-call (spot rescue): calls waiting on it return "frozen, call again to resume", neither INTERRUPTED nor waiting forever.
func TestRescueFreezeEndsCallsInFlight(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-spot3", PlanPro, 3303)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	port, started := blockingBoxd(t)
	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, b.ID, port); err != nil {
		t.Fatal(err)
	}
	b, _ = h.store.Get(ctx, b.ID)
	done := make(chan error, 1)
	go func() {
		_, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "sleep 600"})
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("exec never reached the box")
	}
	f.mu.Lock()
	delete(f.hosts["h1"].running, b.ID)
	f.hosts["h1"].parked[b.ID] = true
	f.mu.Unlock()
	f.spotHeartbeat(t, "h1", []HostVMReport{{VMID: b.ID, State: "frozen", Parked: true}})
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "was frozen while this call was running") {
			t.Fatalf("exec should say the box was frozen: %v", err)
		}
		// The same answer covers a box whose VM died, where only /work is left
		if !strings.Contains(err.Error(), "/work is kept") || strings.Contains(err.Error(), "processes are kept") {
			t.Fatalf("exec should promise /work and nothing more: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("exec still waits for a frozen box")
	}
}
