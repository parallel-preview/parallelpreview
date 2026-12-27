package boxes

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"
)

// takeover.go — sandbox_takeover: the agent opens a takeover, the person takes over the screen from the app and
// leaves a note on handing back; the agent blocks until it is handed back or expires.
// The takeover link is valid for 30 minutes from creation, extended to 30 minutes from when the person first opens
// it (if the agent is stuck on something else, the person may see the link late, and counting from creation
// would leave only minutes). During a takeover the box's state is takeover; hand back, expiry and cancel all return it to ready.

const (
	TakeoverTTL = 30 * time.Minute
	// TakeoverViewerGone: once the person has connected to the takeover screen and closed it without handing back,
	// after this long with nobody viewing it the reaper hands it back for them, so the AI need not wait for expiry.
	// Takeovers the person never opened (waiting) do not count and expire after TakeoverTTL.
	TakeoverViewerGone = 5 * time.Minute
	// viewerGoneNote is the hand-back note left for the agent when handing back on the person's behalf.
	viewerGoneNote = "Handed back automatically: nobody had the takeover screen open for 5 minutes. The person may not have finished what you asked; check before going on."
	// DetailViewerGone is the Detail of the return event for an automatic hand back.
	DetailViewerGone = "viewer_gone"
	// returnCheckTimeout is the longest the return check runs in the box; if it does not finish, the hand back goes
	// ahead (a stuck check must not lock the person in the takeover).
	returnCheckTimeout = 20 * time.Second
	// relayReleaseWait is the longest to wait after a takeover ends for the relay to close the screen connection
	// before waking the agent (the relay closes it within 3 seconds).
	relayReleaseWait = 5 * time.Second
)

var (
	ErrTakeoverExpired   = errors.New("nobody handed the box back in time: the takeover link lasts 30 minutes, and 30 minutes from when the person first opens it")
	ErrTakeoverCancelled = errors.New("takeover was cancelled because the box stopped or was interrupted")
)

func (s *Service) takeoverInfo(ctx context.Context, b *Box, t *Takeover) *TakeoverInfo {
	return &TakeoverInfo{ID: t.ID, Status: t.Status, Note: t.Note, URL: s.TakeoverLink(ctx, b, t), ExpiresAt: t.ExpiresAt.UTC().Format(time.RFC3339)}
}

// TakeoverURL is the takeover link for the person: the app's box page with an HMAC token whose nonce is the
// takeover id and whose expiry is the takeover's expires_at.
func (s *Service) TakeoverURL(b *Box, t *Takeover) string {
	return s.appURL + "/box/" + b.ID + "?t=" + url.QueryEscape(s.TakeoverToken(b.ID, t))
}

// TakeoverToken is the token in the takeover link (GET /v1/takeovers also returns it, so the app can build deep
// links without parsing the URL).
func (s *Service) TakeoverToken(boxID string, t *Takeover) string {
	return s.signer.MintTakeoverToken(boxID, t.ExpiresAt, t.ID)
}

// TakeoverLink is TakeoverURL plus the account's chosen language (lang=zh-Hant, en, ja, ko; omitted if never chosen).
// The takeover page is opened with a token, not signed in, so it cannot read the account's language and would
// follow the browser: an English system or a headless browser shows everything in English, which a
// Traditional Chinese user may not understand ("Hand back to AI"). The app uses this when it has no saved language.
func (s *Service) TakeoverLink(ctx context.Context, b *Box, t *Takeover) string {
	return withLang(s.TakeoverURL(b, t), s.tenantLanguage(ctx, t.TenantID))
}

// tenantLanguage is the account's chosen language; when unknown (not chosen yet, database error) it returns ""
// and the link carries no language.
func (s *Service) tenantLanguage(ctx context.Context, tenantID string) string {
	if tenantID == "" {
		return ""
	}
	lang, err := s.store.TenantLanguage(ctx, tenantID)
	if err != nil {
		return ""
	}
	return lang
}

func withLang(link, lang string) string {
	if lang == "" {
		return link
	}
	return link + "&lang=" + url.QueryEscape(lang)
}

// RequestTakeover opens a takeover; if the box already has an open one, that one is returned (an agent calling
// again means it keeps waiting). byHuman means the person pressed take over in the app: they are already at the
// screen, so no push is sent.
func (s *Service) RequestTakeover(ctx context.Context, b *Box, note string, byHuman bool) (*Takeover, error) {
	return s.RequestCheckedTakeover(ctx, b, note, byHuman, "")
}

// RequestCheckedTakeover is RequestTakeover with a return check: returnCheck is a bash command run in the box when
// the person presses hand back; only exit code 0 hands back, otherwise the takeover stays open and the last line
// it printed is shown to the person (see ReturnTakeover). Empty means no check.
// When an open takeover is reused, its check is replaced by the one given here.
func (s *Service) RequestCheckedTakeover(ctx context.Context, b *Box, note string, byHuman bool, returnCheck string) (*Takeover, error) {
	if err := s.ready(ctx, b); err != nil {
		return nil, err
	}
	if existing, err := s.store.GetOpenTakeoverByBox(ctx, b.ID); err == nil {
		if returnCheck != "" && returnCheck != existing.ReturnCheck {
			if err := s.store.SetTakeoverReturnCheck(ctx, existing.ID, returnCheck); err != nil {
				return nil, err
			}
			existing.ReturnCheck = returnCheck
		}
		return existing, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	actor := ""
	if byHuman {
		actor = ActorHuman
	}
	s.recordNow(ctx, b, eventFields{Kind: EventTakeover, Summary: note, Actor: actor})
	s.screenShowsSomething(ctx, b) // the app opens the screen next: it must know what is on it now
	t := &Takeover{ID: NewID(), BoxID: b.ID, TenantID: b.TenantID, Note: note, ByHuman: byHuman, ReturnCheck: returnCheck, ExpiresAt: s.now().Add(TakeoverTTL)}
	if err := s.store.InsertTakeover(ctx, t); err != nil {
		if errors.Is(err, ErrTakeoverOpen) {
			return s.store.GetOpenTakeoverByBox(ctx, b.ID)
		}
		return nil, err
	}
	if _, err := s.store.Transition(ctx, b.ID, EvTakeoverOpen, ""); err != nil {
		log.Printf("[boxes] takeover open transition %s: %v", b.ID, err)
	}
	created, err := s.store.GetTakeover(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	log.Printf("[boxes] takeover %s requested on box %s", t.ID, b.ID)
	if s.onTakeoverRequested != nil && !byHuman {
		go s.onTakeoverRequested(context.WithoutCancel(ctx), b, created, s.TakeoverLink(ctx, b, created))
	}
	return created, nil
}

// WaitTakeover polls every 2 seconds until the takeover is handed back, expires or is cancelled; tick is called
// after each poll so MCP can send progress. After a hand back or expiry it waits for the relay to close the screen
// connection before returning: boxd on older images answers the agent 423 while anyone is connected to the screen.
func (s *Service) WaitTakeover(ctx context.Context, id string, tick func(t *Takeover, waited time.Duration)) (*Takeover, error) {
	started := s.now()
	for {
		t, err := s.store.GetTakeover(ctx, id)
		if err != nil {
			return nil, err
		}
		switch t.Status {
		case TakeoverReturned:
			s.waitRelayReleased(ctx, t.BoxID)
			return t, nil
		case TakeoverExpired:
			s.waitRelayReleased(ctx, t.BoxID)
			return t, ErrTakeoverExpired
		case TakeoverCancelled:
			return t, ErrTakeoverCancelled
		}
		if !s.now().Before(t.ExpiresAt) {
			s.expireTakeover(ctx, t)
			s.waitRelayReleased(ctx, t.BoxID)
			return t, ErrTakeoverExpired
		}
		if tick != nil {
			tick(t, s.now().Sub(started))
		}
		select {
		case <-ctx.Done():
			return t, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// waitRelayReleased waits, at most relayReleaseWait, until relay connections to this box's screen on every control
// task are closed (no fresh relay_viewers rows). The task receiving the hand back may not be the one holding the
// screen; that task's Relay.Sweep closes it, which takes a second or two.
func (s *Service) waitRelayReleased(ctx context.Context, boxID string) {
	deadline := time.Now().Add(relayReleaseWait)
	for {
		n, err := s.store.CountViewers(ctx, []string{boxID}, viewerFresh)
		if err != nil || n[boxID] == 0 || !time.Now().Before(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// ActivateTakeover is the person's first connection to the screen: waiting → active, with the expiry extended to
// TakeoverTTL from now (left alone if already later).
func (s *Service) ActivateTakeover(ctx context.Context, id string) error {
	return s.store.ActivateTakeover(ctx, id, s.now().Add(TakeoverTTL))
}

// ReturnTakeover is the person handing back: it records the note, returns the box to ready and asks boxd to end
// every takeover session. If the takeover has a return check it runs in the box first (as the person, who still
// holds the takeover); if it fails, 422 is returned, the takeover stays open, and the error is the check's last line.
// force hands back even though the person is giving up (e.g. pressing cancel on their screen): no check is run.
func (s *Service) ReturnTakeover(ctx context.Context, tenantID, id, note string, force bool) (*Takeover, error) {
	existing, err := s.store.GetTakeover(ctx, id)
	if err != nil {
		return nil, err
	}
	if existing.TenantID != tenantID {
		return nil, ErrNotFound
	}
	if !existing.Open() {
		return nil, userErr(409, "takeover %s is already %s", id, existing.Status)
	}
	if !force {
		if refused := s.checkReturn(ctx, existing); refused != "" {
			return nil, userErr(422, "%s", refused)
		}
	}
	t, err := s.store.ReturnTakeover(ctx, id, note)
	if errors.Is(err, ErrNotFound) {
		return nil, userErr(409, "takeover %s is no longer open", id)
	}
	if err != nil {
		return nil, err
	}
	s.closeTakeoverOnBox(ctx, t.BoxID)
	if _, err := s.store.InsertBoxEvent(context.WithoutCancel(ctx), tenantID, t.BoxID, eventFields{Kind: EventReturn, Summary: note, Actor: ActorHuman}, nil, true); err != nil {
		log.Printf("[events] record hand back failed %s: %v", t.BoxID, err)
	}
	log.Printf("[boxes] takeover %s returned on box %s", id, t.BoxID)
	return t, nil
}

// checkReturn runs the takeover's return check and returns, for the person, why it cannot be handed back. No
// check, a passing check, or a check that cannot run (box not operable, no answer, timeout) all return "" and the
// hand back goes ahead: the check helps the person confirm they are done, and a problem on the platform's side
// must not lock them in the takeover.
func (s *Service) checkReturn(ctx context.Context, t *Takeover) string {
	if t.ReturnCheck == "" {
		return ""
	}
	b, err := s.store.Get(ctx, t.BoxID)
	if err != nil || !b.Reported() || !Operable(b.Status) {
		return ""
	}
	cctx, cancel := context.WithTimeout(ctx, returnCheckTimeout+10*time.Second)
	defer cancel()
	res, err := s.boxd.ExecHuman(cctx, b, b.BoxToken, ExecRequest{Cmd: t.ReturnCheck, TimeoutSec: int(returnCheckTimeout / time.Second)})
	switch {
	case err != nil:
		log.Printf("[boxes] takeover %s return check on box %s did not run, returning anyway: %v", t.ID, t.BoxID, err)
		return ""
	case res.TimedOut:
		log.Printf("[boxes] takeover %s return check on box %s timed out, returning anyway", t.ID, t.BoxID)
		return ""
	case res.ExitCode == 0:
		return ""
	}
	refused := strings.TrimSpace(lastLines(strings.TrimSpace(res.Stdout), 1))
	if r := []rune(refused); len(r) > 300 {
		refused = string(r[:300])
	}
	if refused == "" {
		refused = fmt.Sprintf("Not done yet: the check for handing back did not pass (exit %d). Finish the task on the screen, then hand back.", res.ExitCode)
	}
	log.Printf("[boxes] takeover %s on box %s not handed back: return check exit %d", t.ID, t.BoxID, res.ExitCode)
	return refused
}

// ReturnViewerGoneTakeovers is called by the reaper loop: takeovers whose screen the person closed more than
// TakeoverViewerGone ago are handed back for them (without the return check, since nobody would see the result),
// the box returns to ready, and the agent gets viewerGoneNote.
func (s *Service) ReturnViewerGoneTakeovers(ctx context.Context) {
	returned, err := s.store.ReturnViewerGoneTakeovers(ctx, TakeoverViewerGone, viewerFresh, viewerGoneNote)
	if err != nil {
		log.Printf("[boxes] return takeovers nobody is viewing: %v", err)
		return
	}
	for _, t := range returned {
		s.closeTakeoverOnBox(ctx, t.BoxID)
		if _, err := s.store.InsertBoxEvent(context.WithoutCancel(ctx), t.TenantID, t.BoxID, eventFields{Kind: EventReturn, Detail: DetailViewerGone}, nil, true); err != nil {
			log.Printf("[events] record automatic hand back failed %s: %v", t.BoxID, err)
		}
		log.Printf("[boxes] takeover %s on box %s handed back: nobody viewed it for %v", t.ID, t.BoxID, TakeoverViewerGone)
	}
}

func (s *Service) expireTakeover(ctx context.Context, t *Takeover) {
	if err := s.store.CloseTakeover(ctx, t.ID, TakeoverExpired); err != nil {
		log.Printf("[boxes] expire takeover %s: %v", t.ID, err)
		return
	}
	s.closeTakeoverOnBox(ctx, t.BoxID)
	log.Printf("[boxes] takeover %s expired on box %s", t.ID, t.BoxID)
}

// closeTakeoverOnBox returns the box's state to ready and asks boxd to end the takeover session; if the box is gone
// only the state changes. Screen and input connections still open on the relay are closed by each task's
// Relay.Sweep once it sees the takeover ended (the connection may be on another task).
func (s *Service) closeTakeoverOnBox(ctx context.Context, boxID string) {
	b, err := s.store.Transition(ctx, boxID, EvTakeoverClose, "")
	if err != nil {
		var te *TransitionError
		if !errors.As(err, &te) {
			log.Printf("[boxes] takeover close transition %s: %v", boxID, err)
		}
		return
	}
	if b.Reported() && Operable(b.Status) {
		ectx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := s.boxd.TakeoverEnd(ectx, b, b.BoxToken); err != nil {
			log.Printf("[boxes] takeover end on %s: %v", boxID, err)
		}
	}
}

// ExpireTakeovers is called by the reaper loop: it closes every expired takeover.
func (s *Service) ExpireTakeovers(ctx context.Context) {
	expired, err := s.store.ExpireTakeovers(ctx)
	if err != nil {
		log.Printf("[boxes] expire takeovers: %v", err)
		return
	}
	for _, t := range expired {
		s.closeTakeoverOnBox(ctx, t.BoxID)
		log.Printf("[boxes] takeover %s expired on box %s", t.ID, t.BoxID)
	}
}

// AuthorizeTakeoverToken checks that a takeover token belongs to this box and is still open, and returns that takeover.
func (s *Service) AuthorizeTakeoverToken(ctx context.Context, b *Box, token string) (*Takeover, error) {
	tok, err := s.signer.VerifyTakeoverToken(b.ID, token, s.now())
	// Signature valid but the token's time has passed: the takeover was extended when the person opened it, while
	// the link in hand is still the one issued at creation. The database decides expiry.
	expired := errors.Is(err, ErrTokenExpired)
	if err != nil && !expired {
		return nil, userErr(401, "%v", err)
	}
	t, gerr := s.store.GetTakeover(ctx, tok.Nonce)
	if gerr != nil {
		if expired {
			return nil, userErr(401, "%v", err)
		}
		return nil, userErr(401, "takeover %s not found", tok.Nonce)
	}
	if t.BoxID != b.ID {
		return nil, userErr(401, "takeover token does not belong to this box")
	}
	if !t.Open() {
		return nil, userErr(410, "takeover is %s", t.Status)
	}
	if expired && !s.now().Before(t.ExpiresAt) {
		return nil, userErr(401, "%v", err)
	}
	return t, nil
}
