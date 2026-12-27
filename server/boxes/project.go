package boxes

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// project.go — the product line a box belongs to (migration 128): the optional project of sandbox_start, e.g. a product or repo name.
// The app's home page groups boxes into sections by it, so boxes of the same product line sit together; drafts follow the box they are linked to (designCols in designs.go).
// Within one account, names differing only in case are the same product line: a new box reuses the spelling already in the account, so a differently cased name does not add a section.

// projectMax caps the product line name: the home page section title is a single line.
const projectMax = 60

// cleanProject trims leading and trailing whitespace, collapses inner whitespace (including newlines and tabs) to one space, and truncates past projectMax.
func cleanProject(project string) string {
	project = strings.Join(strings.Fields(project), " ")
	if len([]rune(project)) > projectMax {
		project = strings.TrimSpace(string([]rune(project)[:projectMax]))
	}
	return project
}

// projectSpelling returns the spelling used by the account's most recent box of the same product line (case-insensitive); if the account has none yet, it returns this one.
func (s *Store) projectSpelling(ctx context.Context, tenantID, project string) (string, error) {
	if project == "" {
		return "", nil
	}
	var known string
	err := s.db.QueryRowContext(ctx, `SELECT project FROM boxes WHERE tenant_id = $1 AND project <> '' AND lower(project) = lower($2)
		ORDER BY created_at DESC LIMIT 1`, tenantID, project).Scan(&known)
	if errors.Is(err, sql.ErrNoRows) {
		return project, nil
	}
	if err != nil {
		return "", err
	}
	return known, nil
}
