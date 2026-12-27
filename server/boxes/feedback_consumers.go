package boxes

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

const (
	FeedbackClaimWaitMaxSec = 25
	FeedbackLeaseDuration   = 120 * time.Second
)

// ErrFeedbackDispatched means that the registered host has reserved or accepted
// this report. A foreground review must not hand the same report to a second turn.
var ErrFeedbackDispatched = errors.New("feedback is reserved or acknowledged by its registered host")

// FeedbackConsumerBind binds one feedback round: a review (reviewId + boxId) or a design version (a reviewId starting with dsn_;
// designs are not tied to a box, so no boxId).
type FeedbackConsumerBind struct {
	ConsumerID string `json:"consumerId"`
	BoxID      string `json:"boxId,omitempty"`
	ReviewID   string `json:"reviewId"`
	Host       string `json:"host"`
	Capability string `json:"capability"`
}

// FeedbackEvent is one claimed report: a review report carries boxId, a design report carries designId (that design); exactly one of the two is set.
type FeedbackEvent struct {
	EventID    string `json:"eventId"`
	ReportID   string `json:"reportId"`
	BoxID      string `json:"boxId,omitempty"`
	DesignID   string `json:"designId,omitempty"`
	ReviewID   string `json:"reviewId"`
	LeaseToken string `json:"leaseToken"`
	// From is set only when someone else sent it (an account or a guest with the link), not the link's own account (otherSender).
	From           *ReportSender `json:"from,omitempty"`
	LeaseExpiresAt time.Time     `json:"leaseExpiresAt"`
}

type FeedbackAck struct {
	EventID    string `json:"eventId"`
	ReportID   string `json:"reportId"`
	LeaseToken string `json:"leaseToken"`
	State      string `json:"state"`
}

func feedbackConsumerActor(ctx context.Context) (string, error) {
	id := AgentIDFrom(ctx)
	if id == "" || CleanAgentID(id) != id {
		return "", userErr(http.StatusBadRequest, "a valid X-Psbx-Agent is required")
	}
	return id, nil
}

var feedbackHostPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)

func validFeedbackConsumerID(id string) bool {
	return id != "" && CleanAgentID(id) == id
}

// BindFeedbackConsumer binds a trusted host connection to a round created by
// this agent. The registry identity is immutable; a connection can bind more rounds.
func (s *Service) BindFeedbackConsumer(ctx context.Context, tenantID string, req FeedbackConsumerBind) error {
	agent, err := feedbackConsumerActor(ctx)
	if err != nil {
		return err
	}
	// A design version (dsn_) does not belong to a box: the binding has no box, and a supplied one is ignored.
	design := strings.HasPrefix(req.ReviewID, DesignIDPrefix)
	if design {
		req.BoxID = ""
	}
	if !validFeedbackConsumerID(req.ConsumerID) || (!design && strings.TrimSpace(req.BoxID) == "") || strings.TrimSpace(req.ReviewID) == "" || len(req.BoxID) > 256 || len(req.ReviewID) > 256 {
		return userErr(http.StatusBadRequest, "consumerId must be a safe ID of at most 64 characters; reviewId is required, and boxId too unless reviewId is a design version (dsn_…)")
	}
	// The host is a label for the AI client (codex, claude-code, cursor, gemini, ...);
	// new clients need no server change.
	if !feedbackHostPattern.MatchString(req.Host) {
		return userErr(http.StatusBadRequest, "host must be a lowercase client name such as codex, claude-code, cursor or gemini")
	}
	if strings.TrimSpace(req.Capability) == "" || len(req.Capability) > 1024 {
		return userErr(http.StatusBadRequest, "a host capability of at most 1024 bytes is required")
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var creator string
	// A review (reviews) or a design version (design_versions, starting with dsn_): reports on either return to the original conversation this way.
	if design {
		err = tx.QueryRowContext(ctx, `SELECT agent_id FROM design_versions
			WHERE tenant_id=$1 AND id=$2 FOR SHARE`, tenantID, req.ReviewID).Scan(&creator)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT agent_id FROM reviews
			WHERE tenant_id=$1 AND box_id=$2 AND id=$3 FOR SHARE`, tenantID, req.BoxID, req.ReviewID).Scan(&creator)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if creator == "" || creator != agent {
		return userErr(http.StatusForbidden, "only this review's original agent can bind feedback")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO feedback_consumers(tenant_id,consumer_id,agent_id,host,capability)
		VALUES($1,$2,$3,$4,$5) ON CONFLICT(tenant_id,consumer_id) DO NOTHING`, tenantID, req.ConsumerID, agent, req.Host, req.Capability)
	if err != nil {
		return err
	}
	var owner, host, capability string
	err = tx.QueryRowContext(ctx, `SELECT agent_id,host,capability FROM feedback_consumers
		WHERE tenant_id=$1 AND consumer_id=$2 FOR UPDATE`, tenantID, req.ConsumerID).Scan(&owner, &host, &capability)
	if err != nil {
		return err
	}
	if owner != agent {
		return userErr(http.StatusForbidden, "feedback consumer belongs to another agent")
	}
	if host != req.Host || capability != req.Capability {
		return userErr(http.StatusConflict, "feedback consumer host and capability are immutable")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO feedback_review_bindings(tenant_id,consumer_id,box_id,review_id)
		VALUES($1,$2,NULLIF($3,''),$4) ON CONFLICT(tenant_id,review_id) DO NOTHING`, tenantID, req.ConsumerID, req.BoxID, req.ReviewID)
	if err != nil {
		return err
	}
	var boundConsumer, boundBox string
	err = tx.QueryRowContext(ctx, `SELECT consumer_id,COALESCE(box_id,'') FROM feedback_review_bindings
		WHERE tenant_id=$1 AND review_id=$2`, tenantID, req.ReviewID).Scan(&boundConsumer, &boundBox)
	if err != nil {
		return err
	}
	if boundConsumer != req.ConsumerID || boundBox != req.BoxID {
		return userErr(http.StatusConflict, "this review already has a feedback consumer")
	}
	return tx.Commit()
}

func feedbackConsumerForUpdate(ctx context.Context, tx *sql.Tx, tenantID, consumerID, agentID string) error {
	var owner string
	err := tx.QueryRowContext(ctx, `SELECT agent_id FROM feedback_consumers
		WHERE tenant_id=$1 AND consumer_id=$2 FOR UPDATE`, tenantID, consumerID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if owner != agentID {
		return userErr(http.StatusForbidden, "feedback consumer belongs to another agent")
	}
	return nil
}

// feedbackEventID is derived from the account, the report's target (box or design id) and the report id, so the same report is the same event every time it is claimed.
func feedbackEventID(tenantID, targetID, reportID string) string {
	raw, _ := json.Marshal([]string{tenantID, targetID, reportID})
	id := sha256.Sum256(raw)
	return hex.EncodeToString(id[:])
}

func feedbackLeaseToken() (string, error) {
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(token[:]), nil
}

func (s *Store) claimFeedback(ctx context.Context, tenantID, consumerID, agentID string) (*FeedbackEvent, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := feedbackConsumerForUpdate(ctx, tx, tenantID, consumerID, agentID); err != nil {
		return nil, err
	}
	var messageID int64
	event := &FeedbackEvent{}
	var fromJSON []byte
	// A review report matches the binding for the same box; a design report and its binding both have no box (box_id is NULL on both sides).
	err = tx.QueryRowContext(ctx, `SELECT m.id,COALESCE(m.box_id,''),COALESCE(m.design_id,''),m.report_id,b.review_id,m.report->'from'
		FROM feedback_review_bindings b JOIN box_messages m
		  ON m.tenant_id=b.tenant_id AND m.report->>'reviewId'=b.review_id AND m.box_id IS NOT DISTINCT FROM b.box_id
		WHERE b.tenant_id=$1 AND b.consumer_id=$2 AND m.sender='human'
		  AND m.report_id IS NOT NULL AND m.delivered_at IS NULL
		  AND NOT EXISTS(SELECT 1 FROM feedback_dispatches d WHERE d.message_id=m.id
		    AND (d.state<>'leased' OR d.lease_expires_at>clock_timestamp()))
		ORDER BY m.at,m.id LIMIT 1 FOR UPDATE OF m SKIP LOCKED`, tenantID, consumerID).
		Scan(&messageID, &event.BoxID, &event.DesignID, &event.ReportID, &event.ReviewID, &fromJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, tx.Commit()
	}
	if err != nil {
		return nil, err
	}
	if len(fromJSON) > 0 {
		var from *ReportSender
		if err := json.Unmarshal(fromJSON, &from); err != nil {
			return nil, err
		}
		event.From = otherSender(from, tenantID)
	}
	event.EventID = feedbackEventID(tenantID, event.BoxID+event.DesignID, event.ReportID)
	event.LeaseToken, err = feedbackLeaseToken()
	if err != nil {
		return nil, err
	}
	// The report row remains locked until the durable lease commits. A normal tool
	// handoff uses the same row lock and rechecks dispatch after acquiring it.
	err = tx.QueryRowContext(ctx, `INSERT INTO feedback_dispatches
		(message_id,event_id,tenant_id,consumer_id,box_id,review_id,report_id,state,lease_token,lease_expires_at)
		VALUES($1,$2,$3,$4,NULLIF($5,''),$6,$7,'leased',$8,clock_timestamp()+$9*interval '1 second')
		ON CONFLICT(message_id) DO UPDATE SET consumer_id=EXCLUDED.consumer_id,
		  lease_token=EXCLUDED.lease_token,lease_expires_at=EXCLUDED.lease_expires_at,updated_at=clock_timestamp()
		WHERE feedback_dispatches.state='leased' AND feedback_dispatches.lease_expires_at<=clock_timestamp()
		RETURNING lease_expires_at`, messageID, event.EventID, tenantID, consumerID,
		event.BoxID, event.ReviewID, event.ReportID, event.LeaseToken, int(FeedbackLeaseDuration/time.Second)).Scan(&event.LeaseExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, tx.Commit()
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return event, nil
}

// ClaimFeedback waits within the caller's short polling budget. No work is
// removed: an unacknowledged lease becomes claimable again after its deadline.
func (s *Service) ClaimFeedback(ctx context.Context, tenantID, consumerID string, waitSec int) ([]FeedbackEvent, error) {
	agent, err := feedbackConsumerActor(ctx)
	if err != nil {
		return nil, err
	}
	if !validFeedbackConsumerID(consumerID) || waitSec < 0 || waitSec > FeedbackClaimWaitMaxSec {
		return nil, userErr(http.StatusBadRequest, "valid consumerId and integer waitSec between 0 and 25 are required")
	}
	empty := []FeedbackEvent{}
	wctx := ctx
	if waitSec > 0 {
		var cancel context.CancelFunc
		wctx, cancel = context.WithTimeout(ctx, time.Duration(waitSec)*time.Second)
		defer cancel()
	}
	for {
		event, err := s.store.claimFeedback(wctx, tenantID, consumerID, agent)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if waitSec > 0 && wctx.Err() != nil {
				return empty, nil
			}
			return nil, err
		}
		if event != nil {
			return []FeedbackEvent{*event}, nil
		}
		if waitSec == 0 {
			return empty, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wctx.Done():
			return empty, nil
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// AckFeedback records host acceptance/read, not AI completion. The exact event,
// report and current lease must match; an expired unacknowledged lease is stale.
// host_inactive/host_active only report whether the original conversation can
// take a leased report right now (see reportFeedbackHost).
func (s *Service) AckFeedback(ctx context.Context, tenantID, consumerID string, req FeedbackAck) error {
	agent, err := feedbackConsumerActor(ctx)
	if err != nil {
		return err
	}
	if !validFeedbackConsumerID(consumerID) || req.EventID == "" || len(req.EventID) > 128 || !reportIDPattern.MatchString(req.ReportID) || req.LeaseToken == "" || len(req.LeaseToken) > 128 {
		return userErr(http.StatusBadRequest, "valid eventId, reportId and leaseToken are required")
	}
	switch req.State {
	case "host_accepted", "read":
	case "host_inactive", "host_active":
		return s.reportFeedbackHost(ctx, tenantID, consumerID, agent, req)
	default:
		return userErr(http.StatusBadRequest, "state must be host_accepted, read, host_inactive or host_active")
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := feedbackConsumerForUpdate(ctx, tx, tenantID, consumerID, agent); err != nil {
		return err
	}
	var messageID int64
	err = tx.QueryRowContext(ctx, `SELECT m.id FROM feedback_dispatches d JOIN box_messages m ON m.id=d.message_id
		WHERE d.tenant_id=$1 AND d.consumer_id=$2 AND d.event_id=$3 AND d.report_id=$4 FOR UPDATE OF m`,
		tenantID, consumerID, req.EventID, req.ReportID).Scan(&messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE feedback_dispatches
		SET state=CASE WHEN state='read' THEN 'read' ELSE $5 END,host_inactive_at=NULL,
		  acknowledged_at=COALESCE(acknowledged_at,clock_timestamp()),updated_at=clock_timestamp()
		WHERE message_id=$1 AND tenant_id=$2 AND consumer_id=$3 AND lease_token=$4
		  AND (state<>'leased' OR lease_expires_at>clock_timestamp())`,
		messageID, tenantID, consumerID, req.LeaseToken, req.State)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return userErr(http.StatusConflict, "feedback lease is stale or does not match")
	}
	// The existing App receipt means the full report reached a host/tool, not
	// that the AI completed its work. Reading a leased report alone never sets it.
	var reportedAt time.Time
	var boxID, reviewID string
	err = tx.QueryRowContext(ctx, `UPDATE box_messages SET delivered_at=clock_timestamp() WHERE id=$1 AND delivered_at IS NULL
		RETURNING at,COALESCE(box_id,''),COALESCE(report->>'reviewId','')`, messageID).Scan(&reportedAt, &boxID, &reviewID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	first := err == nil
	if err := tx.Commit(); err != nil {
		return err
	}
	if first {
		logReportDelivered(tenantID, boxID, reviewID, req.ReportID, "host", reportedAt)
	}
	return nil
}

// reportFeedbackHost records whether the original conversation can take a leased
// report right now. A local relay reports host_inactive when that conversation is
// not running (Claude Desktop stops idle sessions and their hook waiter dies with
// them), so the App can ask the person to send it a message; host_active withdraws
// that. It acknowledges nothing: the lease, the dispatch state and the App delivery
// time stay as they are, and host acceptance or read clears it.
func (s *Service) reportFeedbackHost(ctx context.Context, tenantID, consumerID, agent string, req FeedbackAck) error {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := feedbackConsumerForUpdate(ctx, tx, tenantID, consumerID, agent); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE feedback_dispatches
		SET host_inactive_at=CASE WHEN $6 THEN COALESCE(host_inactive_at,clock_timestamp()) END,updated_at=clock_timestamp()
		WHERE tenant_id=$1 AND consumer_id=$2 AND event_id=$3 AND report_id=$4 AND lease_token=$5
		  AND state='leased' AND lease_expires_at>clock_timestamp()`,
		tenantID, consumerID, req.EventID, req.ReportID, req.LeaseToken, req.State == "host_inactive")
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return userErr(http.StatusConflict, "feedback lease is stale, does not match or was already acknowledged")
	}
	return tx.Commit()
}

// FeedbackClosure is a round bound to this consumer whose box cannot come back, so the platform cancelled the review
// (reviews.closed_by is ReviewClosedByPlatform); the conversation that handed it over uses this to decide whether to hand over
// again. Reviews cancelled because a person or the AI stopped the box are not included: someone decided not to review that
// version. Once the consumer calls POST /v1/feedback-consumers/{id}/closed it is no longer returned. consumerId is the consumer
// bound to it (so a batch claim can tell which conversation it belongs to).
type FeedbackClosure struct {
	ConsumerID string    `json:"consumerId"`
	BoxID      string    `json:"boxId"`
	ReviewID   string    `json:"reviewId"`
	Reason     string    `json:"reason"`
	ClosedAt   time.Time `json:"closedAt"`
}

// feedbackClosuresMax is the most closures returned with one claim; the rest come with the next one.
const feedbackClosuresMax = 50

func (s *Store) feedbackClosures(ctx context.Context, tenantID string, consumerIDs []string) ([]FeedbackClosure, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT b.consumer_id, r.box_id, r.id, r.closed_why, r.closed_at
		FROM feedback_review_bindings b JOIN reviews r ON r.tenant_id = b.tenant_id AND r.id = b.review_id
		WHERE b.tenant_id = $1 AND b.consumer_id = ANY($2) AND b.closed_seen_at IS NULL
		  AND r.status = 'cancelled' AND r.closed_by = $3
		ORDER BY r.closed_at, r.id LIMIT $4`, tenantID, pq.Array(consumerIDs), ReviewClosedByPlatform, feedbackClosuresMax)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FeedbackClosure{}
	for rows.Next() {
		var c FeedbackClosure
		if err := rows.Scan(&c.ConsumerID, &c.BoxID, &c.ReviewID, &c.Reason, &c.ClosedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// FeedbackClosures returns the platform cancellations these consumers have not acknowledged yet (see FeedbackClosure); consumers
// that do not belong to this account or were not bound by that conversation are skipped.
// They are returned alongside a claim and never make the long poll for reports return early: a consumer that does not
// understand them never acknowledges, so they ride along with every claim until the binding expires.
func (s *Service) FeedbackClosures(ctx context.Context, tenantID string, targets []FeedbackClaimTarget) ([]FeedbackClosure, error) {
	want := make(map[string]string, len(targets))
	ids := make([]string, 0, len(targets))
	for _, t := range targets {
		if _, dup := want[t.ConsumerID]; !dup {
			ids = append(ids, t.ConsumerID)
		}
		want[t.ConsumerID] = t.AgentID
	}
	owners, err := s.store.feedbackConsumerOwners(ctx, tenantID, ids)
	if err != nil {
		return nil, err
	}
	live := make([]string, 0, len(ids))
	for _, id := range ids {
		if agent := want[id]; agent != "" && owners[id] == agent {
			live = append(live, id)
		}
	}
	if len(live) == 0 {
		return []FeedbackClosure{}, nil
	}
	return s.store.feedbackClosures(ctx, tenantID, live)
}

// AckFeedbackClosed records that the consumer passed this round's cancellation to the conversation that handed it over, so later
// claims no longer return it; sending it again still succeeds.
func (s *Service) AckFeedbackClosed(ctx context.Context, tenantID, consumerID, reviewID string) error {
	agent, err := feedbackConsumerActor(ctx)
	if err != nil {
		return err
	}
	if !validFeedbackConsumerID(consumerID) || reviewID == "" || len(reviewID) > 128 {
		return userErr(http.StatusBadRequest, "valid consumerId and reviewId are required")
	}
	owners, err := s.store.feedbackConsumerOwners(ctx, tenantID, []string{consumerID})
	if err != nil {
		return err
	}
	if owners[consumerID] != agent {
		return ErrNotFound
	}
	res, err := s.store.db.ExecContext(ctx, `UPDATE feedback_review_bindings SET closed_seen_at = COALESCE(closed_seen_at, now())
		WHERE tenant_id = $1 AND consumer_id = $2 AND review_id = $3`, tenantID, consumerID, reviewID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Closed round bindings expire with their report messages. A connection remains
// registered while any newer round still points to it, including waiting rounds.
func (s *Store) deleteOldFeedbackConsumers(ctx context.Context, before time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM feedback_review_bindings b USING reviews r
		WHERE r.tenant_id=b.tenant_id AND r.id=b.review_id AND r.closed_at<$1
		  AND NOT EXISTS(SELECT 1 FROM box_messages m WHERE m.tenant_id=b.tenant_id
		    AND m.box_id=b.box_id AND m.report->>'reviewId'=b.review_id)`, before); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM feedback_consumers c WHERE c.created_at<$1
		AND NOT EXISTS(SELECT 1 FROM feedback_review_bindings b
		  WHERE b.tenant_id=c.tenant_id AND b.consumer_id=c.consumer_id)`, before); err != nil {
		return err
	}
	// Card tokens are kept for 7 days like reports; after that the card can no longer poll.
	if _, err := tx.ExecContext(ctx, `DELETE FROM feedback_cards WHERE created_at<$1`, before); err != nil {
		return err
	}
	return tx.Commit()
}

func decodeFeedbackJSON(c *gin.Context, value any) bool {
	return decodeFeedbackJSONMax(c, value, 8192)
}

// decodeFeedbackJSONMax accepts exactly one JSON object, rejects unknown fields, and limits the body to limit bytes.
func decodeFeedbackJSONMax(c *gin.Context, value any, limit int64) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
	decoder := json.NewDecoder(c.Request.Body)
	var raw json.RawMessage
	if err := decoder.Decode(&raw); err != nil || len(raw) == 0 || raw[0] != '{' {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid feedback request"})
		return false
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid feedback request"})
		return false
	}
	fields := json.NewDecoder(strings.NewReader(string(raw)))
	fields.DisallowUnknownFields()
	if err := fields.Decode(value); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid feedback request"})
		return false
	}
	return true
}

func (a *REST) bindFeedbackConsumer(c *gin.Context) {
	var req FeedbackConsumerBind
	if !decodeFeedbackJSON(c, &req) {
		return
	}
	if err := a.svc.BindFeedbackConsumer(c.Request.Context(), principal(c).TenantID, req); err != nil {
		WriteError(c, err)
		return
	}
	out := gin.H{"ok": true, "consumerId": req.ConsumerID, "reviewId": req.ReviewID}
	if !strings.HasPrefix(req.ReviewID, DesignIDPrefix) {
		out["boxId"] = req.BoxID
	}
	c.JSON(http.StatusOK, out)
}

func (a *REST) claimFeedback(c *gin.Context) {
	var req struct {
		WaitSec json.RawMessage `json:"waitSec"`
	}
	if !decodeFeedbackJSON(c, &req) {
		return
	}
	waitSec := 0
	if len(req.WaitSec) > 0 && (string(req.WaitSec) == "null" || json.Unmarshal(req.WaitSec, &waitSec) != nil) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "waitSec must be an integer between 0 and 25"})
		return
	}
	ctx, tenantID, consumerID := c.Request.Context(), principal(c).TenantID, c.Param("consumerId")
	events, err := a.svc.ClaimFeedback(ctx, tenantID, consumerID, waitSec)
	if err != nil {
		if ctx.Err() == nil {
			WriteError(c, err)
		}
		return
	}
	closed, err := a.svc.FeedbackClosures(ctx, tenantID, []FeedbackClaimTarget{{ConsumerID: consumerID, AgentID: AgentIDFrom(ctx)}})
	if err != nil {
		// Still return the reports; closures come with the next claim.
		log.Printf("[feedback] closures of %s: %v", consumerID, err)
		closed = []FeedbackClosure{}
	}
	c.JSON(http.StatusOK, gin.H{"events": events, "closed": closed})
}

// ackFeedbackClosed is the consumer's acknowledgement after passing a round's cancellation to the conversation that handed it over (FeedbackClosure).
func (a *REST) ackFeedbackClosed(c *gin.Context) {
	var req struct {
		ReviewID string `json:"reviewId"`
	}
	if !decodeFeedbackJSON(c, &req) {
		return
	}
	if err := a.svc.AckFeedbackClosed(c.Request.Context(), principal(c).TenantID, c.Param("consumerId"), req.ReviewID); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "reviewId": req.ReviewID})
}

func (a *REST) ackFeedback(c *gin.Context) {
	var req FeedbackAck
	if !decodeFeedbackJSON(c, &req) {
		return
	}
	if err := a.svc.AckFeedback(c.Request.Context(), principal(c).TenantID, c.Param("consumerId"), req); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "eventId": req.EventID, "reportId": req.ReportID, "state": req.State})
}
