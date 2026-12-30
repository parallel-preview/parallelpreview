package boxes

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// wake.go wakes frozen boxes for the paths that are not tenant tool calls:
//   - link (F1): when B connects to A while A is frozen, the tunnel thaws A first.
//   - edge: someone opens a frozen box's URL in a browser; edge calls POST /v1/internal/boxes/:id/wake (X-Internal-Token).
//   - A person opens the box in the app (box page, handover link, using it, watching the screen): the app calls POST /v1/boxes/:id/wake (WakeForPerson), again every minute while open;
//     the takeover/handover screen connection (relay) also wakes a frozen box when it connects. Opening a frozen box wakes it, phones included, without waiting for the AI.
// All share thawShared: a box is thawed only once at a time, and a caller giving up does not abandon a half-thawed box.
// While the edge path is not awake yet it returns a reason, so the wake page says what it is waiting for and roughly how long, not just "Waking this box…".
// The app gets the same from WakeProgress.

// Reasons a wake is not done yet (the reason wake returns; edge picks its page by it). The 202 ones are also what the platform is doing with the box right now (WakeProgress.Doing).
const (
	WakeNoRoom       = "no_room"       // no host has room and none is starting: the demand was just recorded, the host pool adds one next round (within a minute) (503)
	WakeHostStarting = "host_starting" // a new host is booting, or just booted and still making the golden snapshot for this size (503)
	WakeFreezing     = "freezing"      // it was just going to sleep and its memory is being saved, a dozen or so seconds; it is woken right after (202)
	WakeThawing      = "thawing"       // resuming where it was frozen (202)
	WakeMoving       = "moving"        // moving to another host: exporting from the original host to S3 and importing on the new one, minutes (202)
	WakeRestoring    = "restoring"     // an archived box is being restored from its cold snapshot (202, cold.go)
	// WakeNoCapableHost: the box needs something of its host (fixed egress, cold-snapshot restore) that hosts from the current AMI cannot do either, so none is being added (503, capacityGap)
	WakeNoCapableHost = "no_capable_host"
)

// How far a box a person opened has woken (WakeProgress.Phase; the app says what it is waiting for by it).
const (
	WakePhaseBox   = "box"   // the box is still frozen or thawing (moving hosts takes minutes)
	WakePhasePhone = "phone" // the box is awake, and the phone frozen with it is still coming back (Android loads a snapshot, iPhone boots and reopens the foreground app; about half a minute each)
)

// personSeenFor: while a person has a box open, the app checks in every minute (POST /v1/boxes/:id/wake); for this long after the last check-in the box counts as in use,
// and the reaper freezes neither it nor its phone. Much longer than the interval, so a locked phone, a brief app switch or a network blip keeps the box awake.
const personSeenFor = 10 * time.Minute

// personSeen: a person has had this box open in the app recently (see personSeenFor).
func personSeen(b *Box, now time.Time) bool {
	return b.PersonSeenAt != nil && now.Sub(*b.PersonSeenAt) < personSeenFor
}

// ThawWaitError means a frozen box cannot be placed right now: its original host is full and no other has room. REST returns it as a UserError (503);
// edge's wake page also reads Reason (WakeNoRoom, WakeHostStarting or WakeNoCapableHost).
type ThawWaitError struct {
	*UserError
	Reason string
}

func (e *ThawWaitError) Unwrap() error { return e.UserError }

// wakeAnswerWait: edge's wake answers after at most this long (edge waits only 10 seconds). Resuming in place takes a second or two; past this
// it answers 202 with what the box is waiting for, and the thaw still finishes in the background and records use.
var wakeAnswerWait = 8 * time.Second

// sharedThaw is one thaw in progress: many concurrent calls for the same box thaw it once, and the rest wait.
type sharedThaw struct {
	done chan struct{}
	err  error
}

var (
	sharedThawMu sync.Mutex
	sharedThaws  = map[string]*sharedThaw{}
)

// thawShared thaws a box that must be woken first (Box.Asleep): it passes the credits gate like a tenant operation, then thaws (ready; if the reaper is freezing it, calls that off or waits for it first, see awake).
// A box is thawed only once at a time; concurrent callers wait for it.
// How long they wait follows the caller (the tunnel's 20 seconds, edge's request); the thaw itself is not cut short when a caller gives up.
// The thaw gets up to thawClaimTTL: moving hosts takes minutes, and a shorter limit would make the following BeginUse time out after the box is up on the new host, so the caller gets an error.
func (s *Service) thawShared(ctx context.Context, a *Box) (*Box, error) {
	sharedThawMu.Lock()
	t, running := sharedThaws[a.ID]
	if !running {
		t = &sharedThaw{done: make(chan struct{})}
		sharedThaws[a.ID] = t
		ahead := wakingAhead(ctx)
		go func(id string) {
			tctx, cancel := context.WithTimeout(context.Background(), thawClaimTTL)
			defer cancel()
			// A thaw for waking ahead (wake_ahead.go) records no use; if someone really opens it meanwhile, that path still records one use after this thaw.
			if ahead {
				tctx = withWakeAhead(tctx)
			}
			// Reread: between the caller seeing it must wake and getting here, an earlier round may have thawed it already, so no thaw is needed.
			fresh, err := s.store.Get(tctx, id)
			if err == nil && fresh.Asleep() {
				err = s.ready(tctx, fresh)
			}
			t.err = err
			if err != nil {
				log.Printf("[boxes] thaw %s: %v", id, err)
			}
			sharedThawMu.Lock()
			delete(sharedThaws, id)
			sharedThawMu.Unlock()
			close(t.done)
		}(a.ID)
	}
	sharedThawMu.Unlock()
	select {
	case <-t.done:
	case <-ctx.Done():
		return nil, userErr(504, "box %s is still waking up from frozen; retry in a moment", a.ID)
	}
	if t.err != nil {
		var we *ThawWaitError
		if errors.As(t.err, &we) {
			return nil, we
		}
		var back *boxBackError
		if errors.As(t.err, &back) {
			return nil, back
		}
		var ue *UserError
		if errors.As(t.err, &ue) {
			return nil, ue
		}
		return nil, fmt.Errorf("wake box %s: %w", a.ID, t.err)
	}
	return s.store.Get(ctx, a.ID)
}

// WakeFromURL is someone opening this box's URL in a browser (forwarded by edge): like the app's wake it passes the credits gate, thaws, and records one use.
// Recording the use is required: when only URL requests follow, urlBusy counts from this moment before it freezes again. The whole thing is detached from the caller: if edge gives up and answers,
// this still finishes thawing and records the use; otherwise the thawed box has no use recorded, the next reaper round freezes it again, and a reload still shows it frozen.
// Moving hosts takes minutes (about 2 minutes 20 seconds measured), so it waits up to thawClaimTTL.
func (s *Service) WakeFromURL(ctx context.Context, b *Box) (*Box, error) {
	return s.WakeForPerson(ctx, b, true)
}

// WakeForPerson is a person wanting this box (the app opening the box, handover or takeover screen, or a browser opening its URL): if frozen (or being frozen, see awake), it passes the credits gate and thaws, and the
// phones frozen with it come back and attach in the same pass (an iPhone reopens the app that was in the foreground before freezing). touch records one use (wakes from older apps and URLs still count as AI use;
// app check-ins do not, see personSeenFor). Waking a frozen box always records use: the reaper gives another idle period from the last use.
// A box woken ahead when the person opened the app (wake_ahead.go) and not used yet also records one: the one a frozen box's wake would have recorded.
// Detached from the caller, for at most thawClaimTTL: if the caller (the app's request, edge's 10 seconds) leaves, the thaw still finishes.
func (s *Service) WakeForPerson(ctx context.Context, b *Box, touch bool) (*Box, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), thawClaimTTL)
	defer cancel()
	s.wantReviewPhones(ctx, b)
	// Archived box: restore from its cold snapshot (cold.go), the same path as AI tool calls and URLs.
	if b.Archived() || b.RestoringCold() {
		fresh, err := s.restoreCold(ctx, b)
		if err != nil {
			return nil, err
		}
		b, touch = fresh, true
	}
	if b.Asleep() {
		fresh, err := s.thawShared(ctx, b)
		var back *boxBackError
		if errors.As(err, &back) {
			// It came back from its saved /work instead of its memory; a person has no call to send again
			fresh, err = s.store.Get(ctx, b.ID)
		}
		if err != nil {
			return nil, err
		}
		b, touch = fresh, true
	}
	if b.WokenAheadAt != nil || b.WokenAheadUntil != nil {
		touch = true
	}
	if err := s.operable(b); err != nil {
		return nil, err
	}
	if touch {
		if err := s.store.Touch(ctx, b.ID); err != nil {
			return nil, err
		}
	}
	// The handover's phone is gone (frozen snapshot lost, removed after failing to come back): add one from the app saved at handover, in the background; the app reports the phone as coming back via WakeProgress.
	s.maybeRestoreReviewPhone(ctx, b)
	return b, nil
}

// WakeProgress is how far a box a person opened has woken (the body of a 202 from POST /v1/boxes/:id/wake, and the waking message sent on the takeover screen connection).
type WakeProgress struct {
	Status string `json:"status"`
	// Phase is WakePhaseBox or WakePhasePhone; empty once awake.
	Phase string `json:"phase,omitempty"`
	// Phone is the platform (ios, android) of the phone still coming back; set only when Phase is phone.
	Phone string `json:"phone,omitempty"`
	// Doing is what the platform is doing with the box while Phase is box: WakeFreezing, WakeThawing, WakeMoving or WakeRestoring.
	Doing string `json:"doing,omitempty"`
	// Restoring is Doing being WakeRestoring, for app pages that do not know Doing.
	Restoring bool `json:"restoring,omitempty"`
}

// Awake: the box is awake and every phone frozen with it is attached again.
func (p WakeProgress) Awake() bool { return p.Phase == "" }

// WakeProgress reads from the database how far this box has woken. The resume may run on another control task: after the box turns ready it still waits for phones to come back and attach,
// and the resume hold (thaw_claimed_until) is released only when all are attached; each phone coming back from frozen has its own attach hold (attach_claimed_until),
// released when boxd attaches it, whether it came back from a box resume, a reaper retry or an on-demand start.
func (s *Service) WakeProgress(ctx context.Context, id string) (WakeProgress, error) {
	w, err := s.store.WakeState(ctx, id)
	if err != nil {
		return WakeProgress{}, err
	}
	p := WakeProgress{Status: w.Status}
	if w.Status == StatusTerminated || w.Status == StatusClaimed {
		if b, err := s.store.Get(ctx, id); err == nil && (b.Archived() || b.RestoringCold()) {
			p.Phase, p.Doing, p.Restoring = WakePhaseBox, WakeRestoring, true
			if b.Archived() {
				p.Status = StatusArchived
			}
			return p, nil
		}
	}
	switch {
	case w.Status == StatusFrozen:
		p.Phase = WakePhaseBox
	case w.Status != StatusReady && w.Status != StatusTakeover:
	case w.Phone != "":
		p.Phase, p.Phone = WakePhasePhone, w.Phone
	case w.Thawing:
		p.Phase = WakePhaseBox // the box just turned ready and the resume is still finishing (egress, registry)
	}
	if p.Phase == WakePhaseBox {
		switch {
		case w.Freezing:
			p.Doing = WakeFreezing
		case w.Moving && w.Status == StatusFrozen:
			p.Doing = WakeMoving
		default:
			p.Doing = WakeThawing
		}
	}
	return p, nil
}

// waitAwake waits for a box a person opened to wake: wakes it if frozen (WakeForPerson), then waits for the phones frozen with it to attach (the resume may run on another task).
// Every so often it hands progress to progress (the takeover screen connection tells the app what it is waiting for). Phones get at most deviceThawTimeout plus a minute:
// a phone whose device host never has room stays frozen (the reaper retries later), so the person is not kept waiting and sees the box's current screen first.
func (s *Service) waitAwake(ctx context.Context, b *Box, progress func(WakeProgress)) (*Box, error) {
	type woke struct {
		box *Box
		err error
	}
	done := make(chan woke, 1)
	go func() {
		fresh, err := s.WakeForPerson(ctx, b, false)
		done <- woke{fresh, err}
	}()
	tick := time.NewTicker(wakeProgressEvery)
	defer tick.Stop()
	report := func() {
		if p, err := s.WakeProgress(ctx, b.ID); err == nil && progress != nil {
			progress(p)
		}
	}
	report()
thaw:
	for {
		select {
		case r := <-done:
			if r.err != nil {
				return nil, r.err
			}
			b = r.box
			break thaw
		case <-tick.C:
			report()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	deadline := time.Now().Add(deviceThawTimeout + time.Minute)
	for {
		p, err := s.WakeProgress(ctx, b.ID)
		if err != nil {
			return nil, err
		}
		if p.Awake() || time.Now().After(deadline) {
			return s.store.Get(ctx, b.ID)
		}
		if progress != nil {
			progress(p)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wakeProgressEvery):
		}
	}
}

// wakeProgressEvery: how often to check and tell the app while waiting for a box to wake.
var wakeProgressEvery = 2 * time.Second

// wake is edge waking a frozen box for someone opening its page in a browser (X-Internal-Token).
// 200 {status}; credits used up 402 (NoCreditsMessage verbatim, box stays frozen); no such box 404; already reclaimed 410;
// no host has room 503 {error, reason: no_room/host_starting}; not awake within wakeAnswerWait 202 {status, reason: freezing/thawing/moving/restoring}
// (the wake still finishes in the background and records use); still starting, stopping and the like return the tenant-operation error (409).
func (a *InternalAPI) wake(c *gin.Context) {
	if !tokenEqual(a.internalToken, c.GetHeader("X-Internal-Token")) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "bad internal token"})
		return
	}
	ctx := c.Request.Context()
	b, err := a.svc.store.Get(ctx, c.Param("id"))
	if errors.Is(err, ErrNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "unknown box"})
		return
	}
	if err != nil {
		WriteError(c, err)
		return
	}
	if Final(b.Status) && !b.Archived() {
		c.JSON(http.StatusGone, gin.H{"error": "box is " + b.Status, "status": b.Status})
		return
	}
	type woke struct {
		box *Box
		err error
	}
	done := make(chan woke, 1)
	go func() {
		fresh, err := a.svc.WakeFromURL(ctx, b)
		done <- woke{fresh, err}
	}()
	var r woke
	select {
	case r = <-done:
	case <-time.After(wakeAnswerWait):
		p, err := a.svc.WakeProgress(ctx, b.ID)
		if err != nil {
			WriteError(c, err)
			return
		}
		reason := p.Doing
		if reason == "" {
			reason = WakeThawing // the box is up and its phone still coming back
		}
		c.JSON(http.StatusAccepted, gin.H{"status": p.Status, "reason": reason})
		return
	}
	var we *ThawWaitError
	switch {
	case errors.As(r.err, &we):
		c.JSON(we.Status, gin.H{"error": we.Msg, "reason": we.Reason})
	case r.err != nil:
		WriteError(c, r.err)
	default:
		c.JSON(http.StatusOK, gin.H{"status": r.box.Status})
	}
}
