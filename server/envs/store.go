// Package envs implements environments: a tenant's own dev setup. A box attaches to one with sandbox_start { environment }:
// unchanged HTTP services go through externalBaseUrl; private addresses such as databases, Redis and internal services go through a connector
// the customer runs in their network;
// changed services get their full settings for this environment (imported from AWS ECS or uploaded as .env).
package envs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lib/pq"
)

var ErrNotFound = errors.New("not found")

type Environment struct {
	ID              string
	TenantID        string
	Name            string
	ExternalBaseURL string
	// AWSRoleARN is the role the customer grants to boxes (temporary credentials via OIDC); AWSRegion is its region. Empty means no AWS access.
	AWSRoleARN string
	AWSRegion  string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type Connection struct {
	ID               string
	EnvironmentID    string
	TenantID         string
	Name             string
	TokenPrefix      string
	LastSeenAt       *time.Time
	ConnectorVersion string
	CreatedAt        time.Time
	Endpoints        []Endpoint
}

type Endpoint struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

type Session struct {
	ID               string
	ConnectionID     string
	TaskAddr         string
	RemoteAddr       string
	ConnectorVersion string
	Draining         bool
	StartedAt        time.Time
	HeartbeatAt      time.Time
	// RTTMs is the round trip in ms of this control task's latest yamux ping to the connector; nil if not measured yet.
	RTTMs *int
}

type ServiceSetting struct {
	EnvironmentID string
	Name          string
	Source        string
	SourceRef     SourceRef
	Keys          []string
	Ciphertext    []byte
	SyncedAt      time.Time
	UpdatedAt     time.Time
}

// SourceRef records where the settings came from, so a resync can read them again.
type SourceRef struct {
	Region         string `json:"region,omitempty"`
	Cluster        string `json:"cluster,omitempty"`
	Service        string `json:"service,omitempty"`
	Container      string `json:"container,omitempty"`
	TaskDefinition string `json:"taskDefinition,omitempty"`
	// Image is the container's image at import time (the tag is often the deployed commit): when the dev deployment is behind or ahead of the code,
	// the agent uses it to pick a base.
	Image string `json:"image,omitempty"`
	// Skipped lists keys that couldn't be read at import and aren't in the settings (e.g. environmentFiles); the UI shows them plainly.
	Skipped []string `json:"skipped,omitempty"`
}

type TenantAWS struct {
	TenantID   string
	ExternalID string
	RoleARN    string
	VerifiedAt *time.Time
}

type Store struct{ db *sql.DB }

func NewStore(db *sql.DB) *Store { return &Store{db: db} }

// ---- Environments ----

func scanEnv(row interface{ Scan(...any) error }) (*Environment, error) {
	var e Environment
	if err := row.Scan(&e.ID, &e.TenantID, &e.Name, &e.ExternalBaseURL, &e.AWSRoleARN, &e.AWSRegion, &e.CreatedAt, &e.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &e, nil
}

const envCols = `id, tenant_id, name, external_base_url, aws_role_arn, aws_region, created_at, updated_at`

func (s *Store) CreateEnvironment(ctx context.Context, e *Environment) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO environments (id, tenant_id, name, external_base_url) VALUES ($1, $2, $3, $4)`,
		e.ID, e.TenantID, e.Name, e.ExternalBaseURL)
	return err
}

func (s *Store) ListEnvironments(ctx context.Context, tenantID string) ([]*Environment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+envCols+` FROM environments WHERE tenant_id = $1 ORDER BY name`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Environment
	for rows.Next() {
		e, err := scanEnv(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) GetEnvironmentByName(ctx context.Context, tenantID, name string) (*Environment, error) {
	return scanEnv(s.db.QueryRowContext(ctx, `SELECT `+envCols+` FROM environments WHERE tenant_id = $1 AND name = $2`, tenantID, name))
}

func (s *Store) GetEnvironment(ctx context.Context, tenantID, id string) (*Environment, error) {
	return scanEnv(s.db.QueryRowContext(ctx, `SELECT `+envCols+` FROM environments WHERE tenant_id = $1 AND id = $2`, tenantID, id))
}

func (s *Store) UpdateEnvironment(ctx context.Context, e *Environment) error {
	res, err := s.db.ExecContext(ctx, `UPDATE environments SET external_base_url = $3, aws_role_arn = $4, aws_region = $5, updated_at = now() WHERE tenant_id = $1 AND id = $2`,
		e.TenantID, e.ID, e.ExternalBaseURL, e.AWSRoleARN, e.AWSRegion)
	return rowsOrNotFound(res, err)
}

func (s *Store) DeleteEnvironment(ctx context.Context, tenantID, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM environments WHERE tenant_id = $1 AND id = $2`, tenantID, id)
	return rowsOrNotFound(res, err)
}

func rowsOrNotFound(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- Connections ----

const connCols = `id, environment_id, tenant_id, name, token_prefix, last_seen_at, connector_version, created_at`

func scanConn(row interface{ Scan(...any) error }) (*Connection, error) {
	var c Connection
	if err := row.Scan(&c.ID, &c.EnvironmentID, &c.TenantID, &c.Name, &c.TokenPrefix, &c.LastSeenAt, &c.ConnectorVersion, &c.CreatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &c, nil
}

func (s *Store) CreateConnection(ctx context.Context, c *Connection, tokenHash []byte) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO env_connections (id, environment_id, tenant_id, name, token_hash, token_prefix) VALUES ($1, $2, $3, $4, $5, $6)`,
		c.ID, c.EnvironmentID, c.TenantID, c.Name, tokenHash, c.TokenPrefix)
	return err
}

func (s *Store) RotateConnectionToken(ctx context.Context, tenantID, id string, tokenHash []byte, prefix string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE env_connections SET token_hash = $3, token_prefix = $4, updated_at = now() WHERE tenant_id = $1 AND id = $2`,
		tenantID, id, tokenHash, prefix)
	return rowsOrNotFound(res, err)
}

func (s *Store) ListConnections(ctx context.Context, environmentID string) ([]*Connection, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+connCols+` FROM env_connections WHERE environment_id = $1 ORDER BY name`, environmentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Connection
	for rows.Next() {
		c, err := scanConn(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, c := range out {
		if c.Endpoints, err = s.ListEndpoints(ctx, c.ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) GetConnection(ctx context.Context, tenantID, id string) (*Connection, error) {
	c, err := scanConn(s.db.QueryRowContext(ctx, `SELECT `+connCols+` FROM env_connections WHERE tenant_id = $1 AND id = $2`, tenantID, id))
	if err != nil {
		return nil, err
	}
	c.Endpoints, err = s.ListEndpoints(ctx, c.ID)
	return c, err
}

func (s *Store) ConnectionByTokenHash(ctx context.Context, hash []byte) (*Connection, error) {
	return scanConn(s.db.QueryRowContext(ctx, `SELECT `+connCols+` FROM env_connections WHERE token_hash = $1`, hash))
}

func (s *Store) DeleteConnection(ctx context.Context, tenantID, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM env_connections WHERE tenant_id = $1 AND id = $2`, tenantID, id)
	return rowsOrNotFound(res, err)
}

func (s *Store) TouchConnection(ctx context.Context, id, version string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE env_connections SET last_seen_at = now(), connector_version = $2 WHERE id = $1`, id, version)
	return err
}

func (s *Store) ListEndpoints(ctx context.Context, connectionID string) ([]Endpoint, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT host, port FROM env_connection_endpoints WHERE connection_id = $1 ORDER BY host, port`, connectionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Endpoint{}
	for rows.Next() {
		var e Endpoint
		if err := rows.Scan(&e.Host, &e.Port); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ReplaceEndpoints replaces a connection's address list.
func (s *Store) ReplaceEndpoints(ctx context.Context, connectionID string, eps []Endpoint) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM env_connection_endpoints WHERE connection_id = $1`, connectionID); err != nil {
		return err
	}
	for _, e := range eps {
		if _, err := tx.ExecContext(ctx, `INSERT INTO env_connection_endpoints (connection_id, host, port) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
			connectionID, e.Host, e.Port); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ConnectionForEndpoint finds the connection in the environment allowed to reach host:port.
func (s *Store) ConnectionForEndpoint(ctx context.Context, environmentID, host string, port int) (*Connection, error) {
	return scanConn(s.db.QueryRowContext(ctx, `SELECT c.id, c.environment_id, c.tenant_id, c.name, c.token_prefix, c.last_seen_at, c.connector_version, c.created_at
		FROM env_connections c JOIN env_connection_endpoints e ON e.connection_id = c.id
		WHERE c.environment_id = $1 AND e.host = $2 AND e.port = $3 ORDER BY c.name LIMIT 1`, environmentID, host, port))
}

// ---- Connector sessions ----

func (s *Store) InsertSession(ctx context.Context, x *Session) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO env_connection_sessions (id, connection_id, task_addr, remote_addr, connector_version) VALUES ($1, $2, $3, $4, $5)`,
		x.ID, x.ConnectionID, x.TaskAddr, x.RemoteAddr, x.ConnectorVersion)
	return err
}

func (s *Store) DeleteSession(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM env_connection_sessions WHERE id = $1`, id)
	return err
}

func (s *Store) HeartbeatSessions(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE env_connection_sessions SET heartbeat_at = now() WHERE id = ANY($1)`, pq.Array(ids))
	return err
}

// SetSessionRTT records the session's latest measured round-trip time.
func (s *Store) SetSessionRTT(ctx context.Context, id string, ms int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE env_connection_sessions SET rtt_ms = $2 WHERE id = $1`, id, ms)
	return err
}

func (s *Store) MarkSessionsDraining(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE env_connection_sessions SET draining = TRUE WHERE id = ANY($1)`, pq.Array(ids))
	return err
}

// DeleteSessionsOf deletes all session rows of a connection; each control task closes the session when its next heartbeat finds the row gone.
func (s *Store) DeleteSessionsOf(ctx context.Context, connectionID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM env_connection_sessions WHERE connection_id = $1`, connectionID)
	return err
}

// DeleteSessionsAt clears sessions left by a control task (it restarted, so its connectors are already gone).
func (s *Store) DeleteSessionsAt(ctx context.Context, taskAddr string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM env_connection_sessions WHERE task_addr = $1`, taskAddr)
	return err
}

func (s *Store) DeleteStaleSessions(ctx context.Context, olderThan time.Duration) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM env_connection_sessions WHERE heartbeat_at < now() - $1 * interval '1 second'`, olderThan.Seconds())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// LiveSessions returns the connection's sessions with fresh heartbeats, non-draining ones first.
func (s *Store) LiveSessions(ctx context.Context, connectionID string, fresh time.Duration) ([]*Session, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, connection_id, task_addr, remote_addr, connector_version, draining, started_at, heartbeat_at, rtt_ms
		FROM env_connection_sessions WHERE connection_id = $1 AND heartbeat_at > now() - $2 * interval '1 second'
		ORDER BY draining, started_at DESC`, connectionID, fresh.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Session
	for rows.Next() {
		var x Session
		var rtt sql.NullInt64
		if err := rows.Scan(&x.ID, &x.ConnectionID, &x.TaskAddr, &x.RemoteAddr, &x.ConnectorVersion, &x.Draining, &x.StartedAt, &x.HeartbeatAt, &rtt); err != nil {
			return nil, err
		}
		if rtt.Valid {
			ms := int(rtt.Int64)
			x.RTTMs = &ms
		}
		out = append(out, &x)
	}
	return out, rows.Err()
}

// ---- Service settings ----

const svcCols = `environment_id, name, source, source_ref, keys, ciphertext, synced_at, updated_at`

func scanSvc(row interface{ Scan(...any) error }) (*ServiceSetting, error) {
	var x ServiceSetting
	var ref []byte
	if err := row.Scan(&x.EnvironmentID, &x.Name, &x.Source, &ref, pq.Array(&x.Keys), &x.Ciphertext, &x.SyncedAt, &x.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if len(ref) > 0 {
		if err := json.Unmarshal(ref, &x.SourceRef); err != nil {
			return nil, err
		}
	}
	return &x, nil
}

func (s *Store) PutService(ctx context.Context, x *ServiceSetting) error {
	ref, err := json.Marshal(x.SourceRef)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO env_services (environment_id, name, source, source_ref, keys, ciphertext, synced_at)
		VALUES ($1, $2, $3, $4, $5, $6, now())
		ON CONFLICT (environment_id, name) DO UPDATE SET source = EXCLUDED.source, source_ref = EXCLUDED.source_ref, keys = EXCLUDED.keys,
			ciphertext = EXCLUDED.ciphertext, synced_at = now(), updated_at = now()`,
		x.EnvironmentID, x.Name, x.Source, ref, pq.Array(x.Keys), x.Ciphertext)
	return err
}

func (s *Store) ListServices(ctx context.Context, environmentID string) ([]*ServiceSetting, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+svcCols+` FROM env_services WHERE environment_id = $1 ORDER BY name`, environmentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ServiceSetting
	for rows.Next() {
		x, err := scanSvc(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Store) GetService(ctx context.Context, environmentID, name string) (*ServiceSetting, error) {
	return scanSvc(s.db.QueryRowContext(ctx, `SELECT `+svcCols+` FROM env_services WHERE environment_id = $1 AND name = $2`, environmentID, name))
}

func (s *Store) DeleteService(ctx context.Context, environmentID, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM env_services WHERE environment_id = $1 AND name = $2`, environmentID, name)
	return rowsOrNotFound(res, err)
}

// ---- AWS ----

func (s *Store) GetTenantAWS(ctx context.Context, tenantID string) (*TenantAWS, error) {
	var t TenantAWS
	err := s.db.QueryRowContext(ctx, `SELECT tenant_id, external_id, role_arn, verified_at FROM tenant_aws WHERE tenant_id = $1`, tenantID).
		Scan(&t.TenantID, &t.ExternalID, &t.RoleARN, &t.VerifiedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &t, err
}

// EnsureTenantAWS generates the external id the first time AWS settings are viewed and keeps it afterwards (the customer's trust policy contains it).
func (s *Store) EnsureTenantAWS(ctx context.Context, tenantID, externalID string) (*TenantAWS, error) {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO tenant_aws (tenant_id, external_id) VALUES ($1, $2) ON CONFLICT (tenant_id) DO NOTHING`, tenantID, externalID); err != nil {
		return nil, err
	}
	return s.GetTenantAWS(ctx, tenantID)
}

func (s *Store) SetTenantAWSRole(ctx context.Context, tenantID, roleARN string, verified bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE tenant_aws SET role_arn = $2, verified_at = CASE WHEN $3 THEN now() ELSE NULL END, updated_at = now() WHERE tenant_id = $1`,
		tenantID, roleARN, verified)
	return rowsOrNotFound(res, err)
}

// ExistingSessions returns the sessions in ids still in the table (session rows are deleted with their connection).
func (s *Store) ExistingSessions(ctx context.Context, ids []string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM env_connection_sessions WHERE id = ANY($1)`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
