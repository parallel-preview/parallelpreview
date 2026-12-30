package boxes

import (
	"context"
	"errors"
	"log"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// review.go — the agent declares "this version is ready to review", and the box joins the person's Ready for you.
//
// Kept well apart from takeover; the two verbs solve different problems:
//   takeover is "I'm stuck, you operate the screen" — it blocks the agent until the person hands back, and the box's input goes to the person too.
//   review   is "this version is done, go use it as a user" — the card appears at once, and the tool can wait for feedback and then continue.
//
// What the person opens is chosen by the agent (ReviewEntry):
//   web is a page on some port in the box, opened in the browser on the person's own device; a desktop app whose screen comes from a dev server can hand over that port too.
//   box is this box's screen (windows on :99 or an attached phone); from the card the person taps and types on it directly.
// The platform enforces one exception: a box hand-over with no phone attached, when the box has a web version (a page open in the browser or app on screen, or a web page in the box), hands over that page instead (review_screen.go).
// While the person has the screen open, the agent can still operate the box as usual.

// ReviewOpenWeb and ReviewOpenBox are what the agent says the person opens on hand-over.
const (
	ReviewOpenWeb = "web"
	ReviewOpenBox = "box"
)

// ReviewEntry is the hand-over entry the agent chooses: Open is web or box; for web, Port is the product page's port in the box.
// ClearActivity hides the box's earlier activity before the hand-over, so whoever opens the box sees only this hand-over, its self-test recording and later steps.
// It only hides and never deletes: screenshots stay available to the account's own sandbox_media;
// a real delete is the person pressing DELETE /v1/boxes/{id}/events in the app.
type ReviewEntry struct {
	Open string
	Port int
	// Path is the page a web hand-over opens (like /orders?tab=open#new, appended to that port's URL), so opening the hand-over lands where testing starts,
	// not on the home page. The card's picture is taken of this page too. Empty means the root.
	Path          string
	ClearActivity bool
}

// reviewPathMax is the maximum length of Path.
const reviewPathMax = 2048

// reviewPageURL appends Path to that port's URL. Path must be a path on the same site: starting with / but not // (that is another site),
// with no backslashes, whitespace or control characters (encode them first); after joining, the site (scheme and host) must be unchanged.
func reviewPageURL(base, path string) (string, error) {
	if path == "" {
		return base, nil
	}
	bad := len(path) > reviewPathMax || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.ContainsRune(path, '\\') ||
		strings.IndexFunc(path, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0
	if !bad {
		b, err := url.Parse(base)
		u, perr := url.Parse(strings.TrimRight(base, "/") + path)
		if err == nil && perr == nil && u.Scheme == b.Scheme && u.Host == b.Host {
			return u.String(), nil
		}
	}
	return "", userErr(400, "path is the page the review opens on this port's site, starting with / (such as /orders?tab=open): no other site, backslashes, spaces or control characters (percent-encode them), at most %d characters", reviewPathMax)
}

// ErrNothingToReview is a box-screen hand-over with nothing on screen and no phone attached: the person would only see a blank.
var ErrNothingToReview = errors.New("nothing is on this box's screen for a person to use: start the desktop app on the box's display (DISPLAY=:99) or run the phone app on a device from sandbox_device, then call sandbox_review again; for a page in a browser, use open: web with its port")

// ReviewMaxWhat is the limit for the card's text. It is the only explanation the person reads, and anything too long is cut off on the card.
const ReviewMaxWhat = 400

const ReviewWaitMax = 30 * time.Minute

var ErrReviewWaitTimeout = errors.New("review wait timed out; the review and any feedback remain available")

// reviewShotW and reviewShotH are the size of the hand-over picture. The ratio matches the card's frame (5:3), so nothing is cropped.
//
// Deliberately narrower than the virtual screen (1280x800): product pages mostly center content in a narrow card, so shooting at 1280 and shrinking to
// the card's couple hundred px leaves an unreadable small patch in the middle — in practice the content could not be read at all.
// Not narrower, because below 768 most frontends switch to a phone layout, and the card should show what the person sees on opening it.
const (
	reviewShotW = 800
	reviewShotH = 480
)

// reviewShotMax is the longest taking the hand-over picture may take: opening the browser, loading, and waiting for the page to render (reviewShotWaitFor waits up to 15 seconds after load) all count.
const reviewShotMax = 30 * time.Second

// reviewShotWaitFor is the condition to wait for before shooting a web hand-over (boxd's waitFor, evaluated in the page every 100ms after load).
// At load, a single-page app is usually still on its splash screen; shot then, the card in Ready for you is a white page with a logo.
// So it waits for: DOM and resources quiet for 1.5 seconds, no loading markers, visible images loaded, and real text or a large enough image on top.
// Pages that are only a canvas or keep animating never settle: 15 seconds after loading starts it shoots anyway, by which time it shows the product itself.
const reviewShotWaitFor = `js:(() => {
  const now = performance.now();
  if (now > 15000) return true;
  const s = window.__psbxReviewShot = window.__psbxReviewShot || { last: now, res: 0 };
  if (!s.watching) {
    s.watching = true;
    new MutationObserver(() => { s.last = performance.now(); }).observe(document.documentElement, { subtree: true, childList: true, attributes: true, characterData: true });
  }
  const res = performance.getEntriesByType('resource').length;
  if (res !== s.res) { s.res = res; s.last = now; }
  if (now - s.last < 1500 || document.readyState !== 'complete' || document.fonts.status === 'loading') return false;
  const onScreen = (r) => r.width >= 1 && r.height >= 1 && r.bottom > 0 && r.right > 0 && r.top < innerHeight && r.left < innerWidth;
  const seen = (el) => onScreen(el.getBoundingClientRect()) && el.checkVisibility({ checkOpacity: true, checkVisibilityCSS: true });
  const onTop = (el, r) => {
    const hit = document.elementFromPoint(Math.min(Math.max(r.left + r.width / 2, 0), innerWidth - 1), Math.min(Math.max(r.top + r.height / 2, 0), innerHeight - 1));
    return !!hit && (hit === el || el.contains(hit) || hit.contains(el));
  };
  if ([...document.querySelectorAll('[aria-busy="true"],[role="progressbar"]:not([aria-valuenow]),[class*="skeleton" i],[class*="spinner" i],[class*="shimmer" i]')].some(seen)) return false;
  if ([...document.images].some((img) => !img.complete && seen(img))) return false;
  const big = innerWidth * innerHeight * 0.15;
  const media = [...document.querySelectorAll('img,canvas,video,svg')].some((el) => {
    const r = el.getBoundingClientRect();
    return r.width * r.height >= big && seen(el) && onTop(el, r);
  });
  if (media) return true;
  const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
  const range = document.createRange();
  let chars = 0;
  for (let i = 0; i < 3000 && walker.nextNode(); i++) {
    const node = walker.currentNode, el = node.parentElement, text = node.textContent.replace(/\s/g, '');
    if (!text || !el || !seen(el)) continue;
    range.selectNodeContents(node);
    const r = range.getBoundingClientRect();
    if (onScreen(r) && onTop(el, r) && (chars += text.length) >= 12) return true;
  }
  return false;
})()`

// RequestReview takes the agent's declaration. A hand-over still waiting on the same box becomes superseded:
// the person always reviews the latest version. What the person opens follows entry; for box, the box is checked first and a web version is handed over as web instead (the returned Review.OpenNote explains the change).
func (s *Service) RequestReview(ctx context.Context, b *Box, what string, entry ReviewEntry) (*Review, error) {
	if err := s.ready(ctx, b); err != nil {
		return nil, err
	}
	what = strings.TrimSpace(what)
	if what == "" {
		return nil, errors.New("what is required: it is the whole card the person sees")
	}
	if len([]rune(what)) > ReviewMaxWhat {
		what = string([]rune(what)[:ReviewMaxWhat])
	}
	asked, openNote := entry.Open, ""
	if entry.Open == ReviewOpenBox {
		if entry.Port != 0 || entry.Path != "" {
			return nil, userErr(400, "port and path go with open: web; open: box hands over this box's screen")
		}
		// If the box has a web version, hand over that page so the person need not watch the slow box screen (review_screen.go). With a phone attached, the screen is still handed over.
		if !s.hasReadyDevice(ctx, b) {
			v, err := s.reviewScreen(ctx, b)
			switch {
			case err != nil:
				log.Printf("[review] box %s cannot see what is on screen before the hand-over; handing over the box screen as the agent asked: %v", b.ID, err)
			case v.Kind == screenWeb:
				entry.Open, entry.Port, openNote = ReviewOpenWeb, v.Port, v.openChangedNote()
				log.Printf("[review] box %s open: box changed to web: the box has a web version page=%q port=%d found=%s", b.ID, v.Page, v.Port, v.Found)
			case v.Kind == screenWebNoPort:
				log.Printf("[review] box %s open: box blocked: a web version but no port to hand over page=%q", b.ID, v.Page)
				return nil, userErr(409, "%s", v.Msg)
			}
			if entry.Open == ReviewOpenBox && !s.screenShowsSomething(ctx, b) && v.Kind != screenNative {
				return nil, ErrNothingToReview
			}
		}
	}
	webURL := ""
	switch entry.Open {
	case ReviewOpenWeb:
		u, err := s.reviewWebURL(ctx, b, entry.Port)
		if err != nil {
			return nil, err
		}
		if webURL, err = reviewPageURL(u, entry.Path); err != nil {
			return nil, err
		}
	case ReviewOpenBox:
	default:
		return nil, userErr(400, "open must be web (a page on a port in this box, opened in the person's browser) or box (this box's screen)")
	}
	// Close a still-open self-test recording first so this version's timeline has it (selftest.go); it is kept even when activity is cleared.
	s.finishTestRecording(ctx, b)
	// Clear only after the entry is validated, so a failed hand-over does not clear for nothing; the hand-over step is recorded after clearing, so the timeline starts from it when the person opens it.
	if entry.ClearActivity {
		n, err := s.store.hideBoxEvents(ctx, b.TenantID, b.ID)
		if err != nil {
			return nil, err
		}
		log.Printf("[boxes] box %s hid %d activity records before the hand-over", b.ID, n)
	}
	s.recordNow(ctx, b, eventFields{Kind: EventReview, Summary: what})
	shotKey, shotPNG := s.keepReviewShot(ctx, b, entry.Open, webURL)
	r := &Review{ID: NewID(), BoxID: b.ID, TenantID: b.TenantID, AgentID: ConversationIDFrom(ctx), What: what, Screen: entry.Open == ReviewOpenBox, URL: webURL, ShotKey: shotKey}
	old, err := s.store.InsertReview(ctx, r)
	if err != nil {
		if r.ShotKey != "" {
			_ = s.artifacts.Delete(ctx, r.ShotKey)
		}
		return nil, err
	}
	// Old hand-over pictures are no longer read anywhere (their references in the table are cleared), so delete them. Only those under this box's hand-over picture prefix.
	for _, k := range old {
		if !strings.Contains(k, "/boxes/"+b.ID+"/review/") {
			continue
		}
		if err := s.artifacts.Delete(ctx, k); err != nil {
			log.Printf("[boxes] box %s delete old hand-over picture: %v", b.ID, err)
		}
	}
	s.finalizeDesignsOnReview(ctx, b, ConversationIDFrom(ctx))
	// A hand-over of an attached phone's screen: save a copy of the app on the phone so it can be restored if the phone is gone when the person opens it (review_phone.go). Done in the background; the hand-over does not wait
	if r.Screen && s.hasReadyDevice(ctx, b) {
		go s.stashReviewPhones(context.WithoutCancel(ctx), b, r.ID)
	}
	waiting, err := s.store.GetReview(ctx, b.TenantID, b.ID, r.ID)
	if err != nil {
		return nil, err
	}
	waiting.OpenNote, waiting.ShotPNG = openNote, shotPNG
	// Hand-over, open and report each log one line, so the open rate can be computed from logs (review_open.go); asked is what the agent chose, and differing from open means the platform changed it
	log.Printf("[review] created tenant=%s box=%s review=%s open=%s asked=%s employee=%v", b.TenantID, b.ID, waiting.ID, entry.Open, asked, b.Employee)
	// Once in Ready for you, push to the person: one push per version handed over; the person always reviews the latest version.
	if s.onReviewRequested != nil {
		go s.onReviewRequested(context.WithoutCancel(ctx), b, waiting)
	}
	// The review twin uses this version alongside the person, and published tests with "run on every hand-over" AI testers test again (twin.go).
	go s.afterReview(context.WithoutCancel(ctx), b, waiting)
	return waiting, nil
}

// reviewWebURL gives the agent's chosen port a URL the person can open. A box's ports are reachable only inside the box by default;
// only services marked web have their own URL: a service already declared on that port is reused (marked web if not), otherwise it is declared as web-<port>.
func (s *Service) reviewWebURL(ctx context.Context, b *Box, port int) (string, error) {
	if port < 1 || port > 65535 {
		return "", userErr(400, "open: web needs port: the port the page is served on in this box, such as a dev server's")
	}
	var cur *ServiceSpec
	for i := range b.Services {
		if sv := &b.Services[i]; !sv.IsLink() && sv.Target() == port {
			cur = sv
			break
		}
	}
	yes := true
	name := "web-" + strconv.Itoa(port)
	switch {
	case cur == nil:
		if _, err := s.Wire(ctx, b, name, "", port, port, &yes); err != nil {
			return "", err
		}
	case !cur.Web:
		name = cur.Name
		if _, err := s.Wire(ctx, b, name, "", 0, 0, &yes); err != nil {
			return "", err
		}
	default:
		name = cur.Name
	}
	fresh, err := s.store.Get(ctx, b.ID)
	if err != nil {
		return "", err
	}
	b.Services = fresh.Services
	views, _ := s.ServiceViews(b)
	for _, v := range views {
		if v.Name == name && v.URL != "" {
			return v.URL, nil
		}
	}
	return "", userErr(409, "box %s runs boxd %s, which cannot give port %d its own URL; start a new box with sandbox_start and declare the service in services with web: true", b.ID, b.BoxdVersion, port)
}

// BackfillReviewURLs fills in URLs for web hand-overs that were waiting before migration 074: back then the URL was computed from the box's first web service at the time and not stored,
// so it is filled in with the same calculation. Only waiting, non-screen hand-overs with an empty URL are touched; boxes with no web service left stay empty. One-off: later hand-overs carry a URL.
func (s *Service) BackfillReviewURLs(ctx context.Context) (int, error) {
	list, err := s.store.waitingWebReviewsWithoutURL(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range list {
		b, err := s.store.Get(ctx, r.BoxID)
		if err != nil {
			continue
		}
		_, u := s.ServiceViews(b)
		if u == "" {
			continue
		}
		if err := s.store.setReviewURL(ctx, r.ID, u); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// hasReadyDevice reports whether the box has a ready phone attached right now.
func (s *Service) hasReadyDevice(ctx context.Context, b *Box) bool {
	devs, err := s.store.ListDevicesForBox(ctx, b.ID)
	if err != nil {
		return false
	}
	for _, d := range devs {
		if d.Status == DeviceReady {
			return true
		}
	}
	return false
}

// screenShowsSomething asks boxd right now whether anything is on screen, and puts the answer in the table when it differs: screen_in_use comes from heartbeats,
// so when the agent starts an app and hands over or asks for a takeover right away, the table still says "nothing" for up to half a minute, and the app the person opens would tell them there is nothing to operate.
func (s *Service) screenShowsSomething(ctx context.Context, b *Box) bool {
	hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	h, err := s.boxd.Health(hctx, b, b.BoxToken)
	if err != nil {
		return b.ScreenInUse
	}
	if h.ScreenInUse != b.ScreenInUse {
		if err := s.store.SetScreenInUse(ctx, b.ID, h.ScreenInUse); err != nil {
			log.Printf("[boxes] box %s screen in use %v not saved: %v", b.ID, h.ScreenInUse, err)
		}
		b.ScreenInUse = h.ScreenInUse
	}
	return h.ScreenInUse
}

// FinishReview is the person pressing "Passed": the box leaves Ready for you; the pass is recorded as a report from from and goes back to the handing-over conversation (Store.FinishReview).
func (s *Service) FinishReview(ctx context.Context, b *Box, reviewID string, from *ReportSender) (*Review, error) {
	language := s.tenantLanguage(ctx, b.TenantID)
	r, err := s.store.FinishReview(ctx, b, reviewID, language, from)
	if err != nil {
		return nil, err
	}
	s.recordNow(ctx, b, eventFields{Kind: EventSay, Summary: reviewPassedLabel(language), Actor: ActorHuman})
	log.Printf("[review] passed tenant=%s box=%s review=%s", b.TenantID, b.ID, r.ID)
	if ownWords(b.TenantID, from) {
		// passed as it is: what the review twin picked and the owner did not send is what they do not mind
		s.settleTwinPoints(context.WithoutCancel(ctx), b.TenantID, b.ID, r.ID, nil, true)
	}
	return r, nil
}

// GetReview resumes the exact round without creating or superseding a review card.
func (s *Service) GetReview(ctx context.Context, b *Box, reviewID string) (*Review, error) {
	return s.store.GetReview(ctx, b.TenantID, b.ID, reviewID)
}

// ReviewReportID returns the report id already received for this hand-over round, or an empty string if none. When sandbox_review reads back with reviewId,
// it is what brings the report back regardless of waitSec (otherwise a waitSec 0 read-back gets only status done and needs sandbox_status to find reportId).
func (s *Service) ReviewReportID(ctx context.Context, b *Box, reviewID string) (string, error) {
	return s.store.reviewReportID(ctx, b.TenantID, b.ID, reviewID)
}

// WaitReview keeps the foreground handoff open until this round has a report or is
// finished, superseded or cancelled. Timeouts and caller cancellation never close it.
func (s *Service) WaitReview(ctx context.Context, b *Box, reviewID string, wait time.Duration, tick func(*Review, time.Duration)) (*Review, string, error) {
	if wait <= 0 || wait > ReviewWaitMax {
		return nil, "", userErr(400, "review wait must be positive and at most 30 minutes")
	}
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	started := time.Now()
	var current *Review
	for {
		r, err := s.GetReview(wctx, b, reviewID)
		if err != nil {
			if wctx.Err() != nil {
				break
			}
			return current, "", err
		}
		current = r
		reportID, err := s.store.reviewReportID(wctx, b.TenantID, b.ID, reviewID)
		if err != nil {
			if wctx.Err() != nil {
				break
			}
			return r, "", err
		}
		if reportID != "" || r.Status != ReviewWaiting {
			return r, reportID, nil
		}
		if tick != nil {
			tick(r, time.Since(started))
		}
		select {
		case <-wctx.Done():
			if ctx.Err() != nil {
				return r, "", ctx.Err()
			}
			return r, "", ErrReviewWaitTimeout
		case <-time.After(2 * time.Second):
		}
	}
	if ctx.Err() != nil {
		return current, "", ctx.Err()
	}
	return current, "", ErrReviewWaitTimeout
}

// keepReviewShot takes a picture of the product version at hand-over and returns the stored key, or an empty string if it could not.
// A web product is shot from that service's page, not the box's virtual screen: the agent started the service by command, so the screen usually shows nothing.
// A product on screen (phone, desktop app) is shot from the screen — with a phone attached, boxd returns the phone's own screen.
// Failing to shoot does not block the hand-over — a card without a picture still has the agent's text; no card at all is what would really block the person.
func (s *Service) keepReviewShot(ctx context.Context, b *Box, open, webURL string) (string, []byte) {
	sctx, cancel := context.WithTimeout(ctx, reviewShotMax)
	defer cancel()
	req := ShotRequest{Target: "screen"}
	if open != ReviewOpenBox {
		w, h := orientationSize(b.Orientation)
		req = ShotRequest{Target: "url", URL: webURL, Width: w, Height: h, WaitFor: reviewShotWaitFor}
	}
	shot, err := s.boxd.ShotWith(sctx, b, b.BoxToken, req)
	png := shot.PNG
	if err != nil || len(png) == 0 {
		log.Printf("[boxes] box %s take hand-over picture: %v", b.ID, err)
		return "", nil
	}
	key := ArtifactKey(b.TenantID, b.ID, "review", NewID()+".png")
	if err := s.artifacts.Put(sctx, key, "image/png", png); err != nil {
		log.Printf("[boxes] box %s store hand-over picture: %v", b.ID, err)
		return "", png
	}
	return key, png
}

// ReviewShotURL returns the download URL of the product picture at hand-over, or an empty string if none.
func (s *Service) ReviewShotURL(ctx context.Context, r *Review) string {
	if r.ShotKey == "" {
		return ""
	}
	url, err := s.artifacts.PresignGet(ctx, r.ShotKey, presignGetTTL)
	if err != nil {
		return ""
	}
	return url
}

// ReviewURL is the URL this Ready-for-you item opens: for web, the page the agent chose at hand-over; for the box screen, the no-sign-in share page of the chosen review version.
func (s *Service) ReviewURL(b *Box, r *Review) string {
	if r.Screen {
		return s.ReviewAccessURL(b, r)
	}
	return r.URL
}
