package boxes

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

// recording_view.go: the pictures and text a handover recording gives the AI: a contact sheet of the whole run, full-size frames at each laser-pointer stroke and each tap, transcript and action log.
// The hosted version renders them (its worker picks the moments and formats, its video server draws the images; RecordingView).
// Rendering starts in the background as soon as a report is sent; before the AI reads a report (awaited by sandbox_review, or sandbox_report) it waits briefly for it. Rendered images are stored as files of the report
// and the recording gets aiView, so later reads use them directly. Failure does not block the report: audio, screenshots and action log are still given, and the recording gets aiView failed and is not retried.
// When the AI wants another moment, sandbox_report passes recordingId and at, and RecordingFrame renders one more frame (not stored).

// RecordingViewer is implemented by the hosted version (its member-center client over a cross-account bridge).
type RecordingViewer interface {
	RecordingView(ctx context.Context, member, owner string, recording any, lang string, wait time.Duration) (*RecordingView, error)
	RecordingFrame(ctx context.Context, member, owner string, recording any, at, lang string) (*RecordingImage, error)
}

const (
	// Text for the AI is in English (tool results here are all English).
	recordingViewLang = "English"
	// Background rendering after send: the longest to wait for it.
	recordingViewKickWait = 6 * time.Minute
	// How long the presigned URL for the renderer to download the recording stays valid (rendering and extra frames all finish within it).
	recordingSourceTTL = 30 * time.Minute
	// While a recording is still rendering it is asked for again, at least this far apart (the renderer answers after at most 50 seconds, or at once).
	recordingViewAskEvery = 5 * time.Second
)

// recordingAIView is stored in the report's recording (aiView): when ready, images are files of this report (names in files); failed means it could not be rendered and will not be retried.
type recordingAIView struct {
	Status string             `json:"status"`
	Text   string             `json:"text,omitempty"`
	Images []recordingAIImage `json:"images,omitempty"`
}

type recordingAIImage struct {
	File   string `json:"file"`
	Kind   string `json:"kind"`
	AtMs   int64  `json:"atMs"`
	Label  string `json:"label"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	Bytes  int    `json:"bytes,omitempty"`
}

// reportRow is the message holding one report: where images go (under the box's or design's reports/), and the hosted-version member bound to the tenant (decides production or staging).
type reportRow struct {
	messageID int64
	tenantID  string
	prefix    string
	member    string
	report    HumanReport
}

func (s *Store) reportRow(ctx context.Context, tenantID, reportID string) (*reportRow, error) {
	var row reportRow
	var boxID, designID, member sql.NullString
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT m.id, m.box_id, m.design_id, m.report, (SELECT b.member_id FROM member_bindings b WHERE b.tenant_id=m.tenant_id)
		FROM box_messages m WHERE m.tenant_id=$1 AND m.report_id=$2 ORDER BY m.id DESC LIMIT 1`, tenantID, reportID).Scan(&row.messageID, &boxID, &designID, &raw, &member)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &row.report); err != nil {
		return nil, err
	}
	row.tenantID, row.member = tenantID, member.String
	if boxID.Valid {
		row.prefix = MessagePrefix(tenantID) + boxID.String + "/reports/"
	} else {
		row.prefix = MessagePrefix(tenantID) + "designs/" + designID.String + "/reports/"
	}
	return &row, nil
}

// recordingFields reads a recording's fields and id.
func recordingFields(raw json.RawMessage) (map[string]json.RawMessage, string) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil, ""
	}
	var id string
	_ = json.Unmarshal(fields["id"], &id)
	return fields, id
}

func recordingView(fields map[string]json.RawMessage) *recordingAIView {
	var view recordingAIView
	if raw, ok := fields["aiView"]; !ok || json.Unmarshal(raw, &view) != nil || view.Status == "" {
		return nil
	}
	return &view
}

// recordingSource is one recording handed to the renderer: replay (the product page's DOM) first, else the video (the box screen), as a presigned URL;
// transcript and action log as in the report (times are epoch at; the renderer converts). Returns nil when there is no screen to render.
func (s *Service) recordingSource(ctx context.Context, report HumanReport, fields map[string]json.RawMessage) (map[string]any, error) {
	source := map[string]any{}
	for _, key := range []string{"id", "startedAt", "durationMs", "transcript", "events"} {
		if raw, ok := fields[key]; ok {
			source[key] = raw
		}
	}
	for _, kind := range []string{"replay", "video"} {
		var name string
		_ = json.Unmarshal(fields[kind], &name)
		file, ok := report.Files[name]
		if name == "" || !ok || (kind == "replay" && file.ContentType != "application/gzip") || (kind == "video" && !strings.HasPrefix(file.ContentType, "video/")) {
			continue
		}
		url, err := s.artifacts.PresignGet(ctx, file.Key, recordingSourceTTL)
		if err != nil {
			return nil, err
		}
		source[kind] = map[string]string{"url": url}
		return source, nil
	}
	return nil, nil
}

// waitRecordingViews keeps asking until every recording in this report is rendered or definitely failed, for up to wait; it returns the ids still
// rendering by then. Asking once is not enough: the renderer answers "still rendering" before it is done, and waking a sleeping one alone takes about a minute.
func (s *Service) waitRecordingViews(ctx context.Context, tenantID, reportID string, wait time.Duration) ([]string, error) {
	if s.recordingViews == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var pending []string
	for {
		again := time.After(s.recordingViewEvery)
		still, err := s.askRecordingViews(ctx, tenantID, reportID)
		if err == nil {
			pending = still
		}
		if ctx.Err() != nil {
			return pending, nil // out of time: what the last round said
		}
		if err != nil || len(pending) == 0 {
			return pending, err
		}
		select {
		case <-ctx.Done():
			return pending, nil
		case <-again:
		}
	}
}

// askRecordingViews asks the renderer once for each recording in this report without aiView, and records in the report those rendered or definitely failed.
// It returns the ids still rendering, or not asked for before time ran out. The renderer renders a recording only once; asking again joins the same job.
func (s *Service) askRecordingViews(ctx context.Context, tenantID, reportID string) ([]string, error) {
	row, err := s.store.reportRow(ctx, tenantID, reportID)
	if err != nil {
		return nil, err
	}
	var pending []string
	for _, raw := range row.report.Recordings {
		fields, id := recordingFields(raw)
		if id == "" || recordingView(fields) != nil {
			continue
		}
		preparing, err := s.askRecordingView(ctx, row, id, fields)
		switch {
		case preparing || (err != nil && ctx.Err() != nil):
			pending = append(pending, id)
		case err != nil:
			// Renderer unreachable or bridge not open yet: no images this time; retry on the next report read.
			log.Printf("[recording-view] %s report %s recording %s: %v", tenantID, reportID, id, err)
		}
	}
	return pending, nil
}

// askRecordingView asks the renderer for one recording and records it in the report when it is rendered or definitely failed; it reports whether it is still rendering.
func (s *Service) askRecordingView(ctx context.Context, row *reportRow, id string, fields map[string]json.RawMessage) (bool, error) {
	source, err := s.recordingSource(ctx, row.report, fields)
	if err != nil || source == nil {
		return false, err
	}
	// Leave a second for the answer to travel back.
	var wait time.Duration
	if deadline, ok := ctx.Deadline(); ok {
		wait = time.Until(deadline) - time.Second
	}
	view, err := s.recordingViews.RecordingView(ctx, row.member, "ps:"+row.tenantID, source, recordingViewLang, wait)
	if err != nil {
		return false, err
	}
	if view.Status != "ready" && view.Status != "failed" {
		return true, nil
	}
	return false, s.storeRecordingView(ctx, row, id, view)
}

// storeRecordingView stores the images the renderer returned as files of this report and sets the recording's aiView (skipped if someone stored it first).
func (s *Service) storeRecordingView(ctx context.Context, row *reportRow, recordingID string, view *RecordingView) error {
	var uploaded []string
	err := s.store.UpdateReportRecording(ctx, row.messageID, recordingID, func(fields map[string]json.RawMessage, files map[string]ReportFile) error {
		if recordingView(fields) != nil {
			return nil
		}
		stored := recordingAIView{Status: view.Status, Text: view.Text}
		for i, image := range view.Images {
			data, err := base64.StdEncoding.DecodeString(image.Data)
			if err != nil || len(data) == 0 {
				continue
			}
			kind, _, ok := DetectImage(data)
			if !ok {
				continue
			}
			name := fmt.Sprintf("view_%s_%d", recordingID, i)
			if len(name) > 80 {
				name = fmt.Sprintf("view_%s_%d", NewID(), i)
			}
			key := row.prefix + NewID() + "-" + name
			if err := s.artifacts.Put(ctx, key, kind, data); err != nil {
				return err
			}
			uploaded = append(uploaded, key)
			files[name] = ReportFile{Key: key, ContentType: kind}
			stored.Images = append(stored.Images, recordingAIImage{File: name, Kind: image.Kind, AtMs: image.AtMs, Label: image.Label, Width: image.Width, Height: image.Height, Bytes: len(data)})
		}
		var err error
		fields["aiView"], err = json.Marshal(stored)
		return err
	})
	if err != nil {
		for _, key := range uploaded {
			_ = s.artifacts.Delete(context.WithoutCancel(ctx), key)
		}
		return err
	}
	log.Printf("[recording-view] %s report %s recording %s: %s, %d images", row.tenantID, row.report.ID, recordingID, view.Status, len(view.Images))
	return nil
}

// KickRecordingViews: a report was just sent; ask the renderer in the background to start and store the results (usually ready by the time the AI reads the report).
func (s *Service) KickRecordingViews(tenantID string, report HumanReport) {
	if s.recordingViews == nil || len(report.Recordings) == 0 {
		return
	}
	go func() {
		if _, err := s.waitRecordingViews(context.Background(), tenantID, report.ID, recordingViewKickWait); err != nil {
			log.Printf("[recording-view] %s report %s: %v", tenantID, report.ID, err)
		}
	}()
}

// EnsureRecordingViews: before the AI reads a report, wait up to wait for recording images; returns the ids still rendering (an unreadable report or no renderer counts as none).
func (s *Service) EnsureRecordingViews(ctx context.Context, tenantID, reportID string, wait time.Duration) []string {
	if wait <= 0 {
		return nil
	}
	pending, err := s.waitRecordingViews(ctx, tenantID, reportID, wait)
	if err != nil && ctx.Err() == nil {
		log.Printf("[recording-view] %s report %s: %v", tenantID, reportID, err)
	}
	return pending
}

// RecordingFrame renders one more moment of a recording in a report (at is a time like "0:20" or "12.5") for sandbox_report.
func (s *Service) RecordingFrame(ctx context.Context, tenantID, reportID, recordingID, at string) (*RecordingImage, error) {
	if s.recordingViews == nil {
		return nil, userErr(503, "recording frames are not available on this server")
	}
	row, err := s.store.reportRow(ctx, tenantID, reportID)
	if err != nil {
		return nil, err
	}
	for _, raw := range row.report.Recordings {
		fields, id := recordingFields(raw)
		if id != recordingID {
			continue
		}
		source, err := s.recordingSource(ctx, row.report, fields)
		if err != nil {
			return nil, err
		}
		if source == nil {
			return nil, userErr(400, "recording %s has no screen to look at (voice only)", recordingID)
		}
		frame, err := s.recordingViews.RecordingFrame(ctx, row.member, "ps:"+tenantID, source, at, recordingViewLang)
		if err != nil {
			return nil, fmt.Errorf("capture the frame: %w", err)
		}
		return frame, nil
	}
	return nil, userErr(404, "report %s has no recording %s", reportID, recordingID)
}

// RecordingViewContent is what one recording gives the AI: text and images (in order, each labeled); Pending means still rendering.
type RecordingViewContent struct {
	RecordingID string
	Text        string
	Pending     bool
	Images      []RecordingViewImage
}

type RecordingViewImage struct {
	Label       string
	ContentType string
	Data        []byte
}

// RecordingViewContents reads the stored images and text of each recording in this report (pending is the still-rendering ids EnsureRecordingViews returned).
func (s *Service) RecordingViewContents(ctx context.Context, report *HumanReport, pending []string) ([]RecordingViewContent, error) {
	if report == nil {
		return nil, nil
	}
	var out []RecordingViewContent
	for _, raw := range report.Recordings {
		fields, id := recordingFields(raw)
		if id == "" {
			continue
		}
		view := recordingView(fields)
		if view == nil {
			for _, p := range pending {
				if p == id {
					out = append(out, RecordingViewContent{RecordingID: id, Pending: true})
				}
			}
			continue
		}
		content := RecordingViewContent{RecordingID: id, Text: view.Text}
		for _, image := range view.Images {
			file, ok := report.Files[image.File]
			if !ok {
				continue
			}
			data, err := s.artifacts.Get(ctx, file.Key)
			if err != nil {
				return nil, fmt.Errorf("read recording image: %w", err)
			}
			content.Images = append(content.Images, RecordingViewImage{Label: image.Label, ContentType: file.ContentType, Data: data})
		}
		out = append(out, content)
	}
	return out, nil
}

// RecordingImage is one image for the AI: kind is sheet (contact sheet of the run), laser (at a laser-pointer stroke), tap (after a tap) or frame (an extra moment).
type RecordingImage struct {
	Kind        string `json:"kind"`
	AtMs        int64  `json:"atMs"`
	Label       string `json:"label"`
	Data        string `json:"data,omitempty"`
	ContentType string `json:"contentType"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	Bytes       int    `json:"bytes,omitempty"`
}

// RecordingView is what one recording gives the AI. Status: ready, preparing (still rendering; Done/Total is progress, ask again shortly) or failed (could not render, text only).
type RecordingView struct {
	Status string           `json:"status"`
	Done   int              `json:"done,omitempty"`
	Total  int              `json:"total,omitempty"`
	Images []RecordingImage `json:"images,omitempty"`
	Text   string           `json:"text,omitempty"`
}
