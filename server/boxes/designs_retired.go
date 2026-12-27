package boxes

import (
	"context"
	"encoding/json"
	"fmt"
)

// designs_retired.go — after migration 127 removed stored architecture-diagram and Schema designs, this deletes their files in S3.
// Before dropping the tables, 127 recorded those designs and each version's images in retired_designs; this deletes each version's images and report attachments the same way deleting a design does (deleteDesignFiles),
// then clears the row. Runs at control startup; several instances at once is fine (deleting the same file is not an error, and only one can clear the row).
// Once every environment is empty, this file and retired_designs go away together.

// DeleteRetiredDesignFiles returns how many it cleared and the first error: one that fails doesn't block the others; its row stays and it retries on next startup.
func (s *Service) DeleteRetiredDesignFiles(ctx context.Context) (int, error) {
	if s.artifacts == nil {
		return 0, nil
	}
	rows, err := s.store.db.QueryContext(ctx, `SELECT id, tenant_id, images FROM retired_designs`)
	if err != nil {
		return 0, err
	}
	type retired struct {
		id, tenantID string
		raw          []byte
	}
	var list []retired
	for rows.Next() {
		var r retired
		if err := rows.Scan(&r.id, &r.tenantID, &r.raw); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	done := 0
	var firstErr error
	keep := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	for _, r := range list {
		var images []DesignImage
		if err := json.Unmarshal(r.raw, &images); err != nil {
			keep(fmt.Errorf("retired design %s images: %w", r.id, err))
			continue
		}
		if err := s.deleteDesignFiles(ctx, r.tenantID, r.id, images); err != nil {
			keep(fmt.Errorf("retired design %s: %w", r.id, err))
			continue
		}
		if _, err := s.store.db.ExecContext(ctx, `DELETE FROM retired_designs WHERE id = $1`, r.id); err != nil {
			keep(err)
			continue
		}
		done++
	}
	return done, firstErr
}
