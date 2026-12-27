package boxes

import (
	"context"
	"testing"
	"time"
)

// review_freeze_test.go — a hand-over nobody opens freezes the box (REVIEW_FREEZE_AFTER_MIN), checked against a real Postgres (skipped when TEST_POSTGRES_URI is unset):
//   - With a hand-over waiting, the box freezes reviewFreezeAfter past the later of the hand-over and the last call; background commands, URL requests and recordings do not keep it awake (the recording is stopped).
//   - A person in the app and a foreground command still keep it awake; a box without a hand-over follows the usual rules (background commands keep it up to backgroundBusy).
//   - The freeze in sandbox_status gives the hand-over rule: at is that rule's time, and the background-command rules are not listed.

// reviewFreezeHarness opens a microVM box with the prod idle defaults (freeze at 20 minutes, background 20 minutes, URL 30 minutes, 5 minutes after a hand-over),
// with boxd reporting a background command running, a recent URL request and a recording in progress.
func reviewFreezeHarness(t *testing.T, tenantID string, gh int64) (*harness, *Box) {
	t.Helper()
	h := newHarness(t)
	ctx := context.Background()
	useMicroVM(t, h)
	tenant, _ := seedTenant(t, h.pool, tenantID, PlanFree, gh)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.PlacementKind != PlacementMicroVM {
		t.Fatalf("microVM box: %v %+v", err, b)
	}
	h.svc.freezeAfter, h.svc.backgroundBusy, h.svc.urlBusy, h.svc.reviewFreezeAfter = 20*time.Minute, 20*time.Minute, 30*time.Minute, 5*time.Minute
	started := time.Now().Add(-time.Hour)
	h.boxd.mu.Lock()
	h.boxd.idleSec, h.boxd.procSummary, h.boxd.recordingAt = 3, ProcSummary{Running: 1, Total: 1}, &started
	h.boxd.mu.Unlock()
	return h, b
}

func TestBoxFreezesSoonAfterAnUnopenedReviewAgainstPostgres(t *testing.T) {
	h, b := reviewFreezeHarness(t, "tenant-review-freeze", 5101)
	ctx := context.Background()
	lastUse := func(ago string) {
		h.sql(`UPDATE boxes SET last_used_at = now() - $2::interval WHERE id = $1`, b.ID, ago)
	}
	state := func() string {
		st, _ := h.boxState(b.ID)
		return st
	}

	// No hand-over: last call 10 minutes ago, background commands, URL and recording all within grace, so no freeze
	lastUse("10 minutes")
	NewReaper(h.svc).Once(ctx)
	if st := state(); st != StatusReady {
		t.Fatalf("without a review the usual grace applies: %s", st)
	}

	h.boxd.mu.Lock()
	h.boxd.screenInUse = true
	h.boxd.mu.Unlock()
	if _, err := h.svc.RequestReview(ctx, b, "記帳 App 可以新增一筆了", reviewBox); err != nil {
		t.Fatal(err)
	}
	// A recording still open at hand-over is closed and uploaded by the hand-over (this version's self-test, selftest.go); the agent then starts another one
	h.boxd.mu.Lock()
	uploaded := append([]string(nil), h.boxd.recordStops...)
	again := time.Now()
	h.boxd.recordingAt = &again
	h.boxd.mu.Unlock()
	if len(uploaded) != 1 || uploaded[0] == "" {
		t.Fatalf("the review keeps the recording still running as the version's test: %q", uploaded)
	}
	review := func(ago string) {
		h.sql(`UPDATE reviews SET created_at = now() - $2::interval WHERE box_id = $1 AND status = 'waiting'`, b.ID, ago)
	}

	// Hand-over 3 minutes ago, last call 3 minutes ago: 5 minutes not reached yet
	lastUse("3 minutes")
	review("3 minutes")
	NewReaper(h.svc).Once(ctx)
	if st := state(); st != StatusReady {
		t.Fatalf("within reviewFreezeAfter of the review: %s", st)
	}
	// Last call 10 minutes ago, hand-over 2 minutes ago: counted from the hand-over, not reached yet
	lastUse("10 minutes")
	review("2 minutes")
	NewReaper(h.svc).Once(ctx)
	if st := state(); st != StatusReady {
		t.Fatalf("the later of the review and the last call counts: %s", st)
	}
	// Hand-over 10 minutes ago, last call 2 minutes ago (the AI is still working after handing over): counted from the last call, not reached yet
	lastUse("2 minutes")
	review("10 minutes")
	NewReaper(h.svc).Once(ctx)
	if st := state(); st != StatusReady {
		t.Fatalf("a call after the review restarts the count: %s", st)
	}

	// Both 10 minutes ago, but a person has it open in the app: no freeze
	lastUse("10 minutes")
	h.sql(`UPDATE boxes SET person_seen_at = now() - interval '1 minute' WHERE id = $1`, b.ID)
	NewReaper(h.svc).Once(ctx)
	if st := state(); st != StatusReady {
		t.Fatalf("a person in the app keeps it awake: %s", st)
	}
	h.sql(`UPDATE boxes SET person_seen_at = now() - interval '11 minutes' WHERE id = $1`, b.ID)

	// A foreground command is running (the agent is waiting on that call): no freeze
	h.boxd.mu.Lock()
	h.boxd.procSummary = ProcSummary{Running: 1, Total: 2, Foreground: 1}
	h.boxd.mu.Unlock()
	NewReaper(h.svc).Once(ctx)
	if st := state(); st != StatusReady {
		t.Fatalf("a foreground command keeps it awake: %s", st)
	}

	// freeze in sandbox_status: gives the hand-over rule; background commands, URL and recording are not listed
	got, _ := h.store.Get(ctx, b.ID)
	hl := Health{IdleSec: 3, Procs: ProcSummary{Running: 1, Total: 1}, Recording: RecordingStatus{Active: true}}
	out := h.svc.freezeOutlook(ctx, got, &hl)
	if out == nil || out.Review == nil || out.At == "" || out.At != out.Review.At {
		t.Fatalf("freeze must give the review rule's time: %+v", out)
	}
	if at, err := time.Parse(time.RFC3339, out.At); err != nil || at.After(time.Now()) {
		t.Fatalf("the review rule is already due: %s %v", out.At, err)
	}
	for _, fb := range out.BlockedBy {
		if softFreezeBlock(fb.Reason) {
			t.Fatalf("after an unopened review %s no longer keeps the box awake: %+v", fb.Reason, out.BlockedBy)
		}
	}

	// Only background commands, URL and recording left: freezes as usual, and the recording is stopped and kept in the box
	h.boxd.mu.Lock()
	h.boxd.procSummary = ProcSummary{Running: 1, Total: 1}
	h.boxd.mu.Unlock()
	NewReaper(h.svc).Once(ctx)
	if st := state(); st != StatusFrozen {
		t.Fatalf("background commands, URL requests and a recording do not keep an unopened review's box awake: %s", st)
	}
	h.boxd.mu.Lock()
	stops := append([]string(nil), h.boxd.recordStops...)
	h.boxd.mu.Unlock()
	if len(stops) != 2 || stops[1] != "" {
		t.Fatalf("the recording started after the review is stopped and kept in the box: %q", stops)
	}
	if rv, err := h.store.GetWaitingReviewByBox(ctx, b.ID); err != nil || rv.Status != ReviewWaiting {
		t.Fatalf("freezing keeps the review waiting (opening it wakes the box): %+v %v", rv, err)
	}
}

// REVIEW_FREEZE_AFTER_MIN 0: a hand-over does not change the idle rules; background commands still keep it up to backgroundBusy.
func TestReviewFreezeOffKeepsTheUsualGraceAgainstPostgres(t *testing.T) {
	h, b := reviewFreezeHarness(t, "tenant-review-freeze-off", 5102)
	ctx := context.Background()
	h.svc.reviewFreezeAfter = 0
	h.boxd.mu.Lock()
	h.boxd.screenInUse = true
	h.boxd.mu.Unlock()
	if _, err := h.svc.RequestReview(ctx, b, "記帳 App 可以新增一筆了", reviewBox); err != nil {
		t.Fatal(err)
	}
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '10 minutes' WHERE id = $1`, b.ID)
	h.sql(`UPDATE reviews SET created_at = now() - interval '10 minutes' WHERE box_id = $1`, b.ID)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusReady {
		t.Fatalf("with the review rule off the usual grace applies: %s", st)
	}
	got, _ := h.store.Get(ctx, b.ID)
	if out := h.svc.freezeOutlook(ctx, got, &Health{Procs: ProcSummary{Running: 1, Total: 1}}); out == nil || out.Review != nil {
		t.Fatalf("no review rule in freeze when it is off: %+v", out)
	}
}
