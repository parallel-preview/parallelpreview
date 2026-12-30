package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// freeze_called_off_test.go: someone needs a box while it is on its way to sleep. While its persistent folders are being saved the freeze is called off and the box is used as it is;
// once its memory is being saved they wait for that; and what they are told matches. Against a real Postgres, a fake boxd and a fake hostd (the script itself: persist_script_test.go).

// savingBox starts a box with a persistent folder that changed, last used 3 hours ago, and begins the reaper's idle freeze, whose save is held until release.
type savingBox struct {
	h       *harness
	hosts   *parkHostd
	pb      *persistBoxd
	box     *Box
	tenant  string
	frozen  chan error
	release func()
}

func startSavingBox(t *testing.T, tenantID string, seed int64, reason string) *savingBox {
	t.Helper()
	h := newHarness(t)
	ctx := context.Background()
	fastFreezingPoll(t)
	h.svc.freezeAfter = 10 * time.Minute
	s := &savingBox{h: h, hosts: setupParkHosts(t, h, "h1"), pb: &persistBoxd{}, tenant: tenantID, frozen: make(chan error, 1)}
	tenant, _ := seedTenant(t, h.pool, tenantID, PlanPro, seed)
	s.pb.install(h)
	s.pb.setManifest("chrome", "m1")
	b, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome"}})
	if err != nil {
		t.Fatal(err)
	}
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '3 hours' WHERE id = $1`, b.ID)
	saving, release, _ := holdSave(h)
	s.release = release
	if s.box, err = h.store.Get(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	freezing := *s.box
	go func() {
		if reason == freezeIdleReason {
			s.frozen <- h.svc.freezeIdle(ctx, &freezing, time.Now().Add(-10*time.Minute))
			return
		}
		s.frozen <- h.svc.freeze(ctx, &freezing, time.Time{}, reason, false)
	}()
	select {
	case <-saving:
	case err := <-s.frozen:
		t.Fatalf("the freeze never got to saving the folder: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the freeze never got to saving the folder")
	}
	return s
}

func (s *savingBox) hostCalls(what string) int {
	return s.hosts.called("h1 POST /v1/boxes/" + s.box.ID + "/" + what)
}

func TestNeedingABoxWhileItsFoldersAreSavedCallsTheFreezeOff(t *testing.T) {
	for i, who := range []struct {
		name  string
		ahead bool
		need  func(ctx context.Context, s *savingBox) error
	}{
		{"an AI call", false, func(ctx context.Context, s *savingBox) error {
			b, _ := s.h.store.Get(ctx, s.box.ID)
			_, err := s.h.svc.Exec(WithToolCall(ctx), b, ExecRequest{Cmd: "echo here", Note: "look"})
			return err
		}},
		{"a person in the app", false, func(ctx context.Context, s *savingBox) error {
			b, _ := s.h.store.Get(ctx, s.box.ID)
			_, err := s.h.svc.WakeForPerson(ctx, b, false)
			return err
		}},
		{"a person opening its URL", false, func(ctx context.Context, s *savingBox) error {
			code, body := s.h.call(s.h.internal, http.MethodPost, "/v1/internal/boxes/"+s.box.ID+"/wake", "", nil, map[string]string{"X-Internal-Token": "internal-token"})
			if code != http.StatusOK || !strings.Contains(body, StatusReady) {
				return errors.New(body)
			}
			return nil
		}},
		{"the app waking it ahead", true, func(ctx context.Context, s *savingBox) error {
			b, _ := s.h.store.Get(ctx, s.box.ID)
			_, err := s.h.svc.thawShared(withWakeAhead(ctx), b)
			return err
		}},
	} {
		t.Run(who.name, func(t *testing.T) {
			ctx := context.Background()
			s := startSavingBox(t, "tenant-calloff-"+string(rune('a'+i)), int64(5200+20*i), freezeIdleReason)
			if p, err := s.h.svc.WakeProgress(ctx, s.box.ID); err != nil || p.Phase != WakePhaseBox || p.Doing != WakeThawing {
				t.Fatalf("a box that can still be called back is waking, not going to sleep: %+v %v", p, err)
			}
			done := make(chan error, 1)
			go func() { done <- who.need(ctx, s) }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("the box is there for whoever needs it: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("still waiting for the save, which was called off")
			}
			if err := <-s.frozen; !errors.Is(err, errFreezeSkipped) {
				t.Fatalf("the freeze gives up: %v", err)
			}
			if f, th := s.hostCalls("freeze"), s.hostCalls("thaw"); f != 0 || th != 0 {
				t.Fatalf("the machine never stopped running: %d freezes, %d thaws", f, th)
			}
			got, _ := s.h.store.Get(ctx, s.box.ID)
			if got.Status != StatusReady || got.Asleep() {
				t.Fatalf("after: status=%s freezing=%v", got.Status, got.Freezing)
			}
			if p, err := s.h.svc.WakeProgress(ctx, s.box.ID); err != nil || !p.Awake() {
				t.Fatalf("awake: %+v %v", p, err)
			}
			used := got.LastUsedAt != nil && time.Since(*got.LastUsedAt) < time.Minute
			if used == who.ahead || wokenAhead(got, time.Now()) != who.ahead {
				t.Fatalf("counts as what waking it from frozen counts as: last used %v, woken ahead until %v", got.LastUsedAt, got.WokenAheadUntil)
			}
			resume := s.pb.last(&s.pb.resumes)
			if resume == nil || resume["PSBX_PERSIST_RESUME"] == "" {
				t.Fatalf("what the save left behind is cleaned up in the box: %v", resume)
			}
			if f, _ := s.h.store.GetPersist(ctx, s.tenant, "chrome"); f.SHA256 != "" || f.BoxID != s.box.ID {
				t.Fatalf("nothing was saved, the folder stays attached: %+v", f)
			}
			NewReaper(s.h.svc).checkMicroVM(ctx, []*Box{got}, time.Now())
			if n := s.hostCalls("freeze"); n != 0 {
				t.Fatal("the next check must not put it to sleep again right away")
			}
			// Unused again: it freezes as usual, the folder saved this time
			s.release()
			s.h.sql(`UPDATE boxes SET last_used_at = now() - interval '3 hours', woken_ahead_until = NULL WHERE id = $1`, s.box.ID)
			got, _ = s.h.store.Get(ctx, s.box.ID)
			if err := s.h.svc.freezeIdle(ctx, got, time.Now().Add(-10*time.Minute)); err != nil {
				t.Fatalf("idle again: %v", err)
			}
			if f, _ := s.h.store.GetPersist(ctx, s.tenant, "chrome"); f.SHA256 != "sha-m1" {
				t.Fatalf("saved before the freeze: %+v", f)
			}
		})
	}
}

// resumed calls the freeze off with procs as the box's background commands and ended as what the save had stopped, and returns what ran in the box because of it and what the timeline says.
func (s *savingBox) resumed(t *testing.T, procs map[string]ProcStatus, ended string) (ran []ExecRequest, said string) {
	t.Helper()
	ctx := context.Background()
	s.h.boxd.mu.Lock()
	s.h.boxd.procs = procs
	before := len(s.h.boxd.execs)
	s.h.boxd.mu.Unlock()
	s.pb.mu.Lock()
	s.pb.ended = ended
	s.pb.mu.Unlock()
	b, _ := s.h.store.Get(ctx, s.box.ID)
	if _, err := s.h.svc.Exec(WithToolCall(ctx), b, ExecRequest{Cmd: "echo here", Note: "look"}); err != nil {
		t.Fatal(err)
	}
	if err := <-s.frozen; !errors.Is(err, errFreezeSkipped) {
		t.Fatal(err)
	}
	s.h.boxd.mu.Lock()
	for _, req := range s.h.boxd.execs[before:] {
		if req.Cmd != persistResumeScript {
			ran = append(ran, req)
		}
	}
	s.h.boxd.mu.Unlock()
	if err := s.h.pool.QueryRow(`SELECT summary FROM box_events WHERE box_id = $1 AND kind = $2 ORDER BY id DESC LIMIT 1`, b.ID, EventStart).Scan(&said); err != nil {
		t.Fatal(err)
	}
	return ran, said
}

func cmds(reqs []ExecRequest) (out []string) {
	for _, r := range reqs {
		out = append(out, r.Cmd)
	}
	return out
}

func ago(d time.Duration) string { return time.Now().UTC().Add(-d).Format(time.RFC3339) }

// What the save had stopped runs again before anyone gets the box: containers (the box's script starts them), then background commands as they were started, in their order.
// A command that had ended by itself before is left alone.
func TestCallingAFreezeOffStartsWhatTheSaveStopped(t *testing.T) {
	s := startSavingBox(t, "tenant-calloff-jobs", 5300, freezeIdleReason)
	ran, said := s.resumed(t, map[string]ProcStatus{
		"web":   {BgID: "web", Note: "web server", Cmd: "node serve.js", Cwd: "/work/app", Owner: "agent-1", ReadyWhen: "port 5173", Signal: "SIGTERM", StartedAt: ago(time.Hour), FinishedAt: ago(0)},
		"api":   {BgID: "api", Cmd: "./api --data /persist/chrome", StartedAt: ago(2 * time.Hour), FinishedAt: ago(0)},
		"build": {BgID: "build", Cmd: "make", StartedAt: ago(time.Hour), FinishedAt: ago(30 * time.Minute)},
	}, `{"job":"web","name":"node"},{"job":"web","name":"node"},{"job":"api","name":"api"},{"container":"db","started":true}`)
	if want := []string{"./api --data /persist/chrome", "node serve.js", "echo here"}; !slices.Equal(cmds(ran), want) {
		t.Fatalf("ran in the box: %q, want %q", cmds(ran), want)
	}
	if web := ran[1]; !web.Background || web.Cwd != "/work/app" || web.Owner != "agent-1" || web.ReadyPort != 5173 || web.Note != "web server" {
		t.Fatalf("started as it was: %+v", web)
	}
	if !strings.Contains(said, `restarted: container db, "./api --data /persist/chrome" (`) || !strings.Contains(said, `"web server" (`) || strings.Contains(said, "not restarted") {
		t.Fatalf("the timeline names what runs again: %q", said)
	}
}

// What cannot be started again is named on the timeline: a program of a foreground command or of the person's, a container that is gone, a command holding a secret (its value is not kept),
// and one of the programs of a command that goes on running, which is left to that command.
func TestCallingAFreezeOffNamesWhatItCannotStartAgain(t *testing.T) {
	s := startSavingBox(t, "tenant-calloff-lost", 5310, freezeIdleReason)
	ran, said := s.resumed(t, map[string]ProcStatus{
		"watcher": {BgID: "watcher", Cmd: "watch.sh", Running: true, StartedAt: ago(time.Hour)},
		"secret":  {BgID: "secret", Note: "worker", Cmd: "TOKEN=**** ./worker", StartedAt: ago(time.Hour), FinishedAt: ago(0)},
	}, `{"job":"","name":"soffice.bin"},{"job":"fg12","name":"redis"},{"container":"old","started":false},{"job":"secret","name":"worker"},{"job":"watcher","name":"node"}`)
	if want := []string{"echo here"}; !slices.Equal(cmds(ran), want) {
		t.Fatalf("ran in the box: %q, want %q", cmds(ran), want)
	}
	if want := `went on instead of freezing; stopped to save its folders and not restarted: soffice.bin, redis, container old, "worker"; left to its command: node of "watch.sh"`; said != want {
		t.Fatalf("timeline: %q, want %q", said, want)
	}
}

// A box that is frozen for another reason than being idle (stopping it, credits used up) is frozen even if someone opens it meanwhile: they wait and are told it is going to sleep, then it wakes.
func TestAFreezeThatIsNotForBeingIdleIsNotCalledOff(t *testing.T) {
	ctx := context.Background()
	s := startSavingBox(t, "tenant-calloff-credits", 5320, CreditsFrozenReason)
	b, _ := s.h.store.Get(ctx, s.box.ID)
	done := make(chan error, 1)
	go func() {
		_, err := s.h.svc.WakeForPerson(ctx, b, false)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the wake must wait for the freeze: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if p, err := s.h.svc.WakeProgress(ctx, b.ID); err != nil || p.Doing != WakeFreezing {
		t.Fatalf("what they wait for is the freeze: %+v %v", p, err)
	}
	s.release()
	if err := <-s.frozen; err != nil {
		t.Fatalf("the freeze goes on to its end: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if f, th := s.hostCalls("freeze"), s.hostCalls("thaw"); f != 1 || th != 1 {
		t.Fatalf("frozen, then woken: %d freezes, %d thaws", f, th)
	}
}

// Stopping a box while the reaper saves its folders before a freeze waits for that freeze, and nobody has asked for the box: the freeze is not called off by the stop itself (TestStopWaitsForAFreezeThatIsUnderWay).
// Here a person opens it during that wait: the freeze is called off, and the stop goes on by itself.
func TestStoppingABoxWhoseFreezeWasCalledOff(t *testing.T) {
	ctx := context.Background()
	s := startSavingBox(t, "tenant-calloff-stop", 5340, freezeIdleReason)
	b, _ := s.h.store.Get(ctx, s.box.ID)
	stopping := *b
	stopped := make(chan error, 1)
	go func() { stopped <- s.h.svc.Stop(ctx, &stopping, "test") }()
	time.Sleep(100 * time.Millisecond)
	if _, err := s.h.svc.WakeForPerson(ctx, b, false); err != nil {
		var ue *UserError
		if !errors.As(err, &ue) { // the stop may win the box
			t.Fatal(err)
		}
	}
	if err := <-s.frozen; !errors.Is(err, errFreezeSkipped) {
		t.Fatalf("the freeze gives up: %v", err)
	}
	s.release()
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if cur, _ := s.h.store.Get(ctx, b.ID); cur.Status != StatusTerminated {
		t.Fatalf("status after stop: %s", cur.Status)
	}
	if f, _ := s.h.store.GetPersist(ctx, s.tenant, "chrome"); f.SHA256 != "sha-m1" || f.BoxID != "" {
		t.Fatalf("the stop saved the folder: %+v", f)
	}
}

// A folder that cannot be saved in time is a failed freeze: the box goes on with what the save had stopped, and the reaper backs off instead of stopping its programs again every round.
func TestAFreezeWhoseSaveTakesTooLongIsAFailure(t *testing.T) {
	was := freezingTTL
	freezingTTL = time.Second
	t.Cleanup(func() { freezingTTL = was })
	s := startSavingBox(t, "tenant-calloff-slow", 5350, freezeIdleReason)
	err := <-s.frozen
	if err == nil || errors.Is(err, errFreezeSkipped) || !strings.Contains(err.Error(), "did not finish within 1s") {
		t.Fatalf("the freeze fails: %v", err)
	}
	if n := s.hostCalls("freeze"); n != 0 {
		t.Fatal("a box whose folders are not saved is not frozen")
	}
	if s.pb.last(&s.pb.resumes) == nil {
		t.Fatal("what the save had stopped is started again")
	}
	if got, _ := s.h.store.Get(context.Background(), s.box.ID); got.Status != StatusReady || got.Freezing {
		t.Fatalf("the box goes on: status=%s freezing=%v", got.Status, got.Freezing)
	}
}

// The two ends of calling off, on the row: only while the folders are being saved, only once, and never after the machine is being paused; a freeze called off cannot go on.
// If the control task that was freezing the box is gone, the box is free again within calledOffTTL instead of the whole hold.
func TestCallOffAndCommitDecideOnTheSameRow(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	setupParkHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-calloff-row", PlanPro, 5360)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	is := func(what string, want bool) func(bool, error) {
		return func(got bool, err error) {
			t.Helper()
			if err != nil || got != want {
				t.Fatalf("%s: %v %v, want %v", what, got, err, want)
			}
		}
	}
	is("call off a box nobody freezes", false)(h.store.CallOffFreeze(ctx, b.ID))
	is("commit without a hold", false)(h.store.CommitFreeze(ctx, b.ID, time.Minute))

	is("begin", true)(h.store.BeginFreeze(ctx, b.ID, time.Time{}, freezingTTL, true))
	is("called off yet", false)(h.store.FreezeCalledOff(ctx, b.ID))
	is("call off", true)(h.store.CallOffFreeze(ctx, b.ID))
	is("call off twice", false)(h.store.CallOffFreeze(ctx, b.ID))
	is("called off", true)(h.store.FreezeCalledOff(ctx, b.ID))
	is("commit after it was called off", false)(h.store.CommitFreeze(ctx, b.ID, time.Minute))
	is("use before the freeze let go", false)(h.store.BeginUse(ctx, b.ID, true))
	var left float64
	if err := h.pool.QueryRow(`SELECT extract(epoch FROM freezing_until - now()) FROM boxes WHERE id = $1`, b.ID).Scan(&left); err != nil || left > calledOffTTL.Seconds() {
		t.Fatalf("held %vs after it was called off: %v", left, err)
	}
	if err := h.store.EndFreeze(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	is("use after the freeze let go", true)(h.store.BeginUse(ctx, b.ID, true))

	is("begin again", true)(h.store.BeginFreeze(ctx, b.ID, time.Time{}, time.Minute, true))
	is("not called off any more", false)(h.store.FreezeCalledOff(ctx, b.ID))
	is("commit", true)(h.store.CommitFreeze(ctx, b.ID, freezingTTL))
	is("call off after the commit", false)(h.store.CallOffFreeze(ctx, b.ID))
	if err := h.store.EndFreeze(ctx, b.ID); err != nil {
		t.Fatal(err)
	}

	is("begin one that is not called off", true)(h.store.BeginFreeze(ctx, b.ID, time.Time{}, time.Minute, false))
	is("call it off", false)(h.store.CallOffFreeze(ctx, b.ID))
	h.sql(`UPDATE boxes SET freezing_until = now() - interval '1 second' WHERE id = $1`, b.ID)
	is("commit after the hold ran out", false)(h.store.CommitFreeze(ctx, b.ID, time.Minute))
}

// What whoever is waiting is told: going to sleep, waking in place, or moving to another host, each only while it is so.
func TestWakeSaysWhatTheBoxIsDoing(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	fastFreezingPoll(t)
	tenant, _ := seedTenant(t, h.pool, "tenant-wake-doing", PlanPro, 5380)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	was := wakeAnswerWait
	wakeAnswerWait = 100 * time.Millisecond
	t.Cleanup(func() { wakeAnswerWait = was })
	url := func(want string) {
		t.Helper()
		code, body := h.call(h.internal, http.MethodPost, "/v1/internal/boxes/"+b.ID+"/wake", "", nil, map[string]string{"X-Internal-Token": "internal-token"})
		var out map[string]string
		if err := json.Unmarshal([]byte(body), &out); err != nil || code != http.StatusAccepted || out["reason"] != want || out["status"] != StatusFrozen {
			t.Fatalf("the URL's wake: %d %s, want 202 %s", code, body, want)
		}
	}
	doing := func(want string) {
		t.Helper()
		if p, err := h.svc.WakeProgress(ctx, b.ID); err != nil || p.Phase != WakePhaseBox || p.Doing != want || p.Restoring {
			t.Fatalf("progress: %+v %v, want %s", p, err, want)
		}
	}
	ready := func() {
		t.Helper()
		waitFor(t, "the box to wake", func() bool {
			p, err := h.svc.WakeProgress(ctx, b.ID)
			return err == nil && p.Awake()
		})
	}

	// Its memory is being saved on the host
	held := make(chan struct{})
	under := make(chan struct{})
	f.mu.Lock()
	f.onFreeze = func() { close(under); <-held }
	f.mu.Unlock()
	frozen := make(chan error, 1)
	freezing := *b
	go func() { frozen <- h.svc.Freeze(ctx, &freezing) }()
	<-under
	doing(WakeFreezing)
	url(WakeFreezing)
	// Frozen, resuming slowly where it is
	started, slow := make(chan struct{}), make(chan struct{})
	f.mu.Lock()
	f.onFreeze = nil
	f.onThaw = func() { close(started); <-slow }
	f.mu.Unlock()
	close(held)
	if err := <-frozen; err != nil {
		t.Fatal(err)
	}
	<-started
	doing(WakeThawing)
	url(WakeThawing)
	close(slow)
	ready()

	// Frozen on a host without room: copied to the other one
	f.mu.Lock()
	f.onThaw = nil
	f.mu.Unlock()
	b, _ = h.store.Get(ctx, b.ID)
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	doing(WakeThawing)
	started, slow = make(chan struct{}), make(chan struct{})
	f.mu.Lock()
	f.hosts["h1"].full = true
	f.onThaw = func() { close(started); <-slow }
	f.mu.Unlock()
	go func() { _, _ = h.svc.WakeFromURL(ctx, b) }()
	<-started
	doing(WakeMoving)
	url(WakeMoving)
	close(slow)
	ready()
	if got, _ := h.store.Get(ctx, b.ID); !strings.HasPrefix(got.PlacementRef, "h2/") {
		t.Fatalf("moved: %s", got.PlacementRef)
	}
	// The next freeze and wake are in place again: nothing remembers the move
	f.mu.Lock()
	f.onThaw = nil
	f.mu.Unlock()
	b, _ = h.store.Get(ctx, b.ID)
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	doing(WakeThawing)
	if ok, err := h.store.ClaimThaw(ctx, b.ID, time.Minute); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	doing(WakeThawing)
}

// The phone froze just before the box: with the box's freeze called off, the call still gets the box with its phone back.
func TestCallingAFreezeOffBringsThePhoneBack(t *testing.T) {
	h, b, dd, d := freezeHarness(t, "tenant-calloff-phone", 5400, 4)
	ctx := context.Background()
	fastFreezingPoll(t)
	h.sql(`UPDATE devices SET ready_at = now() - interval '2 hours' WHERE id = $1`, d.ID)
	freezeDevice(t, h, b, dd, d)
	if ok, err := h.store.BeginFreeze(ctx, b.ID, time.Time{}, time.Minute, true); err != nil || !ok {
		t.Fatalf("begin freeze: %v %v", ok, err)
	}
	// The freezing side: lets go once it is called off
	go func() {
		for {
			if off, err := h.store.FreezeCalledOff(ctx, b.ID); err != nil || off {
				_ = h.store.EndFreeze(ctx, b.ID)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	keys := thawWith(t, dd, d.ID, 6040)
	cur, _ := h.store.Get(ctx, b.ID)
	if _, err := h.svc.WakeForPerson(ctx, cur, false); err != nil {
		t.Fatal(err)
	}
	if k := <-keys; k == "" {
		t.Fatal("deviced never got the thaw")
	}
	if dev := h.device(d.ID); dev.Status != DeviceReady {
		t.Fatalf("the phone is back: %s", dev.Status)
	}
	if p, err := h.svc.WakeProgress(ctx, b.ID); err != nil || !p.Awake() {
		t.Fatalf("awake with its phone: %+v %v", p, err)
	}
}

// The reaper works from a list that may be minutes old (another box's folders were being saved earlier in the round): a box a person opened since is not put to sleep.
func TestReaperDoesNotFreezeABoxOpenedSinceItsListWasRead(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-calloff-list", PlanPro, 5420)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	h.idle(b)
	h.svc.freezeAfter = time.Minute
	listed, _ := h.store.Get(ctx, b.ID)
	if err := h.store.SeePerson(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	r := NewReaper(h.svc)
	r.checkMicroVM(ctx, []*Box{listed}, time.Now())
	if n := f.called("h1 POST /v1/boxes/" + b.ID + "/freeze"); n != 0 {
		t.Fatal("someone has it open")
	}
	h.sql(`UPDATE boxes SET person_seen_at = NULL WHERE id = $1`, b.ID)
	r.checkMicroVM(ctx, []*Box{listed}, time.Now())
	if n := f.called("h1 POST /v1/boxes/" + b.ID + "/freeze"); n != 1 {
		t.Fatalf("nobody has it open: %d freezes", n)
	}
}
