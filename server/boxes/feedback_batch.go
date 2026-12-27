package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

// feedback_batch.go — one connection per machine: the local feedback relay claims reports for all of its conversations at once and sends heartbeats for all live adapters at once.
//
// With one long poll per conversation that ever handed over work, and short client-side waits (3 seconds for Claude Code, about 20 polls per conversation per minute), a machine with dozens
// of such conversations (most of their adapters long gone) makes over a thousand calls a minute and exhausts its IP's rate limit. Batching makes it one long poll per machine.
//   POST /v1/feedback-consumers/claim  {consumers:[{consumerId,agentId}], waitSec} → {events:[… with consumerId], gone:[consumerId], closed:[… with consumerId]}
//   POST /v1/agents/heartbeat          {agents:[{id,client}]}                       → {ok, count}
// Single-consumer claim/ack and single-agent heartbeat/leave remain: older adapters and relays still use them.

const (
	// FeedbackClaimConsumersMax is the most consumers claimed in one call; a relay with more splits them into batches.
	FeedbackClaimConsumersMax = 200
	// AgentHeartbeatsMax is the most agents one heartbeat call covers.
	AgentHeartbeatsMax = 200
	// feedbackBatchPoll: while waiting for reports, how often one query checks all consumers for pending work (a single-consumer claim is one transaction per 500ms).
	feedbackBatchPoll = time.Second
	// feedbackBatchBodyMax: 200 consumers plus agent ids are about 32 KB.
	feedbackBatchBodyMax = 64 << 10
)

// FeedbackClaimTarget is one consumer in a batch claim, with the conversation that bound it (X-Psbx-Agent at bind time).
type FeedbackClaimTarget struct {
	ConsumerID string `json:"consumerId"`
	AgentID    string `json:"agentId"`
}

// FeedbackClaimedEvent is one report from a batch claim: the same as a single-consumer claim, plus which consumer it is for.
type FeedbackClaimedEvent struct {
	ConsumerID string `json:"consumerId"`
	FeedbackEvent
}

// ClaimFeedbackBatch claims reports for every consumer on one machine. Consumers outside this account, or not bound by that conversation, go into gone and the relay stops asking for them;
// the rest are leased like ClaimFeedback (one transaction per consumer, same locks). While waiting, every feedbackBatchPoll one query checks whether
// these consumers have pending reports and leases only those, so a machine has one long poll no matter how many conversations it has.
func (s *Service) ClaimFeedbackBatch(ctx context.Context, tenantID string, targets []FeedbackClaimTarget, waitSec int) ([]FeedbackClaimedEvent, []string, error) {
	if len(targets) == 0 || len(targets) > FeedbackClaimConsumersMax || waitSec < 0 || waitSec > FeedbackClaimWaitMaxSec {
		return nil, nil, userErr(http.StatusBadRequest, "1 to 200 consumers and an integer waitSec between 0 and 25 are required")
	}
	want := map[string]string{}
	var ids []string
	for _, t := range targets {
		if !validFeedbackConsumerID(t.ConsumerID) || t.AgentID == "" || CleanAgentID(t.AgentID) != t.AgentID {
			return nil, nil, userErr(http.StatusBadRequest, "every consumer needs a valid consumerId and the agentId that bound it")
		}
		if prev, dup := want[t.ConsumerID]; dup {
			if prev != t.AgentID {
				return nil, nil, userErr(http.StatusBadRequest, "a consumer is listed twice with different agents")
			}
			continue
		}
		want[t.ConsumerID] = t.AgentID
		ids = append(ids, t.ConsumerID)
	}
	owners, err := s.store.feedbackConsumerOwners(ctx, tenantID, ids)
	if err != nil {
		return nil, nil, err
	}
	gone := []string{}
	var live []string
	for _, id := range ids {
		if owners[id] != want[id] {
			gone = append(gone, id)
			continue
		}
		live = append(live, id)
	}
	empty := []FeedbackClaimedEvent{}
	if len(live) == 0 {
		return empty, gone, nil
	}
	wctx := ctx
	if waitSec > 0 {
		var cancel context.CancelFunc
		wctx, cancel = context.WithTimeout(ctx, time.Duration(waitSec)*time.Second)
		defer cancel()
	}
	// done separates "wait ran out" (empty result) from "the caller left" (error).
	done := func(err error) ([]FeedbackClaimedEvent, []string, error) {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if waitSec > 0 && wctx.Err() != nil {
			return empty, gone, nil
		}
		return nil, nil, err
	}
	for {
		work, err := s.store.feedbackConsumersWithWork(wctx, tenantID, live)
		if err != nil {
			return done(err)
		}
		var events []FeedbackClaimedEvent
		for _, id := range work {
			event, err := s.store.claimFeedback(wctx, tenantID, id, owners[id])
			if errors.Is(err, ErrNotFound) {
				continue // a consumer just cleaned up: it will not be in owners next round
			}
			if err != nil {
				return done(err)
			}
			if event != nil {
				events = append(events, FeedbackClaimedEvent{ConsumerID: id, FeedbackEvent: *event})
			}
		}
		if len(events) > 0 {
			return events, gone, nil
		}
		if waitSec == 0 {
			return empty, gone, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-wctx.Done():
			return empty, gone, nil
		case <-time.After(feedbackBatchPoll):
		}
	}
}

// feedbackConsumerOwners returns which conversation bound each of these consumers; missing consumers are left out.
func (s *Store) feedbackConsumerOwners(ctx context.Context, tenantID string, ids []string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT consumer_id,agent_id FROM feedback_consumers
		WHERE tenant_id=$1 AND consumer_id=ANY($2)`, tenantID, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, agent string
		if err := rows.Scan(&id, &agent); err != nil {
			return nil, err
		}
		out[id] = agent
	}
	return out, rows.Err()
}

// feedbackConsumersWithWork returns the consumers that have reports to claim now: the same condition as claimFeedback, read without locking, and only those get leased.
func (s *Store) feedbackConsumersWithWork(ctx context.Context, tenantID string, ids []string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT b.consumer_id
		FROM feedback_review_bindings b JOIN box_messages m
		  ON m.tenant_id=b.tenant_id AND m.report->>'reviewId'=b.review_id AND m.box_id IS NOT DISTINCT FROM b.box_id
		WHERE b.tenant_id=$1 AND b.consumer_id=ANY($2) AND m.sender='human'
		  AND m.report_id IS NOT NULL AND m.delivered_at IS NULL
		  AND NOT EXISTS(SELECT 1 FROM feedback_dispatches d WHERE d.message_id=m.id
		    AND (d.state<>'leased' OR d.lease_expires_at>clock_timestamp()))`, tenantID, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// AgentBeat is one adapter in a batch heartbeat: its conversation id and the client it says it is.
type AgentBeat struct {
	ID     string `json:"id"`
	Client string `json:"client"`
}

// AgentHeartbeats heartbeats a batch of adapters in one statement, like AgentHeartbeat: records the latest beat, cancels leave, and does not overwrite client with an empty one.
func (s *Store) AgentHeartbeats(ctx context.Context, tenantID string, beats []AgentBeat) error {
	ids := make([]string, 0, len(beats))
	clients := make([]string, 0, len(beats))
	for _, b := range beats {
		ids = append(ids, b.ID)
		clients = append(clients, b.Client)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO agents (tenant_id, id, client)
		SELECT $1, a.id, a.client FROM unnest($2::text[], $3::text[]) AS a(id, client)
		ON CONFLICT (tenant_id, id) DO UPDATE SET last_seen_at = now(), left_at = NULL,
			client = CASE WHEN EXCLUDED.client = '' THEN agents.client ELSE EXCLUDED.client END`, tenantID, pq.Array(ids), pq.Array(clients))
	return err
}

func (a *REST) claimFeedbackBatch(c *gin.Context) {
	var req struct {
		Consumers []FeedbackClaimTarget `json:"consumers"`
		WaitSec   json.RawMessage       `json:"waitSec"`
	}
	if !decodeFeedbackJSONMax(c, &req, feedbackBatchBodyMax) {
		return
	}
	waitSec := 0
	if len(req.WaitSec) > 0 && (string(req.WaitSec) == "null" || json.Unmarshal(req.WaitSec, &waitSec) != nil) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "waitSec must be an integer between 0 and 25"})
		return
	}
	ctx, tenantID := c.Request.Context(), principal(c).TenantID
	events, gone, err := a.svc.ClaimFeedbackBatch(ctx, tenantID, req.Consumers, waitSec)
	if err != nil {
		if ctx.Err() == nil {
			WriteError(c, err)
		}
		return
	}
	closed, err := a.svc.FeedbackClosures(ctx, tenantID, req.Consumers)
	if err != nil {
		// Reports are still returned: closures are delivered on the next claim
		log.Printf("[feedback] closures of %d consumers: %v", len(req.Consumers), err)
		closed = []FeedbackClosure{}
	}
	c.JSON(http.StatusOK, gin.H{"events": events, "gone": gone, "closed": closed})
}

// agentHeartbeats is the heartbeat the local relay sends for every live adapter on its machine (once a minute per machine, not per adapter).
func (a *REST) agentHeartbeats(c *gin.Context) {
	var body struct {
		Agents []AgentBeat `json:"agents"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, feedbackBatchBodyMax)).Decode(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body: {agents:[{id, client}]}"})
		return
	}
	if len(body.Agents) == 0 || len(body.Agents) > AgentHeartbeatsMax {
		c.JSON(http.StatusBadRequest, gin.H{"error": "1 to 200 agents are required"})
		return
	}
	seen := map[string]bool{}
	beats := make([]AgentBeat, 0, len(body.Agents))
	for _, b := range body.Agents {
		id := CleanAgentID(b.ID)
		if id == "" || id != b.ID {
			c.JSON(http.StatusBadRequest, gin.H{"error": "agent id: letters, digits, - and _ only, at most 64"})
			return
		}
		if seen[id] {
			continue // one statement cannot update the same row twice
		}
		seen[id] = true
		beats = append(beats, AgentBeat{ID: id, Client: cleanBoxName(b.Client)})
	}
	if err := a.svc.store.AgentHeartbeats(c.Request.Context(), principal(c).TenantID, beats); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "count": len(beats)})
}
