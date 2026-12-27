package boxes

import (
	"context"
	"errors"
	"time"
)

// wake_ahead.go — when the person opens the ParallelPreview app, the frozen boxes at the front of the review queue
// are woken ahead, so opening one goes straight to testing instead of a loading screen; only the first two, and
// without touching the last-used time.
//   - When the app opens, returns to the foreground or returns to the list, it calls POST /v1/boxes/:id/wake-ahead
//     (rest.go wakeAheadBox) for the first two frozen boxes waiting for review.
//   - Only boxes waiting for this account's review (a waiting review) are woken, at most wakeAheadMax per account
//     within wakeAheadFor; boxes already awake are left alone.
//   - Not counted as use: last_used_at stays, no person-watching or review-opened record. Reclaiming counts from
//     the freeze before the wake-ahead (kept_frozen_at, migration 107), so a box woken ahead and refrozen over and
//     over because the person often opens the app is still reclaimed on its original schedule.
//   - Within wakeAheadFor the reaper does not freeze it, and its frozen phone comes back with it; if the person
//     does not open it, it freezes again as usual (the post-review freeze rules).
//   - When the person opens it (the app's /wake, the takeover or review screen connection, opening the URL in a
//     browser) or the AI uses it again, one use is recorded, the same as waking any frozen box.

// wakeAheadFor is how long after a wake-ahead the reaper will not freeze the box. Opening the app to tapping into a
// review usually takes seconds to a couple of minutes; it matches personSeenFor, so a brief screen lock still finds it awake.
const wakeAheadFor = 10 * time.Minute

// wakeAheadMax is the most boxes one account may have woken ahead at once (the app only wakes the first two in
// the review queue; an old or broken app cannot wake more).
const wakeAheadMax = 2

type wakeAheadKey struct{}

// withWakeAhead marks this thaw as a wake-ahead, so Store.transition does not record a use.
func withWakeAhead(ctx context.Context) context.Context {
	return context.WithValue(ctx, wakeAheadKey{}, true)
}

func wakingAhead(ctx context.Context) bool {
	v, _ := ctx.Value(wakeAheadKey{}).(bool)
	return v
}

// wokenAhead reports that the box was woken ahead, has not been used yet, and is still within its awake-and-waiting
// window (WokenAheadUntil: wakeAheadFor for a wake-ahead, that round's hold_until for waking all boxes).
func wokenAhead(b *Box, now time.Time) bool {
	return b.WokenAheadUntil != nil && now.Before(*b.WokenAheadUntil)
}

// WakeAhead wakes ahead a frozen box waiting for the person's review (see the file header): like the person
// opening it, it passes the credit gate, brings its phone back and restores a missing review phone, but records no use.
// An awake box is returned as is; an ended box gets 409 (the app shows it as ended from the list), a box with no
// waiting review gets 409, and an account that already has wakeAheadMax woken ahead gets 429.
// Detached from the caller and bounded by thawClaimTTL: if the app's request goes away, the thaw still finishes.
func (s *Service) WakeAhead(ctx context.Context, b *Box) (*Box, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), thawClaimTTL)
	defer cancel()
	if !Active(b.Status) {
		return nil, userErr(409, "box %s has ended", b.ID)
	}
	if _, err := s.store.GetWaitingReviewByBox(ctx, b.ID); errors.Is(err, ErrNotFound) {
		return nil, userErr(409, "box %s has no review waiting; only boxes waiting for the person's review are woken ahead", b.ID)
	} else if err != nil {
		return nil, err
	}
	if !b.Asleep() {
		return b, nil
	}
	n, err := s.store.CountWokenAhead(ctx, b.TenantID, b.ID, wakeAheadFor)
	if err != nil {
		return nil, err
	}
	if n >= wakeAheadMax {
		return nil, userErr(429, "%d boxes of this account were already woken ahead in the last %s; box %s stays frozen until it is opened", n, humanDuration(wakeAheadFor), b.ID)
	}
	s.wantReviewPhones(ctx, b)
	fresh, err := s.thawShared(withWakeAhead(ctx), b)
	if err != nil {
		return nil, err
	}
	s.maybeRestoreReviewPhone(ctx, fresh)
	return fresh, nil
}
