package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// review_wake_test.go — "wake all boxes" for Ready for you, tested against a real Postgres (skipped without TEST_POSTGRES_URI):
//   - The person presses it in the app (signed-in account; not an API key): boxes waiting for the person form one round; pressing again while it runs returns the same round.
//   - Frozen boxes thaw like a wake-ahead: not counted as use, the review is not marked opened; one push once every box has a result, and no more pushes after that.
//   - Woken boxes stay awake for the person: the reaper does not freeze them; opening one in the app extends the others; if the person never comes they freeze again as usual.
//   - A web review is ready only once its page answers in the box and a cold load has no load errors, the same check as the review card shot.
//   - Stopped, not-waiting, out-of-credits and timed-out boxes record a reason; the push's "could not open" only counts out-of-credits and timeouts.

type wakePush struct {
	tenant        string
	ready, failed int
}

type wakePushes struct {
	mu  sync.Mutex
	got []wakePush
}

func (p *wakePushes) push(_ context.Context, tenant string, ready, failed int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got = append(p.got, wakePush{tenant, ready, failed})
}

func (p *wakePushes) all() []wakePush {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.got)
}

// appSession is the account's signed-in app session (not an API key).
func appSession(tenantID string) string {
	session := "app-session-" + NewID()
	testKeys[session] = Principal{TenantID: tenantID}
	return session
}

// startWake is the person pressing "wake all boxes" in the app.
func startWake(t *testing.T, h *harness, token string) (int, *ReviewWakeView) {
	t.Helper()
	return callWake(t, h, http.MethodPost, "/v1/reviews/wake", token)
}

// stopWake is the person pressing "stop" in the app.
func stopWake(t *testing.T, h *harness, token string) (int, *ReviewWakeView) {
	t.Helper()
	return callWake(t, h, http.MethodPost, "/v1/reviews/wake/stop", token)
}

// wakeStatus is the app polling every few seconds for the round's progress.
func wakeStatus(t *testing.T, h *harness, token string) *ReviewWakeView {
	t.Helper()
	code, round := callWake(t, h, http.MethodGet, "/v1/reviews/wake", token)
	if code != http.StatusOK || round == nil {
		t.Fatalf("GET /v1/reviews/wake: %d %+v", code, round)
	}
	return round
}

func callWake(t *testing.T, h *harness, method, path, token string) (int, *ReviewWakeView) {
	t.Helper()
	code, body := h.call(h.rest, method, path, token, nil, nil)
	var out struct {
		Round *ReviewWakeView `json:"round"`
	}
	if code == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &out); err != nil || out.Round == nil {
			t.Fatalf("%s %s: %v %s", method, path, err, body)
		}
	}
	return code, out.Round
}

// step advances every round by one step and waits for the wakes and review-page checks it started.
func step(w *ReviewWaker) {
	w.Once(context.Background())
	w.working.Wait()
}

// runRound steps the round until it is done, at most steps steps.
func runRound(t *testing.T, h *harness, w *ReviewWaker, tenantID string, steps int) *ReviewWakeRound {
	t.Helper()
	ctx := context.Background()
	for range steps {
		step(w)
		r, err := h.store.GetReviewWake(ctx, tenantID)
		if err != nil {
			t.Fatal(err)
		}
		if r.DoneAt != nil {
			return r
		}
	}
	r, _ := h.store.GetReviewWake(ctx, tenantID)
	t.Fatalf("the round is not done after %d steps: ready=%v failed=%v pending=%v", steps, r.Ready, r.Failed, r.Pending())
	return nil
}

func TestReviewWakeWakesEveryBoxWaitingAndPushesOnceAgainstPostgres(t *testing.T) {
	const tenantID = "tenant-review-wake"
	h, key, list := aheadHarness(t, tenantID, 5401, 4)
	ctx := context.Background()
	session := appSession(tenantID)
	waiting := list[:3]
	var reviews []*Review
	lastUsed := map[string]time.Time{}
	for _, b := range waiting {
		reviews = append(reviews, frozenWaitingReview(t, h, b))
		got, _ := h.store.Get(ctx, b.ID)
		lastUsed[b.ID] = *got.LastUsedAt
	}
	// A frozen box without a review is not in the round
	if err := h.svc.Freeze(ctx, list[3]); err != nil {
		t.Fatal(err)
	}

	// Not with an API key: the person presses it in the app
	if code, _ := startWake(t, h, key); code != http.StatusForbidden {
		t.Fatalf("an API key cannot wake every box: %d", code)
	}
	code, round := startWake(t, h, session)
	if code != http.StatusOK || len(round.Boxes) != 3 || round.DoneAt != "" || len(round.Ready) != 0 {
		t.Fatalf("start: %d %+v", code, round)
	}
	for _, b := range waiting {
		if !slices.Contains(round.Boxes, b.ID) {
			t.Fatalf("every box waiting for the person is in the round: %v misses %s", round.Boxes, b.ID)
		}
	}
	// Pressing again while it runs: same round
	if code, again := startWake(t, h, session); code != http.StatusOK || again.ID != round.ID {
		t.Fatalf("pressing again while the round runs returns it: %d %+v (was %s)", code, again, round.ID)
	}

	pushes := &wakePushes{}
	w := NewReviewWaker(h.svc, pushes.push)
	done := runRound(t, h, w, tenantID, 6)
	if len(done.Ready) != 3 || len(done.Failed) != 0 {
		t.Fatalf("every box got ready: ready=%v failed=%v", done.Ready, done.Failed)
	}
	if got := pushes.all(); len(got) != 1 || got[0] != (wakePush{tenantID, 3, 0}) {
		t.Fatalf("one push when every box is ready: %+v", got)
	}
	step(w)
	if got := pushes.all(); len(got) != 1 {
		t.Fatalf("a finished round does not push again: %+v", got)
	}
	for i, b := range waiting {
		got, _ := h.store.Get(ctx, b.ID)
		if got.Status != StatusReady || !near(got.LastUsedAt, lastUsed[b.ID]) || got.PersonSeenAt != nil {
			t.Fatalf("woken without counting a use: status=%s last used %v (was %v) person=%v", got.Status, got.LastUsedAt, lastUsed[b.ID], got.PersonSeenAt)
		}
		if !near(got.WokenAheadUntil, time.Now().Add(reviewWakeHold)) {
			t.Fatalf("a ready box stays awake reviewWakeHold after the round: %v", got.WokenAheadUntil)
		}
		if rv, _ := h.store.GetReview(ctx, tenantID, b.ID, reviews[i].ID); rv.OpenedAt != nil {
			t.Fatalf("waking every box is not the person opening the review: %+v", rv)
		}
	}
	if st, _ := h.boxState(list[3].ID); st != StatusFrozen {
		t.Fatalf("a box with no review waiting stays frozen: %s", st)
	}
	code, body := h.call(h.rest, http.MethodGet, "/v1/reviews/wake", session, nil, nil)
	if code != http.StatusOK || !strings.Contains(body, `"doneAt"`) || !strings.Contains(body, waiting[0].ID) {
		t.Fatalf("GET /v1/reviews/wake: %d %s", code, body)
	}
	// The post-review freeze time has long passed, yet it stays unfrozen while waiting for the person
	NewReaper(h.svc).Once(ctx)
	for _, b := range waiting {
		if st, _ := h.boxState(b.ID); st != StatusReady {
			t.Fatalf("a ready box stays awake while the round holds it: %s", st)
		}
	}

	// The person opens one in the app: one use is recorded, and the other woken boxes stay awake for reviewWakeHold from now
	h.sql(`UPDATE review_wake_rounds SET hold_until = now() + interval '5 minutes' WHERE tenant_id = $1`, tenantID)
	for _, b := range waiting {
		h.sql(`UPDATE boxes SET woken_ahead_until = now() + interval '5 minutes' WHERE id = $1`, b.ID)
	}
	if code, body := h.call(h.rest, http.MethodPost, "/v1/boxes/"+waiting[0].ID+"/wake", session, []byte(`{"presence":true}`), nil); code != http.StatusOK {
		t.Fatalf("the person opens the first: %d %s", code, body)
	}
	opened, _ := h.store.Get(ctx, waiting[0].ID)
	if !near(opened.LastUsedAt, time.Now()) || opened.WokenAheadUntil != nil {
		t.Fatalf("opening a box of the round is a use: last used %v until %v", opened.LastUsedAt, opened.WokenAheadUntil)
	}
	for _, b := range waiting[1:] {
		got, _ := h.store.Get(ctx, b.ID)
		if !near(got.WokenAheadUntil, time.Now().Add(reviewWakeHold)) {
			t.Fatalf("while the person reviews one, the others stay awake reviewWakeHold more: %v", got.WokenAheadUntil)
		}
	}
	if r, _ := h.store.GetReviewWake(ctx, tenantID); r.HoldUntil.Sub(time.Now().Add(reviewWakeHold)).Abs() > time.Minute {
		t.Fatalf("the round's hold moves with it: %v", r.HoldUntil)
	}

	// The person never looks at the rest: they freeze again when the time is up
	for _, b := range waiting[1:] {
		h.sql(`UPDATE boxes SET woken_ahead_until = now() - interval '1 minute' WHERE id = $1`, b.ID)
	}
	NewReaper(h.svc).Once(ctx)
	for _, b := range waiting[1:] {
		got, _ := h.store.Get(ctx, b.ID)
		if got.Status != StatusFrozen || got.WokenAheadUntil != nil {
			t.Fatalf("after the hold the box freezes as usual: status=%s until=%v", got.Status, got.WokenAheadUntil)
		}
	}

	// Pressing after everything is reviewed: no boxes are waiting
	for _, b := range waiting {
		h.sql(`UPDATE reviews SET status = 'done', closed_at = now() WHERE box_id = $1 AND status = 'waiting'`, b.ID)
	}
	if code, _ := startWake(t, h, session); code != http.StatusConflict {
		t.Fatalf("nothing waiting: %d", code)
	}
}

func TestReviewWakeRecordsWhyABoxCannotBeReviewedAgainstPostgres(t *testing.T) {
	const tenantID = "tenant-review-wake-failed"
	h, _, list := aheadHarness(t, tenantID, 5402, 3)
	ctx := context.Background()
	session := appSession(tenantID)
	for _, b := range list {
		frozenWaitingReview(t, h, b)
	}
	if code, round := startWake(t, h, session); code != http.StatusOK || len(round.Boxes) != 3 {
		t.Fatalf("start: %d %+v", code, round)
	}
	// After pressing: one is stopped by someone (no cold snapshot), one's review is closed, and the last cannot wake for lack of credits
	h.sql(`UPDATE boxes SET status = 'terminated' WHERE id = $1`, list[0].ID)
	h.sql(`UPDATE reviews SET status = 'cancelled', closed_at = now() WHERE box_id = $1 AND status = 'waiting'`, list[1].ID)
	h.svc.canStartBox = func(context.Context, string, bool) (CreditGate, error) {
		return CreditGate{Message: "INSUFFICIENT_CREDITS: 當前餘額: -3.00"}, nil
	}
	pushes := &wakePushes{}
	w := NewReviewWaker(h.svc, pushes.push)
	done := runRound(t, h, w, tenantID, 6)
	want := map[string]string{list[0].ID: ReviewWakeStopped, list[1].ID: ReviewWakeClosed, list[2].ID: ReviewWakeCredits}
	if len(done.Ready) != 0 || len(done.Failed) != len(want) {
		t.Fatalf("ready=%v failed=%v", done.Ready, done.Failed)
	}
	for id, why := range want {
		if done.Failed[id] != why {
			t.Fatalf("%s: %q, want %q (%v)", id, done.Failed[id], why, done.Failed)
		}
	}
	// Stopped and closed ones need no review: the push and the button's n/total only count the out-of-credits one
	if got := pushes.all(); len(got) != 1 || got[0] != (wakePush{tenantID, 0, 1}) {
		t.Fatalf("push: %+v", got)
	}
	if n, total := done.Progress(); n != 1 || total != 1 {
		t.Fatalf("progress: %d/%d", n, total)
	}
	if st, _ := h.boxState(list[2].ID); st != StatusFrozen {
		t.Fatalf("out of credits the box stays frozen: %s", st)
	}

	// Only stopped and closed ones left (nothing to review): no push when done
	h.svc.canStartBox = func(context.Context, string, bool) (CreditGate, error) { return CreditGate{Allowed: true}, nil }
	h.sql(`UPDATE reviews SET status = 'cancelled', closed_at = now() WHERE box_id = $1 AND status = 'waiting'`, list[2].ID)
	if _, err := h.store.InsertReview(ctx, &Review{ID: NewID(), BoxID: list[1].ID, TenantID: tenantID, What: "新的一版"}); err != nil {
		t.Fatal(err)
	}
	if code, round := startWake(t, h, session); code != http.StatusOK || len(round.Boxes) != 1 {
		t.Fatalf("second round: %d %+v", code, round)
	}
	h.sql(`UPDATE reviews SET status = 'cancelled', closed_at = now() WHERE box_id = $1 AND status = 'waiting'`, list[1].ID)
	done = runRound(t, h, w, tenantID, 3)
	if done.Failed[list[1].ID] != ReviewWakeClosed {
		t.Fatalf("second round: %v", done.Failed)
	}
	if got := pushes.all(); len(got) != 1 {
		t.Fatalf("nothing left to review: no push: %+v", got)
	}
}

func TestReviewWakeStopsWhenThePersonStopsItAgainstPostgres(t *testing.T) {
	const tenantID = "tenant-review-wake-stop"
	h, key, list := aheadHarness(t, tenantID, 5405, 3)
	ctx := context.Background()
	session := appSession(tenantID)
	for _, b := range list {
		frozenWaitingReview(t, h, b)
	}
	code, round := startWake(t, h, session)
	if code != http.StatusOK || round.Done != 0 || round.Total != 3 {
		t.Fatalf("start: %d %+v", code, round)
	}

	// One gets reviewed after pressing: the total goes down with it
	h.sql(`UPDATE reviews SET status = 'cancelled', closed_at = now() WHERE box_id = $1 AND status = 'waiting'`, list[0].ID)
	pushes := &wakePushes{}
	w := NewReviewWaker(h.svc, pushes.push)
	step(w)
	if got := wakeStatus(t, h, session); got.Done != 0 || got.Total != 2 || got.DoneAt != "" {
		t.Fatalf("a box no longer waiting leaves the count: %+v", got)
	}
	for _, b := range list[1:] {
		got, _ := h.store.Get(ctx, b.ID)
		if got.Status != StatusReady || got.WokenAheadUntil == nil || !got.WokenAheadUntil.After(time.Now().Add(reviewWakeLimit)) {
			t.Fatalf("a woken box is held for the round: status=%s until=%v", got.Status, got.WokenAheadUntil)
		}
	}

	// An API key cannot stop it: the person presses it in the app
	if code, _ := stopWake(t, h, key); code != http.StatusForbidden {
		t.Fatalf("an API key cannot stop waking: %d", code)
	}
	code, stopped := stopWake(t, h, session)
	if code != http.StatusOK || stopped.ID != round.ID || stopped.DoneAt == "" {
		t.Fatalf("stop: %d %+v", code, stopped)
	}
	// Boxes not yet awake are no longer held; a wake still in flight at stop is not held either once it finishes
	r, _ := h.store.GetReviewWake(ctx, tenantID)
	if err := h.store.HoldWokenBox(ctx, r, list[1].ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, b := range list[1:] {
		got, _ := h.store.Get(ctx, b.ID)
		if got.WokenAheadUntil == nil || got.WokenAheadUntil.After(time.Now()) {
			t.Fatalf("after stopping, a box that is not ready is no longer held: %v", got.WokenAheadUntil)
		}
	}
	NewReaper(h.svc).Once(ctx)
	for _, b := range list[1:] {
		if st, _ := h.boxState(b.ID); st != StatusFrozen {
			t.Fatalf("after stopping, the box freezes as usual: %s", st)
		}
	}
	// A stopped round no longer advances or pushes; pressing stop again returns the same round
	step(w)
	if got := pushes.all(); len(got) != 0 {
		t.Fatalf("a stopped round does not push: %+v", got)
	}
	if code, again := stopWake(t, h, session); code != http.StatusOK || again.ID != round.ID {
		t.Fatalf("stopping again returns the round: %d %+v", code, again)
	}
	// After stopping it can be pressed again
	if code, next := startWake(t, h, session); code != http.StatusOK || next.ID == round.ID || next.Total != 2 {
		t.Fatalf("a new round after stopping: %d %+v", code, next)
	}
}

func TestReviewWakeWaitsForTheReviewPageAgainstPostgres(t *testing.T) {
	const tenantID = "tenant-review-wake-page"
	h := newHarness(t)
	ctx := context.Background()
	useMicroVM(t, h)
	tenant, _ := seedTenant(t, h.pool, tenantID, PlanFree, 5403)
	bindMember(t, h, tenantID)
	session := appSession(tenantID)
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
	if err != nil {
		t.Fatal(err)
	}
	h.sql(`UPDATE boxes SET boxd_features = '{shot-wait}' WHERE id = $1`, b.ID)
	page := h.svc.SceneURL(b) + "/orders?tab=open"
	if _, err := h.store.InsertReview(ctx, &Review{ID: NewID(), BoxID: b.ID, TenantID: tenantID, What: "訂單頁", URL: page}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	answer, probes := "000", []string{}
	h.boxd.mu.Lock()
	h.boxd.execResult = func(req ExecRequest) *ExecResult {
		if !strings.HasPrefix(req.Cmd, "curl ") {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		probes = append(probes, req.Cmd)
		return &ExecResult{Stdout: answer}
	}
	h.boxd.shotInfo = `{"loadError":"net::ERR_CONNECTION_REFUSED"}`
	h.boxd.mu.Unlock()
	if code, _ := startWake(t, h, session); code != http.StatusOK {
		t.Fatalf("start: %d", code)
	}
	pushes := &wakePushes{}
	w := NewReviewWaker(h.svc, pushes.push)
	look := func() *ReviewWakeRound {
		t.Helper()
		w.mu.Lock()
		clear(w.looked)
		w.mu.Unlock()
		step(w)
		r, _ := h.store.GetReviewWake(ctx, tenantID)
		return r
	}
	shots := func() []map[string]any {
		h.boxd.mu.Lock()
		defer h.boxd.mu.Unlock()
		return slices.Clone(h.boxd.shotBodies)
	}

	// The review page's port is not up yet: no browser is opened
	if r := look(); len(r.Ready) != 0 || len(shots()) != 0 {
		t.Fatalf("the page's port does not answer yet: ready=%v shots=%d", r.Ready, len(shots()))
	}
	mu.Lock()
	if len(probes) != 1 || !strings.Contains(probes[0], "http://127.0.0.1:5173/orders?tab=open") {
		t.Fatalf("probe the review page's port in the box: %v", probes)
	}
	answer = "200"
	mu.Unlock()
	// The port answers but the cold load fails: not ready yet
	if r := look(); len(r.Ready) != 0 {
		t.Fatalf("the page failed to load: ready=%v", r.Ready)
	}
	got := shots()
	if len(got) != 1 || got[0]["target"] != "url" || got[0]["url"] != page || got[0]["waitFor"] != reviewShotWaitFor {
		t.Fatalf("cold-load the review page like the review card picture: %+v", got)
	}
	// Cold load without load errors: ready, push on the next step
	h.boxd.mu.Lock()
	h.boxd.shotInfo = `{"waitFor":{"met":true}}`
	h.boxd.mu.Unlock()
	if r := look(); !slices.Equal(r.Ready, []string{b.ID}) {
		t.Fatalf("the page loads: ready=%v failed=%v", r.Ready, r.Failed)
	}
	step(w)
	if p := pushes.all(); len(p) != 1 || p[0] != (wakePush{tenantID, 1, 0}) {
		t.Fatalf("push: %+v", p)
	}

	// Next round: the review page never opens, and past reviewWakeLimit it counts as unable to wake
	mu.Lock()
	answer = "000"
	mu.Unlock()
	if code, round := startWake(t, h, session); code != http.StatusOK || round.DoneAt != "" {
		t.Fatalf("second round: %d %+v", code, round)
	}
	look()
	h.sql(`UPDATE review_wake_rounds SET started_at = now() - $2::interval WHERE tenant_id = $1`, tenantID, (reviewWakeLimit + time.Second).String())
	done := runRound(t, h, w, tenantID, 2)
	if done.Failed[b.ID] != ReviewWakeTimeout {
		t.Fatalf("not ready within reviewWakeLimit: %v", done.Failed)
	}
	if p := pushes.all(); len(p) != 2 || p[1] != (wakePush{tenantID, 0, 1}) {
		t.Fatalf("push after a timeout: %+v", p)
	}
}

// While another round runs, the same account pressing again gets that round; a new one starts only when it is done or stuck past reviewWakeLimit.
func TestReviewWakeKeepsOneRoundPerAccountAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	seedTenant(t, h.pool, "tenant-review-wake-one", PlanFree, 5404)
	first, started, err := h.store.StartReviewWake(ctx, "tenant-review-wake-one", "round-1", []string{"b1"}, time.Now().Add(time.Hour))
	if err != nil || !started {
		t.Fatalf("first: %v %v", started, err)
	}
	again, started, err := h.store.StartReviewWake(ctx, "tenant-review-wake-one", "round-2", []string{"b2"}, time.Now().Add(time.Hour))
	if err != nil || started || again.ID != first.ID {
		t.Fatalf("a running round is kept: %+v %v %v", again, started, err)
	}
	h.sql(`UPDATE review_wake_rounds SET started_at = now() - $2::interval WHERE tenant_id = $1`, "tenant-review-wake-one", (reviewWakeLimit + 2*time.Minute).String())
	stuck, started, err := h.store.StartReviewWake(ctx, "tenant-review-wake-one", "round-3", []string{"b3"}, time.Now().Add(time.Hour))
	if err != nil || !started || stuck.ID != "round-3" || !slices.Equal(stuck.BoxIDs, []string{"b3"}) {
		t.Fatalf("a round stuck past the limit is replaced: %+v %v %v", stuck, started, err)
	}
	if err := h.store.ReviewWakeReady(ctx, "tenant-review-wake-one", "round-3", "b3"); err != nil {
		t.Fatal(err)
	}
	if err := h.store.ReviewWakeFailed(ctx, "tenant-review-wake-one", "round-3", "b3", ReviewWakeTimeout); err != nil {
		t.Fatal(err)
	}
	r, _ := h.store.GetReviewWake(ctx, "tenant-review-wake-one")
	if !slices.Equal(r.Ready, []string{"b3"}) || len(r.Failed) != 0 {
		t.Fatalf("a box keeps its first result: ready=%v failed=%v", r.Ready, r.Failed)
	}
	if _, finished, err := h.store.FinishReviewWake(ctx, "tenant-review-wake-one", "round-3", time.Now()); err != nil || !finished {
		t.Fatalf("finish: %v %v", finished, err)
	}
	if _, finished, err := h.store.FinishReviewWake(ctx, "tenant-review-wake-one", "round-3", time.Now()); err != nil || finished {
		t.Fatalf("finishing twice (another leader) does nothing: %v %v", finished, err)
	}
	for i, want := range []bool{true, false} {
		if sent, err := h.store.MarkReviewWakeNotified(ctx, "tenant-review-wake-one", "round-3"); err != nil || sent != want {
			t.Fatalf("notify %d: %v %v", i, sent, err)
		}
	}
	if _, err := h.store.ExtendReviewWake(ctx, "tenant-review-wake-one", "b9", time.Now().Add(time.Hour)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a box outside the round does not extend it: %v", err)
	}
}
