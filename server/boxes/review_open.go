package boxes

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"slices"
	"time"

	"github.com/parallel-preview/parallelpreview/server/brand"
	"github.com/parallel-preview/parallelpreview/server/lang"
)

// review_open.go: whether a review was opened by a person (migration 103).
//
// Why: if the AI hands over versions that nobody ever opens, ParallelPreview is just a remote computer.
// Recording when each one is first opened gives the share of reviews opened, and tells the AI at hand-over whether the person is looking at all (ReviewHistoryOf).
// control logs three lines per review: [review] created, [review] opened, [review] report (plus [review] emailed if a reminder was sent),
// so the open rate can be computed with CloudWatch Logs Insights without touching the database.

// HowItWorksURL is the canonical page on how the product is really used (the how-it-works doc, same path in every language, on brand.SiteURL): how a person opens what the AI handed over,
// how to give feedback, and how feedback gets back to the AI. Review and design tool results and reminder emails link only here instead of repeating the explanation.
// Traditional Chinese is at the root, other languages under /<lang>/; with no language chosen, the English page is used.
func HowItWorksURL(language string) string {
	switch {
	case language == lang.ZhHant:
		return brand.SiteURL + "/docs/how-it-works/"
	case !slices.Contains(lang.Supported, language):
		language = lang.En
	}
	return brand.SiteURL + "/" + language + "/docs/how-it-works/"
}

// Where a review was opened from (reviews.opened_via).
const (
	// ReviewOpenedLink is opened via a share link (the review page's link access), by the account owner or a colleague.
	ReviewOpenedLink = "link"
	// ReviewOpenedApp is the account owner signed into the app opening this box or using it.
	ReviewOpenedApp = "app"
	// ReviewOpenedReport is a report sent without an open recorded first (older app).
	ReviewOpenedReport = "report"
)

// MarkReviewOpened records the first time a review is opened. An empty reviewID means the box's waiting one (the app does not know which when opening a box).
// Does nothing if already recorded or nothing is waiting; failures are only logged and never block opening.
func (s *Service) MarkReviewOpened(ctx context.Context, b *Box, reviewID, via string) {
	r, err := s.store.markReviewOpened(ctx, b.ID, reviewID, via)
	if err != nil {
		log.Printf("[review] record review opened box=%s review=%s: %v", b.ID, reviewID, err)
		return
	}
	if r == nil {
		return
	}
	log.Printf("[review] opened tenant=%s box=%s review=%s via=%s after=%ds employee=%v", r.TenantID, r.BoxID, r.ID, via, int(r.OpenedAt.Sub(r.CreatedAt).Seconds()), b.Employee)
}

// markReviewOpened only touches a review not yet recorded and returns it; nil if there is nothing to record.
// With a reviewID, status does not matter (the review is already closed when the person sends a report); without one, only the box's waiting review is looked up.
// The app checks in every minute while a box is open (wake), so each case gets its own statement to use the primary key and the "box's waiting review" index.
func (s *Store) markReviewOpened(ctx context.Context, boxID, reviewID, via string) (*Review, error) {
	q := `UPDATE reviews SET opened_at = now(), opened_via = $2 WHERE box_id = $1 AND status = 'waiting' AND opened_at IS NULL RETURNING ` + reviewCols
	args := []any{boxID, via}
	if reviewID != "" {
		q = `UPDATE reviews SET opened_at = now(), opened_via = $2 WHERE id = $3 AND box_id = $1 AND opened_at IS NULL RETURNING ` + reviewCols
		args = append(args, reviewID)
	}
	r, err := scanReview(s.db.QueryRowContext(ctx, q, args...))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return r, err
}

// ReviewHistory is how this account's reviews have been opened, used at hand-over to decide what else to tell the person (mcp's tellThePerson).
type ReviewHistory struct {
	// OpenedAny is whether any review of this account was ever opened.
	OpenedAny bool
	// UnopenedInARow is how many reviews were handed over after the last opened one (all of them if none was opened), none opened; exceptID is not counted.
	UnopenedInARow int
}

// ReviewHistoryOf computes this account's ReviewHistory; exceptID is the one just handed over (nobody has had time to open it).
func (s *Service) ReviewHistoryOf(ctx context.Context, tenantID, exceptID string) (ReviewHistory, error) {
	var h ReviewHistory
	var lastOpened sql.NullTime
	err := s.store.db.QueryRowContext(ctx, `SELECT max(created_at) FROM reviews WHERE tenant_id = $1 AND opened_at IS NOT NULL`, tenantID).Scan(&lastOpened)
	if err != nil {
		return h, err
	}
	h.OpenedAny = lastOpened.Valid
	since := time.Time{}
	if lastOpened.Valid {
		since = lastOpened.Time
	}
	err = s.store.db.QueryRowContext(ctx, `SELECT count(*) FROM reviews WHERE tenant_id = $1 AND id <> $2 AND opened_at IS NULL AND created_at > $3`,
		tenantID, exceptID, since).Scan(&h.UnopenedInARow)
	return h, err
}
