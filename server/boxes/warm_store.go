package boxes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lib/pq"
)

// warm_store.go: table operations for the warm pool. A warm box is a box with status 'spare', placement_kind 'microvm' and no tenant yet:
// restored from the donor snapshot with boxd checked in, it is claimed directly at start (ClaimWarm) with no restore wait. See warmpool.go.

const (
	// warmFresh: how recent a warm box's boxd heartbeat must be for it to be claimable (boxd beats every 30 seconds).
	warmFresh = 45 * time.Second
	// warmRestoreStale: restoring to a healthy check-in takes seconds; rows older than this that never checked in are not stock and get reclaimed and replaced.
	warmRestoreStale = 60 * time.Second
)

// InsertWarm inserts a warm box: spare, microvm, size, image; the scene key and boot token are fixed now and kept on claim.
// placement_kind is written at insert: boxd may check in before SetPlacement, and check-in uses placement_kind to decide whether boxd's reported IP overrides the endpoint.
func (s *Store) InsertWarm(ctx context.Context, b *Box) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO boxes (id, status, lifecycle, placement_kind, size, image_id, scene_host, box_token, scene_key)
		VALUES ($1, 'spare', 'spot', 'microvm', $2, $3, $4, $5, $6)`,
		b.ID, b.Size.OrOne(), b.ImageID, b.SceneHost, b.BoxToken, nullString(b.SceneKey))
	return err
}

// DeleteUnplacedSpare deletes warm rows that never got a placement (restore failed, or control changed hands mid-refill).
func (s *Store) DeleteUnplacedSpare(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM boxes WHERE id = $1 AND status = 'spare' AND placement_kind = 'microvm' AND placement_ref = ''`, id)
	return err
}

// RetireSpareIfUnclaimed marks the box finished only while it is still spare (mutually exclusive with claiming, which switches to claimed with FOR UPDATE SKIP LOCKED).
// Only on true may the machine be torn down; false means it was just claimed (or was not spare anyway), so touch nothing.
func (s *Store) RetireSpareIfUnclaimed(ctx context.Context, id, reason string) (bool, error) {
	var got string
	err := s.db.QueryRowContext(ctx, `UPDATE boxes SET status = 'terminated', terminated_at = now(), status_reason = $2, updated_at = now()
		WHERE id = $1 AND status = 'spare' RETURNING id`, id, reason).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// WarmBox is one row of warm stock.
type WarmBox struct {
	ID        string
	Size      Size
	ImageID   string
	HostID    string // empty until the placement is written
	Ref       string
	Ready     bool // boxd checked in, heartbeat fresh
	CreatedAt time.Time
}

// ListWarm returns all warm boxes (every image), including those still restoring.
func (s *Store) ListWarm(ctx context.Context) ([]WarmBox, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, size, image_id, split_part(placement_ref, '/', 1), placement_ref,
			last_used_at IS NOT NULL AND updated_at > now() - $1::interval, created_at
		FROM boxes WHERE status = 'spare' AND placement_kind = 'microvm' ORDER BY created_at, id`, warmFresh.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WarmBox
	for rows.Next() {
		var w WarmBox
		if err := rows.Scan(&w.ID, &w.Size, &w.ImageID, &w.HostID, &w.Ref, &w.Ready, &w.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// WarmSlotsByHost returns the slots warm boxes take on each host (hostd's reported slots_used includes warm boxes; subtract them to get what users are using).
func (s *Store) WarmSlotsByHost(ctx context.Context) (map[string]Size, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT split_part(placement_ref, '/', 1), sum(size) FROM boxes
		WHERE status = 'spare' AND placement_kind = 'microvm' AND placement_ref <> '' GROUP BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Size{}
	for rows.Next() {
		var host string
		var n Size
		if err := rows.Scan(&host, &n); err != nil {
			return nil, err
		}
		out[host] = n
	}
	return out, rows.Err()
}

// ClaimPeaks returns, for each size since since, the most microVM boxes successfully opened in any 30-second bucket (with a tenant and having reached ready;
// cold starts, snapshot starts and warm claims all count). Requests rejected with 503 leave no row and are not measured.
func (s *Store) ClaimPeaks(ctx context.Context, since time.Time) (map[Size]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT size, max(n) FROM (
			SELECT size, floor(extract(epoch FROM claimed_at) / 30) AS bucket, count(*) AS n FROM boxes
			WHERE placement_kind = 'microvm' AND claimed_at > $1 AND tenant_id IS NOT NULL AND ready_at IS NOT NULL
			GROUP BY size, bucket) t GROUP BY size`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[Size]int{}
	for rows.Next() {
		var size Size
		var n int
		if err := rows.Scan(&size, &n); err != nil {
			return nil, err
		}
		out[size] = n
	}
	return out, rows.Err()
}

// ClaimWarm atomically picks a claimable warm box of this size and image for the tenant: status goes to claimed, tenant settings are filled, the token becomes the claim token.
// Claimable: boxd checked in, heartbeat within 45 seconds, supports what this configuration needs; its host is ready, not retiring, heartbeat within 60 seconds.
// Picks the fullest host (as placement does, so emptier hosts can drain and be retired); skips hosts where this start's fixed exit already failed and hosts short on disk (hostdisk.go). ErrNotFound if none.
func (s *Store) ClaimWarm(ctx context.Context, p ClaimParams) (*Box, error) {
	services, err := json.Marshal(p.Services)
	if err != nil {
		return nil, err
	}
	return scanBox(s.db.QueryRowContext(ctx, `UPDATE boxes SET status = 'claimed', tenant_id = $1, started_from = 'spare', claimed_at = now(),
		last_used_at = now(), updated_at = now(), box_token = $2, services = $3, external_base_url = $4, secret_names = $5, idle_timeout_min = $6, toolchains = $7, name = $8, client_name = $9,
		environment_id = $10, goal = $13, agent_id = $14, orientation = $15, origin_url = $16, employee = $17, egress = $21, persist = $22, project = $26,egress_id=$27,egress_allocation_id=$28, system_work = $29
		WHERE id = (
			SELECT b.id FROM boxes b JOIN hosts h ON h.host_id = split_part(b.placement_ref, '/', 1)
			WHERE b.status = 'spare' AND b.placement_kind = 'microvm' AND b.size = $18 AND b.image_id = $11
				AND b.last_used_at IS NOT NULL AND b.updated_at > now() - $19::interval AND b.boxd_features @> $12::text[]
				AND h.state = 'ready' AND h.retiring_at IS NULL AND h.last_heartbeat_at > now() - $20::interval
				AND h.features @> $23::text[] AND NOT (h.host_id = ANY($24::text[]))
				AND ($25::bigint <= 0 OR h.disk_free_bytes IS NULL OR h.disk_free_bytes >= $25::bigint)
			ORDER BY h.slots_total - h.slots_used - h.slots_frozen ASC, b.created_at
			LIMIT 1 FOR UPDATE OF b SKIP LOCKED
		) RETURNING `+boxCols,
		p.TenantID, p.BoxToken, services, p.ExternalBaseURL, pq.Array(p.SecretNames), p.IdleTimeoutMin, pq.Array(p.Toolchains), p.Name, p.ClientName, p.EnvironmentID, p.ImageID, pq.Array(nonNil(p.RequiredFeatures)),
		p.Goal, p.AgentID, orientationOrLandscape(p.Orientation), p.OriginURL, p.Employee, p.Size.OrOne(), warmFresh.String(), HostHeartbeatStale.String(),
		p.Egress, pq.Array(nonNil(p.Persist)), pq.Array(nonNil(requiredHostFeatures(p.Egress))), pq.Array(nonNil(p.excludedHosts())), p.diskMinFree, p.Project, normalizedEgressID(p.EgressID), p.EgressAllocationID, p.System))
}

// PlaceableHost is a host that can fit some size, with the warm boxes on it that can make way (smallest first).
type PlaceableHost struct {
	*Host
	Warm []WarmBox
}

// Avail is the slots on this host not yet used by users: hostd's reported free slots plus those taken by warm boxes.
func (p PlaceableHost) Avail() Size {
	n := p.FreeSlots()
	for _, w := range p.Warm {
		n += w.Size
	}
	return n
}

// ListPlaceableHosts returns hosts that can fit size (free slots plus warm boxes making way), fewest free slots (fullest) first; retiring hosts and stale heartbeats excluded.
// User boxes use this, so warm boxes never cause no capacity for a box that would otherwise fit. features is what this box needs from the host's hostd
// (a fixed exit needs egressProxy, see requiredHostFeatures); empty means any.
func (s *Store) ListPlaceableHosts(ctx context.Context, staleAfter time.Duration, size Size, features ...string) ([]PlaceableHost, error) {
	size = size.OrOne()
	rows, err := s.db.QueryContext(ctx, `SELECT `+hostCols+` FROM hosts WHERE state = 'ready' AND retiring_at IS NULL AND last_heartbeat_at > now() - $1::interval
		AND $2::numeric = ANY(golden_sizes) AND features @> $3::text[]
		AND slots_total - slots_used - slots_frozen + COALESCE((SELECT sum(b.size) FROM boxes b WHERE b.status = 'spare' AND b.placement_kind = 'microvm'
			AND b.placement_ref LIKE hosts.host_id || '/%'), 0) >= $2::numeric
		ORDER BY slots_total - slots_used - slots_frozen ASC, created_at`, staleAfter.String(), size, pq.Array(nonNil(features)))
	if err != nil {
		return nil, err
	}
	var hosts []*Host
	for rows.Next() {
		h, err := scanHost(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		hosts = append(hosts, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(hosts) == 0 {
		return nil, nil
	}
	warm, err := s.ListWarm(ctx)
	if err != nil {
		return nil, err
	}
	byHost := map[string][]WarmBox{}
	for _, w := range warm {
		if w.HostID != "" {
			byHost[w.HostID] = append(byHost[w.HostID], w)
		}
	}
	out := make([]PlaceableHost, 0, len(hosts))
	for _, h := range hosts {
		ws := byHost[h.HostID]
		// Smallest make way first: if one fits exactly, tear down no more
		sortWarmBySize(ws)
		out = append(out, PlaceableHost{Host: h, Warm: ws})
	}
	return out, nil
}

func sortWarmBySize(ws []WarmBox) {
	for i := 1; i < len(ws); i++ {
		for j := i; j > 0 && ws[j].Size < ws[j-1].Size; j-- {
			ws[j], ws[j-1] = ws[j-1], ws[j]
		}
	}
}

// pickEvictions picks warm boxes on this host to make way: none if free slots already suffice; one that fits exactly if there is one; otherwise smallest up until enough.
// The returned list is not reclaimed yet; the caller must RetireSpareIfUnclaimed each one and only send those it got to hostd for teardown.
func pickEvictions(free, size Size, warm []WarmBox) []WarmBox {
	if free >= size {
		return nil
	}
	need := size - free
	for _, w := range warm {
		if w.Size >= need {
			return []WarmBox{w}
		}
	}
	var out []WarmBox
	var got Size
	for _, w := range warm {
		if got >= need {
			break
		}
		out = append(out, w)
		got += w.Size
	}
	if got < need {
		return nil
	}
	return out
}

// SetHostRetiring marks this host for retirement (first of the two retirement phases); already marked hosts are left alone. at uses the host pool's clock, against which the wait before shutdown is measured.
func (s *Store) SetHostRetiring(ctx context.Context, hostID string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE hosts SET retiring_at = COALESCE(retiring_at, $2), updated_at = now() WHERE host_id = $1`, hostID, at)
	return err
}

// ClearHostRetiring cancels retirement (space is needed again, or boxes were found on it).
func (s *Store) ClearHostRetiring(ctx context.Context, hostID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE hosts SET retiring_at = NULL, updated_at = now() WHERE host_id = $1`, hostID)
	return err
}

// ListWarmOnHost returns the warm box ids on this host (reclaimed together when retiring or draining).
func (s *Store) ListWarmOnHost(ctx context.Context, hostID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM boxes WHERE status = 'spare' AND placement_kind = 'microvm' AND placement_ref LIKE $1 || '/%'`, hostID)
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
