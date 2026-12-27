package boxes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"
)

// review_wake.go — "Wake all boxes" on the review list: when many boxes are waiting for the person, wake them all at once,
// bring each to a state where it can be reviewed, and send a push when done.
//   - The person taps "Wake all boxes" in the app's review list: POST /v1/reviews/wake (rest.go startReviewWake). The boxes waiting for
//     the account at that moment (WaitingForPerson: handoffs and takeover requests, the same list and order as the review row) are recorded
//     as this round (review_wake_rounds; one account keeps only its latest round). If the previous round is still running, it is returned instead.
//   - ReviewWaker on the leader advances one step every reviewWakeEvery: frozen boxes are woken ahead and thawed (not counted as usage, same path
//     as wake_ahead.go), archived ones are restored from the cold snapshot (counted as one use, like the person opening it), and phones are
//     reattached; at most reviewWakeParallel at once, and boxes the hosts cannot fit are retried next step (the wait is recorded, the host pool scales on it).
//   - Once awake, check whether it can be reviewed on tap (reviewReady): for a web handoff, first probe the handoff page's port inside the box;
//     if it answers, cold-open it once the same way the handoff card shot does (reviewShotWaitFor), and it is ready only with no load error.
//     For screen handoffs and takeover requests, the phones frozen with the box must be reattached. These are control's own actions:
//     not usage, not recorded, not AI steps.
//   - Once every box has a result (ready, could not wake, closed by the person or the AI), send one push (ReviewWakePush): when all are ready it says
//     "All boxes are ready / You can start reviewing".
//   - Ready boxes stay awake for the person until the round's hold_until (boxes.woken_ahead_until; the reaper does not freeze them before then):
//     reviewWakeHold after the round finishes, and each time the person opens one of them in the app (checking in every minute) it extends
//     reviewWakeHold from then, so they do not freeze while being reviewed one by one; if nobody comes they freeze as usual, and reclaim time is unchanged.
//   - The person taps "Stop" in the app: POST /v1/reviews/wake/stop (rest.go stopReviewWake). The round ends there without a push: boxes not yet
//     woken are not woken, ready ones stay awake as if the round finished, other woken ones freeze as usual (releaseRound); wakes and page checks
//     still in flight when it stopped no longer hold their boxes.
//   - The "n/total" on the app's button follows Progress: total counts only boxes in this round the person still has to review, and shrinks as
//     boxes are stopped, reviewed or closed midway.

const (
	// reviewWakeEvery: how often to advance a step. Thawing takes seconds and restoring from archive a minute or two; after tapping, the person should see boxes wake one by one quickly.
	reviewWakeEvery = 5 * time.Second
	// reviewWakeParallel: max boxes handled at once per round (waking and page checks both count). Waking all at once would overwhelm the hosts and pull every cold snapshot from S3 together.
	reviewWakeParallel = 4
	// reviewWakeHold: how long ready boxes stay awake for the person after the round finishes, and after the person last opens one of them in the app.
	reviewWakeHold = 30 * time.Minute
	// reviewWakeLimit: the longest a round runs; boxes still not ready, or whose handoff page still does not open, count as timed out and the push goes out anyway.
	reviewWakeLimit = 20 * time.Minute
	// reviewWakeRecheck: minimum gap between two handoff page checks of the same box (after an archive restore, background commands rerun and the page takes a while to come up).
	reviewWakeRecheck = 15 * time.Second
	// reviewWakeRetry: how long to wait before waking again after an error (other than no host room or credits running out).
	reviewWakeRetry = 30 * time.Second
)

// Why a box could not be woken or no longer needs waking (values of review_wake_rounds.failed).
const (
	ReviewWakeStopped = "stopped" // box stopped or closed
	ReviewWakeClosed  = "closed"  // since the round started the handoff was closed, the AI handed over a new version, or the takeover ended: no longer waiting
	ReviewWakeCredits = "credits" // out of credits, cannot wake
	ReviewWakeTimeout = "timeout" // not ready, or handoff page not opening, within reviewWakeLimit
)

// ReviewWakeRound is one wake round of an account (a review_wake_rounds row).
type ReviewWakeRound struct {
	TenantID string
	ID       string
	// BoxIDs are the boxes waiting for the person at the moment of tapping, newest first.
	BoxIDs []string
	// Ready are boxes awake and reviewable on tap; Failed maps box id to why it could not be woken or no longer needs waking (ReviewWakeStopped…).
	Ready      []string
	Failed     map[string]string
	StartedAt  time.Time
	DoneAt     *time.Time
	NotifiedAt *time.Time
	// HoldUntil is how long ready boxes stay awake for the person (boxes.woken_ahead_until is written from it).
	HoldUntil time.Time
}

// Pending are the boxes with no result yet, in BoxIDs order.
func (r *ReviewWakeRound) Pending() []string {
	out := []string{}
	for _, id := range r.BoxIDs {
		if _, failed := r.Failed[id]; !failed && !slices.Contains(r.Ready, id) {
			out = append(out, id)
		}
	}
	return out
}

// Counts returns how many are ready and how many could not be woken; stopped and no-longer-waiting boxes are not counted (the push only covers what the person still has to review).
func (r *ReviewWakeRound) Counts() (ready, failed int) {
	for _, why := range r.Failed {
		if why != ReviewWakeStopped && why != ReviewWakeClosed {
			failed++
		}
	}
	return len(r.Ready), failed
}

// Progress is the "n/total" on the app's button: total is the boxes in this round the person still has to review (stopped and no-longer-waiting excluded); n is those with a result (ready or could not wake).
func (r *ReviewWakeRound) Progress() (done, total int) {
	ready, failed := r.Counts()
	return ready + failed, len(r.BoxIDs) - (len(r.Failed) - failed)
}

const reviewWakeCols = `tenant_id, id, box_ids, ready_box_ids, failed, started_at, done_at, notified_at, hold_until`

func scanReviewWake(row interface{ Scan(...any) error }) (*ReviewWakeRound, error) {
	var r ReviewWakeRound
	var failed []byte
	var done, notified sql.NullTime
	err := row.Scan(&r.TenantID, &r.ID, pq.Array(&r.BoxIDs), pq.Array(&r.Ready), &failed, &r.StartedAt, &done, &notified, &r.HoldUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.Failed = map[string]string{}
	if len(failed) > 0 {
		if err := json.Unmarshal(failed, &r.Failed); err != nil {
			return nil, fmt.Errorf("review wake %s failed: %w", r.ID, err)
		}
	}
	if r.BoxIDs == nil {
		r.BoxIDs = []string{}
	}
	if r.Ready == nil {
		r.Ready = []string{}
	}
	r.DoneAt, r.NotifiedAt = nullTime(done), nullTime(notified)
	return &r, nil
}

// StartReviewWake records a new round for the account; if the previous round is still running (not done and not past reviewWakeLimit), it is left alone and returned with started false.
func (s *Store) StartReviewWake(ctx context.Context, tenantID, id string, boxIDs []string, hold time.Time) (*ReviewWakeRound, bool, error) {
	r, err := scanReviewWake(s.db.QueryRowContext(ctx, `INSERT INTO review_wake_rounds (tenant_id, id, box_ids, hold_until) VALUES ($1, $2, $3, $4)
		ON CONFLICT (tenant_id) DO UPDATE SET id = EXCLUDED.id, box_ids = EXCLUDED.box_ids, ready_box_ids = '{}', failed = '{}'::jsonb,
			started_at = now(), done_at = NULL, notified_at = NULL, hold_until = EXCLUDED.hold_until
		WHERE review_wake_rounds.done_at IS NOT NULL OR review_wake_rounds.started_at < now() - $5::interval
		RETURNING `+reviewWakeCols, tenantID, id, pq.Array(boxIDs), hold, (reviewWakeLimit + time.Minute).String()))
	if errors.Is(err, ErrNotFound) {
		cur, err := s.GetReviewWake(ctx, tenantID)
		return cur, false, err
	}
	return r, err == nil, err
}

// GetReviewWake is the account's latest round; ErrNotFound if it never started one.
func (s *Store) GetReviewWake(ctx context.Context, tenantID string) (*ReviewWakeRound, error) {
	return scanReviewWake(s.db.QueryRowContext(ctx, `SELECT `+reviewWakeCols+` FROM review_wake_rounds WHERE tenant_id = $1`, tenantID))
}

// OpenReviewWakes are all rounds not yet done, earliest first.
func (s *Store) OpenReviewWakes(ctx context.Context) ([]*ReviewWakeRound, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+reviewWakeCols+` FROM review_wake_rounds WHERE done_at IS NULL ORDER BY started_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ReviewWakeRound
	for rows.Next() {
		r, err := scanReviewWake(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReviewWakeReady records that one box of the round is ready; boxes that already have a result are left alone.
func (s *Store) ReviewWakeReady(ctx context.Context, tenantID, roundID, boxID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE review_wake_rounds SET ready_box_ids = array_append(ready_box_ids, $3)
		WHERE tenant_id = $1 AND id = $2 AND done_at IS NULL AND NOT ($3 = ANY(ready_box_ids)) AND NOT failed ? $3`, tenantID, roundID, boxID)
	return err
}

// ReviewWakeFailed records that one box of the round could not be woken or no longer needs waking (why is ReviewWakeStopped…); boxes that already have a result are left alone.
func (s *Store) ReviewWakeFailed(ctx context.Context, tenantID, roundID, boxID, why string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE review_wake_rounds SET failed = failed || jsonb_build_object($3::text, $4::text)
		WHERE tenant_id = $1 AND id = $2 AND done_at IS NULL AND NOT ($3 = ANY(ready_box_ids)) AND NOT failed ? $3`, tenantID, roundID, boxID, why)
	return err
}

// FinishReviewWake closes the round: records the finish time and keeps ready boxes awake until hold. Returns finished false if already closed (so a leader change does not push twice).
func (s *Store) FinishReviewWake(ctx context.Context, tenantID, roundID string, hold time.Time) (*ReviewWakeRound, bool, error) {
	r, err := scanReviewWake(s.db.QueryRowContext(ctx, `UPDATE review_wake_rounds SET done_at = now(), hold_until = $3
		WHERE tenant_id = $1 AND id = $2 AND done_at IS NULL RETURNING `+reviewWakeCols, tenantID, roundID, hold))
	if errors.Is(err, ErrNotFound) {
		return nil, false, nil
	}
	return r, err == nil, err
}

// StopReviewWake: the person stops the account's running round. Records the finish time, marks the push as sent too (stopped rounds do not push),
// and keeps ready boxes awake until hold. ErrNotFound if no round is running.
func (s *Store) StopReviewWake(ctx context.Context, tenantID string, hold time.Time) (*ReviewWakeRound, error) {
	return scanReviewWake(s.db.QueryRowContext(ctx, `UPDATE review_wake_rounds SET done_at = now(), notified_at = now(), hold_until = $2
		WHERE tenant_id = $1 AND done_at IS NULL RETURNING `+reviewWakeCols, tenantID, hold))
}

// MarkReviewWakeNotified records that the round's push went out; false means it was already sent.
func (s *Store) MarkReviewWakeNotified(ctx context.Context, tenantID, roundID string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE review_wake_rounds SET notified_at = now() WHERE tenant_id = $1 AND id = $2 AND notified_at IS NULL`, tenantID, roundID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ExtendReviewWake: the person has boxID open in the app (checking in every minute) and it belongs to the account's round still holding boxes awake: that round holds until at least until. ErrNotFound otherwise.
func (s *Store) ExtendReviewWake(ctx context.Context, tenantID, boxID string, until time.Time) (*ReviewWakeRound, error) {
	return scanReviewWake(s.db.QueryRowContext(ctx, `UPDATE review_wake_rounds SET hold_until = GREATEST(hold_until, $3)
		WHERE tenant_id = $1 AND $2 = ANY(box_ids) AND hold_until > now() RETURNING `+reviewWakeCols, tenantID, boxID, until))
}

// HoldWokenBox keeps a box just made ready in this round awake until until (the reaper does not freeze it before then, wokenAhead); not held if the round is already done or stopped.
func (s *Store) HoldWokenBox(ctx context.Context, r *ReviewWakeRound, id string, until time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET woken_ahead_until = $2 WHERE id = $1 AND status IN ('ready', 'takeover')
		AND EXISTS (SELECT 1 FROM review_wake_rounds WHERE tenant_id = $3 AND id = $4 AND done_at IS NULL)`, id, until, r.TenantID, r.ID)
	return err
}

// Rehold replaces the hold time of boxes still held awake and not yet used; with extend it only moves later.
func (s *Store) Rehold(ctx context.Context, ids []string, until time.Time, extend bool) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET woken_ahead_until = CASE WHEN $3 THEN GREATEST(woken_ahead_until, $2) ELSE $2 END
		WHERE id = ANY($1) AND woken_ahead_until IS NOT NULL AND status IN ('ready', 'takeover')`, pq.Array(ids), until, extend)
	return err
}

// ReviewWakeView is a round as the app sees it (the round of POST and GET /v1/reviews/wake).
type ReviewWakeView struct {
	ID string `json:"id"`
	// Boxes are this round's boxes, Ready are awake, Failed maps boxes that could not be woken or no longer need waking to the reason (stopped, closed, credits, timeout).
	Boxes  []string          `json:"boxes"`
	Ready  []string          `json:"ready"`
	Failed map[string]string `json:"failed"`
	// Done and Total are the "n/total" on the button (ReviewWakeRound.Progress).
	Done      int    `json:"done"`
	Total     int    `json:"total"`
	StartedAt string `json:"startedAt"`
	// DoneAt is when every box had a result and the push went out; empty while running.
	DoneAt string `json:"doneAt,omitempty"`
	// HoldUntil is how long ready boxes stay awake for the person.
	HoldUntil string `json:"holdUntil"`
}

func reviewWakeView(r *ReviewWakeRound) *ReviewWakeView {
	v := &ReviewWakeView{ID: r.ID, Boxes: r.BoxIDs, Ready: r.Ready, Failed: r.Failed,
		StartedAt: r.StartedAt.UTC().Format(time.RFC3339), HoldUntil: r.HoldUntil.UTC().Format(time.RFC3339)}
	v.Done, v.Total = r.Progress()
	if r.DoneAt != nil {
		v.DoneAt = r.DoneAt.UTC().Format(time.RFC3339)
	}
	return v
}

// StartReviewWake starts waking every box of the account that is waiting for the person (see file header) and returns the round; if the previous round is still running it returns that one. 409 if no box is waiting.
func (s *Service) StartReviewWake(ctx context.Context, tenantID string) (*ReviewWakeView, error) {
	list, err := s.WaitingForPerson(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, it := range list.Items {
		if it.Type == "box" {
			ids = append(ids, it.BoxID)
		}
	}
	if len(ids) == 0 {
		return nil, userErr(409, "no boxes are waiting for you")
	}
	// While running, ready boxes stay awake until reviewWakeHold after the round's latest possible finish; on finish it is recalculated from the actual finish time
	r, started, err := s.store.StartReviewWake(ctx, tenantID, NewID(), ids, s.clock().Add(reviewWakeLimit+reviewWakeHold))
	if err != nil {
		return nil, err
	}
	if started {
		log.Printf("[review-wake] started tenant=%s round=%s boxes=%d", tenantID, r.ID, len(r.BoxIDs))
	}
	return reviewWakeView(r), nil
}

// StopReviewWake stops the account's running round (see file header) and returns it; a finished round is returned as is, nil if it never started one.
func (s *Service) StopReviewWake(ctx context.Context, tenantID string) (*ReviewWakeView, error) {
	r, err := s.store.StopReviewWake(ctx, tenantID, s.clock().Add(reviewWakeHold))
	if errors.Is(err, ErrNotFound) {
		return s.ReviewWakeStatus(ctx, tenantID)
	}
	if err != nil {
		return nil, err
	}
	s.releaseRound(ctx, r)
	done, total := r.Progress()
	log.Printf("[review-wake] stopped tenant=%s round=%s done=%d/%d after %s", tenantID, r.ID, done, total, r.DoneAt.Sub(r.StartedAt).Round(time.Second))
	return reviewWakeView(r), nil
}

// releaseRound: when a round finishes or is stopped, ready boxes stay awake until the round's hold_until; other woken boxes (timed out, no longer waiting, not ready when stopped) are no longer held and freeze as usual.
func (s *Service) releaseRound(ctx context.Context, r *ReviewWakeRound) {
	if err := s.store.Rehold(ctx, r.Ready, r.HoldUntil, false); err != nil {
		log.Printf("[review-wake] round %s: keep the ready boxes awake: %v", r.ID, err)
	}
	notReady := []string{}
	for _, id := range r.BoxIDs {
		if !slices.Contains(r.Ready, id) {
			notReady = append(notReady, id)
		}
	}
	if err := s.store.Rehold(ctx, notReady, s.clock(), false); err != nil {
		log.Printf("[review-wake] round %s: let the boxes that did not get ready freeze: %v", r.ID, err)
	}
}

// ReviewWakeStatus is the account's latest round; nil if it never started one.
func (s *Service) ReviewWakeStatus(ctx context.Context, tenantID string) (*ReviewWakeView, error) {
	r, err := s.store.GetReviewWake(ctx, tenantID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return reviewWakeView(r), nil
}

// extendReviewWake: the person has one of this round's boxes open in the app (checking in via POST /v1/boxes/:id/wake): the round's ready, not-yet-used boxes stay awake another reviewWakeHold from now.
func (s *Service) extendReviewWake(ctx context.Context, b *Box) {
	r, err := s.store.ExtendReviewWake(ctx, b.TenantID, b.ID, s.clock().Add(reviewWakeHold))
	if errors.Is(err, ErrNotFound) {
		return
	}
	if err == nil {
		err = s.store.Rehold(ctx, r.Ready, r.HoldUntil, true)
	}
	if err != nil {
		log.Printf("[review-wake] keep the boxes of tenant %s awake while %s is open: %v", b.TenantID, b.ID, err)
	}
}

// wakeForRound wakes one box of the round: frozen ones are woken ahead and thawed (not usage), archived ones are restored from the cold snapshot (like the person opening it), phones come back with it, and a missing handoff phone is replaced.
func (s *Service) wakeForRound(ctx context.Context, b *Box) (*Box, error) {
	s.wantReviewPhones(ctx, b)
	var fresh *Box
	var err error
	if b.Archived() || b.RestoringCold() {
		fresh, err = s.restoreCold(ctx, b)
	} else {
		fresh, err = s.thawShared(withWakeAhead(ctx), b)
	}
	if err != nil {
		return nil, err
	}
	s.maybeRestoreReviewPhone(ctx, fresh)
	return fresh, nil
}

// reviewReady checks whether an awake box is reviewable on tap (see file header): phones frozen with it are reattached; for a web handoff, the page answers inside the box and cold-opens with no load error.
// When not yet, why is the reason (for the log); empty means still waiting (phones still coming back).
func (s *Service) reviewReady(ctx context.Context, b *Box, kind string) (ok bool, why string) {
	p, err := s.WakeProgress(ctx, b.ID)
	if err != nil {
		return false, err.Error()
	}
	if !p.Awake() {
		return false, ""
	}
	if kind != WaitingReview {
		return true, ""
	}
	r, err := s.store.GetWaitingReviewByBox(ctx, b.ID)
	if err != nil {
		return false, "waiting review: " + err.Error()
	}
	if r.Screen || r.URL == "" {
		return true, ""
	}
	// Probe the handoff page's port inside the box first: after an archive restore background commands rerun, so no browser is opened until the program is up
	port, path, found := s.reviewPagePort(b, r.URL)
	if found {
		code, err := s.probePort(ctx, b, port, path)
		if err != nil {
			return false, "probe: " + err.Error()
		}
		if code < 200 || code >= 400 {
			return false, fmt.Sprintf("port %d answered %d", port, code)
		}
	}
	// Same as the handoff card shot: cold-open and wait for the page to render (older images have no waitFor; reachable is enough)
	if !slices.Contains(b.BoxdFeatures, FeatureShotWait) {
		return true, ""
	}
	sctx, cancel := context.WithTimeout(ctx, reviewShotMax)
	defer cancel()
	w, h := orientationSize(b.Orientation)
	shot, err := s.boxd.ShotWith(sctx, b, b.BoxToken, ShotRequest{Target: "url", URL: r.URL, Width: w, Height: h, WaitFor: reviewShotWaitFor})
	if err != nil {
		return false, "open the review page: " + err.Error()
	}
	if loadErr, _ := shot.Info["loadError"].(string); loadErr != "" {
		return false, "open the review page: " + loadErr
	}
	return true, ""
}

// reviewPagePort is the port and path of the handoff URL inside the box (the URL's host matched to a box service marked web); false if none matches.
func (s *Service) reviewPagePort(b *Box, pageURL string) (int, string, bool) {
	u, err := url.Parse(pageURL)
	if err != nil || u.Host == "" {
		return 0, "", false
	}
	views, _ := s.ServiceViews(b)
	for _, v := range views {
		if v.URL == "" {
			continue
		}
		if vu, err := url.Parse(v.URL); err == nil && strings.EqualFold(vu.Host, u.Host) {
			return v.Target(), u.RequestURI(), true
		}
	}
	return 0, "", false
}

// probePort requests http://127.0.0.1:<port><path> inside the box and returns the status code (redirects not followed: redirecting to the page under review still counts as answering); 0 if it cannot connect.
func (s *Service) probePort(ctx context.Context, b *Box, port int, path string) (int, error) {
	pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := "curl -s -o /dev/null -m 10 -w '%{http_code}' " + shq(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
	res, err := s.boxd.Exec(pctx, b, b.BoxToken, ExecRequest{Cmd: cmd, TimeoutSec: 15, ReadOnly: slices.Contains(b.BoxdFeatures, FeatureExecReadOnly)})
	if err != nil {
		return 0, err
	}
	code, _ := strconv.Atoi(strings.TrimSpace(res.Stdout))
	return code, nil
}

// ReviewWakePush pushes that the round is done: ready boxes are reviewable on tap, failed could not be woken (push.Notifier.ReviewsReady).
type ReviewWakePush func(ctx context.Context, tenantID string, ready, failed int)

// ReviewWaker is the background job that advances each wake round (runs on the leader).
type ReviewWaker struct {
	svc      *Service
	push     ReviewWakePush
	interval time.Duration
	mu       sync.Mutex
	// busy: boxes being woken or having their handoff page checked; looked: when the last page check started; retryAt: after a wake error, do not wake before this
	busy    map[string]bool
	looked  map[string]time.Time
	retryAt map[string]time.Time
	// working tracks wakes and page checks still running (Run waits for them on exit).
	working sync.WaitGroup
}

func NewReviewWaker(svc *Service, push ReviewWakePush) *ReviewWaker {
	return &ReviewWaker{svc: svc, push: push, interval: reviewWakeEvery, busy: map[string]bool{}, looked: map[string]time.Time{}, retryAt: map[string]time.Time{}}
}

func (w *ReviewWaker) Run(ctx context.Context) {
	t := time.NewTicker(w.interval)
	defer t.Stop()
	defer w.working.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.Once(ctx)
		}
	}
}

// Once advances every unfinished round by one step.
func (w *ReviewWaker) Once(ctx context.Context) {
	rounds, err := w.svc.store.OpenReviewWakes(ctx)
	if err != nil {
		log.Printf("[review-wake] list open rounds: %v", err)
		return
	}
	for _, r := range rounds {
		w.advance(ctx, r)
	}
}

func (w *ReviewWaker) isBusy(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.busy[id]
}

// claim marks the box as being handled; false if someone is already handling it.
func (w *ReviewWaker) claim(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.busy[id] {
		return false
	}
	w.busy[id] = true
	return true
}

// spawn wakes a box or checks its handoff page in the background (thawing, restoring from archive and cold-opening the page all take a while; they must not block other boxes or other accounts' rounds).
func (w *ReviewWaker) spawn(job func()) {
	w.working.Add(1)
	go func() {
		defer w.working.Done()
		job()
	}()
}

func (w *ReviewWaker) release(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.busy, id)
}

// advance moves the round one step: for boxes with no result, record a result first for those stopped, no longer waiting or timed out; wake or check the page of the rest by state; when all have results, finish and push.
func (w *ReviewWaker) advance(ctx context.Context, r *ReviewWakeRound) {
	now := w.svc.clock()
	overdue := now.Sub(r.StartedAt) >= reviewWakeLimit
	list, err := w.svc.WaitingForPerson(ctx, r.TenantID)
	if err != nil {
		log.Printf("[review-wake] round %s: list what is waiting: %v", r.ID, err)
		return
	}
	waiting := map[string]string{}
	for _, it := range list.Items {
		if it.Type == "box" {
			waiting[it.BoxID] = it.Waiting
		}
	}
	working := 0
	for _, id := range r.BoxIDs {
		if w.isBusy(id) {
			working++
		}
	}
	for _, id := range r.Pending() {
		if w.isBusy(id) {
			continue
		}
		b, err := w.svc.store.Get(ctx, id)
		kind, still := waiting[id]
		switch {
		case errors.Is(err, ErrNotFound) || err == nil && (Final(b.Status) && !b.Archived() || b.Status == StatusStopping):
			w.result(ctx, r, id, ReviewWakeStopped)
			continue
		case err != nil:
			log.Printf("[review-wake] round %s box %s: %v", r.ID, id, err)
			continue
		case !still:
			w.result(ctx, r, id, ReviewWakeClosed)
			continue
		case overdue:
			log.Printf("[review-wake] round %s box %s: not ready after %s (status %s)", r.ID, id, reviewWakeLimit, PublicStatus(b))
			w.result(ctx, r, id, ReviewWakeTimeout)
			continue
		case working >= reviewWakeParallel:
			continue
		}
		w.mu.Lock()
		retry, looked := w.retryAt[id], w.looked[id]
		w.mu.Unlock()
		switch {
		case b.Asleep() || b.Archived():
			if now.Before(retry) || !w.claim(id) {
				continue
			}
			working++
			w.spawn(func() { w.wake(r, b) })
		case Operable(b.Status):
			if now.Sub(looked) < reviewWakeRecheck || !w.claim(id) {
				continue
			}
			w.mu.Lock()
			w.looked[id] = now
			w.mu.Unlock()
			working++
			w.spawn(func() { w.look(r, b, kind) })
		}
		// Other states (claimed, halfway through a cold snapshot restore): wait for them to finish
	}
	fresh, err := w.svc.store.GetReviewWake(ctx, r.TenantID)
	if err != nil || fresh.ID != r.ID || fresh.DoneAt != nil || len(fresh.Pending()) > 0 {
		return
	}
	w.finish(ctx, fresh)
}

// result records that one box of the round could not be woken or no longer needs waking.
func (w *ReviewWaker) result(ctx context.Context, r *ReviewWakeRound, id, why string) {
	if err := w.svc.store.ReviewWakeFailed(ctx, r.TenantID, r.ID, id, why); err != nil {
		log.Printf("[review-wake] round %s box %s: record %s: %v", r.ID, id, why, err)
	}
}

// wake wakes one box. A wait for host room is recorded in wakeNoRoom and retried next step; out of credits is recorded as could not wake; other errors retry after reviewWakeRetry until timeout.
func (w *ReviewWaker) wake(r *ReviewWakeRound, b *Box) {
	defer w.release(b.ID)
	ctx, cancel := context.WithTimeout(context.Background(), thawClaimTTL)
	defer cancel()
	// Restoring from archive counts as one use: do not wake if the person just tapped Stop
	if cur, err := w.svc.store.GetReviewWake(ctx, r.TenantID); err != nil || cur.ID != r.ID || cur.DoneAt != nil {
		return
	}
	_, err := w.svc.wakeForRound(ctx, b)
	var we *ThawWaitError
	var ue *UserError
	switch {
	case err == nil:
		log.Printf("[review-wake] round %s box %s woke up", r.ID, b.ID)
		// Checking the handoff page takes a while (archive restores wait for programs to rerun): hold it awake until the round's hold_until so the reaper does not freeze it in between
		if err := w.svc.store.HoldWokenBox(ctx, r, b.ID, r.HoldUntil); err != nil {
			log.Printf("[review-wake] round %s box %s: keep it awake: %v", r.ID, b.ID, err)
		}
	case errors.As(err, &we):
	case errors.As(err, &ue) && ue.Status == 402:
		w.result(ctx, r, b.ID, ReviewWakeCredits)
	default:
		log.Printf("[review-wake] round %s box %s could not be woken (%v); trying again in %s", r.ID, b.ID, err, reviewWakeRetry)
		w.mu.Lock()
		w.retryAt[b.ID] = w.svc.clock().Add(reviewWakeRetry)
		w.mu.Unlock()
	}
}

// look checks whether an awake box is reviewable on tap; if so it records ready and keeps it awake for the person until the round's hold_until.
func (w *ReviewWaker) look(r *ReviewWakeRound, b *Box, kind string) {
	defer w.release(b.ID)
	ctx, cancel := context.WithTimeout(context.Background(), reviewShotMax+30*time.Second)
	defer cancel()
	ok, why := w.svc.reviewReady(ctx, b, kind)
	if !ok {
		if why != "" {
			log.Printf("[review-wake] round %s box %s not ready yet: %s", r.ID, b.ID, why)
		}
		return
	}
	if err := w.svc.store.HoldWokenBox(ctx, r, b.ID, r.HoldUntil); err != nil {
		log.Printf("[review-wake] round %s box %s: keep it awake: %v", r.ID, b.ID, err)
		return
	}
	if err := w.svc.store.ReviewWakeReady(ctx, r.TenantID, r.ID, b.ID); err != nil {
		log.Printf("[review-wake] round %s box %s: record ready: %v", r.ID, b.ID, err)
	}
}

// finish closes the round: ready boxes stay awake for the person reviewWakeHold from now, and one push is sent (once per round; none if nothing needs review).
func (w *ReviewWaker) finish(ctx context.Context, r *ReviewWakeRound) {
	hold := w.svc.clock().Add(reviewWakeHold)
	done, finished, err := w.svc.store.FinishReviewWake(ctx, r.TenantID, r.ID, hold)
	if err != nil || !finished {
		if err != nil {
			log.Printf("[review-wake] round %s: finish: %v", r.ID, err)
		}
		return
	}
	w.svc.releaseRound(ctx, done)
	w.mu.Lock()
	for _, id := range done.BoxIDs {
		delete(w.looked, id)
		delete(w.retryAt, id)
	}
	w.mu.Unlock()
	ready, failed := done.Counts()
	log.Printf("[review-wake] done tenant=%s round=%s ready=%d failed=%d took=%s", r.TenantID, r.ID, ready, failed, done.DoneAt.Sub(done.StartedAt).Round(time.Second))
	if w.push == nil || ready+failed == 0 {
		return
	}
	if sent, err := w.svc.store.MarkReviewWakeNotified(ctx, r.TenantID, r.ID); err != nil || !sent {
		return
	}
	w.push(ctx, r.TenantID, ready, failed)
}
