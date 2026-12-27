package boxes

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// MoveBoxedDesignImages is the one-time move for "designs are not tied to a box" (migration 093): images drawn before 093 live under the box
// (tenants/<t>/boxes/<b>/designs/…), so clearing that box's media (DELETE /v1/boxes/:id/media) would delete the design images too.
// This copies them under the account (tenants/<t>/designs/…, same file names), updates design_versions.images, and then deletes the old files.
// Runs at control startup; several instances at once is fine (the new key derives from the old one and writes the same file; only one instance can update the row, and only that one deletes the old files).
// Once moved no such rows remain and it does nothing; when every environment has moved, this file can be deleted. Returns how many versions moved and the first error (a version that fails doesn't block the others; it retries on next startup).
func (s *Service) MoveBoxedDesignImages(ctx context.Context) (int, error) {
	if s.artifacts == nil {
		return 0, nil
	}
	rows, err := s.store.db.QueryContext(ctx, `SELECT id, tenant_id, images FROM design_versions WHERE images::text LIKE '%/boxes/%'`)
	if err != nil {
		return 0, err
	}
	type boxed struct {
		id, tenantID string
		raw          []byte
	}
	var list []boxed
	for rows.Next() {
		var b boxed
		if err := rows.Scan(&b.id, &b.tenantID, &b.raw); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	moved := 0
	var firstErr error
	for _, v := range list {
		n, err := s.moveDesignImages(ctx, v.id, v.tenantID, v.raw)
		moved += n
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return moved, firstErr
}

// moveDesignImages moves one version's images; if another instance already changed images in the table (it did the move), it leaves the row alone and returns 0.
func (s *Service) moveDesignImages(ctx context.Context, id, tenantID string, raw []byte) (int, error) {
	var images []DesignImage
	if err := json.Unmarshal(raw, &images); err != nil {
		return 0, fmt.Errorf("design %s images: %w", id, err)
	}
	var old []string
	for i, img := range images {
		key, ok := unboxedDesignKey(tenantID, img.Key)
		if !ok {
			continue
		}
		data, err := s.artifacts.Get(ctx, img.Key)
		if err != nil {
			return 0, fmt.Errorf("design %s: read %s: %w", id, img.Key, err)
		}
		if err := s.artifacts.Put(ctx, key, "image/png", data); err != nil {
			return 0, fmt.Errorf("design %s: write %s: %w", id, key, err)
		}
		old = append(old, img.Key)
		images[i].Key = key
	}
	if len(old) == 0 {
		return 0, nil
	}
	moved, _ := json.Marshal(images)
	res, err := s.store.db.ExecContext(ctx, `UPDATE design_versions SET images = $2 WHERE id = $1 AND images = $3::jsonb`, id, moved, raw)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return 0, nil
	}
	for _, key := range old {
		_ = s.artifacts.Delete(ctx, key)
	}
	return 1, nil
}

// unboxedDesignKey turns tenants/<t>/boxes/<b>/designs/<name> into tenants/<t>/designs/<name>; returns false for any other key.
func unboxedDesignKey(tenantID, key string) (string, bool) {
	prefix := TenantPrefix(tenantID) + "boxes/"
	if !strings.HasPrefix(key, prefix) {
		return "", false
	}
	rest := key[len(prefix):]
	i := strings.Index(rest, "/designs/")
	if i <= 0 || strings.Contains(rest[:i], "/") {
		return "", false
	}
	return TenantPrefix(tenantID) + "designs/" + rest[i+len("/designs/"):], true
}
