package boxes

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"log"
	"strings"
	"time"

	"github.com/lib/pq"
)

// agents.go — whether the conversation on the adapter side is still there (migration 058).
// Each adapter start picks a random id and sends it in X-Psbx-Agent; while alive it heartbeats every minute, and calls leave when the conversation is closed.
// A box records the last agent that touched it (boxes.agent_id), and the list page uses both to tell apart:
//   working — the AI is using it: recent calls;
//   away    — the AI is busy elsewhere: the conversation is alive but has not touched this box past the freeze threshold (or it is frozen);
//   left    — the AI stopped: the conversation that opened the box closed, nobody is coming back, and a person decides whether to continue or clean up;
//   idle    — the AI stopped: untouched for an hour, treated as abandoned.
// "Frozen" is not a state shown to people: what they need to know is whose move it is.

const (
	AgentWorking = "working"
	AgentAway    = "away"
	AgentLeft    = "left"
	AgentIdle    = "idle"

	// AgentHeader carries the adapter's agent id.
	AgentHeader = "X-Psbx-Agent"

	agentIDMax = 64
	// agentGoneAfter: the adapter heartbeats every 60s, so this tolerates two missed beats; three silent minutes means the conversation is gone (kill -9, machine asleep).
	agentGoneAfter = 3 * time.Minute
	// agentIdleAfter: a box untouched for an hour counts as the AI having stopped, whether or not the conversation is alive.
	agentIdleAfter = time.Hour
	// stepsShown is how many steps sandbox_status shows an agent picking up the box.
	stepsShown = 30
)

type agentIDKey struct{}

// CleanAgentID accepts only alphanumerics, - and _, up to 64 characters; anything else is treated as absent (empty string).
func CleanAgentID(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > agentIDMax {
		return ""
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return ""
		}
	}
	return v
}

// WithAgentID puts X-Psbx-Agent into the context; empty values are skipped.
func WithAgentID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, agentIDKey{}, id)
}

// AgentIDFrom returns the agent id in the context; empty if none (older adapters, the app, direct REST calls).
func AgentIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(agentIDKey{}).(string)
	return id
}

// remoteConversationKey: remote clients (ChatGPT, ...) do not send X-Psbx-Agent; the host puts a conversation id in the tool call's _meta
// (ChatGPT's openai/session). It is used only to know which conversation drew a design and to route reports back to it; box ownership,
// presence and local adapter decisions still look only at X-Psbx-Agent.
type remoteConversationKey struct{}

// WithRemoteConversation puts the host's conversation id into the context as conv-<hash> (the raw value is never stored); empty values are skipped.
func WithRemoteConversation(ctx context.Context, hostConversation string) context.Context {
	hostConversation = strings.TrimSpace(hostConversation)
	if hostConversation == "" {
		return ctx
	}
	sum := sha256.Sum256([]byte(hostConversation))
	return context.WithValue(ctx, remoteConversationKey{}, "conv-"+hex.EncodeToString(sum[:16]))
}

// ConversationIDFrom is the conversation this call came from: X-Psbx-Agent if present, otherwise the host's conversation id for remote clients, else empty.
func ConversationIDFrom(ctx context.Context) string {
	if id := AgentIDFrom(ctx); id != "" {
		return id
	}
	id, _ := ctx.Value(remoteConversationKey{}).(string)
	return id
}

// AgentPresence is a row of the agents table: the last heartbeat and when it said it was leaving.
type AgentPresence struct {
	LastSeenAt time.Time
	LeftAt     *time.Time
}

// AgentView is "what the AI is doing now" on a list page card: State is one of the four above, IdleSec is how long the box has been untouched.
// ThisConversation appears only in sandbox_status/sandbox_list: the conversation asking is the one that last touched this box.
// An agent picking up a box that sees working, and not itself, knows another conversation is still using it and should not grab it.
type AgentView struct {
	State            string `json:"state"`
	IdleSec          int    `json:"idleSec"`
	ThisConversation bool   `json:"thisConversation,omitempty"`
	// Untracked: the last call on this box carried no conversation id (X-Psbx-Agent): API key scripts, direct REST, remote connections
	// not through the local adapter. Nobody knows whether that caller is still there, so state is only a guess from idle time; without
	// this flag a script-opened box looks like another conversation is using it, and agents avoid touching it.
	Untracked bool `json:"untracked,omitempty"`
}

// AgentStates computes the AI state for a batch of boxes (keyed by box id; stopped boxes are absent). If heartbeats cannot be read it uses idle time only, without blocking the list.
func (s *Service) AgentStates(ctx context.Context, tenantID string, list []*Box) map[string]*AgentView {
	var ids []string
	for _, b := range list {
		if b.AgentID != "" {
			ids = append(ids, b.AgentID)
		}
	}
	presence, err := s.store.AgentPresences(ctx, tenantID, ids)
	if err != nil {
		log.Printf("[boxes] reading agent heartbeats failed: %v", err)
		presence = map[string]AgentPresence{}
	}
	caller := AgentIDFrom(ctx)
	now := s.now()
	out := make(map[string]*AgentView, len(list))
	for _, b := range list {
		v := agentStateOf(b, presence, now, s.freezeAfter)
		if v == nil {
			continue
		}
		v.ThisConversation = caller != "" && caller == b.AgentID
		out[b.ID] = v
	}
	return out
}

// agentStateOf returns the box's AI state; nil for boxes stopped or not yet claimed (there is no next step for a person to decide).
func agentStateOf(b *Box, presence map[string]AgentPresence, now time.Time, freezeAfter time.Duration) *AgentView {
	switch b.Status {
	case StatusClaimed, StatusReady, StatusTakeover, StatusFrozen:
	default:
		return nil
	}
	since := b.CreatedAt
	if b.ClaimedAt != nil {
		since = *b.ClaimedAt
	}
	if b.LastUsedAt != nil && b.LastUsedAt.After(since) {
		since = *b.LastUsedAt
	}
	idle := max(now.Sub(since), 0)
	v := &AgentView{IdleSec: int(idle.Seconds()), Untracked: b.AgentID == ""}
	if p, ok := presence[b.AgentID]; ok && b.AgentID != "" {
		if p.LeftAt != nil || now.Sub(p.LastSeenAt) > agentGoneAfter {
			v.State = AgentLeft
			return v
		}
	}
	switch {
	case idle >= agentIdleAfter:
		v.State = AgentIdle
	case b.Status == StatusFrozen || (freezeAfter > 0 && idle >= freezeAfter):
		v.State = AgentAway
	default:
		v.State = AgentWorking
	}
	return v
}

// screenActive reports whether the box has a screen now: running with something on screen counts, regardless of recent changes.
// A box with a screen is shown as "AI testing"; requiring recent changes would miss tests where the screen sits still.
func screenActive(b *Box) bool {
	return b.Status == StatusReady && b.ScreenInUse
}

// AgentHeartbeat records the adapter is alive; a heartbeat after leave (the same id came back) cancels the leave.
func (s *Store) AgentHeartbeat(ctx context.Context, tenantID, id, client string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO agents (tenant_id, id, client) VALUES ($1, $2, $3)
		ON CONFLICT (tenant_id, id) DO UPDATE SET last_seen_at = now(), left_at = NULL,
			client = CASE WHEN EXCLUDED.client = '' THEN agents.client ELSE EXCLUDED.client END`, tenantID, id, client)
	return err
}

// AgentLeave records the adapter saying it is leaving (the conversation was closed).
func (s *Store) AgentLeave(ctx context.Context, tenantID, id string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO agents (tenant_id, id, left_at) VALUES ($1, $2, now())
		ON CONFLICT (tenant_id, id) DO UPDATE SET left_at = now()`, tenantID, id)
	return err
}

// AgentPresences fetches these agents' heartbeats in one query; the list page reloads every five seconds, and one query per card would make N.
func (s *Store) AgentPresences(ctx context.Context, tenantID string, ids []string) (map[string]AgentPresence, error) {
	out := map[string]AgentPresence{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, last_seen_at, left_at FROM agents WHERE tenant_id = $1 AND id = ANY($2)`, tenantID, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var p AgentPresence
		var left sql.NullTime
		if err := rows.Scan(&id, &p.LastSeenAt, &left); err != nil {
			return nil, err
		}
		p.LeftAt = nullTime(left)
		out[id] = p
	}
	return out, rows.Err()
}

// DeleteOldAgents removes agents with no heartbeat for a long time; called by the reap pass (same retention as the activity log).
func (s *Store) DeleteOldAgents(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM agents WHERE last_seen_at < $1`, before)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// adapterNoise reports whether the event is adapter housekeeping (comparing files in the box before a sync); an agent picking up the box does not need it.
func adapterNoise(e BoxEvent) bool {
	switch e.Kind {
	case EventExec:
		return strings.HasPrefix(e.Summary, "node /work/.psbx-sync/")
	case EventSync:
		return strings.HasPrefix(e.Target, ".psbx-sync/")
	}
	return false
}

// Steps returns the last stepsShown things done in this box (oldest first) for an agent taking over: commands, directories and the agent's notes, without output.
func (s *Service) Steps(ctx context.Context, b *Box) []BoxEvent {
	events, err := s.store.ListBoxEvents(ctx, b.ID, stepsShown*2)
	if err != nil {
		return nil
	}
	var out []BoxEvent
	for _, e := range events {
		if adapterNoise(e) {
			continue
		}
		out = append(out, e)
		if len(out) == stepsShown {
			break
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}
