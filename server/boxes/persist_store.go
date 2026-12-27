package boxes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// persist_store.go — the persist_folders table (migration 086): an account's persistent folders, their current content, and which
// box each is attached to.

type PersistFolder struct {
	TenantID   string
	Name       string
	ObjectKey  string // key of the current content (tar.gz) in the artifacts bucket; empty means never saved (attaches as an empty folder)
	SHA256     string
	Bytes      int64
	Manifest   string // hash of file names, sizes and mtimes at save time; an identical next save is skipped
	SavedAt    *time.Time
	SavedByBox string
	BoxID      string // box it is attached to; empty means not attached (an attached box that has ended also counts as not attached)
	AttachedAt *time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// PersistInUseError: the folder is attached to another box that has not ended (only one at a time). Stopping means that box is stopping: the folder is released once it is saved and the box has stopped.
type PersistInUseError struct {
	Name     string
	BoxID    string
	Stopping bool
}

func (e *PersistInUseError) Error() string {
	return fmt.Sprintf("persistent folder %q is attached to box %s", e.Name, e.BoxID)
}

// ErrPersistNotAttached: the folder being saved is no longer attached to this box (taken elsewhere, or this box has ended).
var ErrPersistNotAttached = errors.New("persistent folder is not attached to this box")

const persistCols = `tenant_id, name, object_key, sha256, bytes, manifest, saved_at, saved_by_box, COALESCE(box_id, ''), attached_at, created_at, updated_at`

func scanPersist(row interface{ Scan(...any) error }) (*PersistFolder, error) {
	var f PersistFolder
	var saved, attached sql.NullTime
	err := row.Scan(&f.TenantID, &f.Name, &f.ObjectKey, &f.SHA256, &f.Bytes, &f.Manifest, &saved, &f.SavedByBox, &f.BoxID, &attached, &f.CreatedAt, &f.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	f.SavedAt = nullTime(saved)
	f.AttachedAt = nullTime(attached)
	return &f, nil
}

func scanPersists(rows *sql.Rows, err error) ([]*PersistFolder, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*PersistFolder
	for rows.Next() {
		f, err := scanPersist(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// persistHeldBy returns the box the folder is attached to now; nil if not attached, or if that box has ended or does not exist.
func persistHeldBy(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, f *PersistFolder) (*PersistInUseError, error) {
	if f.BoxID == "" {
		return nil, nil
	}
	var b Box
	var frozen, stopRequested sql.NullTime
	err := q.QueryRowContext(ctx, `SELECT status, frozen_at, stop_requested_at FROM boxes WHERE id = $1`, f.BoxID).Scan(&b.Status, &frozen, &stopRequested)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if Final(b.Status) {
		return nil, nil
	}
	b.FrozenAt, b.StopRequestedAt = nullTime(frozen), nullTime(stopRequested)
	return &PersistInUseError{Name: f.Name, BoxID: f.BoxID, Stopping: PublicStatus(&b) == StatusStopping}, nil
}

// AttachPersist attaches the account's folder to a box (creating an empty one if missing). already means it was already attached to
// this box (re-claimed after boxd restarts):
// the copy in the box is newer than the one in S3 and must not be overwritten by a restore. Returns *PersistInUseError if attached to
// another box that has not ended.
func (s *Store) AttachPersist(ctx context.Context, tenantID, name, boxID string) (*PersistFolder, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO persist_folders (tenant_id, name) VALUES ($1, $2) ON CONFLICT DO NOTHING`, tenantID, name); err != nil {
		return nil, false, err
	}
	f, err := scanPersist(tx.QueryRowContext(ctx, `SELECT `+persistCols+` FROM persist_folders WHERE tenant_id = $1 AND name = $2 FOR UPDATE`, tenantID, name))
	if err != nil {
		return nil, false, err
	}
	if f.BoxID == boxID {
		return f, true, tx.Commit()
	}
	if other, err := persistHeldBy(ctx, tx, f); err != nil {
		return nil, false, err
	} else if other != nil {
		return nil, false, other
	}
	if _, err := tx.ExecContext(ctx, `UPDATE persist_folders SET box_id = $3, attached_at = now(), updated_at = now() WHERE tenant_id = $1 AND name = $2`, tenantID, name, boxID); err != nil {
		return nil, false, err
	}
	f.BoxID = boxID
	return f, false, tx.Commit()
}

// PersistInUse returns the first of these folders that is attached to another box that has not ended (checked before a box starts);
// nil if none.
func (s *Store) PersistInUse(ctx context.Context, tenantID string, names []string) (*PersistInUseError, error) {
	list, err := scanPersists(s.db.QueryContext(ctx, `SELECT `+persistCols+` FROM persist_folders WHERE tenant_id = $1 AND name = ANY($2) AND box_id IS NOT NULL`, tenantID, pq.Array(names)))
	if err != nil {
		return nil, err
	}
	for _, f := range list {
		if other, err := persistHeldBy(ctx, s.db, f); err != nil || other != nil {
			return other, err
		}
	}
	return nil, nil
}

// PersistOfBox returns the folders attached to this box.
func (s *Store) PersistOfBox(ctx context.Context, boxID string) ([]*PersistFolder, error) {
	return scanPersists(s.db.QueryContext(ctx, `SELECT `+persistCols+` FROM persist_folders WHERE box_id = $1 ORDER BY name`, boxID))
}

// GetPersist returns one of the account's folders.
func (s *Store) GetPersist(ctx context.Context, tenantID, name string) (*PersistFolder, error) {
	return scanPersist(s.db.QueryRowContext(ctx, `SELECT `+persistCols+` FROM persist_folders WHERE tenant_id = $1 AND name = $2`, tenantID, name))
}

// ListPersist returns all of the account's folders (sorted by name).
func (s *Store) ListPersist(ctx context.Context, tenantID string) ([]*PersistFolder, error) {
	return scanPersists(s.db.QueryContext(ctx, `SELECT `+persistCols+` FROM persist_folders WHERE tenant_id = $1 ORDER BY name`, tenantID))
}

// CommitPersistSave records the copy the box just saved (already uploaded to S3) and returns the replaced old key (the caller deletes
// it).
// If the folder is no longer attached to this box, nothing is recorded and ErrPersistNotAttached is returned (the caller deletes the
// just-uploaded copy).
func (s *Store) CommitPersistSave(ctx context.Context, tenantID, name, boxID, key, sha256, manifest string, bytes int64) (string, error) {
	var old string
	err := s.db.QueryRowContext(ctx, `WITH prev AS (SELECT object_key FROM persist_folders WHERE tenant_id = $1 AND name = $2 AND box_id = $3 FOR UPDATE)
		UPDATE persist_folders f SET object_key = $4, sha256 = $5, manifest = $6, bytes = $7, saved_at = now(), saved_by_box = $3, updated_at = now()
		FROM prev WHERE f.tenant_id = $1 AND f.name = $2 AND f.box_id = $3 RETURNING prev.object_key`,
		tenantID, name, boxID, key, sha256, manifest, bytes).Scan(&old)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrPersistNotAttached
	}
	return old, err
}

// ImportPersist replaces a folder's content without a box (PUT /v1/persist/{name}/content, for migrating data): creates it if missing;
// returns *PersistInUseError if attached to a box that has not ended.
func (s *Store) ImportPersist(ctx context.Context, tenantID, name, key, sha256 string, bytes int64) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO persist_folders (tenant_id, name) VALUES ($1, $2) ON CONFLICT DO NOTHING`, tenantID, name); err != nil {
		return "", err
	}
	f, err := scanPersist(tx.QueryRowContext(ctx, `SELECT `+persistCols+` FROM persist_folders WHERE tenant_id = $1 AND name = $2 FOR UPDATE`, tenantID, name))
	if err != nil {
		return "", err
	}
	if other, err := persistHeldBy(ctx, tx, f); err != nil {
		return "", err
	} else if other != nil {
		return "", other
	}
	if _, err := tx.ExecContext(ctx, `UPDATE persist_folders SET object_key = $3, sha256 = $4, bytes = $5, manifest = '', saved_at = now(), saved_by_box = '',
		box_id = NULL, attached_at = NULL, updated_at = now() WHERE tenant_id = $1 AND name = $2`, tenantID, name, key, sha256, bytes); err != nil {
		return "", err
	}
	return f.ObjectKey, tx.Commit()
}

// DetachPersist detaches the folder from the box (no-op if it is not attached to this box).
func (s *Store) DetachPersist(ctx context.Context, tenantID, name, boxID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE persist_folders SET box_id = NULL, attached_at = NULL, updated_at = now() WHERE tenant_id = $1 AND name = $2 AND box_id = $3`, tenantID, name, boxID)
	return err
}

// DetachAllPersist detaches every folder attached to this box (the box has ended).
func (s *Store) DetachAllPersist(ctx context.Context, boxID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE persist_folders SET box_id = NULL, attached_at = NULL, updated_at = now() WHERE box_id = $1`, boxID)
	return err
}

// DetachTenantPersist detaches all of the account's folders from their boxes (account deletion, before stopping the boxes).
func (s *Store) DetachTenantPersist(ctx context.Context, tenantID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE persist_folders SET box_id = NULL, attached_at = NULL, updated_at = now() WHERE tenant_id = $1 AND box_id IS NOT NULL`, tenantID)
	return err
}

// DeletePersist deletes the account's folder and returns its content key (the caller deletes it from S3). Returns *PersistInUseError if attached to a box that has not ended.
func (s *Store) DeletePersist(ctx context.Context, tenantID, name string) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	f, err := scanPersist(tx.QueryRowContext(ctx, `SELECT `+persistCols+` FROM persist_folders WHERE tenant_id = $1 AND name = $2 FOR UPDATE`, tenantID, name))
	if err != nil {
		return "", err
	}
	if other, err := persistHeldBy(ctx, tx, f); err != nil {
		return "", err
	} else if other != nil {
		return "", other
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM persist_folders WHERE tenant_id = $1 AND name = $2`, tenantID, name); err != nil {
		return "", err
	}
	return f.ObjectKey, tx.Commit()
}

// AddBoxPersist and RemoveBoxPersist change the box's recorded folder list (boxes.persist): later stops and freezes save by it.
func (s *Store) AddBoxPersist(ctx context.Context, boxID, name string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET persist = array_append(persist, $2), updated_at = now() WHERE id = $1 AND NOT ($2 = ANY(persist))`, boxID, name)
	return err
}

func (s *Store) RemoveBoxPersist(ctx context.Context, boxID, name string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET persist = array_remove(persist, $2), updated_at = now() WHERE id = $1`, boxID, name)
	return err
}
