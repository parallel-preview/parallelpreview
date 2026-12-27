package boxes

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lib/pq"
)

// egress_store.go — the egress_ips table (migrations 086, 101, 121): an account's fixed egress IP, which private IP on which
// egress gateway it is attached to, the egress credential generation, and how long it is held; box_egress (migration 121)
// records which host a dedicated box's fixed egress is attached on.
// last_used_at is the last time it was used (wanted, a box left it, the gateway reported proxy traffic); IPs idle too long are
// taken back by the reaper and given back to AWS (ReleaseIdleEgressIPs).
// Taking it back from the account (released_at) and giving it back to AWS (returned_at, core migration 002) are two steps: taking back
// is one UPDATE on the same row "wanting it" (UseEgressIP) changes, so when both come at once only one wins; a failed return to AWS is
// retried the next round.

// EgressIP is one fixed egress IP (Elastic IP) of an account. GatewayID, ENIID and PrivateIP are where it sits on the gateway
// (AssociationID is the binding). An empty GatewayID marks an old row not yet moved to a gateway: then ENIID and PrivateIP
// are a secondary private IP assigned for the box on the host's ENI, and BoxID and Placement are the bound box.
type EgressIP struct {
	Region          string
	Managed         bool
	ResourceID      string
	AllocationID    string
	TenantID        string
	PublicIP        string
	BoxID           string
	Placement       string
	ENIID           string
	PrivateIP       string
	AssociationID   string
	GatewayID       string
	ProxyGeneration int
	HoldUntil       *time.Time
	CreatedAt       time.Time
	ReleasedAt      *time.Time
}

// ErrEgressInUse: the gateway private IP being reserved already belongs to another account (two tasks picked the same one
// concurrently).
var ErrEgressInUse = errors.New("the egress gateway address is in use")

const egressCols = `allocation_id, tenant_id, public_ip, COALESCE(box_id, ''), placement, eni_id, private_ip, association_id, gateway_id, proxy_generation, hold_until, created_at, released_at, resource_id,managed,region`

// activeBoxStatuses are the box statuses that still hold resources (same as Active), used in SQL to check whether a bound box
// has ended.
const activeBoxStatuses = `('claimed', 'ready', 'takeover', 'frozen', 'stopping')`

func scanEgressIP(row interface{ Scan(...any) error }) (*EgressIP, error) {
	var e EgressIP
	var released, hold sql.NullTime
	err := row.Scan(&e.AllocationID, &e.TenantID, &e.PublicIP, &e.BoxID, &e.Placement, &e.ENIID, &e.PrivateIP, &e.AssociationID, &e.GatewayID, &e.ProxyGeneration, &hold, &e.CreatedAt, &released, &e.ResourceID, &e.Managed, &e.Region)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	e.ReleasedAt = nullTime(released)
	e.HoldUntil = nullTime(hold)
	return &e, nil
}

func scanEgressIPs(rows *sql.Rows, err error) ([]*EgressIP, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*EgressIP
	for rows.Next() {
		e, err := scanEgressIP(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ActiveEgressIP returns the account's current fixed IP (the one not released); ErrNotFound if none.
func (s *Store) ActiveEgressIP(ctx context.Context, tenantID string) (*EgressIP, error) {
	return s.ActiveEgressResource(ctx, tenantID, "default")
}

func (s *Store) ActiveEgressResource(ctx context.Context, tenantID, resourceID string) (*EgressIP, error) {
	return scanEgressIP(s.db.QueryRowContext(ctx, `SELECT `+egressCols+` FROM egress_ips WHERE tenant_id=$1 AND resource_id=$2 AND released_at IS NULL`, tenantID, resourceID))
}

// EgressIPByAllocation returns this fixed IP (released ones included).
func (s *Store) EgressIPByAllocation(ctx context.Context, allocationID string) (*EgressIP, error) {
	return scanEgressIP(s.db.QueryRowContext(ctx, `SELECT `+egressCols+` FROM egress_ips WHERE allocation_id = $1`, allocationID))
}

// InsertEgressIP records a fixed IP just allocated (or reclaimed) for the account. Returns false if the account already has
// an unreleased one (blocked by a unique index; the caller releases the extra).
func (s *Store) InsertEgressIP(ctx context.Context, e *EgressIP) (bool, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO egress_ips (allocation_id, tenant_id, public_ip,resource_id,region) VALUES ($1, $2, $3,$4,$5)
		ON CONFLICT DO NOTHING`, e.AllocationID, e.TenantID, e.PublicIP, normalizedEgressID(e.ResourceID), e.Region)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// UsedGatewaySlots returns the gateway private IPs already handed out ("<gateway>/<private IP>"). Ones taken back but not yet given
// back to AWS count too: that Elastic IP is still bound there.
func (s *Store) UsedGatewaySlots(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT gateway_id, private_ip FROM egress_ips WHERE returned_at IS NULL AND gateway_id <> ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var g, ip string
		if err := rows.Scan(&g, &ip); err != nil {
			return nil, err
		}
		out[g+"/"+ip] = true
	}
	return out, rows.Err()
}

// ReserveGatewaySlot reserves a private IP on the gateway for this IP (not yet associated); returns ErrEgressInUse if it is
// taken, or ErrGatewayClosed if the gateway is being shut down.
// The legacy per-box binding (box_id, placement) is cleared too: the IP now egresses through the gateway.
// For gateways launched by the gateway pool (with an egress_gateways row), the row is locked FOR SHARE first, so this cannot
// interleave with the final retirement (FinishEgressGatewayRetire locks the same row), and the retiring side always sees the
// address just reserved. Gateways launched by infrastructure have no row and are unaffected.
func (s *Store) ReserveGatewaySlot(ctx context.Context, allocationID, gatewayID, eniID, privateIP string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var state, gatewayRegion string
	err = tx.QueryRowContext(ctx, `SELECT state, region FROM egress_gateways WHERE id = $1 FOR SHARE`, gatewayID).Scan(&state, &gatewayRegion)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case state != GatewayAvailable && state != GatewayRetiring:
		return ErrGatewayClosed
	}
	res, err := tx.ExecContext(ctx, `UPDATE egress_ips SET gateway_id = $2, eni_id = $3, private_ip = $4, association_id = '',
		box_id = NULL, placement = '', updated_at = now()
		WHERE allocation_id = $1 AND released_at IS NULL AND ($5='' OR region=$5)`, allocationID, gatewayID, eniID, privateIP, gatewayRegion)
	var pe *pq.Error
	if errors.As(err, &pe) && pe.Code == "23505" {
		return ErrEgressInUse
	}
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrGatewayClosed
	}
	return tx.Commit()
}

// ClearGatewaySlot frees a reserved gateway private IP that could not be associated (another is picked next time).
func (s *Store) ClearGatewaySlot(ctx context.Context, allocationID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE egress_ips SET gateway_id = '', eni_id = '', private_ip = '', association_id = '', updated_at = now()
		WHERE allocation_id = $1 AND association_id = ''`, allocationID)
	return err
}

// SetGatewayAssociation records the association binding the Elastic IP to the gateway private IP (empty = gone on the AWS
// side, waiting to be re-associated).
func (s *Store) SetGatewayAssociation(ctx context.Context, allocationID, associationID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE egress_ips SET association_id = $2, updated_at = now() WHERE allocation_id = $1 AND released_at IS NULL`, allocationID, associationID)
	return err
}

// NextProxyGeneration issues egress credentials: rotate increments the generation; otherwise generation 1 is issued only if
// none was issued yet (two tasks issuing concurrently do not produce two generations).
func (s *Store) NextProxyGeneration(ctx context.Context, allocationID string, rotate bool) (*EgressIP, error) {
	q := `UPDATE egress_ips SET proxy_generation = 1, updated_at = now(), last_used_at = now() WHERE allocation_id = $1 AND released_at IS NULL AND proxy_generation = 0`
	if rotate {
		q = `UPDATE egress_ips SET proxy_generation = proxy_generation + 1, updated_at = now(), last_used_at = now() WHERE allocation_id = $1 AND released_at IS NULL`
	}
	if _, err := s.db.ExecContext(ctx, q, allocationID); err != nil {
		return nil, err
	}
	return s.EgressIPByAllocation(ctx, allocationID)
}

// GatewayEgressIPs returns the fixed IPs on this gateway that are associated on the AWS side and have credentials issued
// (the accounts returned by gateway sync).
func (s *Store) GatewayEgressIPs(ctx context.Context, gatewayID string) ([]*EgressIP, error) {
	return scanEgressIPs(s.db.QueryContext(ctx, `SELECT `+egressCols+` FROM egress_ips WHERE released_at IS NULL AND gateway_id = $1
		AND association_id <> '' AND proxy_generation > 0 AND (NOT managed OR hold_until>now()) ORDER BY tenant_id`, gatewayID))
}

// GatewayBoundEgressIPs returns all fixed IPs placed on a gateway (holding a slot), for the reaper to reconcile with AWS.
func (s *Store) GatewayBoundEgressIPs(ctx context.Context) ([]*EgressIP, error) {
	return scanEgressIPs(s.db.QueryContext(ctx, `SELECT `+egressCols+` FROM egress_ips WHERE released_at IS NULL AND gateway_id <> '' ORDER BY allocation_id`))
}

// LegacyEgressIPsToMove returns fixed IPs not yet moved to a gateway and not bound to a box that has not ended (the reaper
// moves them).
func (s *Store) LegacyEgressIPsToMove(ctx context.Context) ([]*EgressIP, error) {
	return scanEgressIPs(s.db.QueryContext(ctx, `SELECT `+egressCols+` FROM egress_ips WHERE released_at IS NULL AND gateway_id = ''
		AND (box_id IS NULL OR NOT EXISTS (SELECT 1 FROM boxes b WHERE b.id = egress_ips.box_id AND b.status IN `+activeBoxStatuses+`))
		ORDER BY allocation_id`))
}

// RecordProxyUse records proxy traffic reported by the gateway: the last time this account's fixed IP on this gateway was
// used.
func (s *Store) RecordProxyUse(ctx context.Context, gatewayID, tenantID string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE egress_ips SET last_used_at = GREATEST(last_used_at, $3), last_proxy_at = GREATEST(COALESCE(last_proxy_at, $3), $3)
		WHERE (CASE WHEN resource_id='default' THEN tenant_id ELSE tenant_id || '~' || resource_id END) = $2 AND gateway_id = $1 AND released_at IS NULL`, gatewayID, tenantID, at)
	return err
}

// UseEgressIP records that this fixed IP is used now, so idleness counts from this moment; false if it was already taken back.
func (s *Store) UseEgressIP(ctx context.Context, allocationID string) (bool, error) {
	return changed(s.db.ExecContext(ctx, `UPDATE egress_ips SET last_used_at = now() WHERE allocation_id = $1 AND released_at IS NULL`, allocationID))
}

// changed: whether the statement changed a row.
func changed(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// HoldEgressIP keeps this IP until until (not reclaimed as idle before it) and returns the changed row; paid records it as one a member bought (managed):
// until is its paid-up date, after which it cannot be used. One already given back to AWS returns ErrNotFound.
func (s *Store) HoldEgressIP(ctx context.Context, allocationID string, until time.Time, paid bool) (*EgressIP, error) {
	return scanEgressIP(s.db.QueryRowContext(ctx, `UPDATE egress_ips SET hold_until = $2, managed = managed OR $3, updated_at = now()
		WHERE allocation_id = $1 AND released_at IS NULL RETURNING `+egressCols, allocationID, until, paid))
}

// PinBoxEgress records that the box now uses this fixed IP of the account.
func (s *Store) PinBoxEgress(ctx context.Context, boxID, allocationID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET egress_allocation_id = $2 WHERE id = $1`, boxID, allocationID)
	return err
}

// RunningDedicatedBoxes returns the account's awake (ready, takeover) dedicated boxes: after egress credentials rotate, the new
// ones must be handed to their hostd.
func (s *Store) RunningDedicatedBoxes(ctx context.Context, tenantID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM boxes WHERE tenant_id = $1 AND egress = 'dedicated' AND status IN ('ready', 'takeover') ORDER BY created_at`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ActiveDedicatedBox returns one box of the account using this fixed IP that has not ended (empty string if none).
func (s *Store) ActiveDedicatedBox(ctx context.Context, tenantID, resourceID string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM boxes WHERE tenant_id = $1 AND egress_id = $2 AND egress = 'dedicated' AND status IN `+activeBoxStatuses+` ORDER BY created_at LIMIT 1`, tenantID, resourceID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// paidEgressGrace: how long a fixed IP a member bought is kept after its paid-up date: unusable meanwhile, and the same address if renewed.
// It matches how long the operator's billing retries a failed renewal, so a member whose retry succeeds gets the old address back.
const paidEgressGrace = 16 * 24 * time.Hour

// egressStuckAfter: taken back but not given back to AWS, or assigned but not yet listed by AWS, for longer than this needs someone to
// look (egressSweepLine). It normally takes one round.
const egressStuckAfter = time.Hour

// ReleaseIdleEgressIPs takes idle fixed IPs back from their accounts and returns those taken back:
//   - the account's own: last used before before and not within a hold; one a member bought (managed): paidEgressGrace past its paid-up date (hold_until);
//   - every box that used it ended before before (stopped, archived, interrupted, machine gone too).
func (s *Store) ReleaseIdleEgressIPs(ctx context.Context, before, now time.Time) ([]*EgressIP, error) {
	return scanEgressIPs(s.db.QueryContext(ctx, `UPDATE egress_ips SET released_at = now(), box_id = NULL, updated_at = now()
		WHERE released_at IS NULL
			AND CASE WHEN managed THEN COALESCE(hold_until, last_used_at) < $3 ELSE last_used_at < $1 AND (hold_until IS NULL OR hold_until <= $2) END
			AND NOT EXISTS (SELECT 1 FROM boxes b WHERE b.tenant_id = egress_ips.tenant_id AND b.egress = 'dedicated' AND b.egress_id = egress_ips.resource_id
				AND (b.status IN `+activeBoxStatuses+` OR b.terminated_at >= $1))
			AND (box_id IS NULL OR NOT EXISTS (SELECT 1 FROM boxes b WHERE b.id = egress_ips.box_id AND b.status IN `+activeBoxStatuses+`))
		RETURNING `+egressCols, before, now, now.Add(-paidEgressGrace)))
}

// ReleaseEgressIP takes this fixed IP back from its account (the account gives it back, account deletion); false if already taken back.
func (s *Store) ReleaseEgressIP(ctx context.Context, allocationID string) (bool, error) {
	return changed(s.db.ExecContext(ctx, `UPDATE egress_ips SET released_at = now(), box_id = NULL, updated_at = now() WHERE allocation_id = $1 AND released_at IS NULL`, allocationID))
}

// EgressIPsToReturn returns fixed IPs taken back from their accounts and not yet given back to AWS.
func (s *Store) EgressIPsToReturn(ctx context.Context) ([]*EgressIP, error) {
	return scanEgressIPs(s.db.QueryContext(ctx, `SELECT `+egressCols+` FROM egress_ips WHERE released_at IS NOT NULL AND returned_at IS NULL ORDER BY released_at`))
}

// MarkEgressIPReturned records that this IP was given back to AWS (after ReleaseAddress succeeds).
func (s *Store) MarkEgressIPReturned(ctx context.Context, allocationID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE egress_ips SET returned_at = now(), updated_at = now() WHERE allocation_id = $1 AND returned_at IS NULL`, allocationID)
	return err
}

// ListActiveEgressIPs returns all of the account's unreleased fixed IPs (all released when the account is deleted).
func (s *Store) ListActiveEgressIPs(ctx context.Context, tenantID string) ([]*EgressIP, error) {
	return scanEgressIPs(s.db.QueryContext(ctx, `SELECT `+egressCols+` FROM egress_ips WHERE tenant_id = $1 AND released_at IS NULL`, tenantID))
}

// SetBoxEgress changes a box's egress mode (PUT /v1/boxes/{id}/egress).
func (s *Store) SetBoxEgress(ctx context.Context, boxID, egress string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET egress = $2, updated_at = now() WHERE id = $1`, boxID, egress)
	return err
}

// SetBoxEgressApplied records which host this box's fixed egress is attached on (after hostd PUT egress succeeds).
func (s *Store) SetBoxEgressApplied(ctx context.Context, boxID, host string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO box_egress (box_id, host_id) VALUES ($1, $2)
		ON CONFLICT (box_id) DO UPDATE SET host_id = EXCLUDED.host_id, applied_at = now()`, boxID, host)
	return err
}

// BoxEgressApplied returns which host this box's fixed egress is attached on (empty string if never attached).
func (s *Store) BoxEgressApplied(ctx context.Context, boxID string) (string, error) {
	var host string
	err := s.db.QueryRowContext(ctx, `SELECT host_id FROM box_egress WHERE box_id = $1`, boxID).Scan(&host)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return host, err
}

// ClearBoxEgressApplied removes this box's fixed egress record (switched back to shared egress, or the box ended).
func (s *Store) ClearBoxEgressApplied(ctx context.Context, boxID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM box_egress WHERE box_id = $1`, boxID)
	return err
}
