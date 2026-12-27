package boxes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"
)

// account_media.go — sandbox_media: steps that left screen captures across all of this account's boxes (stopped ones included), by time.
// A task run by the embedding app (e.g. a weekly changelog writer) wants the screenshots taken during review without knowing which boxes,
// and there may be more than the 100 boxes sandbox_list returns, so it queries across boxes by time (index from migration 084).
// It only reads the database and never touches boxes.

const (
	accountMediaDefaultLimit = 20
	accountMediaMaxLimit     = 50
)

// AccountMediaQuery is the sandbox_media filter: Since ≤ at < Until (zero values mean mediaRetention ago until now);
// Query matches the box's name and goal and the step's note and summary, case-insensitively; Cursor is the previous page's NextCursor.
type AccountMediaQuery struct {
	Since, Until time.Time
	Query        string
	Cursor       string
	Limit        int
}

// AccountMediaStep is a step that left screen captures, with the box it belongs to; oldest first.
type AccountMediaStep struct {
	At      time.Time   `json:"at"`
	BoxID   string      `json:"boxId"`
	BoxName string      `json:"boxName,omitempty"`
	Goal    string      `json:"goal,omitempty"`
	Kind    string      `json:"kind"`
	Summary string      `json:"summary"`
	Note    string      `json:"note,omitempty"`
	Media   []MediaView `json:"media"`

	id     int64
	stored []StepMedia
}

type AccountMediaPage struct {
	Steps      []AccountMediaStep `json:"steps"`
	NextCursor string             `json:"nextCursor,omitempty"`
}

// mediaCursor is the (at, id) of the previous page's last step; at is in microseconds, matching Postgres precision, so comparisons neither skip nor repeat.
func encodeMediaCursor(at time.Time, id int64) string {
	return base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, "%d.%d", at.UnixMicro(), id))
}

func decodeMediaCursor(s string) (time.Time, int64, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	var us, id int64
	if err == nil {
		_, err = fmt.Sscanf(string(raw), "%d.%d", &us, &id)
	}
	if err != nil || id <= 0 {
		return time.Time{}, 0, userErr(400, "cursor %q is not a nextCursor sandbox_media returned", s)
	}
	return time.UnixMicro(us), id, nil
}

// ListAccountMedia returns this tenant's steps with screen captures in [since, until) whose (at, id) is after the cursor, oldest first,
// at most limit rows. query is a lowercase match string; empty means no filter.
func (s *Store) ListAccountMedia(ctx context.Context, tenantID string, since, until time.Time, query string, afterAt time.Time, afterID int64, limit int) ([]AccountMediaStep, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT e.id, e.at, e.box_id, b.name, b.goal, e.kind, e.summary, e.note, e.media
		FROM box_events e JOIN boxes b ON b.id = e.box_id AND b.tenant_id = e.tenant_id
		WHERE e.tenant_id = $1 AND e.media IS NOT NULL AND e.at >= $2 AND e.at < $3 AND (e.at, e.id) > ($4, $5)
			AND ($6 = '' OR strpos(lower(b.name), $6) > 0 OR strpos(lower(b.goal), $6) > 0
				OR strpos(lower(e.note), $6) > 0 OR strpos(lower(e.summary), $6) > 0)
		ORDER BY e.at, e.id LIMIT $7`, tenantID, since, until, afterAt, afterID, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AccountMediaStep{}
	for rows.Next() {
		var st AccountMediaStep
		var media []byte
		if err := rows.Scan(&st.id, &st.At, &st.BoxID, &st.BoxName, &st.Goal, &st.Kind, &st.Summary, &st.Note, &media); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(media, &st.stored); err != nil {
			log.Printf("[events] reading media of event %d: %v", st.id, err)
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// AccountMedia is sandbox_media: one page of steps with screen captures, the captures replaced by signed download URLs (like SignMedia).
func (s *Service) AccountMedia(ctx context.Context, tenantID string, q AccountMediaQuery) (*AccountMediaPage, error) {
	now := s.now()
	since, until := q.Since, q.Until
	if since.IsZero() {
		since = now.Add(-mediaRetention)
	}
	if until.IsZero() {
		until = now
	}
	if !until.After(since) {
		return nil, userErr(400, "until (%s) must be after since (%s)", until.Format(time.RFC3339), since.Format(time.RFC3339))
	}
	limit := q.Limit
	if limit <= 0 {
		limit = accountMediaDefaultLimit
	}
	limit = min(limit, accountMediaMaxLimit)
	afterAt, afterID := since, int64(0)
	if q.Cursor != "" {
		var err error
		if afterAt, afterID, err = decodeMediaCursor(q.Cursor); err != nil {
			return nil, err
		}
	}
	steps, err := s.store.ListAccountMedia(ctx, tenantID, since, until, strings.ToLower(strings.TrimSpace(q.Query)), afterAt, afterID, limit+1)
	if err != nil {
		return nil, err
	}
	page := &AccountMediaPage{Steps: steps}
	if len(steps) > limit {
		page.Steps = steps[:limit]
		last := page.Steps[limit-1]
		page.NextCursor = encodeMediaCursor(last.At, last.id)
	}
	for i := range page.Steps {
		page.Steps[i].Media = s.signStepMedia(ctx, page.Steps[i].stored)
	}
	return page, nil
}
