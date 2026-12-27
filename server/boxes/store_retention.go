package boxes

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// store_retention.go: queries for retention.go: exports left after idle-rule reclaims, boxes due a warning, and boxes that never started.

// DeleteUnplaced deletes a box that never started (startSnapshot found no host with room): only if still claimed, unplaced and never reported.
// If another table references it (foreign key) the delete fails and returns an error; the caller then marks it ended as usual.
func (s *Store) DeleteUnplaced(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM boxes WHERE id = $1 AND status = 'claimed' AND placement_ref = '' AND private_ip = '' AND last_used_at IS NULL`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ClearParkedURI clears the export location recorded on a box (the export was deleted, or the box can no longer be restored).
func (s *Store) ClearParkedURI(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET parked_uri = '' WHERE id = $1`, id)
	return err
}

// Revive turns a box reclaimed by idle rules, with its export still there, back to frozen (Service.Restore): it then thaws like any frozen box, imported from S3.
// Only this tenant's microVM boxes still terminated, with an export recorded and ended less than within ago; otherwise ErrNotFound.
// The end time is cleared and last use set to now (idle rules restart from now); the metering mark jumps to now, so the time between ending and restore is not billed.
// The manual-stop mark is cleared: otherwise the reaper would treat the just-restored, still-frozen box as one to stop and reclaim it again.
func (s *Store) Revive(ctx context.Context, tenantID, id, reason string, within time.Duration) error {
	res, err := s.db.ExecContext(ctx, `UPDATE boxes SET status = 'frozen', status_reason = $3, terminated_at = NULL, frozen_at = now(),
		last_used_at = now(), stop_requested_at = NULL, metered_until = now(), updated_at = now()
		WHERE id = $1 AND tenant_id = $2 AND status = 'terminated' AND placement_kind = 'microvm' AND parked_uri <> ''
			AND terminated_at > now() - $4::interval`, id, tenantID, reason, within.String())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// KeepTerminatedAtLeast keeps an ended box's end time no earlier than at (when restore fails, the restore deadline uses the later of the moment it just stopped and the original).
// The metering mark moves up to the end time too: usage.Meter bills ended boxes up to terminated_at, and an end time later than the real stop is not running time.
// (The right-hand sides of the UPDATE are pre-update values: terminated_at here is the now stopIdle just recorded.)
func (s *Store) KeepTerminatedAtLeast(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET terminated_at = GREATEST(terminated_at, $2),
		metered_until = GREATEST(metered_until, terminated_at, $2) WHERE id = $1 AND status = 'terminated'`, id, at)
	return err
}

// ListExpiredRestores returns boxes ended more than within ago whose export is still recorded (only idle-rule reclaims keep one), at most limit at a time.
func (s *Store) ListExpiredRestores(ctx context.Context, within time.Duration, limit int) ([]*Box, error) {
	return scanBoxes(s.db.QueryContext(ctx, `SELECT `+boxCols+` FROM boxes WHERE status = 'terminated' AND parked_uri <> ''
		AND terminated_at < now() - $1::interval ORDER BY terminated_at LIMIT $2`, within.String(), limit))
}

// ListLiveForAgent returns the tenant's boxes this agent last used, or whose id is boxID, in only the states idle rules reclaim.
func (s *Store) ListLiveForAgent(ctx context.Context, tenantID, agentID, boxID string) ([]*Box, error) {
	return scanBoxes(s.db.QueryContext(ctx, `SELECT `+boxCols+` FROM boxes WHERE tenant_id = $1 AND status IN ('ready', 'takeover', 'frozen')
		AND ((agent_id = $2 AND $2 <> '') OR id = $3) ORDER BY created_at LIMIT 20`, tenantID, agentID, boxID))
}

// KeyName returns an API key's name (to record who stopped a box); ErrNotFound if the key is not this tenant's.
func (s *Store) KeyName(ctx context.Context, tenantID, keyID string) (string, error) {
	var name string
	err := s.db.QueryRowContext(ctx, `SELECT name FROM api_keys WHERE id = $1 AND tenant_id = $2`, keyID, tenantID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return name, err
}
