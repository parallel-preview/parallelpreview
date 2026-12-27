package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
)

type reviewAccessKey struct{}
type reviewAccess struct {
	// claims.ReviewID is the review this request actually maps to: the link's own review (still waiting, or someone sent feedback or passed it and the AI has not handed over the next one),
	// or the newer review if the same box has handed over a new one.
	claims ReviewAccessToken
	token  string
	// linked is the link's original review (differs from claims.ReviewID once it moved to a newer one).
	linked string
	// publishID is set for a tester who came in through a "published for testing" link (pb1): the published test they are testing; reports go to the publisher, not the AI. Empty for handover links.
	publishID string
}

// covers is the review the link holder may touch: the link's original one, or the newer one the link followed to.
func (g reviewAccess) covers(reviewID string) bool {
	return reviewID == g.claims.ReviewID || reviewID == g.linked
}

func reviewGuest(ctx context.Context) (reviewAccess, bool) {
	g, ok := ctx.Value(reviewAccessKey{}).(reviewAccess)
	return g, ok
}

func reviewTokenBoxID(token string) string {
	parts := strings.Split(token, ".")
	if (len(parts) != 5 || parts[0] != reviewAccessTokenVersion) && (len(parts) != 4 || parts[0] != publishAccessTokenVersion) {
		return ""
	}
	return parts[1]
}

// guestLinkToken is a token for someone coming in by link rather than as the account: a handover link (rv1) or a published-for-testing link (pb1).
func guestLinkToken(token string) bool {
	return strings.HasPrefix(token, reviewAccessTokenVersion+".") || strings.HasPrefix(token, publishAccessTokenVersion+".")
}

// reviewLinkOpen is the box state in which its handover link can be issued and opened: the box still exists, or is archived (opening restores it from the cold snapshot, cold.go).
// Both issuing (ReviewAccessToken) and verifying (AuthorizeReviewAccessToken) use this rule.
func reviewLinkOpen(b *Box) bool {
	return b.TenantID != "" && (!Final(b.Status) || b.Archived()) && b.Status != StatusStopping
}

// ReviewAccessToken expires with the waiting review, never later than seven days after submission.
func (s *Service) ReviewAccessToken(b *Box, rev *Review) string {
	if b == nil || rev == nil || rev.BoxID != b.ID || rev.TenantID != b.TenantID || rev.Status != ReviewWaiting || rev.ClosedAt != nil || rev.CreatedAt.IsZero() || !reviewLinkOpen(b) {
		return ""
	}
	exp := rev.CreatedAt.Add(ReviewAccessTTL)
	if !s.now().Before(exp) {
		return ""
	}
	return s.signer.MintReviewAccessToken(b.ID, rev.ID, exp)
}

// The capability stays in the URL fragment, away from server request logs and referrers.
func (s *Service) ReviewAccessURL(b *Box, rev *Review) string {
	token := s.ReviewAccessToken(b, rev)
	if token == "" {
		return ""
	}
	return strings.TrimRight(s.appURL, "/") + "/review/" + url.PathEscape(b.ID) + "/" + url.PathEscape(rev.ID) + "#" + token
}

// AuthorizeReviewAccessToken verifies someone coming in by link: a handover link (rv1) or a published-for-testing link (pb1, publish_access.go),
// returning the box and the review the link maps to now. The takeover screen, speech-to-text and REST all use this one check.
func (s *Service) AuthorizeReviewAccessToken(ctx context.Context, boxID, token string) (*Box, *Review, error) {
	if strings.HasPrefix(token, publishAccessTokenVersion+".") {
		b, rev, _, err := s.authorizePublishAccess(ctx, boxID, token)
		return b, rev, err
	}
	claims, err := s.signer.VerifyReviewAccessToken(boxID, token, s.now())
	if err != nil {
		return nil, nil, userErr(http.StatusUnauthorized, "review access expired or unavailable")
	}
	b, err := s.store.Get(ctx, boxID)
	if err != nil {
		return nil, nil, err
	}
	if !reviewLinkOpen(b) {
		return nil, nil, userErr(http.StatusUnauthorized, "review access expired or unavailable")
	}
	rev, err := s.store.GetWaitingReviewByBox(ctx, boxID)
	if errors.Is(err, ErrNotFound) {
		// No waiting review: someone sent feedback on or passed the latest one, and the AI has not handed over the next. The same link may have gone to several people, so it still opens and still takes feedback.
		rev, err = s.store.LatestClosedReviewByBox(ctx, boxID)
	}
	if err != nil || rev.TenantID != b.TenantID || claims.Exp.After(rev.CreatedAt.Add(ReviewAccessTTL)) {
		return nil, nil, userErr(http.StatusUnauthorized, "review access expired or unavailable")
	}
	if rev.ID != claims.ReviewID && !s.reviewLinkFollows(ctx, b, claims.ReviewID, rev) {
		return nil, nil, userErr(http.StatusUnauthorized, "review access expired or unavailable")
	}
	return b, rev, nil
}

// reviewLinkFollows: when the link's review has ended (feedback sent, passed, or replaced by a newer one) and the same box later handed over a new one,
// the same link opens the new one. The link holder is the one trying this box, and the next version the AI made from their feedback is for them too;
// otherwise their link would stay on the old review, only the AI would know about the next version, and the back-and-forth would break on the second round.
// The link still expires 7 days after its original review was handed over (signed in the token); following does not extend it.
func (s *Service) reviewLinkFollows(ctx context.Context, b *Box, linkedID string, current *Review) bool {
	linked, err := s.store.GetReview(ctx, b.TenantID, b.ID, linkedID)
	if err != nil || linked.Status == ReviewWaiting {
		return false
	}
	return current.CreatedAt.After(linked.CreatedAt)
}

// Only these REST handlers can receive an owner tenant context from a review capability.
// Other API groups keep their normal authentication, and Relay never receives this principal.
func reviewAccessAllowed(method, route string) bool {
	if method == http.MethodGet {
		switch route {
		case "/v1/boxes/:id", "/v1/boxes/:id/review-access", "/v1/boxes/:id/media", "/v1/boxes/:id/events", "/v1/boxes/:id/running", "/v1/boxes/:id/messages", "/v1/boxes/:id/twin":
			return true
		}
	}
	if method == http.MethodPost {
		switch route {
		case "/v1/boxes/:id/reports", "/v1/boxes/:id/review/done", "/v1/boxes/:id/view-token", "/v1/boxes/:id/wake", "/v1/boxes/:id/twin/seen", "/v1/boxes/:id/twin/send", "/v1/transcription/token":
			return true
		}
	}
	return false
}

func (a *REST) authenticateReview(c *gin.Context, token string) bool {
	boxID := c.Param("id")
	if c.FullPath() == "/v1/transcription/token" {
		boxID = reviewTokenBoxID(token)
	}
	if strings.HasPrefix(token, publishAccessTokenVersion+".") {
		return a.authenticatePublish(c, boxID, token)
	}
	if !reviewAccessAllowed(c.Request.Method, c.FullPath()) {
		c.JSON(http.StatusForbidden, gin.H{"error": "review access does not permit this action"})
		return false
	}
	b, rev, err := a.svc.AuthorizeReviewAccessToken(c.Request.Context(), boxID, token)
	if err != nil {
		WriteError(c, err)
		return false
	}
	claims, err := a.svc.signer.VerifyReviewAccessToken(b.ID, token, a.svc.now())
	if err != nil {
		WriteError(c, userErr(http.StatusUnauthorized, "review access expired or unavailable"))
		return false
	}
	linked := claims.ReviewID
	claims.ReviewID = rev.ID
	ctx := context.WithValue(c.Request.Context(), reviewAccessKey{}, reviewAccess{claims: claims, token: token, linked: linked})
	ctx = WithPrincipal(ctx, Principal{TenantID: b.TenantID})
	c.Request = c.Request.WithContext(ctx)
	return true
}

func (a *REST) reviewStatus(c *gin.Context, b *Box) StatusView {
	v := a.svc.Status(c.Request.Context(), b)
	if _, guest := reviewGuest(c.Request.Context()); guest {
		// Never disclose a general takeover token, tenant registry or links to other boxes.
		v.Takeover, v.Registry, v.Links, v.LinkedFrom = nil, nil, nil, nil
		v.SecretNames = nil
		// The origin is the account owner's own conversation (a deep link into their AI client), not for people coming in by a shared link.
		v.OriginURL = ""
		v.Services = reviewServices(v.Services)
	}
	return v
}

// Guests need the page's own services, not its environment or links to other boxes.
func reviewServices(services []ServiceView) []ServiceView {
	if services == nil {
		return nil
	}
	visible := make([]ServiceView, 0, len(services))
	for _, service := range services {
		if service.IsLink() {
			continue
		}
		service.Env = nil
		visible = append(visible, service)
	}
	return visible
}

func (a *REST) reviewAccessInfo(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	// A link holder gets the review the link maps to (feedback may have been sent and the AI not handed over the next yet); the account owner gets the one the box is waiting on.
	g, guest := reviewGuest(c.Request.Context())
	var rev *Review
	var err error
	if guest {
		rev, err = a.svc.store.GetReview(c.Request.Context(), b.TenantID, b.ID, g.claims.ReviewID)
	} else {
		rev, err = a.svc.store.GetWaitingReviewByBox(c.Request.Context(), b.ID)
	}
	if err != nil {
		WriteError(c, err)
		return
	}
	via := ReviewOpenedApp
	if guest {
		via = ReviewOpenedLink
	}
	a.svc.MarkReviewOpened(c.Request.Context(), b, rev.ID, via)
	sum := a.summary(b)
	if _, guest := reviewGuest(c.Request.Context()); guest {
		sum.Services = reviewServices(sum.Services)
		sum.OriginURL = ""
	}
	sum.Review = &reviewView{ID: rev.ID, What: rev.What, URL: a.svc.ReviewURL(b, rev), Screen: rev.Screen,
		ShotURL: a.svc.ReviewShotURL(c.Request.Context(), rev), CreatedAt: rev.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00"), Status: rev.Status}
	if rev.Status == ReviewDone {
		// Someone pressed "done, passed" on the link's review: the page switches to passed and no longer shows the report box.
		if passed, err := a.svc.store.PassedReviews(c.Request.Context(), b.TenantID, []string{rev.ID}); err != nil {
			log.Printf("[review] read whether review passed review=%s: %v", rev.ID, err)
		} else {
			sum.Review.Passed = passed[rev.ID]
		}
	}
	if conversations, err := a.svc.store.ReviewConversations(c.Request.Context(), b.TenantID, []string{rev.ID}); err != nil {
		log.Printf("[review] read AI conversation the review returns to review=%s: %v", rev.ID, err)
	} else if conv, ok := conversations[rev.ID]; ok {
		sum.Review.Conversation = &conv
	}
	// The link followed to a newer review: give that review's no-sign-in URL so the page switches to it (the review in the URL and where feedback is recorded then match).
	if g, guest := reviewGuest(c.Request.Context()); guest && g.linked != rev.ID {
		sum.Review.ShareURL = a.svc.ReviewAccessURL(b, rev)
	}
	// A tester of a published test: the reward and slots shown in the top line.
	if g, guest := reviewGuest(c.Request.Context()); guest && g.publishID != "" {
		if sum.Publish, err = a.svc.publishGuestInfo(c.Request.Context(), b.TenantID, g.publishID); err != nil {
			WriteError(c, err)
			return
		}
	}
	c.JSON(http.StatusOK, sum)
}

// Scope report submission to the capability's review before the existing transaction runs.
func (a *REST) reviewReport(c *gin.Context) {
	g, guest := reviewGuest(c.Request.Context())
	if !guest {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, reportMaxBytes)
	if err := c.Request.ParseMultipartForm(4 << 20); err != nil {
		WriteError(c, userErr(http.StatusBadRequest, "invalid report or report exceeds 128 MB"))
		c.Abort()
		return
	}
	defer c.Request.MultipartForm.RemoveAll()
	raw := c.Request.PostForm.Get("report")
	var report HumanReport
	if len(raw) > 2<<20 || json.Unmarshal([]byte(raw), &report) != nil {
		WriteError(c, userErr(http.StatusBadRequest, "invalid report"))
		c.Abort()
		return
	}
	if report.ReviewID != "" && !g.covers(report.ReviewID) {
		WriteError(c, userErr(http.StatusForbidden, "review access is for another review"))
		c.Abort()
		return
	}
	report.ReviewID = g.claims.ReviewID
	encoded, _ := json.Marshal(report)
	c.Request.PostForm.Set("report", string(encoded))
	c.Request.Form.Set("report", string(encoded))
	c.Request.MultipartForm.Value["report"] = []string{string(encoded)}
	c.Next()
}
