package boxes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/lib/pq"
)

// events.go — box activity log.
// Every MCP and REST action goes through control, so "the agent runs bash" is one exec event.
// Only a summary of the action is recorded, never its output: output can be large and may contain customer secrets.

const (
	EventExec     = "exec"
	EventBuild    = "build"
	EventSync     = "sync"
	EventWire     = "wire"
	EventShot     = "shot"
	EventDevice   = "device"
	EventStart    = "start"
	EventStop     = "stop"
	EventTakeover = "takeover"
	EventReview   = "review"
	EventReturn   = "return"
	EventSay      = "say"

	eventSummaryMax = 200
	// eventRetention is how long steps without screenshots, recordings, messages and agent heartbeats are kept.
	eventRetention = 7 * 24 * time.Hour
	// mediaRetention is how long steps with screenshots are kept: the weekly digest (each Monday, covering the previous Monday to
	// Sunday) must still find screenshots taken while checking the work during development.
	// Recordings take space, so their files are deleted after eventRetention; the step itself stays with its screenshots.
	mediaRetention = 30 * 24 * time.Hour
)

const (
	ActorHuman = "human"

	DetailBackground = "background"
	DetailReused     = "reused"
	DetailRecord     = "record" // shot: a segment the agent recorded itself with sandbox_shot (self-test before handover, selftest.go)
)

// BoxEvent's Summary holds only raw content (command, directory, service name, message, note) and no text in any language; the app
// builds sentences in the viewer's language.
type BoxEvent struct {
	At      time.Time `json:"at"`
	Kind    string    `json:"kind"`
	Summary string    `json:"summary"`
	Target  string    `json:"target,omitempty"` // directory uploaded or built
	Note    string    `json:"note,omitempty"`   // one-line note written by the agent
	// Setup is how the self-test recording was made (account, data, screen size, which version), written by record describe after the
	// agent stops recording (selftest.go)
	Setup  string `json:"setup,omitempty"`
	Actor  string `json:"actor,omitempty"`  // ActorHuman; empty for the agent and the platform
	Detail string `json:"detail,omitempty"` // DetailBackground for exec, DetailReused for build, box or external for wire
	MS     *int   `json:"ms,omitempty"`
	OK     bool   `json:"ok"`
	// ExitCode/Signal/TimedOut are the result of a foreground command (not yet known when a background command starts); Error is an
	// error on the platform side
	// (box did not respond, taken over by a person, call dropped midway), one line, never the command's output. An agent taking over or
	// retrying reads these fields to know whether that step actually succeeded.
	ExitCode *int   `json:"exitCode,omitempty"`
	Signal   string `json:"signal,omitempty"`
	TimedOut bool   `json:"timedOut,omitempty"`
	Error    string `json:"error,omitempty"`
	// Media is the images this step left (signed download URLs), filled only by the app's REST and sandbox_media; sandbox_status steps[]
	// does not include it.
	// Steps hidden by a handover with clearActivity (hidden_at, migration 085) are listed only by sandbox_media, not by the timeline,
	// the app or the list.
	Media []MediaView `json:"media,omitempty"`

	id     int64
	stored []StepMedia
}

const (
	MediaVideo = "video"
	MediaImage = "image"
)

// StepMedia is one file in box_events.media (migration 061).
type StepMedia struct {
	Kind        string `json:"kind"`
	Key         string `json:"key"`
	Bytes       int64  `json:"bytes,omitempty"`
	DurationSec int    `json:"durationSec,omitempty"`
	// AtMs and Note are a step of a self-test recording (selftest.go): this screenshot's position in that recording, and what the agent
	// wrote this step did (the title the person reads in the app).
	// Width and Height are the screenshot's pixel size; Detail and Looks are the description paragraphs and the spots to look at (green
	// boxes, DescribeTest) the agent adds after viewing it.
	AtMs   *int64   `json:"atMs,omitempty"`
	Note   string   `json:"note,omitempty"`
	Width  int      `json:"width,omitempty"`
	Height int      `json:"height,omitempty"`
	Detail []string `json:"detail,omitempty"`
	Looks  []Look   `json:"looks,omitempty"`
}

// MediaView is for the app: keys are replaced with signed URLs.
type MediaView struct {
	Kind        string   `json:"kind"`
	URL         string   `json:"url"`
	Bytes       int64    `json:"bytes,omitempty"`
	DurationSec int      `json:"durationSec,omitempty"`
	AtMs        *int64   `json:"atMs,omitempty"`
	Note        string   `json:"note,omitempty"`
	Width       int      `json:"width,omitempty"`
	Height      int      `json:"height,omitempty"`
	Detail      []string `json:"detail,omitempty"`
	Looks       []Look   `json:"looks,omitempty"`
}

type eventFields struct {
	Kind, Summary, Target, Note, Actor, Detail string
	// Repo is set only by sync: the repo name the adapter gives when the local copy is a git working tree. The list page's labels use
	// only this.
	Repo string
	// Media is images available right away (sandbox_shot); the segment exec records automatically is added later (SetBoxEventMedia).
	Media []StepMedia
	// ExitCode, Signal, TimedOut, Error: see BoxEvent (migration 080).
	ExitCode *int
	Signal   string
	TimedOut bool
	Error    string
}

// setOutcome fills in the result of this exec step: the foreground command's exit code, signal and timeout; or, when the platform
// failed or the call returned early, a one-line summary (no output, no box private addresses).
func (f *eventFields) setOutcome(req ExecRequest, res ExecResult, err error) {
	if err == nil {
		switch {
		case res.StillRunning:
			f.Error = "the call returned at the caller's time limit before the command finished; it kept running on the box until it ended or timeoutSec ran out: sandbox_procs wait with bgId " + req.ID + " returns its result"
		case !req.Background:
			code := res.ExitCode
			f.ExitCode, f.Signal, f.TimedOut = &code, res.Signal, res.TimedOut
		}
		return
	}
	f.Error = stepError(err, req.ID)
}

// stepError is the platform error recorded on a step: the reason boxd itself gave, or one of a few known cases; never the raw
// connection error (it contains the box's private address).
func stepError(err error, execID string) string {
	var be *BoxdError
	switch {
	case errors.As(err, &be) && be.Takeover:
		return "a person had taken the box over"
	case errors.As(err, &be):
		return trimSummary(be.Message)
	case errors.Is(err, context.Canceled) && execID != "":
		return "the call was closed before the command finished; it kept running on the box until it ended or timeoutSec ran out: sandbox_procs wait with bgId " + execID + " returns its result"
	case errors.Is(err, context.Canceled):
		return "the call was closed before the command finished"
	case errors.Is(err, ErrBoxUnreachable):
		return "the box did not respond"
	}
	return "the call failed before the box answered"
}

// trimSummary truncates by character: cutting by byte can split a multi-byte character, Postgres rejects invalid UTF-8, and the event
// would not be written.
func trimSummary(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if r := []rune(s); len(r) > eventSummaryMax {
		return string(r[:eventSummaryMax]) + "…"
	}
	return s
}

// InsertBoxEvent records an activity and returns its id (used to attach images later).
func (s *Store) InsertBoxEvent(ctx context.Context, tenantID, boxID string, f eventFields, ms *int, ok bool) (int64, error) {
	var t, repo, media any
	if f.Target != "" {
		t = f.Target
	}
	if f.Repo != "" {
		repo = f.Repo
	}
	if len(f.Media) > 0 {
		raw, err := json.Marshal(f.Media)
		if err != nil {
			return 0, err
		}
		media = raw
	}
	var id int64
	var signal, stepErr any
	if f.Signal != "" {
		signal = f.Signal
	}
	if f.Error != "" {
		stepErr = f.Error
	}
	err := s.db.QueryRowContext(ctx, `INSERT INTO box_events (tenant_id, box_id, kind, summary, target, note, actor, detail, ms, ok, repo, media, exit_code, signal, timed_out, error)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16) RETURNING id`,
		tenantID, boxID, f.Kind, trimSummary(f.Summary), t, trimSummary(f.Note), f.Actor, f.Detail, ms, ok, repo, media, f.ExitCode, signal, f.TimedOut, stepErr).Scan(&id)
	return id, err
}

// SetBoxEventMedia attaches images obtained after the fact (recorded automatically by exec) to that activity.
func (s *Store) SetBoxEventMedia(ctx context.Context, id int64, media []StepMedia) error {
	raw, err := json.Marshal(media)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE box_events SET media = $2 WHERE id = $1`, id, raw)
	return err
}

// ListBoxMedia returns this box's steps that have images, oldest first (reads like a sequence), at most limit (the most recent ones).
func (s *Store) ListBoxMedia(ctx context.Context, boxID string, limit int) ([]BoxEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `SELECT * FROM (
			SELECT id, at, kind, summary, coalesce(target, ''), note, actor, detail, ms, ok, media,
				exit_code, coalesce(signal, ''), timed_out, coalesce(error, ''), setup FROM box_events
			WHERE box_id = $1 AND media IS NOT NULL AND hidden_at IS NULL ORDER BY at DESC, id DESC LIMIT $2
		) t ORDER BY at, id`, boxID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEventsWithMedia(rows)
}

// BoxMediaCounts returns the number of steps with images per box, for the list card's "Screenshots and recordings · N".
func (s *Store) BoxMediaCounts(ctx context.Context, boxIDs []string) (map[string]int, error) {
	out := map[string]int{}
	if len(boxIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT box_id, count(*) FROM box_events
		WHERE box_id = ANY($1) AND media IS NOT NULL AND hidden_at IS NULL GROUP BY box_id`, pq.Array(boxIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

func scanEventsWithMedia(rows *sql.Rows) ([]BoxEvent, error) {
	out := []BoxEvent{}
	for rows.Next() {
		var e BoxEvent
		var ms, exitCode sql.NullInt64
		var media []byte
		if err := rows.Scan(&e.id, &e.At, &e.Kind, &e.Summary, &e.Target, &e.Note, &e.Actor, &e.Detail, &ms, &e.OK, &media,
			&exitCode, &e.Signal, &e.TimedOut, &e.Error, &e.Setup); err != nil {
			return nil, err
		}
		if ms.Valid {
			n := int(ms.Int64)
			e.MS = &n
		}
		if exitCode.Valid {
			n := int(exitCode.Int64)
			e.ExitCode = &n
		}
		if len(media) > 0 {
			if err := json.Unmarshal(media, &e.stored); err != nil {
				log.Printf("[events] read media of event %d: %v", e.id, err)
			}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// BoxRepos returns which repos these boxes contain (most recently synced first), used as labels on the list page.
// Only synced git working trees count: scratch directories (tools, deps, temporary copies) are not repos and should not appear on cards.
func (s *Store) BoxRepos(ctx context.Context, boxIDs []string) (map[string][]string, error) {
	out := map[string][]string{}
	if len(boxIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT box_id, repo FROM (
			SELECT box_id, repo, max(at) AS last_at FROM box_events
			WHERE box_id = ANY($1) AND repo IS NOT NULL AND repo <> '' AND hidden_at IS NULL
			GROUP BY box_id, repo
		) t ORDER BY box_id, last_at DESC`, pq.Array(boxIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, target string
		if err := rows.Scan(&id, &target); err != nil {
			return nil, err
		}
		if len(out[id]) < 8 {
			out[id] = append(out[id], target)
		}
	}
	return out, rows.Err()
}

func (s *Store) ListBoxEvents(ctx context.Context, boxID string, limit int) ([]BoxEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, at, kind, summary, coalesce(target, ''), note, actor, detail, ms, ok, media,
			exit_code, coalesce(signal, ''), timed_out, coalesce(error, ''), setup FROM box_events
		WHERE box_id = $1 AND hidden_at IS NULL ORDER BY at DESC, id DESC LIMIT $2`, boxID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEventsWithMedia(rows)
}

// recentNotesShown is how many recent notes sandbox_list attaches to each box.
const recentNotesShown = 3

// RecentNotes returns the notes of the last few steps for each of a batch of boxes (note: the line sandbox_exec and others carry),
// oldest first; steps without a note do not count.
// sandbox_list uses it so an agent can tell what other boxes are doing and which test account they use without calling
// sandbox_status on each.
func (s *Store) RecentNotes(ctx context.Context, boxIDs []string, n int) (map[string][]string, error) {
	out := map[string][]string{}
	if len(boxIDs) == 0 || n <= 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT box_id, note FROM (
			SELECT box_id, note, at, id, row_number() OVER (PARTITION BY box_id ORDER BY at DESC, id DESC) AS rn
			FROM box_events WHERE box_id = ANY($1) AND COALESCE(note, '') <> '' AND hidden_at IS NULL
		) t WHERE rn <= $2 ORDER BY box_id, at, id`, pq.Array(boxIDs), n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, note string
		if err := rows.Scan(&id, &note); err != nil {
			return nil, err
		}
		out[id] = append(out[id], note)
	}
	return out, rows.Err()
}

// LastBoxEvents returns the latest event for each of a batch of boxes, for the box list.
func (s *Store) LastBoxEvents(ctx context.Context, boxIDs []string) (map[string]BoxEvent, error) {
	out := map[string]BoxEvent{}
	if len(boxIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT ON (box_id) box_id, at, kind, summary, coalesce(target, ''), note, actor, detail, ms, ok
		FROM box_events WHERE box_id = ANY($1) AND hidden_at IS NULL ORDER BY box_id, at DESC`, pq.Array(boxIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var e BoxEvent
		var ms sql.NullInt64
		if err := rows.Scan(&id, &e.At, &e.Kind, &e.Summary, &e.Target, &e.Note, &e.Actor, &e.Detail, &ms, &e.OK); err != nil {
			return nil, err
		}
		if ms.Valid {
			n := int(ms.Int64)
			e.MS = &n
		}
		out[id] = e
	}
	return out, rows.Err()
}

// DeleteOldBoxEvents deletes expired activity, called by the sweep: steps without screenshots are kept for eventRetention, those with
// screenshots for mediaRetention;
// recordings older than eventRetention are removed from the media of the steps that remain. Returns how many rows were deleted and the
// keys of deleted steps' media and removed recordings (the caller deletes the files).
func (s *Store) DeleteOldBoxEvents(ctx context.Context, now time.Time) (int64, []string, error) {
	rows, err := s.db.QueryContext(ctx, `DELETE FROM box_events
		WHERE at < $2 OR (at < $1 AND (media IS NULL OR NOT media @> '[{"kind":"image"}]'::jsonb))
		RETURNING media`, now.Add(-eventRetention), now.Add(-mediaRetention))
	if err != nil {
		return 0, nil, err
	}
	n, keys, err := collectEventMedia(rows)
	rows.Close()
	if err != nil {
		return n, keys, err
	}
	// The old steps that remain all have screenshots; remove their recordings from media and return those for file deletion.
	rows, err = s.db.QueryContext(ctx, `WITH old AS (
			SELECT id, media FROM box_events WHERE at < $1 AND media @> '[{"kind":"video"}]'::jsonb FOR UPDATE
		)
		UPDATE box_events e SET media = (
			SELECT jsonb_agg(m ORDER BY i) FROM jsonb_array_elements(old.media) WITH ORDINALITY AS x(m, i) WHERE m->>'kind' IS DISTINCT FROM 'video'
		)
		FROM old WHERE e.id = old.id
		RETURNING (SELECT jsonb_agg(m) FROM jsonb_array_elements(old.media) AS y(m) WHERE m->>'kind' = 'video')`, now.Add(-eventRetention))
	if err != nil {
		return n, keys, err
	}
	defer rows.Close()
	_, videos, err := collectEventMedia(rows)
	return n, append(keys, videos...), err
}

// collectEventMedia reads the result of DELETE … RETURNING media: how many rows were deleted and those steps' media keys (the caller
// deletes the files).
func collectEventMedia(rows *sql.Rows) (int64, []string, error) {
	var n int64
	var keys []string
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return n, keys, err
		}
		n++
		if len(raw) == 0 {
			continue
		}
		var media []StepMedia
		if err := json.Unmarshal(raw, &media); err != nil {
			log.Printf("[events] read media to delete: %v", err)
			continue
		}
		for _, m := range media {
			keys = append(keys, m.Key)
		}
	}
	return n, keys, rows.Err()
}

// record records an activity that took time and returns its id (0 if it could not be recorded); a failure is only logged and does not
// affect the customer's action.
func (s *Service) record(ctx context.Context, b *Box, f eventFields, started time.Time, err error) int64 {
	ms := int(time.Since(started).Milliseconds())
	ok := err == nil || errors.Is(err, context.Canceled)
	id, e := s.store.InsertBoxEvent(context.WithoutCancel(ctx), b.TenantID, b.ID, f, &ms, ok)
	if e != nil {
		log.Printf("[events] record %s/%s failed: %v", b.ID, f.Kind, e)
	}
	return id
}

// recordNow records an activity with no duration (stop, takeover, message, wire, sandbox_shot).
func (s *Service) recordNow(ctx context.Context, b *Box, f eventFields) {
	if _, e := s.store.InsertBoxEvent(context.WithoutCancel(ctx), b.TenantID, b.ID, f, nil, true); e != nil {
		log.Printf("[events] record %s/%s failed: %v", b.ID, f.Kind, e)
	}
}

func execDetail(req ExecRequest) string {
	if req.Background {
		return DetailBackground
	}
	return ""
}

// topDir takes the first path segment as the repo name: an upload to electron/renderer counts under electron.
func topDir(p string) string {
	p = strings.Trim(strings.TrimSpace(p), "/")
	if p == "" || p == "." {
		return ""
	}
	if i := strings.IndexByte(p, '/'); i > 0 {
		return p[:i]
	}
	return p
}
