package boxes

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// wake_ahead_test.go — when the person opens the app, the frozen boxes at the top of Ready for you are woken ahead; tested
// against a real Postgres (skipped without TEST_POSTGRES_URI):
//   - Waking ahead is not use: last_used_at stays, no person-watching is recorded, the review is not marked opened; the reaper does not freeze it within wakeAheadFor, and sandbox_status says so.
//   - If nobody opens it, it freezes again as usual; reclaiming counts from the freeze before the wake-ahead, however many times it is woken ahead, so frequently opening the app never keeps it forever.
//   - When the person opens it (the app's /wake) or the AI uses it again, one use is recorded like waking any frozen box, and reclaiming is recomputed from that use.
//   - Only boxes waiting for this account's review are woken, at most two per account; awake ones are untouched; stopped boxes and share links are refused.

// aheadHarness opens n microVM boxes with the production idle defaults (freeze after 20 minutes, 5 minutes after a review, frozen boxes kept 24 hours).
func aheadHarness(t *testing.T, tenantID string, gh int64, n int) (*harness, string, []*Box) {
	t.Helper()
	h := newHarness(t)
	ctx := context.Background()
	useMicroVM(t, h)
	tenant, key := seedTenant(t, h.pool, tenantID, PlanFree, gh)
	bindMember(t, h, tenant.TenantID)
	h.svc.freezeAfter, h.svc.reviewFreezeAfter, h.svc.frozenRetention = 20*time.Minute, 5*time.Minute, 24*time.Hour
	var list []*Box
	for range n {
		b, err := h.svc.Start(ctx, tenant, StartRequest{})
		if err != nil || b.PlacementKind != PlacementMicroVM {
			t.Fatalf("microVM box: %v %+v", err, b)
		}
		list = append(list, b)
	}
	return h, key, list
}

// frozenWaitingReview hands over a web review, with the review and last use 3 hours ago and the box frozen 2 hours ago.
func frozenWaitingReview(t *testing.T, h *harness, b *Box) *Review {
	t.Helper()
	ctx := context.Background()
	if _, err := h.store.InsertReview(ctx, &Review{ID: NewID(), BoxID: b.ID, TenantID: b.TenantID, What: "記帳 App 可以新增一筆了"}); err != nil {
		t.Fatal(err)
	}
	r, err := h.store.GetWaitingReviewByBox(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	h.sql(`UPDATE reviews SET created_at = now() - interval '3 hours' WHERE id = $1`, r.ID)
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '3 hours', frozen_at = now() - interval '2 hours' WHERE id = $1`, b.ID)
	return r
}

func (h *harness) wakeAhead(key string, b *Box) (int, string) {
	h.t.Helper()
	return h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/wake-ahead", key, nil, nil)
}

func near(at *time.Time, want time.Time) bool {
	return at != nil && at.Sub(want).Abs() < time.Minute
}

func TestWakeAheadIsNotAUseAndKeepsTheReclaimTimeAgainstPostgres(t *testing.T) {
	h, key, list := aheadHarness(t, "tenant-wake-ahead", 5301, 1)
	b := list[0]
	ctx := context.Background()
	r := frozenWaitingReview(t, h, b)
	frozen, _ := h.store.Get(ctx, b.ID)
	lastUsed, firstFrozen := *frozen.LastUsedAt, *frozen.FrozenAt
	wantStop := firstFrozen.Add(24 * time.Hour)
	if at := h.svc.StopsAt(frozen); at.Sub(wantStop).Abs() > time.Minute {
		t.Fatalf("frozen box stops 24 hours after it froze: %v, want %v", at, wantStop)
	}

	if code, body := h.wakeAhead(key, b); code != http.StatusOK || !strings.Contains(body, `"status":"ready"`) {
		t.Fatalf("wake ahead a frozen box waiting for review: %d %s", code, body)
	}
	got, _ := h.store.Get(ctx, b.ID)
	if got.Status != StatusReady || !near(got.LastUsedAt, lastUsed) {
		t.Fatalf("woken ahead without counting a use: status=%s last used %v (was %v)", got.Status, got.LastUsedAt, lastUsed)
	}
	if got.PersonSeenAt != nil || !near(got.WokenAheadAt, time.Now()) || !near(got.WokenAheadUntil, time.Now().Add(wakeAheadFor)) || !near(got.KeptFrozenAt, firstFrozen) {
		t.Fatalf("woken ahead: person=%v ahead=%v until=%v kept=%v", got.PersonSeenAt, got.WokenAheadAt, got.WokenAheadUntil, got.KeptFrozenAt)
	}
	if rv, _ := h.store.GetReview(ctx, b.TenantID, b.ID, r.ID); rv.OpenedAt != nil {
		t.Fatalf("waking ahead is not the person opening the review: %+v", rv)
	}
	if at := h.svc.StopsAt(got); at.Sub(wantStop).Abs() > time.Minute {
		t.Fatalf("waking ahead must not move the reclaim time: %v, want %v", at, wantStop)
	}
	found := false
	for _, fb := range h.svc.freezeOutlook(ctx, got, nil).BlockedBy {
		found = found || (fb.Reason == "woken_ahead" && fb.Until != "")
	}
	if !found {
		t.Fatal("sandbox_status freeze must say the box was woken ahead and until when")
	}
	// The post-review freeze time has long passed, yet it stays unfrozen during the wake-ahead
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusReady {
		t.Fatalf("a box woken ahead stays awake for wakeAheadFor: %s", st)
	}

	// The person never opens it: after wakeAheadFor it freezes again as usual, and reclaiming counts from the first freeze
	h.sql(`UPDATE boxes SET woken_ahead_at = now() - interval '11 minutes', woken_ahead_until = now() - interval '1 minute' WHERE id = $1`, b.ID)
	NewReaper(h.svc).Once(ctx)
	got, _ = h.store.Get(ctx, b.ID)
	if got.Status != StatusFrozen || got.WokenAheadAt != nil || got.WokenAheadUntil != nil || !near(got.KeptFrozenAt, firstFrozen) || !near(got.LastUsedAt, lastUsed) {
		t.Fatalf("refrozen: status=%s ahead=%v until=%v kept=%v last used %v", got.Status, got.WokenAheadAt, got.WokenAheadUntil, got.KeptFrozenAt, got.LastUsedAt)
	}
	if got.FrozenAt == nil || time.Since(*got.FrozenAt) > time.Minute {
		t.Fatalf("frozen_at is still this freeze (metering and exports read it): %v", got.FrozenAt)
	}
	if at := h.svc.StopsAt(got); at.Sub(wantStop).Abs() > time.Minute {
		t.Fatalf("refrozen after waking ahead, the box still stops at the first freeze's time: %v, want %v", at, wantStop)
	}

	// Opening the app again still keeps the first freeze time
	if code, body := h.wakeAhead(key, b); code != http.StatusOK {
		t.Fatalf("wake ahead again: %d %s", code, body)
	}
	if got, _ = h.store.Get(ctx, b.ID); got.Status != StatusReady || !near(got.KeptFrozenAt, firstFrozen) {
		t.Fatalf("waking ahead twice keeps the first freeze: status=%s kept=%v", got.Status, got.KeptFrozenAt)
	}

	// The person opens it: one use is recorded like waking a frozen box, the wake-ahead ends, and reclaiming is recomputed from this use
	if code, body := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/wake", key, []byte(`{"presence":true}`), nil); code != http.StatusOK {
		t.Fatalf("the person opens it: %d %s", code, body)
	}
	got, _ = h.store.Get(ctx, b.ID)
	if !near(got.LastUsedAt, time.Now()) || got.WokenAheadAt != nil || got.WokenAheadUntil != nil || got.KeptFrozenAt != nil || got.PersonSeenAt == nil {
		t.Fatalf("opened after waking ahead: last used %v ahead=%v until=%v kept=%v person=%v", got.LastUsedAt, got.WokenAheadAt, got.WokenAheadUntil, got.KeptFrozenAt, got.PersonSeenAt)
	}
	if rv, _ := h.store.GetReview(ctx, b.TenantID, b.ID, r.ID); rv.OpenedAt == nil || rv.OpenedVia != ReviewOpenedApp {
		t.Fatalf("opening it marks the review opened: %+v", rv)
	}
	if at := h.svc.StopsAt(got); at.Before(time.Now().Add(24 * time.Hour)) {
		t.Fatalf("after the person used it, the reclaim time counts from that use: %v", at)
	}
}

// The AI using it again (a tool call records use) also ends the wake-ahead.
func TestToolCallAfterWakeAheadCountsAsUseAgainstPostgres(t *testing.T) {
	h, key, list := aheadHarness(t, "tenant-wake-ahead-ai", 5302, 1)
	b := list[0]
	ctx := context.Background()
	frozenWaitingReview(t, h, b)
	if code, body := h.wakeAhead(key, b); code != http.StatusOK {
		t.Fatalf("wake ahead: %d %s", code, body)
	}
	if ok, err := h.store.BeginUse(ctx, b.ID, true); err != nil || !ok {
		t.Fatalf("tool call on the woken box: %v %v", ok, err)
	}
	got, _ := h.store.Get(ctx, b.ID)
	if !near(got.LastUsedAt, time.Now()) || got.WokenAheadAt != nil || got.KeptFrozenAt != nil {
		t.Fatalf("a tool call is a use: last used %v ahead=%v kept=%v", got.LastUsedAt, got.WokenAheadAt, got.KeptFrozenAt)
	}
}

func TestWakeAheadOnlyWakesTwoBoxesWaitingForReviewAgainstPostgres(t *testing.T) {
	h, key, list := aheadHarness(t, "tenant-wake-ahead-few", 5303, 4)
	ctx := context.Background()
	state := func(b *Box) string {
		st, _ := h.boxState(b.ID)
		return st
	}
	// A frozen box not waiting for review is not woken
	plain := list[3]
	if err := h.svc.Freeze(ctx, plain); err != nil {
		t.Fatal(err)
	}
	if code, body := h.wakeAhead(key, plain); code != http.StatusConflict || state(plain) != StatusFrozen {
		t.Fatalf("a box with no review waiting stays frozen: %d %s %s", code, body, state(plain))
	}
	// A share link cannot wake ahead (a fresh review with a valid link; this route is not on the share link's allowed list)
	if _, err := h.store.InsertReview(ctx, &Review{ID: NewID(), BoxID: list[0].ID, TenantID: list[0].TenantID, What: "剛交的"}); err != nil {
		t.Fatal(err)
	}
	r0, _ := h.store.GetWaitingReviewByBox(ctx, list[0].ID)
	link := h.svc.ReviewAccessToken(list[0], r0)
	if err := h.svc.Freeze(ctx, list[0]); err != nil {
		t.Fatal(err)
	}
	if code, body := h.wakeAhead(link, list[0]); code != http.StatusForbidden || state(list[0]) != StatusFrozen {
		t.Fatalf("a share link cannot wake ahead: %d %s %s", code, body, state(list[0]))
	}
	frozenWaitingReview(t, h, list[1])
	frozenWaitingReview(t, h, list[2])
	for _, b := range list[:2] {
		if code, body := h.wakeAhead(key, b); code != http.StatusOK || state(b) != StatusReady {
			t.Fatalf("wake ahead %s: %d %s %s", b.ID, code, body, state(b))
		}
	}
	// The third: two are already woken ahead, so it stays frozen
	if code, body := h.wakeAhead(key, list[2]); code != http.StatusTooManyRequests || state(list[2]) != StatusFrozen {
		t.Fatalf("a third box stays frozen: %d %s %s", code, body, state(list[2]))
	}
	// The person opens the first (now used): only one is woken ahead, so the third can be woken
	if code, body := h.call(h.rest, http.MethodPost, "/v1/boxes/"+list[0].ID+"/wake", key, []byte(`{"presence":true}`), nil); code != http.StatusOK {
		t.Fatalf("open the first: %d %s", code, body)
	}
	if code, body := h.wakeAhead(key, list[2]); code != http.StatusOK || state(list[2]) != StatusReady {
		t.Fatalf("after the person opened one, the next can be woken ahead: %d %s %s", code, body, state(list[2]))
	}
	// An awake box is returned as-is, without extending its awake time
	if code, body := h.wakeAhead(key, list[0]); code != http.StatusOK {
		t.Fatalf("wake ahead an awake box: %d %s", code, body)
	}
	if got, _ := h.store.Get(ctx, list[0].ID); got.WokenAheadAt != nil {
		t.Fatalf("an awake box is not woken ahead: %v", got.WokenAheadAt)
	}
	// A stopped box: 409, and the app says it ended per the list
	h.sql(`UPDATE boxes SET status = 'terminated' WHERE id = $1`, list[1].ID)
	if code, body := h.wakeAhead(key, list[1]); code != http.StatusConflict {
		t.Fatalf("an ended box: %d %s", code, body)
	}
}
