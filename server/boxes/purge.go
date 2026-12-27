package boxes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// purge.go — a person deletes stored data on demand (without waiting for the retention period):
//   - DELETE /v1/build-cache: the tenant's whole sandbox_build cache; the records (build_artifacts) and the outputs on S3
//     are deleted together, so later builds with the same fingerprint rebuild.
//   - DELETE /v1/versions/{id}: deletes a version record; when no other version in the tenant points at the same image
//     tag, that tag is deleted from the tenant's registry (when the tag points at an image index, the manifests under it
//     are deleted too; see Registry.DeleteImage).
//   - DELETE /v1/boxes/{id}/media: a box's screenshots, recordings (including those recorded automatically per step),
//     frozen cover and review card image; works on running and stopped boxes.
//   - DELETE /v1/boxes/{id}/events: a box's activity log (app timeline, sandbox_status steps) and the frames recorded
//     automatically for those steps. This lets a box be shown to someone else (e.g. an app store reviewer) without its
//     earlier step notes and the commands visible on hover, instead of waiting for retention or starting a new box.
//
// Stored volume (usage's artifact_storage) is measured hourly as the size of the S3 prefix tenants/<tenant>/, so
// deletion always removes whole prefixes (tenants/<t>/build-cache/, tenants/<t>/boxes/<b>/), including files the tables
// never recorded; from the next hour on they are no longer counted.
// Tables are cleared before files are deleted: if a build or frame is uploading at the same time, the worst case is a
// row pointing at a deleted file (a build that cannot be pulled is rebuilt, a frame is simply gone), never a file absent
// from the tables that keeps counting toward storage. A deletion that fails halfway returns 502; calling again deletes the rest.

// PurgeResult is the number of files deleted and their total size on S3.
type PurgeResult struct {
	Deleted int
	Bytes   int64
}

// BoxArtifactPrefix is the prefix of all of a box's frames (ArtifactKey's tenants/<t>/boxes/<b>/).
func BoxArtifactPrefix(tenantID, boxID string) string {
	return TenantPrefix(tenantID) + "boxes/" + boxID + "/"
}

// ClearBuildCache deletes the tenant's whole build cache.
func (s *Service) ClearBuildCache(ctx context.Context, tenantID string) (PurgeResult, error) {
	if tenantID == "" {
		return PurgeResult{}, userErr(http.StatusUnauthorized, "unauthorized")
	}
	if _, err := s.store.db.ExecContext(ctx, `DELETE FROM build_artifacts WHERE tenant_id = $1`, tenantID); err != nil {
		return PurgeResult{}, err
	}
	return s.deleteUnder(ctx, BuildCachePrefix(tenantID))
}

// DeleteBoxMedia deletes every frame stored for this box. The caller has already confirmed the box belongs to the tenant.
// The activity log (what each step did) stays; only the frames go: GET /v1/boxes/{id}/media is empty afterwards, and the
// cover and review image in the list are gone too.
func (s *Service) DeleteBoxMedia(ctx context.Context, b *Box) (PurgeResult, error) {
	if b.TenantID == "" || b.ID == "" {
		return PurgeResult{}, ErrNotFound
	}
	if err := s.store.clearBoxMedia(ctx, b.TenantID, b.ID); err != nil {
		return PurgeResult{}, err
	}
	b.PosterKey = ""
	return s.deleteUnder(ctx, BoxArtifactPrefix(b.TenantID, b.ID))
}

// DeleteBoxEvents clears this box's whole activity log and returns how many rows were cleared and how many step frames
// were deleted. The caller has already confirmed the box belongs to the tenant.
// Screenshots and recordings have their own DELETE /v1/boxes/{id}/media; this deletes only the frames attached to steps
// (without the steps there is nowhere to view them). A failed file deletion is only logged: no row points at the file
// any more, and the bucket's lifecycle cleans it up as well.
func (s *Service) DeleteBoxEvents(ctx context.Context, b *Box) (int64, int, error) {
	if b.TenantID == "" || b.ID == "" {
		return 0, 0, ErrNotFound
	}
	n, keys, err := s.store.deleteBoxEvents(ctx, b.TenantID, b.ID)
	if err != nil {
		return 0, 0, err
	}
	deleted := 0
	for _, key := range keys {
		if s.artifacts == nil {
			break
		}
		if err := s.artifacts.Delete(ctx, key); err != nil {
			log.Printf("[purge] delete step frame %s: %v", key, err)
			continue
		}
		deleted++
	}
	return n, deleted, nil
}

// hideBoxEvents hides a box's current activity log (a review with clearActivity): the timeline, app, sandbox_status and
// sandbox_list no longer list it, while screenshots and recordings stay available to sandbox_media and keep their
// retention (the reaper clears them by at). Self-test recordings made after the previous review are not hidden: they
// are this version's timeline (selftest.go).
// Returns how many rows were hidden.
func (s *Store) hideBoxEvents(ctx context.Context, tenantID, boxID string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE box_events SET hidden_at = now() WHERE tenant_id = $1 AND box_id = $2 AND hidden_at IS NULL
		AND NOT (kind = $3 AND detail = $4 AND at > coalesce((SELECT max(created_at) FROM reviews WHERE box_id = $2), '-infinity'))`,
		tenantID, boxID, EventShot, DetailRecord)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// deleteBoxEvents deletes a box's activity log and returns how many rows were deleted and the frame keys of those steps.
func (s *Store) deleteBoxEvents(ctx context.Context, tenantID, boxID string) (int64, []string, error) {
	rows, err := s.db.QueryContext(ctx, `DELETE FROM box_events WHERE tenant_id = $1 AND box_id = $2 RETURNING media`, tenantID, boxID)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	return collectEventMedia(rows)
}

// clearBoxMedia removes, in one transaction, every table reference to this box's frames: per-step frames, the frozen cover and the review card image.
func (s *Store) clearBoxMedia(ctx context.Context, tenantID, boxID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{
		`UPDATE box_events SET media = NULL WHERE box_id = $1 AND media IS NOT NULL`,
		`UPDATE reviews SET shot_key = '' WHERE box_id = $1 AND shot_key <> ''`,
		// Designs are not here: a design is not tied to a box and its images live under the account (tenants/<t>/designs/), so clearing a box's frames leaves them alone.
	} {
		if _, err := tx.ExecContext(ctx, q, boxID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE boxes SET poster_key = '', updated_at = now() WHERE id = $1 AND tenant_id = $2 AND poster_key <> ''`, boxID, tenantID); err != nil {
		return err
	}
	return tx.Commit()
}

// deleteUnder deletes the files under a prefix; a failure halfway returns 502 with how much was already deleted.
func (s *Service) deleteUnder(ctx context.Context, prefix string) (PurgeResult, error) {
	if s.artifacts == nil {
		return PurgeResult{}, nil
	}
	n, bytes, err := s.artifacts.DeleteUnder(ctx, prefix)
	res := PurgeResult{Deleted: n, Bytes: bytes}
	if err != nil {
		log.Printf("[purge] delete %s: %v", prefix, err)
		return res, userErr(http.StatusBadGateway, "deleted %d files (%d bytes) but could not delete the rest; call again to finish", n, bytes)
	}
	return res, nil
}

// VersionDeleteResult is what DELETE /v1/versions/{id} did to the image: when it was not deleted, Reason says why.
type VersionDeleteResult struct {
	ImageDeleted bool
	Reason       string
}

// imageTagRe is docker's tag rule.
var imageTagRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

// versionImageDeleteTimeout: how long deleting a registry tag may hold the tenant's version lock.
const versionImageDeleteTimeout = 30 * time.Second

// DeleteVersion deletes a version record. When no other version in the tenant points at the same tag
// (<imagePrefix><tag>, with or without @sha256:… counts as the same), that tag is deleted from the tenant's registry; if
// the registry returns an error nothing is deleted (502), the record stays, and calling again is enough.
// lockVersions is held throughout: between confirming nobody uses the tag and deleting it, no new version can register the same image.
func (s *Service) DeleteVersion(ctx context.Context, tenantID, id string) (VersionDeleteResult, error) {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return VersionDeleteResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockVersions(ctx, tx, tenantID); err != nil {
		return VersionDeleteResult{}, err
	}
	var image string
	err = tx.QueryRowContext(ctx, `DELETE FROM box_versions WHERE id = $1 AND tenant_id = $2 RETURNING image`, id, tenantID).Scan(&image)
	if errors.Is(err, sql.ErrNoRows) {
		return VersionDeleteResult{}, ErrNotFound
	}
	if err != nil {
		return VersionDeleteResult{}, err
	}
	res, err := s.dropVersionImage(ctx, tx, tenantID, image)
	if err != nil {
		return VersionDeleteResult{}, err
	}
	return res, tx.Commit()
}

// dropVersionImage decides, inside the transaction that deleted the version record, whether to delete the registry tag, and deletes it if so.
func (s *Service) dropVersionImage(ctx context.Context, tx *sql.Tx, tenantID, image string) (VersionDeleteResult, error) {
	if s.registry == nil {
		return VersionDeleteResult{Reason: "tenant registry is not configured on this control plane"}, nil
	}
	prefix := s.registry.ImagePrefix(tenantID)
	tag, _, _ := strings.Cut(strings.TrimPrefix(image, prefix), "@")
	if !strings.HasPrefix(image, prefix) || !imageTagRe.MatchString(tag) {
		return VersionDeleteResult{Reason: "image is not a tag in your registry namespace " + prefix}, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT service, label FROM box_versions WHERE tenant_id = $1 AND split_part(image, '@', 1) = $2 ORDER BY created_at`, tenantID, prefix+tag)
	if err != nil {
		return VersionDeleteResult{}, err
	}
	var users []string
	for rows.Next() {
		var service, label string
		if err := rows.Scan(&service, &label); err != nil {
			rows.Close()
			return VersionDeleteResult{}, err
		}
		users = append(users, service+"/"+label)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return VersionDeleteResult{}, err
	}
	if len(users) > 0 {
		shown := users
		if len(shown) > 5 {
			shown = append(shown[:5:5], "…")
		}
		return VersionDeleteResult{Reason: fmt.Sprintf("image is still used by %d other version(s): %s", len(users), strings.Join(shown, ", "))}, nil
	}
	dctx, cancel := context.WithTimeout(ctx, versionImageDeleteTimeout)
	defer cancel()
	deleted, err := s.registry.DeleteImage(dctx, tenantID, tag)
	if err != nil {
		log.Printf("[versions] tenant %s delete image tag %s: %v", tenantID, tag, err)
		return VersionDeleteResult{}, userErr(http.StatusBadGateway, "could not delete image tag %s from your registry, so the version was kept; try again", tag)
	}
	if !deleted {
		return VersionDeleteResult{Reason: fmt.Sprintf("image tag %s is no longer in your registry", tag)}, nil
	}
	log.Printf("[versions] tenant %s deleted image tag %s", tenantID, tag)
	return VersionDeleteResult{ImageDeleted: true}, nil
}
