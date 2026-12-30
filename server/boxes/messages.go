package boxes

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"
)

// messages.go — two-way messages on a box.
// agent → person: `sandbox_say`, where the agent explains what it is doing (the activity log shows commands, not intent).
// person → agent: a report can come back directly while sandbox_review waits, or be reread by reportId.
// Other pending messages ride along with the holder's say, exec, scene and status responses, with images attached as image content.
// Attached images live in the artifacts bucket under messages/<tenant>/<box>/ (outside the tenants/ prefix, so they do not count toward storage) and expire with the message.

const (
	SenderAgent     = "agent"
	SenderHuman     = "human"
	messageTextMax  = 2000
	messageKeepDays = 7

	MessageImagesMax    = 4
	MessageImageMaxSize = 3 << 20
)

// messageImageTypes: accepted image formats (detected from content, not the client's Content-Type) and their stored file extensions.
var messageImageTypes = map[string]string{"image/jpeg": "jpg", "image/png": "png", "image/gif": "gif", "image/webp": "webp"}

// DetectImage checks from content whether an uploaded image is an accepted format, returning its Content-Type and stored extension (shared by message images and suggestions).
func DetectImage(data []byte) (contentType, ext string, ok bool) {
	contentType = http.DetectContentType(data)
	ext, ok = messageImageTypes[contentType]
	return contentType, ext, ok
}

// MessageImage is one image a person attached.
type MessageImage struct {
	Key         string `json:"key"`
	ContentType string `json:"contentType"`
}

type BoxMessage struct {
	ID          int64
	Report      *HumanReport
	DeliveredAt *time.Time
	At          time.Time
	Sender      string
	Text        string
	Images      []MessageImage
}

// ImageUpload is one image uploaded by the app (not stored yet).
type ImageUpload struct {
	Data []byte
}

func (s *Store) InsertBoxMessage(ctx context.Context, tenantID, boxID, sender, text string, images []MessageImage) error {
	if len([]rune(text)) > messageTextMax {
		text = string([]rune(text)[:messageTextMax]) + "…"
	}
	if images == nil {
		images = []MessageImage{}
	}
	raw, err := json.Marshal(images)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO box_messages (tenant_id, box_id, sender, text, images)
		VALUES ($1, $2, $3, $4, $5)`, tenantID, boxID, sender, text, raw)
	return err
}

func scanMessages(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]BoxMessage, error) {
	out := []BoxMessage{}
	for rows.Next() {
		var m BoxMessage
		var raw, reportRaw []byte
		if err := rows.Scan(&m.ID, &m.At, &m.Sender, &m.Text, &raw, &reportRaw, &m.DeliveredAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &m.Images); err != nil {
			return nil, fmt.Errorf("message images: %w", err)
		}
		if err := json.Unmarshal(reportRaw, &m.Report); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListBoxMessages returns messages between the box and the AI; reports from testers of a published test (sender='tester') are for the publisher and shown in that published test.
func (s *Store) ListBoxMessages(ctx context.Context, boxID string, limit int) ([]BoxMessage, error) {
	return s.listMessages(ctx, `box_id = $1 AND sender <> 'tester'`, []any{boxID}, limit)
}

// ListDesignMessages returns a person's reports on a design (every version), newest first, in the same format as box messages;
// the app's draft card orders its "person" rounds and delivery states by it (report.reviewId is the dsn_ id of the version reported on).
func (s *Store) ListDesignMessages(ctx context.Context, tenantID, designID string, limit int) ([]BoxMessage, error) {
	return s.listMessages(ctx, `tenant_id = $1 AND design_id = $2`, []any{tenantID, designID}, limit)
}

func (s *Store) listMessages(ctx context.Context, where string, args []any, limit int) ([]BoxMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, at, sender, text, images, report, delivered_at FROM box_messages
		WHERE `+where+fmt.Sprintf(` ORDER BY at DESC LIMIT $%d`, len(args)+1), append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// deliverMessages serializes concurrent handoffs and marks a tool handoff only after all
// report files and inline images have been prepared. It is not an acknowledgement from the AI.
// A report ID explicitly replays that durable report, without changing the box's holder or
// consuming other messages. Automatic pending delivery still belongs only to the holder.
// An empty boxID means the call names no box: pending reports belong to the conversation that handed that version over (design_versions.agent_id
// for a design, reviews.agent_id for a version in a box, as long as no other conversation has taken the box since), and a report ID is one on a design.
func (s *Store) deliverMessages(ctx context.Context, tenantID, boxID, agentID, reportID string, reviewDelivery bool, prepare func([]BoxMessage) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if reportID == "" && boxID != "" {
		var holder string
		if err := tx.QueryRowContext(ctx, `SELECT agent_id FROM boxes WHERE id=$1 AND tenant_id=$2 FOR SHARE`, boxID, tenantID).Scan(&holder); err != nil {
			return err
		}
		if holder != agentID {
			return nil
		}
	}
	var rows *sql.Rows
	if boxID != "" {
		rows, err = tx.QueryContext(ctx, `SELECT id, at, sender, text, images, report, delivered_at FROM box_messages
			WHERE tenant_id=$1 AND box_id=$2 AND sender='human'
			  AND (($4<>'' AND report_id=$4) OR ($4='' AND delivered_at IS NULL
			    AND EXISTS (SELECT 1 FROM boxes WHERE id=$2 AND tenant_id=$1 AND agent_id=$3)
			    AND NOT EXISTS (SELECT 1 FROM feedback_dispatches d WHERE d.message_id=box_messages.id)
			    AND NOT EXISTS (SELECT 1 FROM feedback_review_bindings b WHERE b.tenant_id=$1
			      AND b.box_id=$2 AND b.review_id=box_messages.report->>'reviewId')))
			ORDER BY at, id FOR UPDATE`, tenantID, boxID, agentID, reportID)
	} else {
		rows, err = tx.QueryContext(ctx, `SELECT m.id, m.at, m.sender, m.text, m.images, m.report, m.delivered_at FROM box_messages m
			WHERE m.tenant_id=$1 AND m.sender='human'
			  AND (($3<>'' AND m.design_id IS NOT NULL AND m.report_id=$3) OR ($3='' AND $2<>'' AND m.delivered_at IS NULL
			    AND (EXISTS (SELECT 1 FROM design_versions v WHERE v.tenant_id=$1 AND v.id=m.report->>'reviewId' AND v.agent_id=$2)
			      OR EXISTS (SELECT 1 FROM reviews r JOIN boxes x ON x.id=r.box_id AND x.tenant_id=r.tenant_id
			        WHERE r.tenant_id=$1 AND r.box_id=m.box_id AND r.id=m.report->>'reviewId' AND r.agent_id=$2 AND COALESCE(x.agent_id,'') IN ('', $2)))
			    AND NOT EXISTS (SELECT 1 FROM feedback_dispatches d WHERE d.message_id=m.id)
			    AND NOT EXISTS (SELECT 1 FROM feedback_review_bindings b WHERE b.tenant_id=$1
			      AND b.box_id IS NOT DISTINCT FROM m.box_id AND b.review_id=m.report->>'reviewId')))
			ORDER BY m.at, m.id FOR UPDATE`, tenantID, agentID, reportID)
	}
	if err != nil {
		return err
	}
	msgs, err := scanMessages(rows)
	rows.Close()
	if err != nil {
		return err
	}
	if reportID != "" && len(msgs) == 0 {
		return ErrNotFound
	}
	return finishDelivery(ctx, tx, tenantID, boxID, msgs, reportID, reviewDelivery, prepare)
}

// deliverBoxDesignMessages hands over undelivered reports on designs linked to this box to a remote client that sends no agent id (ChatGPT, ...):
// the version has no recorded conversation id (the host sent none, or it was drawn before ids were recorded) or was drawn by this conversation, and the box is held by a remote client (boxes.agent_id is empty).
func (s *Store) deliverBoxDesignMessages(ctx context.Context, tenantID, boxID, conversationID string, prepare func([]BoxMessage) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT m.id, m.at, m.sender, m.text, m.images, m.report, m.delivered_at FROM box_messages m
		JOIN designs d ON d.id=m.design_id AND d.tenant_id=m.tenant_id
		WHERE m.tenant_id=$1 AND d.box_id=$2 AND m.sender='human' AND m.delivered_at IS NULL
		  AND EXISTS (SELECT 1 FROM boxes WHERE id=$2 AND tenant_id=$1 AND COALESCE(agent_id,'')='')
		  AND EXISTS (SELECT 1 FROM design_versions v WHERE v.tenant_id=$1 AND v.id=m.report->>'reviewId' AND v.agent_id IN ('', $3))
		  AND NOT EXISTS (SELECT 1 FROM feedback_dispatches x WHERE x.message_id=m.id)
		  AND NOT EXISTS (SELECT 1 FROM feedback_review_bindings b WHERE b.tenant_id=$1
		    AND b.box_id IS NULL AND b.review_id=m.report->>'reviewId')
		ORDER BY m.at, m.id FOR UPDATE OF m`, tenantID, boxID, conversationID)
	if err != nil {
		return err
	}
	msgs, err := scanMessages(rows)
	rows.Close()
	if err != nil {
		return err
	}
	return finishDelivery(ctx, tx, tenantID, "", msgs, "", false, prepare)
}

// finishDelivery is the second half of deliverMessages and deliverBoxDesignMessages: msgs are already locked in tx;
// it confirms no hook claimed them and the tool result is prepared before recording the delivery time, then logs after the commit.
func finishDelivery(ctx context.Context, tx *sql.Tx, tenantID, boxID string, msgs []BoxMessage, reportID string, reviewDelivery bool, prepare func([]BoxMessage) error) error {
	if len(msgs) == 0 {
		return nil
	}
	// Query again after acquiring the message locks: a claim may have committed
	// while this SELECT waited. The message row is the common delivery boundary.
	prepared := make([]BoxMessage, 0, len(msgs))
	ids := make([]int64, 0, len(msgs))
	for _, msg := range msgs {
		var dispatched bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM feedback_dispatches WHERE message_id=$1)
			OR EXISTS(SELECT 1 FROM feedback_review_bindings b JOIN box_messages m
			  ON m.tenant_id=b.tenant_id AND m.report->>'reviewId'=b.review_id AND m.box_id IS NOT DISTINCT FROM b.box_id
			  WHERE m.id=$1)`, msg.ID).Scan(&dispatched); err != nil {
			return err
		}
		// A registered review belongs to its original consumer even before the
		// first lease is claimed or while its native turn is still running.
		if (reportID == "" || reviewDelivery) && dispatched {
			continue
		}
		prepared = append(prepared, msg)
		// Explicit replay never changes dispatch state, even after a lease expires.
		// Otherwise reading media and crashing before host acceptance would lose it.
		if reportID == "" || reviewDelivery || !dispatched {
			ids = append(ids, msg.ID)
		}
	}
	msgs = prepared
	if len(msgs) == 0 {
		if reviewDelivery {
			return ErrFeedbackDispatched
		}
		return nil
	}
	if err := prepare(msgs); err != nil {
		return err
	}
	if len(ids) > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE box_messages SET delivered_at=COALESCE(delivered_at,clock_timestamp())
			WHERE tenant_id=$1 AND id=ANY($2)`, tenantID, pq.Array(ids)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, msg := range msgs {
		if msg.Report != nil && msg.DeliveredAt == nil && slices.Contains(ids, msg.ID) {
			logReportDelivered(tenantID, boxID, msg.Report.ReviewID, msg.Report.ID, "tool", msg.At)
		}
	}
	return nil
}

// logReportDelivered logs a report's first delivery to the AI: matched with the [review] report line it gives the share of feedback that reaches the AI (tools/feedback-delivery-rate.py).
func logReportDelivered(tenantID, boxID, reviewID, reportID, via string, reportedAt time.Time) {
	log.Printf("[feedback] delivered tenant=%s box=%s review=%s report=%s via=%s after=%ds", tenantID, boxID, reviewID, reportID, via, int(time.Since(reportedAt).Seconds()))
}

// DeleteOldBoxMessages deletes expired messages and returns how many were deleted and the keys of their images (the caller deletes the images from the bucket).
func (s *Store) DeleteOldBoxMessages(ctx context.Context, before time.Time) (int64, []string, error) {
	rows, err := s.db.QueryContext(ctx, `DELETE FROM box_messages WHERE at < $1 RETURNING images, report`, before)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var n int64
	var keys []string
	for rows.Next() {
		var raw, reportRaw []byte
		if err := rows.Scan(&raw, &reportRaw); err != nil {
			return n, keys, err
		}
		var report HumanReport
		if err := json.Unmarshal(reportRaw, &report); err != nil {
			return n, keys, err
		}
		for _, file := range report.Files {
			keys = append(keys, file.Key)
		}
		n++
		var images []MessageImage
		if err := json.Unmarshal(raw, &images); err != nil {
			return n, keys, err
		}
		for _, img := range images {
			keys = append(keys, img.Key)
		}
	}
	if err := rows.Err(); err != nil {
		return n, keys, err
	}
	if err := rows.Close(); err != nil {
		return n, keys, err
	}
	return n, keys, s.deleteOldFeedbackConsumers(ctx, before)
}

// Say is the agent explaining what it is doing; it also records an activity so the list page shows it.
func (s *Service) Say(ctx context.Context, b *Box, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return userErr(400, "text is required")
	}
	if err := s.store.InsertBoxMessage(ctx, b.TenantID, b.ID, SenderAgent, text, nil); err != nil {
		return err
	}
	s.recordNow(ctx, b, eventFields{Kind: EventSay, Summary: text})
	return nil
}

func messageImageKey(tenantID, boxID, ext string) string {
	var r [6]byte
	if _, err := rand.Read(r[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	return MessagePrefix(tenantID) + fmt.Sprintf("%s/%s-%s.%s", boxID, time.Now().UTC().Format("20060102T150405"), hex.EncodeToString(r[:]), ext)
}

// SendHumanMessage is a person leaving a message for the agent in the app: text, images or both. Images are stored in the bucket before the message is written.
func (s *Service) SendHumanMessage(ctx context.Context, b *Box, text string, uploads []ImageUpload) error {
	text = strings.TrimSpace(text)
	if text == "" && len(uploads) == 0 {
		return userErr(400, "text or an image is required")
	}
	if len(uploads) > MessageImagesMax {
		return userErr(400, "at most %d images per message", MessageImagesMax)
	}
	images := make([]MessageImage, 0, len(uploads))
	for i, up := range uploads {
		if len(up.Data) == 0 || len(up.Data) > MessageImageMaxSize {
			return userErr(400, "image %d must be between 1 byte and %d MB", i+1, MessageImageMaxSize>>20)
		}
		contentType, ext, ok := DetectImage(up.Data)
		if !ok {
			return userErr(400, "image %d is %s; send jpeg, png, gif or webp", i+1, contentType)
		}
		key := messageImageKey(b.TenantID, b.ID, ext)
		if err := s.artifacts.Put(ctx, key, contentType, up.Data); err != nil {
			return fmt.Errorf("store message image: %w", err)
		}
		images = append(images, MessageImage{Key: key, ContentType: contentType})
	}
	if err := s.store.InsertBoxMessage(ctx, b.TenantID, b.ID, SenderHuman, text, images); err != nil {
		return err
	}
	s.recordNow(ctx, b, eventFields{Kind: EventSay, Summary: text, Actor: ActorHuman})
	return nil
}

// MessageImageURL gives the app a short-lived URL for an attached image.
func (s *Service) MessageImageURL(ctx context.Context, img MessageImage) (string, error) {
	return s.artifacts.PresignGetStable(ctx, img.Key, presignGetTTL)
}

// MessageImageData reads an attached image itself, to include in a tool response for the agent.
func (s *Service) MessageImageData(ctx context.Context, img MessageImage) ([]byte, error) {
	return s.artifacts.Get(ctx, img.Key)
}

// DeliverPendingForAgent prepares pending messages under a row lock. Failed preparation
// or a cancelled call leaves them pending for the next call, including every attachment.
func (s *Service) DeliverPendingForAgent(ctx context.Context, b *Box, prepare func([]BoxMessage) error) error {
	return s.store.deliverMessages(ctx, b.TenantID, b.ID, AgentIDFrom(ctx), "", false, prepare)
}

// DeliverReport replays one account-owned report even after an earlier tool handoff.
// It never claims the box or takes unrelated pending feedback from another conversation.
func (s *Service) DeliverReport(ctx context.Context, b *Box, reportID string, prepare func([]BoxMessage) error) error {
	if !reportIDPattern.MatchString(reportID) {
		return userErr(400, "valid reportId is required")
	}
	return s.store.deliverMessages(ctx, b.TenantID, b.ID, AgentIDFrom(ctx), reportID, false, prepare)
}

// HasBoxReport reports whether this box has this report (sandbox_report carries a box id, but the report may be on a design).
func (s *Service) HasBoxReport(ctx context.Context, b *Box, reportID string) bool {
	var exists bool
	_ = s.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM box_messages WHERE tenant_id=$1 AND box_id=$2 AND report_id=$3)`,
		b.TenantID, b.ID, reportID).Scan(&exists)
	return exists
}

// DeliverPendingConversationFeedback hands over undelivered reports on what this conversation handed over (those no hook claims), designs it drew and
// versions it put up for review alike, on whatever tool it calls next, whether or not that call names a box.
// The conversation is identified by ConversationIDFrom (remote clients use the conversation id their host provides); calls with no identifiable conversation get none.
func (s *Service) DeliverPendingConversationFeedback(ctx context.Context, tenantID string, prepare func([]BoxMessage) error) error {
	conversationID := ConversationIDFrom(ctx)
	if conversationID == "" {
		return nil
	}
	return s.store.deliverMessages(ctx, tenantID, "", conversationID, "", false, prepare)
}

// DeliverPendingBoxDesignFeedback: when a remote client that sends no agent id (ChatGPT, ...) uses this box, reports on designs linked to the box are handed over with it.
// When the host sends no conversation id, or the version was drawn before conversation ids were recorded, the only thing known is that the conversation using this box is the one doing the work;
// without this, draft reports from such clients never reach the conversation even though it keeps using the box. Calls with an agent id use DeliverPendingConversationFeedback to find the conversation that drew it.
func (s *Service) DeliverPendingBoxDesignFeedback(ctx context.Context, b *Box, prepare func([]BoxMessage) error) error {
	if AgentIDFrom(ctx) != "" {
		return nil
	}
	return s.store.deliverBoxDesignMessages(ctx, b.TenantID, b.ID, ConversationIDFrom(ctx), prepare)
}

// DeliverDesignReport rereads one report on a design by reportId (sandbox_report without a box id); like DeliverReport it does not take other pending reports.
func (s *Service) DeliverDesignReport(ctx context.Context, tenantID, reportID string, prepare func([]BoxMessage) error) error {
	if !reportIDPattern.MatchString(reportID) {
		return userErr(400, "valid reportId is required")
	}
	return s.store.deliverMessages(ctx, tenantID, "", AgentIDFrom(ctx), reportID, false, prepare)
}

// DeliverReviewReport is a normal foreground handoff. It shares the dispatch
// claim boundary; sandbox_report uses DeliverReport for durable explicit replay.
func (s *Service) DeliverReviewReport(ctx context.Context, b *Box, reportID string, prepare func([]BoxMessage) error) error {
	if !reportIDPattern.MatchString(reportID) {
		return userErr(400, "valid reportId is required")
	}
	return s.store.deliverMessages(ctx, b.TenantID, b.ID, AgentIDFrom(ctx), reportID, true, prepare)
}

// TenantLanguage is the language the account chose, so MCP can write tool descriptions in it.
func (s *Service) TenantLanguage(ctx context.Context, tenantID string) (string, error) {
	return s.store.TenantLanguage(ctx, tenantID)
}
