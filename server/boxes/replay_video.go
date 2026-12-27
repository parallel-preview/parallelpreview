package boxes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

// replay_video.go: renders the product-page review toolbar's replay into a video (feature replay-render).
//
// A browser cannot record another site's screen: the toolbar records only audio, plus the page structure with rrweb, sent with the report (recordings[].replay, gzipped JSON).
// If the box's boxd reported replay-render at submit time, that recording is marked replayVideo: "pending"; this loop (a singleton run by the leader) picks it up,
// asks the box hosting the product to play the replay at the original viewport size, record it to mp4 with the audio, upload it to a presigned URL, and add it to the report:
// recordings[].video points at the new file and replayVideo is removed. On failure it records replayVideo: "failed"; audio, screenshots and the action log all remain.
//
// State lives only in the report itself (box_messages.report), so a control restart or leader change picks it up; the box side uses the same job id, so a resend never renders twice.
// Images and fonts load from the product's scene URL, so rendering must happen while the box is still around; if the box stopped, it is marked failed right away.

const FeatureReplayRender = "replay-render"

const (
	replayRenderInterval = 10 * time.Second
	replayRenderPoll     = 3 * time.Second
	// Give up when still not rendered this long after submission (the box has most likely stopped).
	replayRenderMaxAge   = 48 * time.Hour
	replayRenderAttempts = 3
	replayURLTTL         = 30 * time.Minute
)

// replayPendingNote is appended to the report message to tell the AI the video is still being made; UpdateReportRecording removes it once every recording in that report is rendered or definitely failed.
const replayPendingNote = " The screen video of the recording is still being made from the page replay; read this report again with sandbox_report in a few minutes to get it."

type ReplayRenderer struct {
	svc      *Service
	interval time.Duration
	poll     time.Duration
}

func NewReplayRenderer(svc *Service) *ReplayRenderer {
	return &ReplayRenderer{svc: svc, interval: replayRenderInterval, poll: replayRenderPoll}
}

func (r *ReplayRenderer) Run(ctx context.Context) {
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		r.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (r *ReplayRenderer) tick(ctx context.Context) {
	items, err := r.svc.store.PendingReplayRenders(ctx, 10)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("[replay] find pending replays: %v", err)
		}
		return
	}
	for _, item := range items {
		if ctx.Err() != nil {
			return
		}
		r.renderMessage(ctx, item)
	}
}

type pendingReplay struct {
	MessageID int64
	TenantID  string
	BoxID     string
	At        time.Time
	Report    HumanReport
}

type replayRecording struct {
	ID          string `json:"id"`
	Replay      string `json:"replay"`
	Audio       string `json:"audio"`
	Video       string `json:"video"`
	StartedAt   int64  `json:"startedAt"`
	DurationMs  int64  `json:"durationMs"`
	ReplayVideo string `json:"replayVideo"`
	Attempts    int    `json:"replayAttempts"`
}

func (r *ReplayRenderer) renderMessage(ctx context.Context, item pendingReplay) {
	for _, raw := range item.Report.Recordings {
		var rec replayRecording
		if json.Unmarshal(raw, &rec) != nil || rec.ReplayVideo != "pending" || rec.ID == "" {
			continue
		}
		err := r.renderRecording(ctx, item, rec)
		switch {
		case err == nil:
		case errors.Is(err, errReplayRetry):
			// The box is rendering another one, or could not be woken for now: retry next round, not counted as a failure.
		case ctx.Err() != nil:
			return
		default:
			log.Printf("[replay] %s report %s recording %s: %v", item.BoxID, item.Report.ID, rec.ID, err)
			attempts := rec.Attempts + 1
			final := attempts >= replayRenderAttempts || errors.Is(err, errReplayGiveUp)
			if uerr := r.svc.store.UpdateReportRecording(ctx, item.MessageID, rec.ID, func(fields map[string]json.RawMessage, _ map[string]ReportFile) error {
				fields["replayAttempts"], _ = json.Marshal(attempts)
				if final {
					fields["replayVideo"], _ = json.Marshal("failed")
				}
				return nil
			}); uerr != nil {
				log.Printf("[replay] %s record failure: %v", item.BoxID, uerr)
			}
		}
	}
}

var (
	errReplayRetry  = errors.New("replay render will be retried")
	errReplayGiveUp = errors.New("replay render cannot succeed")
)

func (r *ReplayRenderer) renderRecording(ctx context.Context, item pendingReplay, rec replayRecording) error {
	if time.Since(item.At) > replayRenderMaxAge {
		return fmt.Errorf("%w: submitted %s ago", errReplayGiveUp, time.Since(item.At).Round(time.Minute))
	}
	replay, ok := item.Report.Files[rec.Replay]
	if !ok || replay.ContentType != "application/gzip" {
		return fmt.Errorf("%w: replay file %q missing", errReplayGiveUp, rec.Replay)
	}
	b, err := r.svc.store.Get(ctx, item.BoxID)
	if err != nil || b == nil || b.TenantID != item.TenantID {
		return fmt.Errorf("%w: box not found", errReplayGiveUp)
	}
	if b.Status == StatusTerminated || b.Status == StatusInterrupted || !slices.Contains(b.BoxdFeatures, FeatureReplayRender) {
		return fmt.Errorf("%w: box %s is %s or cannot render replays", errReplayGiveUp, b.ID, b.Status)
	}
	if err := r.svc.ready(ctx, b); err != nil {
		var uerr *UserError
		if errors.As(err, &uerr) && uerr.Status == 402 {
			return fmt.Errorf("%w: %v", errReplayGiveUp, err)
		}
		return fmt.Errorf("%w: box not ready: %v", errReplayRetry, err)
	}
	replayURL, err := r.svc.boxFiles.PresignGet(ctx, replay.Key, replayURLTTL)
	if err != nil {
		return err
	}
	req := ReplayRenderRequest{ID: fmt.Sprintf("m%d-%s", item.MessageID, rec.ID), ReplayURL: replayURL, StartedAt: rec.StartedAt,
		MaxDurationSec: int(rec.DurationMs/1000) + 120}
	if audio, ok := item.Report.Files[rec.Audio]; ok && rec.Audio != "" {
		if req.AudioURL, err = r.svc.boxFiles.PresignGet(ctx, audio.Key, replayURLTTL); err != nil {
			return err
		}
	}
	job, err := r.svc.boxd.ReplayRender(ctx, b, b.BoxToken, req)
	if err != nil {
		var berr *BoxdError
		if errors.As(err, &berr) && berr.Status == 409 {
			return fmt.Errorf("%w: %v", errReplayRetry, err)
		}
		return err
	}
	deadline := time.Now().Add(time.Duration(req.MaxDurationSec)*time.Second + 5*time.Minute)
	for job.State == "running" {
		if time.Now().After(deadline) {
			return errors.New("replay render timed out")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(r.poll):
		}
		// Keep the box from being frozen as idle while rendering.
		_ = r.svc.store.Touch(ctx, b.ID)
		if job, err = r.svc.boxd.ReplayStatus(ctx, b, b.BoxToken, req.ID); err != nil {
			return err
		}
	}
	if job.State != "done" {
		return fmt.Errorf("%w: %s", errReplayGiveUp, job.Error)
	}
	key := MessagePrefix(b.TenantID) + b.ID + "/reports/" + NewID() + "-replay-" + rec.ID + ".mp4"
	putURL, err := r.svc.boxFiles.PresignPut(ctx, key, presignPutTTL)
	if err != nil {
		return err
	}
	if err := r.svc.boxd.ReplayUpload(ctx, b, b.BoxToken, req.ID, putURL); err != nil {
		return err
	}
	name := "replay_" + rec.ID
	if err := r.svc.store.UpdateReportRecording(ctx, item.MessageID, rec.ID, func(fields map[string]json.RawMessage, files map[string]ReportFile) error {
		files[name] = ReportFile{Key: key, ContentType: "video/mp4"}
		fields["video"], _ = json.Marshal(name)
		// The audio is already in the video: the app does not need a separate audio player.
		fields["videoHasAudio"], _ = json.Marshal(req.AudioURL != "")
		delete(fields, "replayVideo")
		delete(fields, "replayAttempts")
		return nil
	}); err != nil {
		_ = r.svc.artifacts.Delete(ctx, key)
		return err
	}
	log.Printf("[replay] %s report %s recording %s: screen video added", b.ID, item.Report.ID, rec.ID)
	return nil
}

// PendingReplayRenders finds reports with recordings still waiting to be rendered (oldest first).
func (s *Store) PendingReplayRenders(ctx context.Context, limit int) ([]pendingReplay, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, tenant_id, box_id, at, report FROM box_messages
		WHERE report_id IS NOT NULL AND box_id IS NOT NULL AND at > now() - interval '3 days'
		  AND jsonb_path_exists(report, '$.recordings[*] ? (@.replayVideo == "pending")')
		ORDER BY at LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pendingReplay
	for rows.Next() {
		var item pendingReplay
		var raw []byte
		if err := rows.Scan(&item.MessageID, &item.TenantID, &item.BoxID, &item.At, &raw); err != nil {
			return nil, err
		}
		if json.Unmarshal(raw, &item.Report) != nil {
			continue
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// UpdateReportRecording locks the report, changes one recording's fields (adding files if needed), and writes the whole report back.
// deliverMessages, which hands reports to the agent, locks the same row, so the two queue up and never overwrite each other.
// If no recording is still waiting for a video afterwards, the "video still being made" sentence is removed from the message, so later reads no longer tell the AI to wait.
func (s *Store) UpdateReportRecording(ctx context.Context, messageID int64, recordingID string, update func(fields map[string]json.RawMessage, files map[string]ReportFile) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var raw []byte
	var text string
	if err := tx.QueryRowContext(ctx, `SELECT report, text FROM box_messages WHERE id=$1 FOR UPDATE`, messageID).Scan(&raw, &text); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("report message %d is gone", messageID)
		}
		return err
	}
	var report HumanReport
	if err := json.Unmarshal(raw, &report); err != nil {
		return err
	}
	if report.Files == nil {
		report.Files = map[string]ReportFile{}
	}
	found, pending := false, false
	for i, item := range report.Recordings {
		var fields map[string]json.RawMessage
		if json.Unmarshal(item, &fields) != nil {
			continue
		}
		var id string
		_ = json.Unmarshal(fields["id"], &id)
		if id == recordingID && !found {
			if err := update(fields, report.Files); err != nil {
				return err
			}
			if report.Recordings[i], err = json.Marshal(fields); err != nil {
				return err
			}
			found = true
		}
		var state string
		_ = json.Unmarshal(fields["replayVideo"], &state)
		pending = pending || state == "pending"
	}
	if !found {
		return fmt.Errorf("recording %s is not in report message %d", recordingID, messageID)
	}
	if !pending {
		text = strings.Replace(text, replayPendingNote, "", 1)
	}
	out, err := json.Marshal(report)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE box_messages SET report=$2, text=$3 WHERE id=$1`, messageID, out, text); err != nil {
		return err
	}
	return tx.Commit()
}
