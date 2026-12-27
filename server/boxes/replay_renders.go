package boxes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/parallel-preview/parallelpreview/server/brand"
)

// replay_renders.go — public API: callers with an API key turn rrweb recordings into mp4
// (POST /v1/replay-renders, GET /v1/replay-renders/{id}).
//
// Any product with rrweb recordings (rrweb records the DOM; the recordings live in the caller's own storage) can call
// this to get a video. It uses the same boxd capability as review reports' replay_video.go (POST /replay/render),
// except that: the box is started here on the caller's behalf and stopped when done; the replay comes in several
// chunks, asset URLs are rewritten before playback, chosen elements are blurred, text is overlaid and idle time is
// skipped (boxd feature replay-render-api); the result is PUT straight to the caller's presigned URL and
// ParallelPreview keeps no copy.
//
// Credits: the render box is billed like a staff box (boxes.employee = true, usage_events still records credits),
// charged to the API key's account; both accepting the request and starting the box pass the credit gate, and no
// credits returns 402.
//
// States: pending (waiting for a box) → rendering (the box plays and records) → uploading (PUT to putUrl) → done;
// failed when it definitely cannot be done. State lives only in the replay_renders table: ReplayRenderJobs on the
// leader picks up unfinished jobs nobody is driving (lease expired) every 5 seconds, one goroutine per job; when
// control restarts or the leader changes, the new leader resumes once the lease expires (boxd answers a resent job
// id with that job's existing progress).

// FeatureReplayRenderAPI: boxd understands the public API's replay options (replayUrls, assetRewrite, blurSelectors,
// overlays, skipInactive). Older boxd silently ignores these fields and still returns an unblurred video, so a render
// box that does not report it is not used. Until such boxes can be started, control works as usual and this API just
// fails every job, so it is not listed in boxd-features.required.
const FeatureReplayRenderAPI = "replay-render-api"

const (
	replayAPIIDPrefix = "rr_"
	// Cap on replayUrls: each presigned URL is 1–2 KB, and this many fit in the global 1 MiB request limit (80 minutes at 10 seconds per chunk).
	replayAPIMaxURLs          = 500
	replayAPIMaxURLLen        = 8192
	replayAPIMaxRewrites      = 32
	replayAPIMaxRewriteLen    = 2048
	replayAPIMaxBlurSelectors = 50
	replayAPIMaxSelectorLen   = 500
	replayAPIMaxOverlays      = 200
	replayAPIMaxOverlayText   = 500
	replayAPIDefaultSec       = 3600
	replayAPIMaxSec           = 7200

	replayAPITick  = 5 * time.Second
	replayAPIPoll  = 3 * time.Second
	replayAPILease = 2 * time.Minute
	replayAPIBatch = 10
	// How long a job may queue when no box can be started (hosts full, switching image); after that it fails and the caller should resend later.
	replayAPIQueueLimit = time.Hour
	replayAPIReadyWait  = 10 * time.Minute
	// When the box fails (stopped, unreachable) the render is retried on a new box, up to this many attempts in total.
	replayAPIAttempts = 3
	// When nobody drives a render box (control died and nobody took over), the reaper stops it after this much idle
	// time; while driving, it is touched every 3 seconds.
	replayAPIBoxIdleMin = 30
	replayAPIKeep       = 30 * 24 * time.Hour
)

// ReplayRenderSpec is the body of POST /v1/replay-renders, stored as is in replay_renders.request (cleared when done).
type ReplayRenderSpec struct {
	// ReplayURLs are presigned GET URLs for the chunks; each chunk is a gzipped JSON array of rrweb events, joined in order into one replay.
	ReplayURLs []string `json:"replayUrls"`
	// AssetRewrite does prefix replacement on the raw text after decompressing and before parsing (e.g. replacing
	// capacitor://localhost/, reachable only on the recording side, with URLs the player can load).
	AssetRewrite map[string]string `json:"assetRewrite,omitempty"`
	// BlurSelectors inserts `<selector> { filter: blur(8px) !important; }` into the replay's iframe during playback.
	BlurSelectors []string `json:"blurSelectors,omitempty"`
	// Overlays put text over the video, timed from the replay's first event at 0 ms; with idle skipping they follow the replay's timeline.
	Overlays []ReplayOverlay `json:"overlays,omitempty"`
	// SkipInactive is rrweb Replayer's idle skipping: a shorter video and less box time.
	SkipInactive bool `json:"skipInactive,omitempty"`
	// PutURL is where the result is PUT with Content-Type: video/mp4.
	PutURL string `json:"putUrl"`
	// MaxDurationSec is the longest playback (the longest video); past it, what was recorded is delivered; 0 means replayAPIDefaultSec.
	MaxDurationSec int `json:"maxDurationSec,omitempty"`
}

type ReplayOverlay struct {
	FromMs int64  `json:"fromMs"`
	ToMs   int64  `json:"toMs"`
	Text   string `json:"text"`
}

// validate checks the spec and fills in defaults; its errors are for the caller (400). Limits match boxd's
// checkReplayRequest or are stricter.
func (s *ReplayRenderSpec) validate() error {
	if len(s.ReplayURLs) == 0 || len(s.ReplayURLs) > replayAPIMaxURLs {
		return fmt.Errorf("replayUrls must list 1 to %d presigned URLs, one per chunk, in order", replayAPIMaxURLs)
	}
	for i, u := range s.ReplayURLs {
		if !httpURL(u) {
			return fmt.Errorf("replayUrls[%d] must be an http(s) URL of at most %d characters", i, replayAPIMaxURLLen)
		}
	}
	if !httpURL(s.PutURL) {
		return fmt.Errorf("putUrl must be an http(s) presigned PUT URL of at most %d characters; the mp4 is PUT there with Content-Type video/mp4", replayAPIMaxURLLen)
	}
	if len(s.AssetRewrite) > replayAPIMaxRewrites {
		return fmt.Errorf("assetRewrite has %d entries; at most %d", len(s.AssetRewrite), replayAPIMaxRewrites)
	}
	for from, to := range s.AssetRewrite {
		// The replacement goes straight into the events' raw JSON: quotes, backslashes and control characters would break it.
		if from == "" || !plainRewriteText(from) || !plainRewriteText(to) {
			return fmt.Errorf("assetRewrite %q: keys cannot be empty, and keys and values must be at most %d characters without quotes, backslashes or control characters", from, replayAPIMaxRewriteLen)
		}
	}
	if len(s.BlurSelectors) > replayAPIMaxBlurSelectors {
		return fmt.Errorf("blurSelectors has %d entries; at most %d", len(s.BlurSelectors), replayAPIMaxBlurSelectors)
	}
	for _, selector := range s.BlurSelectors {
		if strings.TrimSpace(selector) == "" || strings.ContainsAny(selector, "{}") || hasControlChar(selector) || utf8.RuneCountInString(selector) > replayAPIMaxSelectorLen {
			return fmt.Errorf("blurSelectors %q: each must be one CSS selector of at most %d characters, without braces", selector, replayAPIMaxSelectorLen)
		}
	}
	if len(s.Overlays) > replayAPIMaxOverlays {
		return fmt.Errorf("overlays has %d entries; at most %d", len(s.Overlays), replayAPIMaxOverlays)
	}
	for i, o := range s.Overlays {
		if o.FromMs < 0 || o.ToMs <= o.FromMs || strings.TrimSpace(o.Text) == "" || utf8.RuneCountInString(o.Text) > replayAPIMaxOverlayText {
			return fmt.Errorf("overlays[%d]: needs 0 <= fromMs < toMs (milliseconds from the first rrweb event) and a text of 1 to %d characters", i, replayAPIMaxOverlayText)
		}
	}
	switch {
	case s.MaxDurationSec < 0 || s.MaxDurationSec > replayAPIMaxSec:
		return fmt.Errorf("maxDurationSec must be 1 to %d (default %d)", replayAPIMaxSec, replayAPIDefaultSec)
	case s.MaxDurationSec == 0:
		s.MaxDurationSec = replayAPIDefaultSec
	}
	return nil
}

func httpURL(raw string) bool {
	if len(raw) > replayAPIMaxURLLen {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

func plainRewriteText(s string) bool {
	return utf8.RuneCountInString(s) <= replayAPIMaxRewriteLen && !strings.ContainsAny(s, `"\`) && !hasControlChar(s)
}

func hasControlChar(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0
}

// ReplayRender is one job's progress (GET /v1/replay-renders/{id}).
type ReplayRender struct {
	ID          string   `json:"id"`
	State       string   `json:"state"` // pending, rendering, uploading, done, failed
	Error       string   `json:"error,omitempty"`
	DurationSec *float64 `json:"durationSec,omitempty"`
	Bytes       *int64   `json:"bytes,omitempty"`
	// BoxID is the box rendering this job (visible in the account's box list; usage is recorded on it).
	BoxID      string `json:"boxId,omitempty"`
	CreatedAt  string `json:"createdAt"`
	FinishedAt string `json:"finishedAt,omitempty"`
}

// replayRenderJob is the job ReplayRenderJobs drives (including the caller's request).
type replayRenderJob struct {
	ID        string
	TenantID  string
	State     string
	BoxID     string
	Attempts  int
	Spec      ReplayRenderSpec
	CreatedAt time.Time
	StartedAt *time.Time
}

// boxdID is the job id sent to boxd (boxd only accepts [A-Za-z0-9_-]{8,96}).
func (j *replayRenderJob) boxdID() string { return "api-" + j.ID }

func (j *replayRenderJob) boxdRequest() ReplayRenderRequest {
	return ReplayRenderRequest{ID: j.boxdID(), ReplayURLs: j.Spec.ReplayURLs, AssetRewrite: j.Spec.AssetRewrite, BlurSelectors: j.Spec.BlurSelectors,
		Overlays: j.Spec.Overlays, SkipInactive: j.Spec.SkipInactive, MaxDurationSec: j.Spec.MaxDurationSec}
}

// ---- REST ----

func (a *REST) startReplayRender(c *gin.Context) {
	var spec ReplayRenderSpec
	dec := json.NewDecoder(c.Request.Body)
	// A misspelled field (blurSelector) silently ignored would deliver an unblurred video: better to return 400.
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			WriteError(c, userErr(http.StatusRequestEntityTooLarge, "the request body is over %d bytes; send fewer, longer replay chunks", tooBig.Limit))
			return
		}
		WriteError(c, userErr(http.StatusBadRequest, "body: %v", err))
		return
	}
	if err := spec.validate(); err != nil {
		WriteError(c, userErr(http.StatusBadRequest, "%v", err))
		return
	}
	r, err := a.svc.StartReplayRender(c.Request.Context(), principal(c), spec)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"id": r.ID, "state": r.State})
}

func (a *REST) getReplayRender(c *gin.Context) {
	r, err := a.svc.store.GetReplayRender(c.Request.Context(), principal(c).TenantID, c.Param("id"))
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, r)
}

// StartReplayRender accepts a job (no box started yet). The credit gate is checked once with the render box's
// billing (a staff box): no credits returns 402 and nothing is queued.
// New-account credits are not granted here: the account's own API key grants them when it is verified
// (tenantAuth.VerifyKey in cmd/control).
func (s *Service) StartReplayRender(ctx context.Context, p Principal, spec ReplayRenderSpec) (*ReplayRender, error) {
	gate, err := s.creditGate(ctx, p.TenantID, true, false)
	if err != nil {
		return nil, err
	}
	if !gate.Allowed {
		return nil, userErr(http.StatusPaymentRequired, "%s", NoCreditsMessage(gate))
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	id := replayAPIIDPrefix + NewID()
	if _, err := s.store.db.ExecContext(ctx, `INSERT INTO replay_renders (id, tenant_id, key_id, request) VALUES ($1, $2, $3, $4)`,
		id, p.TenantID, p.KeyID, raw); err != nil {
		return nil, err
	}
	log.Printf("[replay-api] %s tenant=%s key=%s chunks=%d blur=%d overlays=%d skipInactive=%v", id, p.TenantID, p.KeyID,
		len(spec.ReplayURLs), len(spec.BlurSelectors), len(spec.Overlays), spec.SkipInactive)
	return &ReplayRender{ID: id, State: "pending"}, nil
}

// ---- Driving jobs (runs on the leader) ----

type ReplayRenderJobs struct {
	svc   *Service
	owner string
	tick  time.Duration
	poll  time.Duration
	lease time.Duration

	cleaned time.Time
}

func NewReplayRenderJobs(svc *Service) *ReplayRenderJobs {
	return &ReplayRenderJobs{svc: svc, owner: NewID(), tick: replayAPITick, poll: replayAPIPoll, lease: replayAPILease}
}

func (r *ReplayRenderJobs) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	t := time.NewTicker(r.tick)
	defer t.Stop()
	for {
		r.dispatch(ctx, &wg)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// dispatch picks up unfinished jobs nobody is driving and drives each in its own goroutine.
func (r *ReplayRenderJobs) dispatch(ctx context.Context, wg *sync.WaitGroup) {
	ids, err := r.svc.store.LeaseReplayRenders(ctx, r.owner, r.lease, replayAPIBatch)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("[replay-api] lease pending renders: %v", err)
		}
		return
	}
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.work(ctx, id)
		}()
	}
	if time.Since(r.cleaned) > time.Hour {
		r.cleaned = time.Now()
		if n, err := r.svc.store.DeleteOldReplayRenders(ctx, replayAPIKeep); err != nil {
			log.Printf("[replay-api] delete old records: %v", err)
		} else if n > 0 {
			log.Printf("[replay-api] deleted %d records older than 30 days", n)
		}
	}
}

// replayRenderFatal is a job that definitely cannot be done (bad input, boxd render failed, upload URL refused, no
// credits); msg is shown to the caller as is.
type replayRenderFatal struct{ msg string }

func (e *replayRenderFatal) Error() string { return e.msg }

func fatalf(format string, a ...any) error { return &replayRenderFatal{msg: fmt.Sprintf(format, a...)} }

// work drives a job to the end, or to a point where it must wait (no box available). It keeps renewing the lease
// and stops when it cannot (someone else took it, the record was deleted); on stopping it releases the lease so a new
// leader picks it up on its next pass.
func (r *ReplayRenderJobs) work(parent context.Context, id string) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	defer func() {
		if err := r.svc.store.ReleaseReplayRender(context.WithoutCancel(ctx), id, r.owner); err != nil {
			log.Printf("[replay-api] %s release lease: %v", id, err)
		}
	}()
	go func() {
		t := time.NewTicker(r.lease / 4)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if ok, err := r.svc.store.RenewReplayRender(ctx, id, r.owner, r.lease); err == nil && !ok {
					cancel()
					return
				}
			}
		}
	}()
	for ctx.Err() == nil {
		job, err := r.svc.store.replayRenderForWork(ctx, id, r.owner)
		if err != nil {
			if !errors.Is(err, ErrNotFound) && ctx.Err() == nil {
				log.Printf("[replay-api] %s read failed: %v", id, err)
			}
			return
		}
		var more bool
		switch job.State {
		case "pending":
			more, err = r.startBox(ctx, job)
		case "rendering":
			more, err = r.render(ctx, job)
		case "uploading":
			more, err = r.upload(ctx, job)
		default:
			return
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			more = r.settle(ctx, job, err)
		}
		if !more {
			return
		}
	}
}

// settle handles a failed step: a definite failure is recorded as failed; anything else (box stopped, unreachable)
// is retried on a new box, replayAPIAttempts times in total. It returns whether to keep driving.
func (r *ReplayRenderJobs) settle(ctx context.Context, job *replayRenderJob, err error) bool {
	var fatal *replayRenderFatal
	if errors.As(err, &fatal) {
		r.finish(ctx, job, "failed", fatal.msg)
		return false
	}
	attempts := job.Attempts + 1
	log.Printf("[replay-api] %s attempt %d did not render (box=%s): %v", job.ID, attempts, job.BoxID, err)
	if attempts >= replayAPIAttempts {
		r.finish(ctx, job, "failed", fmt.Sprintf("the replay could not be rendered after %d attempts: %s", attempts, publicReplayError(err)))
		return false
	}
	r.stopBox(ctx, job, "replay render will be retried on a new box")
	if err := r.svc.store.RetryReplayRender(ctx, job.ID, r.owner, attempts); err != nil {
		log.Printf("[replay-api] %s record retry: %v", job.ID, err)
		return false
	}
	return true
}

// publicReplayError is the reason shown to the caller: errors about an unreachable box carry internal addresses, which are not exposed.
func publicReplayError(err error) string {
	if errors.Is(err, ErrBoxUnreachable) {
		return "the render box stopped responding"
	}
	return err.Error()
}

func (r *ReplayRenderJobs) finish(ctx context.Context, job *replayRenderJob, state, msg string) {
	// Record done even if cancelled right after the upload (lease lost): otherwise the next driver would think it was
	// not rendered and render it again on a new box
	if err := r.svc.store.FinishReplayRender(context.WithoutCancel(ctx), job.ID, r.owner, state, msg); err != nil {
		log.Printf("[replay-api] %s record as %s: %v", job.ID, state, err)
	}
	r.stopBox(ctx, job, "replay render "+state)
	log.Printf("[replay-api] %s %s (box=%s) %s", job.ID, state, job.BoxID, msg)
}

// stopBox stops the render box, even if the driving ctx was just cancelled (lease lost, leader changed); otherwise
// the box would stay up, still billed, until the reaper stops it for idling.
func (r *ReplayRenderJobs) stopBox(ctx context.Context, job *replayRenderJob, reason string) {
	if job.BoxID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	b, err := r.svc.store.Get(ctx, job.BoxID)
	if err != nil || b.TenantID != job.TenantID || Final(b.Status) {
		return
	}
	if err := r.svc.Stop(ctx, b, reason); err != nil {
		log.Printf("[replay-api] %s stop box %s: %v", job.ID, b.ID, err)
	}
}

// startBox starts a box for the caller's account (billed as a staff box), waits for it and asks boxd to start
// rendering. If no box can be started (hosts full) it returns false to retry on the next pass.
func (r *ReplayRenderJobs) startBox(ctx context.Context, job *replayRenderJob) (bool, error) {
	if time.Since(job.CreatedAt) > replayAPIQueueLimit {
		return false, fatalf("no box could be started for this render within %s because %s is out of capacity; send the request again later", replayAPIQueueLimit, brand.Name)
	}
	if job.BoxID != "" {
		// The previous driver started a box but stopped before submitting: keep using it (if it is stopped, the render step replaces it)
		return r.beginRender(ctx, job)
	}
	b, err := r.svc.Start(ctx, Principal{TenantID: job.TenantID, Employee: true}, StartRequest{
		Name: "rrweb → mp4 " + job.ID, ClientName: "replay-renders", Size: SizeOne, Orientation: "landscape", IdleTimeoutMin: replayAPIBoxIdleMin,
		Goal: "Render rrweb replay " + job.ID + " to mp4 for POST /v1/replay-renders, upload it to the caller's URL, then stop.",
	})
	if b != nil && b.ID != "" {
		// A started box must always be recorded (even at the moment the leader changes), or nobody will stop it
		job.BoxID = b.ID
		if serr := r.svc.store.SetReplayRenderBox(context.WithoutCancel(ctx), job.ID, r.owner, b.ID); serr != nil {
			return false, serr
		}
	}
	if err != nil {
		var wait *StartWaitError
		var ue *UserError
		switch {
		case errors.As(err, &wait):
			return false, nil
		case errors.As(err, &ue) && ue.Status == http.StatusPaymentRequired:
			return false, fatalf("%s", ue.Msg)
		case errors.As(err, &ue) && ue.Status == http.StatusServiceUnavailable:
			return false, nil
		}
		return false, err
	}
	return r.beginRender(ctx, job)
}

// beginRender hands the job to boxd once the box is ready and records it as rendering.
func (r *ReplayRenderJobs) beginRender(ctx context.Context, job *replayRenderJob) (bool, error) {
	b, err := r.readyBox(ctx, job)
	if err != nil {
		return false, err
	}
	if !slices.Contains(b.BoxdFeatures, FeatureReplayRenderAPI) {
		return false, fatalf("replay rendering is not available on %s's current box image yet (box %s runs boxd %s); try again after the box image is updated", brand.Name, b.ID, b.BoxdVersion)
	}
	if _, err := r.svc.boxd.ReplayRender(ctx, b, b.BoxToken, job.boxdRequest()); err != nil {
		var be *BoxdError
		if errors.As(err, &be) && be.Status == http.StatusBadRequest {
			return false, fatalf("%s", be.Message)
		}
		return false, err
	}
	if err := r.svc.store.SetReplayRenderState(ctx, job.ID, r.owner, "rendering", nil, nil); err != nil {
		return false, err
	}
	return true, nil
}

// readyBox waits until the render box is usable (a cold start may still be booting) and records a use; if the box
// stopped or it waits too long, it returns an error (retry on a new box).
func (r *ReplayRenderJobs) readyBox(ctx context.Context, job *replayRenderJob) (*Box, error) {
	deadline := time.Now().Add(replayAPIReadyWait)
	for {
		b, err := r.svc.store.Get(ctx, job.BoxID)
		if err != nil {
			return nil, err
		}
		if b.TenantID != job.TenantID || Final(b.Status) || b.Status == StatusStopping {
			return nil, fmt.Errorf("render box %s is %s: %s", b.ID, b.Status, b.StatusReason)
		}
		if b.Status != StatusClaimed {
			if err := r.svc.ready(ctx, b); err != nil {
				var ue *UserError
				if errors.As(err, &ue) && ue.Status == http.StatusPaymentRequired {
					return nil, fatalf("%s", ue.Msg)
				}
				return nil, err
			}
			return b, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("render box %s did not become ready in %s", b.ID, replayAPIReadyWait)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(r.poll):
		}
	}
}

// render waits for boxd to finish (touching the box so it is not frozen for idling) and records uploading when done.
func (r *ReplayRenderJobs) render(ctx context.Context, job *replayRenderJob) (bool, error) {
	b, err := r.readyBox(ctx, job)
	if err != nil {
		return false, err
	}
	started := time.Now()
	if job.StartedAt != nil {
		started = *job.StartedAt
	}
	// Same scheme as boxd's timeout (1.5x the playback limit plus 2 minutes), with extra time here for downloading and starting the browser.
	limit := time.Duration(job.Spec.MaxDurationSec)*time.Second*3/2 + 10*time.Minute
	unreachable := 0
	for {
		_ = r.svc.store.Touch(ctx, b.ID)
		st, err := r.svc.boxd.ReplayStatus(ctx, b, b.BoxToken, job.boxdID())
		var be *BoxdError
		switch {
		case errors.As(err, &be) && be.Status == http.StatusNotFound:
			// boxd does not know this job (boxd was replaced, or a failed upload already dropped the result): resend, rendering again under the same id.
			if _, err := r.svc.boxd.ReplayRender(ctx, b, b.BoxToken, job.boxdRequest()); err != nil {
				return false, err
			}
		case err != nil:
			if unreachable++; unreachable >= 10 {
				return false, err
			}
		case st.State == "done":
			bytes, seconds := st.Bytes, st.DurationSec
			if err := r.svc.store.SetReplayRenderState(ctx, job.ID, r.owner, "uploading", &bytes, &seconds); err != nil {
				return false, err
			}
			return true, nil
		case st.State == "failed":
			return false, fatalf("%s", st.Error)
		default:
			unreachable = 0
		}
		if time.Since(started) > limit {
			return false, fatalf("rendering took longer than %s; maxDurationSec is %d", limit.Round(time.Minute), job.Spec.MaxDurationSec)
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(r.poll):
		}
	}
}

// upload asks boxd to PUT the result to the caller's putUrl (Content-Type: video/mp4) and records done on success.
// A 4xx from the upload URL (expired, bad signature) is the caller's problem and fails the job; other failures (boxd
// already dropped the result, unreachable) retry on a new box.
func (r *ReplayRenderJobs) upload(ctx context.Context, job *replayRenderJob) (bool, error) {
	b, err := r.readyBox(ctx, job)
	if err != nil {
		return false, err
	}
	_ = r.svc.store.Touch(ctx, b.ID)
	err = r.svc.boxd.ReplayUpload(ctx, b, b.BoxToken, job.boxdID(), job.Spec.PutURL)
	var be *BoxdError
	switch {
	case err == nil:
		r.finish(ctx, job, "done", "")
		return false, nil
	case errors.As(err, &be) && be.Status == http.StatusNotFound:
		return false, errors.New("the finished video was gone from the render box before it was uploaded")
	case errors.As(err, &be) && be.Status == http.StatusBadGateway && strings.Contains(be.Message, "HTTP 4"):
		return false, fatalf("the PUT to putUrl was rejected (%s); check that the presigned URL is still valid and allows Content-Type video/mp4", be.Message)
	}
	return false, err
}

// ---- Table ----

func scanReplayRender(row interface{ Scan(...any) error }) (*ReplayRender, error) {
	var r ReplayRender
	var boxID sql.NullString
	var seconds sql.NullFloat64
	var bytes sql.NullInt64
	var created time.Time
	var finished *time.Time
	if err := row.Scan(&r.ID, &r.State, &r.Error, &boxID, &seconds, &bytes, &created, &finished); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	r.BoxID = boxID.String
	if seconds.Valid {
		r.DurationSec = &seconds.Float64
	}
	if bytes.Valid {
		r.Bytes = &bytes.Int64
	}
	r.CreatedAt = created.UTC().Format(time.RFC3339)
	r.FinishedAt = fmtTime(finished)
	return &r, nil
}

// GetReplayRender returns one of this account's jobs; other accounts' jobs are treated as missing.
func (s *Store) GetReplayRender(ctx context.Context, tenantID, id string) (*ReplayRender, error) {
	return scanReplayRender(s.db.QueryRowContext(ctx, `SELECT id, state, error, box_id, duration_sec, bytes, created_at, finished_at
		FROM replay_renders WHERE tenant_id = $1 AND id = $2`, tenantID, id))
}

// LeaseReplayRenders leases to owner up to limit unfinished jobs nobody is driving (oldest first).
func (s *Store) LeaseReplayRenders(ctx context.Context, owner string, lease time.Duration, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `UPDATE replay_renders SET lease_owner = $1, lease_until = now() + make_interval(secs => $2), updated_at = now()
		WHERE id IN (SELECT id FROM replay_renders WHERE state IN ('pending', 'rendering', 'uploading') AND (lease_until IS NULL OR lease_until < now())
			ORDER BY created_at LIMIT $3 FOR UPDATE SKIP LOCKED)
		RETURNING id`, owner, lease.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// RenewReplayRender renews the lease; false means owner no longer drives this job (or it was deleted or finished).
func (s *Store) RenewReplayRender(ctx context.Context, id, owner string, lease time.Duration) (bool, error) {
	err := oneRow(s.db.ExecContext(ctx, `UPDATE replay_renders SET lease_until = now() + make_interval(secs => $3), updated_at = now()
		WHERE id = $1 AND lease_owner = $2 AND state IN ('pending', 'rendering', 'uploading')`, id, owner, lease.Seconds()))
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) ReleaseReplayRender(ctx context.Context, id, owner string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE replay_renders SET lease_owner = '', lease_until = NULL WHERE id = $1 AND lease_owner = $2`, id, owner)
	return err
}

// replayRenderForWork reads the job owner is driving; if owner no longer holds it (someone else took it) it returns ErrNotFound.
func (s *Store) replayRenderForWork(ctx context.Context, id, owner string) (*replayRenderJob, error) {
	var j replayRenderJob
	var boxID sql.NullString
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT id, tenant_id, state, box_id, attempts, request, created_at, started_at
		FROM replay_renders WHERE id = $1 AND lease_owner = $2 AND lease_until > now()`, id, owner).
		Scan(&j.ID, &j.TenantID, &j.State, &boxID, &j.Attempts, &raw, &j.CreatedAt, &j.StartedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	j.BoxID = boxID.String
	if err := json.Unmarshal(raw, &j.Spec); err != nil {
		return nil, fmt.Errorf("replay render %s request: %w", id, err)
	}
	return &j, nil
}

func (s *Store) SetReplayRenderBox(ctx context.Context, id, owner, boxID string) error {
	return oneRow(s.db.ExecContext(ctx, `UPDATE replay_renders SET box_id = $3, updated_at = now() WHERE id = $1 AND lease_owner = $2`, id, owner, boxID))
}

// SetReplayRenderState moves to rendering (recording the start time, not reset on re-render) or uploading (recording
// the result's size and length).
func (s *Store) SetReplayRenderState(ctx context.Context, id, owner, state string, bytes *int64, seconds *float64) error {
	var b sql.NullInt64
	var d sql.NullFloat64
	if bytes != nil && *bytes > 0 {
		b = sql.NullInt64{Int64: *bytes, Valid: true}
	}
	if seconds != nil && *seconds > 0 {
		d = sql.NullFloat64{Float64: *seconds, Valid: true}
	}
	return oneRow(s.db.ExecContext(ctx, `UPDATE replay_renders SET state = $3, started_at = COALESCE(started_at, now()),
		bytes = COALESCE($4, bytes), duration_sec = COALESCE($5, duration_sec), updated_at = now()
		WHERE id = $1 AND lease_owner = $2`, id, owner, state, b, d))
}

// RetryReplayRender starts over on a new box (back to pending, with box, start time and result cleared).
func (s *Store) RetryReplayRender(ctx context.Context, id, owner string, attempts int) error {
	return oneRow(s.db.ExecContext(ctx, `UPDATE replay_renders SET state = 'pending', attempts = $3, box_id = NULL, started_at = NULL,
		bytes = NULL, duration_sec = NULL, updated_at = now() WHERE id = $1 AND lease_owner = $2`, id, owner, attempts))
}

// FinishReplayRender records done or failed and clears the caller's request (including presigned URLs) from the database.
func (s *Store) FinishReplayRender(ctx context.Context, id, owner, state, msg string) error {
	return oneRow(s.db.ExecContext(ctx, `UPDATE replay_renders SET state = $3, error = $4, request = '{}'::jsonb, finished_at = now(),
		lease_owner = '', lease_until = NULL, updated_at = now() WHERE id = $1 AND lease_owner = $2`, id, owner, state, msg))
}

func (s *Store) DeleteOldReplayRenders(ctx context.Context, keep time.Duration) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM replay_renders WHERE state IN ('done', 'failed') AND finished_at < now() - make_interval(secs => $1)`, keep.Seconds())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
