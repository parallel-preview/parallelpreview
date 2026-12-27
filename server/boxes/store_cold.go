package boxes

import (
	"context"
	"time"
)

// store_cold.go — queries used by cold.go: record a finished cold snapshot, bring an archived box back (terminated → claimed), return a failed restore to archived, and expired cold snapshots.

// SetCold records the cold snapshot taken of a frozen box (not closed yet: the reaper archives it in its next step). If the box is no longer frozen (someone just woke it), nothing is recorded and ErrNotFound is returned.
func (s *Store) SetCold(ctx context.Context, id, uri string, bytes int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE boxes SET cold_uri = $2, cold_bytes = $3 WHERE id = $1 AND status = 'frozen'`, id, uri, bytes)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkArchived records when the box was archived (the moment it was closed with its cold snapshot kept).
func (s *Store) MarkArchived(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET cold_at = now() WHERE id = $1 AND cold_uri <> ''`, id)
	return err
}

// ClearCold clears the box's recorded cold snapshot (the S3 copy was deleted: the box was restored, stopped, or expired).
func (s *Store) ClearCold(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET cold_uri = '', cold_bytes = 0, cold_restore_at = NULL WHERE id = $1`, id)
	return err
}

// ReviveCold turns an archived box back into claimed and starts restoring it from the cold snapshot (Service.restoreCold): only one caller at a
// time can make the change; the one that gets true boots it, the others (false) wait for it. Placement and endpoints are cleared (a cold boot may
// land on another host or slot); last_used_at is cleared and filled in when boxd checks in this time (Reported); ready_at is cleared so the check-in
// claims it like a new box (internal_api.report). The metering watermark jumps to now: the archived period is not runtime.
// The manual stop mark (stop_requested_at) is cleared: a restored box follows the normal idle rules.
func (s *Store) ReviveCold(ctx context.Context, id, reason string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE boxes SET status = 'claimed', status_reason = $2, terminated_at = NULL, ready_at = NULL,
		last_used_at = NULL, private_ip = '', placement_ref = '', boxd_port = 0, scene_port = 0, frozen_at = NULL, parked_uri = '',
		cold_restore_at = now(), stop_requested_at = NULL, metered_until = now(), updated_at = now()
		WHERE id = $1 AND status = 'terminated' AND cold_uri <> ''`, id, reason)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ColdRestored: the box restored from the cold snapshot is ready; clear the restoring mark (the caller deletes the cold snapshot, then ClearCold).
func (s *Store) ColdRestored(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET cold_restore_at = NULL WHERE id = $1`, id)
	return err
}

// ColdRestoreFailed returns a box whose restore failed to archived (terminated, cold snapshot kept), with the reason in status_reason. Last use is
// set to now: a platform-side failure must not eat into the retention period (otherwise hours of failed restores can push the export past expiry).
// The metering watermark moves to now: it never reached ready, so this is not runtime.
func (s *Store) ColdRestoreFailed(ctx context.Context, id, reason string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET status = 'terminated', status_reason = $2, terminated_at = now(), last_used_at = now(),
		ready_at = NULL, cold_restore_at = NULL, metered_until = now(), updated_at = now()
		WHERE id = $1 AND cold_uri <> '' AND status IN ('claimed', 'stopping', 'terminated')`, id, reason)
	return err
}

// ListExpiredColds returns boxes archived longer than retention without use (counted from the later of archiving and last use, same as ColdUntil), at most limit at a time.
func (s *Store) ListExpiredColds(ctx context.Context, retention time.Duration, limit int) ([]*Box, error) {
	return scanBoxes(s.db.QueryContext(ctx, `SELECT `+boxCols+` FROM boxes WHERE status = 'terminated' AND cold_uri <> ''
		AND GREATEST(COALESCE(last_used_at, ready_at, created_at), cold_at) < now() - $1::interval ORDER BY last_used_at LIMIT $2`, retention.String(), limit))
}

// RequestStop records that someone stopped this frozen box (StopAndArchive): the reaper archives it without waiting for the idle rules. Last use is
// set to now, so the archive is kept ColdRetention from the moment of stopping; the reason goes to status_reason (after archiving, the conversation
// that opens it can see who stopped it). If the box is no longer frozen (just woken), nothing is recorded and ErrNotFound is returned.
func (s *Store) RequestStop(ctx context.Context, id, reason string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE boxes SET stop_requested_at = now(), status_reason = $2, last_used_at = now()
		WHERE id = $1 AND status = 'frozen'`, id, reason)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListArchivedByTenant returns this tenant's archived boxes (their cold snapshots are deleted together when the account is deleted, or when the hosted version stops employee boxes).
func (s *Store) ListArchivedByTenant(ctx context.Context, tenantID string) ([]*Box, error) {
	return scanBoxes(s.db.QueryContext(ctx, `SELECT `+boxCols+` FROM boxes WHERE tenant_id = $1 AND status = 'terminated' AND cold_uri <> ''
		ORDER BY last_used_at`, tenantID))
}
