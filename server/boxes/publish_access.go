package boxes

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
)

// Published test link (pb1): a tester opens the version the box is currently handing over. It uses the same guest permissions
// as the review link (rv1, reviewAccessAllowed); the differences are that reports go to the publisher (the publish target in
// reports.go), the tester cannot press "Reviewed, passed", the link follows each new version, and it stops working once the
// published test is closed.

// currentReview is the version the box is currently handing over: the one still waiting, or else the latest one (someone sent
// feedback and the AI has not handed over the next version yet).
func (s *Service) currentReview(ctx context.Context, boxID string) (*Review, error) {
	rev, err := s.store.GetWaitingReviewByBox(ctx, boxID)
	if errors.Is(err, ErrNotFound) {
		rev, err = s.store.LatestClosedReviewByBox(ctx, boxID)
	}
	return rev, err
}

func (s *Service) authorizePublishAccess(ctx context.Context, boxID, token string) (*Box, *Review, *Publish, error) {
	denied := userErr(http.StatusUnauthorized, "this test link is closed or unavailable")
	publishID, err := s.signer.VerifyPublishAccessToken(boxID, token)
	if err != nil {
		return nil, nil, nil, denied
	}
	b, err := s.store.Get(ctx, boxID)
	if err != nil {
		return nil, nil, nil, err
	}
	if !reviewLinkOpen(b) {
		return nil, nil, nil, denied
	}
	p, err := s.store.GetPublish(ctx, b.TenantID, publishID)
	if errors.Is(err, ErrNotFound) || (err == nil && (p.BoxID != b.ID || p.ClosedAt != nil)) {
		return nil, nil, nil, denied
	}
	if err != nil {
		return nil, nil, nil, err
	}
	rev, err := s.currentReview(ctx, b.ID)
	if errors.Is(err, ErrNotFound) || (err == nil && rev.TenantID != b.TenantID) {
		return nil, nil, nil, denied
	}
	if err != nil {
		return nil, nil, nil, err
	}
	return b, rev, p, nil
}

// PublishURL is the link the publisher gives to testers. Its second path segment is the publish record, not a version: the
// link always opens the version the box is currently handing over.
func (s *Service) PublishURL(b *Box, p *Publish) string {
	token := s.signer.MintPublishAccessToken(b.ID, p.ID)
	return strings.TrimRight(s.appURL, "/") + "/review/" + url.PathEscape(b.ID) + "/" + url.PathEscape(p.ID) + "#" + token
}

func (a *REST) authenticatePublish(c *gin.Context, boxID, token string) bool {
	// Same guest permissions as the review link, plus claiming credits and keeping an account after reporting; "Reviewed, passed"
	// is not allowed (reports go to the publisher).
	if c.FullPath() == "/v1/boxes/:id/review/done" || !(reviewAccessAllowed(c.Request.Method, c.FullPath()) || publishTesterRoute(c.Request.Method, c.FullPath())) {
		c.JSON(http.StatusForbidden, gin.H{"error": "this test link does not permit this action"})
		return false
	}
	b, rev, p, err := a.svc.authorizePublishAccess(c.Request.Context(), boxID, token)
	if err != nil {
		WriteError(c, err)
		return false
	}
	g := reviewAccess{claims: ReviewAccessToken{BoxID: b.ID, ReviewID: rev.ID}, token: token, linked: rev.ID, publishID: p.ID}
	ctx := context.WithValue(c.Request.Context(), reviewAccessKey{}, g)
	ctx = WithPrincipal(ctx, Principal{TenantID: b.TenantID})
	c.Request = c.Request.WithContext(ctx)
	return true
}

// publishGuestView is the top line of the tester page: the reward and how many slots are left (only slots when there is no reward).
type publishGuestView struct {
	RewardKind   string `json:"rewardKind"`
	RewardAmount int    `json:"rewardAmount"`
	SlotsLeft    int    `json:"slotsLeft"`
}

func (s *Service) publishGuestInfo(ctx context.Context, tenantID, publishID string) (*publishGuestView, error) {
	p, err := s.store.GetPublish(ctx, tenantID, publishID)
	if err != nil {
		return nil, err
	}
	taken, err := s.store.publishHumansTaken(ctx, s.store.db, p.ID)
	if err != nil {
		return nil, err
	}
	return &publishGuestView{RewardKind: p.RewardKind, RewardAmount: p.RewardAmount, SlotsLeft: max(0, p.Humans-taken)}, nil
}
