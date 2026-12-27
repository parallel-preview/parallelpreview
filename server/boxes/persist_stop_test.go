package boxes

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// persist_stop_test.go: saving persistent folders on stop, and calls still waiting on a box while it stops; run against a real Postgres and a fake boxd.

// A save that takes longer than one round of table checks still finishes: a stopping box still answers, so the table check (checkBoxCalls) must not cancel the save the stopping side is making.
func TestStopWaitsForThePersistentFolder(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.svc.calls.mu.Lock()
	h.svc.calls.every = 20 * time.Millisecond
	h.svc.calls.mu.Unlock()
	tenant, _ := seedTenant(t, h.pool, "tenant-persist-stop", PlanPro, 4110)
	pb := &persistBoxd{}
	pb.install(h)
	pb.setManifest("chrome", "m1")
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome"}})
	if err != nil {
		t.Fatal(err)
	}

	var during atomic.Value
	h.boxd.mu.Lock()
	answer := h.boxd.execResult
	h.boxd.execResult = func(req ExecRequest) *ExecResult {
		if req.Cmd == persistSaveScript {
			time.Sleep(20 * 20 * time.Millisecond)
			if cur, err := h.store.Get(ctx, b.ID); err == nil {
				during.Store(cur.Status)
			}
		}
		return answer(req)
	}
	h.boxd.mu.Unlock()
	if err := h.svc.Stop(ctx, b, "test"); err != nil {
		t.Fatal(err)
	}
	f, err := h.store.GetPersist(ctx, tenant.TenantID, "chrome")
	if err != nil || f.SHA256 != "sha-m1" || f.SavedByBox != b.ID || f.BoxID != "" {
		t.Fatalf("the folder must be saved to the end before the box goes: %+v %v", f, err)
	}
	// it is already stopping while it saves: nobody else's new call gets in to open programs again halfway through
	if during.Load() != StatusStopping {
		t.Fatalf("status while saving: %v", during.Load())
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusTerminated {
		t.Fatalf("status after stop: %s", cur.Status)
	}
}

// silentBoxd is a hung box: it accepts connections and answers nothing but /shutdown. execs counts /exec calls; started gets one send per request left unanswered.
func silentBoxd(t *testing.T) (port int, execs *atomic.Int32, started chan struct{}) {
	t.Helper()
	execs, started = &atomic.Int32{}, make(chan struct{}, 8)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // read the body so the server notices the caller hanging up
		if r.URL.Path == "/shutdown" {
			return
		}
		if r.URL.Path == "/exec" {
			execs.Add(1)
		}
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
	return port, execs, started
}

// A hung box cannot save: it is not waited on, it stops anyway, and the folder keeps its last saved copy and is released for the next box.
func TestStopDoesNotWaitForABoxThatDoesNotAnswer(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	was := persistAnswerTimeout
	persistAnswerTimeout = 200 * time.Millisecond
	t.Cleanup(func() { persistAnswerTimeout = was })
	tenant, key := seedTenant(t, h.pool, "tenant-persist-silent", PlanPro, 4111)
	pb := &persistBoxd{}
	pb.install(h)
	pb.setManifest("chrome", "m1")
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome"}})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := h.call(h.rest, "POST", "/v1/boxes/"+b.ID+"/persist/chrome/save", key, nil, nil); code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	saved, _ := h.store.GetPersist(ctx, tenant.TenantID, "chrome")

	port, execs, _ := silentBoxd(t)
	h.sql(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, b.ID, port)
	b, _ = h.store.Get(ctx, b.ID)
	began := time.Now()
	if err := h.svc.Stop(ctx, b, "test"); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("stop waited %s for a box that does not answer", took)
	}
	if n := execs.Load(); n != 0 {
		t.Fatalf("a box that does not answer is not asked to save: %d", n)
	}
	f, _ := h.store.GetPersist(ctx, tenant.TenantID, "chrome")
	if f.BoxID != "" || f.ObjectKey != saved.ObjectKey || f.SHA256 != "sha-m1" {
		t.Fatalf("the folder keeps its last saved copy and is free again: %+v", f)
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusTerminated {
		t.Fatalf("status after stop: %s", cur.Status)
	}
}

// restartingBoxd stands in front of the fake boxd and acts like boxd crashing and being restarted by systemd: while down, connections drop at once; once up, it has forgotten the box token,
// and every other call answers 401 until the box is claimed again.
type restartingBoxd struct {
	mu      sync.Mutex
	down    bool
	forgot  bool
	refused int
	next    http.Handler
}

func (p *restartingBoxd) set(down, forgot bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down, p.forgot = down, forgot
}

func (p *restartingBoxd) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	down := p.down
	if r.URL.Path == "/claim" && !down {
		p.forgot = false
	}
	forgot := p.forgot
	if down || forgot {
		p.refused++
	}
	p.mu.Unlock()
	switch {
	case down:
		if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = c.Close()
		}
	case forgot:
		http.Error(w, `{"error":"this needs the bootToken or the boxToken"}`, http.StatusUnauthorized)
	default:
		p.next.ServeHTTP(w, r)
	}
}

// boxd is restarting at the moment of stopping: wait until it is back and its heartbeat has it claimed again, then save and stop. The folder is still on the box's disk and would be lost without waiting.
func TestStopWaitsForABoxWhoseServiceIsRestarting(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-persist-restart", PlanPro, 4117)
	pb := &persistBoxd{}
	pb.install(h)
	pb.setManifest("chrome", "m1")
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome"}})
	if err != nil {
		t.Fatal(err)
	}
	p := &restartingBoxd{down: true, next: h.boxd.handler()}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	h.sql(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, b.ID, port)
	b, _ = h.store.Get(ctx, b.ID)

	stopped := make(chan error, 1)
	go func() { stopped <- h.svc.Stop(ctx, b, "test") }()
	refused := func() int { p.mu.Lock(); defer p.mu.Unlock(); return p.refused }
	waitFor(t, "the stop to ask the box", func() bool { return refused() > 0 })
	h.boxd.mu.Lock()
	h.boxd.state, h.boxd.claim = "spare", nil
	h.boxd.mu.Unlock()
	p.set(false, true)
	seen := refused()
	waitFor(t, "the stop to ask again", func() bool { return refused() > seen })
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusReady {
		t.Fatalf("a box that is coming back is claimed again only while it is ready: %s", cur.Status)
	}
	if code, body := h.call(h.internal, "POST", "/v1/internal/boxes/"+b.ID+"/heartbeat", h.signer.BootToken(b.ID), []byte(`{"ok":true,"state":"spare","boxdVersion":"test"}`), nil); code != 200 || !strings.Contains(body, `"reclaim"`) {
		t.Fatalf("heartbeat of the restarted box: %d %s", code, body)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if f, _ := h.store.GetPersist(ctx, tenant.TenantID, "chrome"); f.SHA256 != "sha-m1" || f.SavedByBox != b.ID || f.BoxID != "" {
		t.Fatalf("the folder must be saved once the box is back: %+v", f)
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusTerminated {
		t.Fatalf("status after stop: %s", cur.Status)
	}
}

// holdSave holds the box's first save until release is called, and later ones queue behind it (like flock in the box). saving is closed when the first starts; calls counts them.
func holdSave(h *harness) (saving chan struct{}, release func(), calls *atomic.Int32) {
	held := make(chan struct{})
	saving, release, calls = make(chan struct{}), sync.OnceFunc(func() { close(held) }), &atomic.Int32{}
	h.t.Cleanup(release)
	h.boxd.mu.Lock()
	defer h.boxd.mu.Unlock()
	answer := h.boxd.execResult
	var lock sync.Mutex
	h.boxd.execResult = func(req ExecRequest) *ExecResult {
		if req.Cmd == persistSaveScript {
			n := calls.Add(1)
			lock.Lock()
			defer lock.Unlock()
			if n == 1 {
				close(saving)
				<-held
			}
		}
		return answer(req)
	}
	return saving, release, calls
}

// Someone stops the box while the reaper is freezing it (still saving folders, or the host already freezing): wait until it is frozen, then stop without another save; a frozen machine does not answer.
func TestStopWaitsForAFreezeThatIsUnderWay(t *testing.T) {
	for i, when := range []string{"saving", "on the host"} {
		t.Run(when, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			fastFreezingPoll(t)
			hosts := setupParkHosts(t, h, "h1")
			tenant, _ := seedTenant(t, h.pool, "tenant-persist-freeze-stop", PlanPro, int64(4118+20*i))
			pb := &persistBoxd{}
			pb.install(h)
			pb.setManifest("chrome", "m1")
			b, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome"}})
			if err != nil {
				t.Fatal(err)
			}
			saving, release, calls := holdSave(h)
			under := saving
			if when == "on the host" {
				release()
				held := make(chan struct{})
				under, release = make(chan struct{}), sync.OnceFunc(func() { close(held) })
				t.Cleanup(release)
				hosts.mu.Lock()
				hosts.onFreeze = func() { close(under); <-held }
				hosts.mu.Unlock()
			}
			frozen, stopped := make(chan error, 1), make(chan error, 1)
			freezing, stopping := *b, *b
			go func() { frozen <- h.svc.Freeze(ctx, &freezing) }()
			<-under
			go func() { stopped <- h.svc.Stop(ctx, &stopping, "test") }()
			select {
			case err := <-stopped:
				t.Fatalf("the stop must wait for the freeze: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusReady {
				t.Fatalf("status while it is being frozen: %s", cur.Status)
			}
			release()
			if err := <-frozen; err != nil {
				t.Fatalf("the freeze goes on to its end: %v", err)
			}
			if err := <-stopped; err != nil {
				t.Fatal(err)
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("a frozen box was saved before the freeze and cannot save again: %d saves", n)
			}
			if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusTerminated {
				t.Fatalf("status after stop: %s", cur.Status)
			}
			if f, _ := h.store.GetPersist(ctx, tenant.TenantID, "chrome"); f.SHA256 != "sha-m1" || f.BoxID != "" {
				t.Fatalf("the folder is saved and free: %+v", f)
			}
		})
	}
}

// Someone started stopping before the reaper came to freeze it: after saving the folders it sees the stop and does not freeze, and the stopping side finishes.
func TestFreezeGivesUpOnABoxThatIsBeingStopped(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	hosts := setupParkHosts(t, h, "h1")
	var froze atomic.Bool
	hosts.mu.Lock()
	hosts.onFreeze = func() { froze.Store(true) }
	hosts.mu.Unlock()
	tenant, _ := seedTenant(t, h.pool, "tenant-persist-stop-freeze", PlanPro, 4128)
	pb := &persistBoxd{}
	pb.install(h)
	pb.setManifest("chrome", "m1")
	b, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome"}})
	if err != nil {
		t.Fatal(err)
	}
	saving, release, _ := holdSave(h)
	frozen, freezing := make(chan error, 1), *b
	go func() { frozen <- h.svc.Freeze(ctx, &freezing) }()
	<-saving
	stopping, err := h.store.Transition(ctx, b.ID, EvStop, "test")
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-frozen; !errors.Is(err, errFreezeSkipped) {
		t.Fatalf("a box that is being stopped is not frozen: %v", err)
	}
	if froze.Load() {
		t.Fatal("the host must not be asked to freeze a box that is stopping")
	}
	h.svc.FinishStop(ctx, stopping)
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusTerminated {
		t.Fatalf("status after stop: %s", cur.Status)
	}
	if f, _ := h.store.GetPersist(ctx, tenant.TenantID, "chrome"); f.SHA256 != "sha-m1" || f.BoxID != "" {
		t.Fatalf("the folder is saved and free: %+v", f)
	}
}

// While a stop waits for the box to answer, someone else already reclaimed it (host gone, marked interrupted): there is nothing to stop, and no error.
func TestStopOfABoxThatIsLostMeanwhile(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	was := persistAnswerTimeout
	persistAnswerTimeout = 500 * time.Millisecond
	t.Cleanup(func() { persistAnswerTimeout = was })
	tenant, _ := seedTenant(t, h.pool, "tenant-persist-lost", PlanPro, 4129)
	pb := &persistBoxd{}
	pb.install(h)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome"}})
	if err != nil {
		t.Fatal(err)
	}
	port, _, asked := silentBoxd(t)
	h.sql(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, b.ID, port)
	b, _ = h.store.Get(ctx, b.ID)
	stopped, stopping := make(chan error, 1), *b
	go func() { stopped <- h.svc.Stop(ctx, &stopping, "test") }()
	<-asked
	if err := h.svc.MarkInterrupted(ctx, b, "host lost"); err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; err != nil {
		t.Fatalf("a box that is gone needs no stop: %v", err)
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusInterrupted || cur.StatusReason != "host lost" {
		t.Fatalf("status after the stop: %s %q", cur.Status, cur.StatusReason)
	}
}

// A hung box with folders attached can still freeze: the save is not waited on, so the freeze happens in time and /work is kept.
func TestFreezeDoesNotWaitForABoxThatDoesNotAnswer(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	was := persistAnswerTimeout
	persistAnswerTimeout = 200 * time.Millisecond
	t.Cleanup(func() { persistAnswerTimeout = was })
	setupParkHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-persist-freeze-silent", PlanPro, 4119)
	pb := &persistBoxd{}
	pb.install(h)
	b, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome"}})
	if err != nil {
		t.Fatal(err)
	}
	port, execs, _ := silentBoxd(t)
	h.sql(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, b.ID, port)
	b, _ = h.store.Get(ctx, b.ID)
	frozen := make(chan error, 1)
	go func() { frozen <- h.svc.Freeze(ctx, b) }()
	select {
	case err := <-frozen:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("a box that does not answer is frozen without a save: asked %d times", execs.Load())
	}
	if execs.Load() != 0 {
		t.Fatalf("a box that does not answer is not asked to save: %d times", execs.Load())
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusFrozen {
		t.Fatalf("status after the freeze: %s", cur.Status)
	}
}

// Stopping the same box a second time (boxd reports when it shuts down and control reclaims it again): it is already shutting down, so no save is asked for, and it is reclaimed anyway.
func TestStopAgainWhileTheBoxShutsDownDoesNotSaveAgain(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-persist-twice", PlanPro, 4113)
	pb := &persistBoxd{}
	pb.install(h)
	pb.setManifest("chrome", "m1")
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome"}})
	if err != nil {
		t.Fatal(err)
	}
	h.sql(`UPDATE boxes SET status = 'stopping' WHERE id = $1`, b.ID)
	h.boxd.mu.Lock()
	h.boxd.state = "stopping"
	h.boxd.mu.Unlock()
	b, _ = h.store.Get(ctx, b.ID)
	if err := h.svc.reclaim(ctx, b, "box shut down"); err != nil {
		t.Fatal(err)
	}
	if env := pb.last(&pb.saves); env != nil {
		t.Fatalf("a box that is shutting down is not asked to save: %v", env)
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusTerminated {
		t.Fatalf("status after the second stop: %s", cur.Status)
	}
	if f, _ := h.store.GetPersist(ctx, tenant.TenantID, "chrome"); f.BoxID != "" {
		t.Fatalf("the folder is free again: %+v", f)
	}
}

// The control stopping a box went away midway: the box keeps running and sending heartbeats, which must not make it look like it just started stopping; before stopDeadline it is left alone (a large
// folder being saved looks the same, and not answering then is not an interruption), after that the reaper saves the folders, reclaims it and releases the folders.
func TestReaperFinishesAStopNobodyIsDoing(t *testing.T) {
	for i, kind := range []string{PlacementEC2, PlacementMicroVM} {
		t.Run(kind, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			tenant, _ := seedTenant(t, h.pool, "tenant-persist-orphan-stop", PlanPro, int64(4114+10*i))
			pb := &persistBoxd{}
			pb.install(h)
			pb.setManifest("chrome", "m1")
			if kind == PlacementMicroVM {
				setupParkHosts(t, h, "h1")
			} else {
				h.spare()
			}
			b, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome"}})
			if err != nil {
				t.Fatal(err)
			}
			if b.PlacementKind != kind {
				t.Fatalf("the box runs on %s", b.PlacementKind)
			}
			stopping, err := h.store.Transition(ctx, b.ID, EvStop, "test")
			if err != nil {
				t.Fatal(err)
			}
			if kind == PlacementEC2 {
				h.ec2.described = append(h.ec2.described, InstanceInfo{InstanceID: b.InstanceID, BoxID: b.ID, State: "running", LaunchTime: time.Now()})
			}
			beat := func() {
				t.Helper()
				if err := h.store.HeartbeatBoxd(ctx, b.ID, "v", b.BoxdFeatures, false, nil); err != nil {
					t.Fatal(err)
				}
				if err := h.store.Heartbeat(ctx, b.ID); err != nil {
					t.Fatal(err)
				}
				// a call that was running before the stop finishes only now
				if err := h.store.Touch(ctx, b.ID); err != nil {
					t.Fatal(err)
				}
			}
			beat()
			if cur, _ := h.store.Get(ctx, b.ID); !cur.UpdatedAt.Equal(stopping.UpdatedAt) {
				t.Fatalf("a heartbeat or a call that ends must not restart the clock of a stop: %s, was %s", cur.UpdatedAt, stopping.UpdatedAt)
			}

			silent, _, _ := silentBoxd(t)
			h.sql(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, b.ID, silent)
			h.svc.now = func() time.Time { return stopping.UpdatedAt.Add(stopDeadline - 30*time.Second) }
			NewReaper(h.svc).Once(ctx)
			if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusStopping {
				t.Fatalf("a stop that is still within its time is left to whoever is doing it: %s %q", cur.Status, cur.StatusReason)
			}

			h.sql(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, b.ID, b.BoxdPort)
			beat()
			h.svc.now = func() time.Time { return stopping.UpdatedAt.Add(stopDeadline + 30*time.Second) }
			NewReaper(h.svc).Once(ctx)
			waitFor(t, "the reaper to finish the stop", func() bool { cur, _ := h.store.Get(ctx, b.ID); return cur.Status == StatusTerminated })
			if f, _ := h.store.GetPersist(ctx, tenant.TenantID, "chrome"); f.SHA256 != "sha-m1" || f.SavedByBox != b.ID || f.BoxID != "" {
				t.Fatalf("the reaper saves the folder before the box goes: %+v", f)
			}
		})
	}
}

// Finishing up waits for the folders to be saved, and the reaper must not wait on it: the round still completes, the same box is not reclaimed twice, and the machine that is saving is not taken for an orphan.
func TestReaperGoesOnWhileItFinishesAStop(t *testing.T) {
	for i, kind := range []string{PlacementEC2, PlacementMicroVM} {
		t.Run(kind, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			tenant, _ := seedTenant(t, h.pool, "tenant-persist-slow-finish", PlanPro, int64(4134+10*i))
			pb := &persistBoxd{}
			pb.install(h)
			pb.setManifest("chrome", "m1")
			if kind == PlacementMicroVM {
				setupParkHosts(t, h, "h1")
			} else {
				h.spare()
			}
			b, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome"}})
			if err != nil {
				t.Fatal(err)
			}
			stopping, err := h.store.Transition(ctx, b.ID, EvStop, "test")
			if err != nil {
				t.Fatal(err)
			}
			if kind == PlacementEC2 {
				h.ec2.described = append(h.ec2.described, InstanceInfo{InstanceID: b.InstanceID, BoxID: b.ID, State: "running", LaunchTime: time.Now()})
			}
			saving, release, calls := holdSave(h)
			h.svc.now = func() time.Time { return stopping.UpdatedAt.Add(stopDeadline + 30*time.Second) }
			r := NewReaper(h.svc)
			rounds := make(chan struct{})
			go func() {
				r.Once(ctx)
				<-saving
				r.Once(ctx)
				close(rounds)
			}()
			select {
			case <-rounds:
			case <-time.After(20 * time.Second):
				t.Fatal("the reaper waits for the folder of one box, every other box waits with it")
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("a stop is finished once: %d saves", n)
			}
			if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusStopping {
				t.Fatalf("status while its folder is being saved: %s %q", cur.Status, cur.StatusReason)
			}
			if kind == PlacementEC2 && contains(h.ec2.terminated, b.InstanceID) {
				t.Fatal("the machine must stay up until its folder is saved")
			}
			release()
			waitFor(t, "the stop to finish", func() bool { cur, _ := h.store.Get(ctx, b.ID); return cur.Status == StatusTerminated })
			if f, _ := h.store.GetPersist(ctx, tenant.TenantID, "chrome"); f.SHA256 != "sha-m1" || f.BoxID != "" {
				t.Fatalf("the folder is saved and free: %+v", f)
			}
		})
	}
}

// How long the heartbeat has been missing is counted from the moment the list was read: a long round before reaching this box does not mean it has long missed its heartbeat.
func TestReaperJudgesHeartbeatsByWhenTheListWasRead(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	setupParkHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-reaper-late", PlanPro, 4135)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	port, _, _ := silentBoxd(t)
	h.sql(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, b.ID, port)
	b, _ = h.store.Get(ctx, b.ID)
	read := b.UpdatedAt.Add(20 * time.Second)
	h.svc.now = func() time.Time { return read.Add(4 * time.Minute) }
	NewReaper(h.svc).checkMicroVM(ctx, []*Box{b}, read)
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusReady {
		t.Fatalf("a box that sent a heartbeat 20 seconds before the list was read: %s %q", cur.Status, cur.StatusReason)
	}
}

// The box the folder is attached to is stopping: starting a box with it, attaching and deleting all answer 409 saying to wait until it stops, not to stop or detach it; once stopped it attaches.
func TestAFolderBeingSavedByAStoppingBoxSaysToWait(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-persist-wait", PlanPro, 4116)
	pb := &persistBoxd{}
	pb.install(h)
	pb.setManifest("chrome", "m1")
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome"}})
	if err != nil {
		t.Fatal(err)
	}
	held := func(what string, err error, stopping bool) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), b.ID) {
			t.Fatalf("%s: the folder is still attached: %v", what, err)
		}
		if says := strings.Contains(err.Error(), "is stopping"); says != stopping || strings.Contains(err.Error(), "DELETE") == stopping {
			t.Fatalf("%s: %v", what, err)
		}
	}
	held("start", h.svc.checkPersistFree(ctx, tenant.TenantID, []string{"chrome"}), false)
	held("delete", h.svc.DeletePersistFolder(ctx, tenant.TenantID, "chrome"), false)
	// A frozen box: one frozen by idleness still needs stopping or detaching; one someone stopped that awaits archiving (shown as stopping) is waited on until archived
	h.sql(`UPDATE boxes SET status = 'frozen', frozen_at = now() WHERE id = $1`, b.ID)
	held("start while it is frozen", h.svc.checkPersistFree(ctx, tenant.TenantID, []string{"chrome"}), false)
	h.sql(`UPDATE boxes SET stop_requested_at = now() WHERE id = $1`, b.ID)
	held("start while it is being archived", h.svc.checkPersistFree(ctx, tenant.TenantID, []string{"chrome"}), true)
	h.sql(`UPDATE boxes SET status = 'ready', frozen_at = NULL, stop_requested_at = NULL WHERE id = $1`, b.ID)
	if _, err := h.store.Transition(ctx, b.ID, EvStop, "test"); err != nil {
		t.Fatal(err)
	}
	held("start", h.svc.checkPersistFree(ctx, tenant.TenantID, []string{"chrome"}), true)
	held("delete", h.svc.DeletePersistFolder(ctx, tenant.TenantID, "chrome"), true)
	b2 := *b
	b2.ID = "another-box"
	_, err = h.svc.attachPersist(ctx, &b2, "chrome")
	held("attach", err, true)

	b, _ = h.store.Get(ctx, b.ID)
	if err := h.svc.Stop(ctx, b, "test"); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.checkPersistFree(ctx, tenant.TenantID, []string{"chrome"}); err != nil {
		t.Fatalf("the folder is free once the box has stopped: %v", err)
	}
}

// Account deletion stops boxes: the persistent folders are deleted with the account next, so the box is not asked to save another copy.
func TestDeletingAnAccountDoesNotSaveItsFolders(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-persist-delete", PlanPro, 4115)
	pb := &persistBoxd{}
	pb.install(h)
	pb.setManifest("chrome", "m1")
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.StopAllForTenant(ctx, tenant.TenantID, "account deleted"); err != nil {
		t.Fatal(err)
	}
	if env := pb.last(&pb.saves); env != nil {
		t.Fatalf("a folder that is about to be deleted is not saved: %v", env)
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusTerminated {
		t.Fatalf("status after the account's boxes were stopped: %s", cur.Status)
	}
	if f, _ := h.store.GetPersist(ctx, tenant.TenantID, "chrome"); f.BoxID != "" || f.ObjectKey != "" {
		t.Fatalf("the folder is free and was never written: %+v", f)
	}
}

// Calls waiting on a box while it stops: once the box is reclaimed they fail and say who stopped it, instead of waiting on; the same whether this task or another stopped it.
func TestStopEndsCallsInFlight(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.svc.calls.mu.Lock()
	h.svc.calls.every = 50 * time.Millisecond
	h.svc.calls.mu.Unlock()
	tenant, _ := seedTenant(t, h.pool, "tenant-stop-calls", PlanPro, 4112)
	port, _, started := silentBoxd(t)
	for _, tc := range []struct {
		name  string
		other bool
	}{{"same task", false}, {"another task", true}} {
		h.spare()
		b, err := h.svc.Start(ctx, tenant, StartRequest{})
		if err != nil {
			t.Fatal(err)
		}
		h.sql(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, b.ID, port)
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
		stopper := h.svc
		if tc.other {
			stopper = h.task().svc
		}
		if err := stopper.Stop(ctx, b, "sandbox_stop by someone else"); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "sandbox_stop by someone else") {
				t.Fatalf("%s: sync should say who stopped the box: %v", tc.name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: sync still waits for a box that is gone", tc.name)
		}
	}
}
