package boxes

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lib/pq"
)

// egress_gateway_store.go — the egress_gateways table (migration 125): egress gateways that control launches itself (the hosted edition's gateway pool).
// All times are passed in by the caller (the gateway pool's clock); boot timeout, minimum lifetime and retire wait are all measured against it.

const (
	GatewayBooting   = "booting"
	GatewayAvailable = "available"
	GatewayRetiring  = "retiring"
	GatewayTeardown  = "teardown"
	GatewayRemoved   = "removed"
)

// ErrGatewayClosed: the gateway an address is being reserved on is being removed or already removed (assign the IP on the next gateway).
var ErrGatewayClosed = errors.New("the egress gateway is being removed")

// EgressGateway is one egress gateway launched by control. Endpoint is the proxy entry host:port (the host of proxyUrl); InstanceID and SubnetID are set only after boot.
type EgressGateway struct {
	Region      string
	ID          string
	State       string
	Endpoint    string
	InstanceID  string
	SubnetID    string
	Reason      string
	SyncedAt    *time.Time
	CreatedAt   time.Time
	AvailableAt *time.Time
	RetiringAt  *time.Time
}

const egressGatewayCols = `id, state, endpoint, instance_id, subnet_id, reason, synced_at, created_at, available_at, retiring_at, region`

func scanEgressGateways(rows *sql.Rows, err error) ([]*EgressGateway, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*EgressGateway
	for rows.Next() {
		var g EgressGateway
		var synced, avail, retiring sql.NullTime
		if err := rows.Scan(&g.ID, &g.State, &g.Endpoint, &g.InstanceID, &g.SubnetID, &g.Reason, &synced, &g.CreatedAt, &avail, &retiring, &g.Region); err != nil {
			return nil, err
		}
		g.SyncedAt, g.AvailableAt, g.RetiringAt = nullTime(synced), nullTime(avail), nullTime(retiring)
		out = append(out, &g)
	}
	return out, rows.Err()
}

// ClaimEgressGateway records that this gateway is being launched (booting); returns false if one is already booting or this id was used before (another task recorded it first).
func (s *Store) ClaimEgressGateway(ctx context.Context, id, region, endpoint string, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO egress_gateways (id, state, endpoint, created_at, region) VALUES ($1, 'booting', $2, $3, $4)
		ON CONFLICT DO NOTHING`, id, endpoint, at, region)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// EgressGatewaysIn returns the gateways in these states (in launch order).
func (s *Store) EgressGatewaysIn(ctx context.Context, region string, states ...string) ([]*EgressGateway, error) {
	return scanEgressGateways(s.db.QueryContext(ctx, `SELECT `+egressGatewayCols+` FROM egress_gateways WHERE state = ANY($1) AND region=$2 ORDER BY created_at`, pq.Array(states), region))
}

// BootingEgressGateway returns the gateway that is booting; nil if none.
func (s *Store) BootingEgressGateway(ctx context.Context, region string) (*EgressGateway, error) {
	list, err := s.EgressGatewaysIn(ctx, region, GatewayBooting)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return list[0], nil
}

// EgressGatewayIDs returns the ids of every gateway in the table (removed ones included: ids are never reused).
func (s *Store) EgressGatewayIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM egress_gateways`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// SetEgressGatewayInstance records the launched instance and its subnet.
func (s *Store) SetEgressGatewayInstance(ctx context.Context, id, instanceID, subnetID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE egress_gateways SET instance_id = $2, subnet_id = $3, updated_at = now() WHERE id = $1`, id, instanceID, subnetID)
	return err
}

// NoteEgressGateway records where this gateway last got stuck (written into the ALERT when it is torn down on timeout).
func (s *Store) NoteEgressGateway(ctx context.Context, id, reason string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE egress_gateways SET reason = $2, updated_at = now() WHERE id = $1`, id, reason)
	return err
}

// RecordEgressGatewaySync records that a booting gateway synced with control for the first time (POST /v1/internal/egress-gateways/{id}/sync).
func (s *Store) RecordEgressGatewaySync(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE egress_gateways SET synced_at = now(), updated_at = now() WHERE id = $1 AND state = 'booting' AND synced_at IS NULL`, id)
	return err
}

// MarkEgressGatewayAvailable: verified; accounts can be assigned its addresses.
func (s *Store) MarkEgressGatewayAvailable(ctx context.Context, id string, at time.Time) error {
	return s.moveEgressGateway(ctx, id, GatewayBooting, `state = 'available', available_at = $3, reason = ''`, at)
}

// StartEgressGatewayTeardown: boot or verification timed out; start tearing it down.
func (s *Store) StartEgressGatewayTeardown(ctx context.Context, id, reason string) error {
	return s.moveEgressGateway(ctx, id, GatewayBooting, `state = 'teardown', reason = $3`, reason)
}

// MarkEgressGatewayRemoved: teardown finished.
func (s *Store) MarkEgressGatewayRemoved(ctx context.Context, id string, at time.Time) error {
	return s.moveEgressGateway(ctx, id, GatewayTeardown, `state = 'removed', ended_at = $3`, at)
}

// StartEgressGatewayRetire: an empty gateway starts retiring (no longer assigned to accounts). Returns false if it is no longer available.
func (s *Store) StartEgressGatewayRetire(ctx context.Context, id string, at time.Time) (bool, error) {
	err := s.moveEgressGateway(ctx, id, GatewayAvailable, `state = 'retiring', retiring_at = $3`, at)
	if errors.Is(err, ErrGatewayState) {
		return false, nil
	}
	return err == nil, err
}

// CancelEgressGatewayRetire: a retiring gateway goes back to available (it got assigned, or free capacity ran short again).
func (s *Store) CancelEgressGatewayRetire(ctx context.Context, id, reason string) (bool, error) {
	err := s.moveEgressGateway(ctx, id, GatewayRetiring, `state = 'available', retiring_at = NULL, reason = $3`, reason)
	if errors.Is(err, ErrGatewayState) {
		return false, nil
	}
	return err == nil, err
}

// FinishEgressGatewayRetire runs when the retire period ends: it locks this gateway's row and rechecks whether any account IPs are on it (IP assignment
// locks the same row with FOR SHARE, so the two never interleave); if none, it moves to teardown (returns true), otherwise back to available (returns false; inUse is the number of account IPs on it).
func (s *Store) FinishEgressGatewayRetire(ctx context.Context, id string) (torn bool, inUse int, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var state string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM egress_gateways WHERE id = $1 FOR UPDATE`, id).Scan(&state); err != nil {
		return false, 0, err
	}
	if state != GatewayRetiring {
		return false, 0, ErrGatewayState
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM egress_ips WHERE gateway_id = $1 AND returned_at IS NULL`, id).Scan(&inUse); err != nil {
		return false, 0, err
	}
	if inUse > 0 {
		_, err = tx.ExecContext(ctx, `UPDATE egress_gateways SET state = 'available', retiring_at = NULL, reason = 'assigned while retiring', updated_at = now() WHERE id = $1`, id)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE egress_gateways SET state = 'teardown', reason = 'retired: no account IPs on it', updated_at = now() WHERE id = $1`, id)
	}
	if err != nil {
		return false, 0, err
	}
	return inUse == 0, inUse, tx.Commit()
}

// RetiringEgressGatewayIDs returns the ids of gateways that are retiring, being torn down or removed (ListGateways does not offer them to accounts).
func (s *Store) RetiringEgressGatewayIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM egress_gateways WHERE state IN ('retiring', 'teardown', 'removed')`)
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

// GatewayAccountCounts returns the number of account IPs on each gateway (like UsedGatewaySlots, reclaimed ones AWS has not taken back yet count too).
func (s *Store) GatewayAccountCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT gateway_id, COUNT(*) FROM egress_ips WHERE returned_at IS NULL AND gateway_id <> '' GROUP BY gateway_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

var ErrGatewayState = errors.New("egress gateway is not in the expected state")

func (s *Store) moveEgressGateway(ctx context.Context, id, from, set string, arg any) error {
	res, err := s.db.ExecContext(ctx, `UPDATE egress_gateways SET `+set+`, updated_at = now() WHERE id = $1 AND state = $2`, id, from, arg)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrGatewayState
	}
	return nil
}
