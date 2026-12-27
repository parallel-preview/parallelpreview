package boxes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// feedback.go — usage feedback an agent submits after using a box (sandbox_feedback), stored in the feedback table for the
// ParallelPreview team to improve the product. The team reads, updates status and deletes it through /internal/feedback
// (internal_feedback.go).

const (
	feedbackFieldMax = 8000

	FeedbackOpen    = "open"
	FeedbackDone    = "done"
	FeedbackWontfix = "wontfix"
)

var feedbackStatuses = map[string]bool{FeedbackOpen: true, FeedbackDone: true, FeedbackWontfix: true}

// Feedback is one feedback entry; BoxID is optional, and if given must be a box of this tenant (verified by the caller).
type Feedback struct {
	ID          int64     `json:"id"`
	TenantID    string    `json:"tenantId"`
	TenantLogin string    `json:"tenantLogin,omitempty"`
	BoxID       string    `json:"boxId"`
	ClientName  string    `json:"clientName"`
	Task        string    `json:"task"`
	Usage       string    `json:"usage"`
	Problems    string    `json:"problems"`
	Suggestions string    `json:"suggestions"`
	Status      string    `json:"status"`
	TeamNote    string    `json:"teamNote"`
	At          time.Time `json:"at"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// FeedbackFilter holds list conditions; Before is the id of the last entry of the previous page (paging toward older).
type FeedbackFilter struct {
	Status   string
	TenantID string
	BoxID    string
	Since    time.Time
	Before   int64
	Limit    int
}

// FeedbackPatch changes only the fields that are set.
type FeedbackPatch struct {
	Task        *string `json:"task"`
	Usage       *string `json:"usage"`
	Problems    *string `json:"problems"`
	Suggestions *string `json:"suggestions"`
	Status      *string `json:"status"`
	TeamNote    *string `json:"teamNote"`
}

const feedbackColumns = `f.id, f.tenant_id, coalesce(t.github_login, ''), f.box_id, f.client_name, f.task, f.usage, f.problems, f.suggestions,
	f.status, f.team_note, f.at, f.updated_at`

func scanFeedback(row interface{ Scan(...any) error }) (Feedback, error) {
	var f Feedback
	err := row.Scan(&f.ID, &f.TenantID, &f.TenantLogin, &f.BoxID, &f.ClientName, &f.Task, &f.Usage, &f.Problems, &f.Suggestions,
		&f.Status, &f.TeamNote, &f.At, &f.UpdatedAt)
	return f, err
}

func (s *Store) InsertFeedback(ctx context.Context, f Feedback) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `INSERT INTO feedback (tenant_id, box_id, client_name, task, usage, problems, suggestions)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`,
		f.TenantID, f.BoxID, f.ClientName, f.Task, f.Usage, f.Problems, f.Suggestions).Scan(&id)
	return id, err
}

func (s *Store) GetFeedback(ctx context.Context, id int64) (Feedback, error) {
	f, err := scanFeedback(s.db.QueryRowContext(ctx, `SELECT `+feedbackColumns+` FROM feedback f
		LEFT JOIN tenants t ON t.id = f.tenant_id WHERE f.id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return f, ErrNotFound
	}
	return f, err
}

// ListFeedback returns newest first; Limit is given by the caller (1–500).
func (s *Store) ListFeedback(ctx context.Context, q FeedbackFilter) ([]Feedback, error) {
	where := []string{"true"}
	args := []any{}
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, fmt.Sprintf(cond, len(args)))
	}
	if q.Status != "" {
		add("f.status = $%d", q.Status)
	}
	if q.TenantID != "" {
		add("f.tenant_id = $%d", q.TenantID)
	}
	if q.BoxID != "" {
		add("f.box_id = $%d", q.BoxID)
	}
	if !q.Since.IsZero() {
		add("f.at >= $%d", q.Since)
	}
	if q.Before > 0 {
		add("f.id < $%d", q.Before)
	}
	args = append(args, q.Limit)
	rows, err := s.db.QueryContext(ctx, `SELECT `+feedbackColumns+` FROM feedback f LEFT JOIN tenants t ON t.id = f.tenant_id
		WHERE `+strings.Join(where, " AND ")+fmt.Sprintf(` ORDER BY f.id DESC LIMIT $%d`, len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Feedback{}
	for rows.Next() {
		f, err := scanFeedback(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) UpdateFeedback(ctx context.Context, id int64, p FeedbackPatch) error {
	res, err := s.db.ExecContext(ctx, `UPDATE feedback SET
		task = coalesce($2, task), usage = coalesce($3, usage), problems = coalesce($4, problems), suggestions = coalesce($5, suggestions),
		status = coalesce($6, status), team_note = coalesce($7, team_note), updated_at = now()
		WHERE id = $1`, id, p.Task, p.Usage, p.Problems, p.Suggestions, p.Status, p.TeamNote)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteFeedback(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM feedback WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func clipFeedback(text string) string {
	text = strings.TrimSpace(text)
	if len([]rune(text)) > feedbackFieldMax {
		text = string([]rune(text)[:feedbackFieldMax]) + "…"
	}
	return text
}

// SubmitFeedback requires all four fields to have content ("none" when there is nothing to report); overlong text is
// truncated.
func (s *Service) SubmitFeedback(ctx context.Context, f Feedback) (int64, error) {
	f.Task, f.Usage, f.Problems, f.Suggestions = clipFeedback(f.Task), clipFeedback(f.Usage), clipFeedback(f.Problems), clipFeedback(f.Suggestions)
	// List every empty field at once, so the caller can fix them all in one retry instead of being rejected field by field.
	var missing []string
	for _, field := range []struct{ name, value string }{{"task", f.Task}, {"usage", f.Usage}, {"problems", f.Problems}, {"suggestions", f.Suggestions}} {
		if field.value == "" {
			missing = append(missing, field.name)
		}
	}
	switch len(missing) {
	case 0:
	case 1:
		return 0, userErr(400, "%s is required (write \"none\" if there is nothing to report)", missing[0])
	default:
		return 0, userErr(400, "%s are required (write \"none\" in any that has nothing to report)", strings.Join(missing, ", "))
	}
	return s.store.InsertFeedback(ctx, f)
}

// EditFeedback validates status, rejects emptying a content field, and truncates overlong text.
func (s *Service) EditFeedback(ctx context.Context, id int64, p FeedbackPatch) (Feedback, error) {
	if p.Status != nil && !feedbackStatuses[*p.Status] {
		return Feedback{}, userErr(400, "status must be open, done or wontfix")
	}
	for _, field := range []struct {
		name  string
		value *string
	}{{"task", p.Task}, {"usage", p.Usage}, {"problems", p.Problems}, {"suggestions", p.Suggestions}} {
		if field.value == nil {
			continue
		}
		*field.value = clipFeedback(*field.value)
		if *field.value == "" {
			return Feedback{}, userErr(400, "%s cannot be empty", field.name)
		}
	}
	if p.TeamNote != nil {
		*p.TeamNote = clipFeedback(*p.TeamNote)
	}
	if err := s.store.UpdateFeedback(ctx, id, p); err != nil {
		return Feedback{}, err
	}
	return s.store.GetFeedback(ctx, id)
}
