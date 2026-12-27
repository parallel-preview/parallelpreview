package boxes

import (
	"context"
	"time"
)

// PushDevice is the FCM token a phone app registers after sign-in; pushes go to every device of the tenant. Locale is the language the app sent when registering (empty from older apps).
type PushDevice struct {
	Token     string
	TenantID  string
	Platform  string
	Locale    string
	UpdatedAt time.Time
}

func (s *Store) UpsertPushDevice(ctx context.Context, tenantID, token, platform, locale string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO push_devices (token, tenant_id, platform, locale) VALUES ($1, $2, $3, $4)
		ON CONFLICT (token) DO UPDATE SET tenant_id = EXCLUDED.tenant_id, platform = EXCLUDED.platform, locale = EXCLUDED.locale, updated_at = now()`,
		token, tenantID, platform, locale)
	return err
}

// DeletePushDevice is the app revoking its own token on sign-out; it only deletes the row that belongs to this tenant.
func (s *Store) DeletePushDevice(ctx context.Context, tenantID, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM push_devices WHERE token = $1 AND tenant_id = $2`, token, tenantID)
	return err
}

// DeletePushToken cleans up when FCM answers UNREGISTERED, regardless of tenant.
func (s *Store) DeletePushToken(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM push_devices WHERE token = $1`, token)
	return err
}

func (s *Store) ListPushDevices(ctx context.Context, tenantID string) ([]PushDevice, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT token, tenant_id, platform, locale, updated_at FROM push_devices WHERE tenant_id = $1 ORDER BY updated_at DESC`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PushDevice
	for rows.Next() {
		var d PushDevice
		if err := rows.Scan(&d.Token, &d.TenantID, &d.Platform, &d.Locale, &d.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
