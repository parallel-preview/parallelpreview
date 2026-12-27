package boxes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lib/pq"
)

// Host is one host in the microVM host pool: written by hostd registration and heartbeats; placement picks the ready host with the most free slots.
type Host struct {
	HostID           string
	InstanceID       string
	PrivateIP        string
	InstanceType     string
	AvailabilityZone string
	ImageID          string
	SlotsTotal       Size // slot counts are all Size: half-slot boxes can make them .5
	SlotsUsed        Size
	SlotsFrozen      Size // frozen boxes still holding a slot (frozen in place by older hostd, or failed to give up their slot)
	SlotsParked      Size // frozen boxes parked without holding a slot (hostd's parkFrozen)
	GoldenReady      bool
	GoldenSizes      []Size
	Features         []string // what hostd reports it can do: parkFrozen, exportFrozen
	State            string
	LastHeartbeatAt  *time.Time
	// RetiringAt: when the host pool decided to retire this host (the first of two retirement stages). Once set, placement, warm-box claims and thaws on the original host all skip it.
	RetiringAt *time.Time
	// DiskFreeBytes, DiskTotalBytes: free and total space of $PSBX_ROOT (NVMe) from hostd heartbeats; nil means not reported (older hostd reports only free space).
	// Parked frozen boxes, imported boxes and the data disks of running boxes all live on this disk; a host with too little left gets nothing new (hostdisk.go).
	DiskFreeBytes  *int64
	DiskTotalBytes *int64
	// AMIID is the AMI the host pool launched this host with (returned by RunInstances); empty means unknown. If a host launched from the current HOST_AMI_ID cannot do something, launching more will not help (HostLacks).
	AMIID     string
	CreatedAt time.Time
	UpdatedAt time.Time
}

const (
	HostBooting  = "booting"
	HostReady    = "ready"
	HostDraining = "draining"
	HostGone     = "gone"
)

// FreeSlots is the number of slots still available: parked frozen boxes take no slot (hostd's reported frozen count covers only those still holding one).
func (h *Host) FreeSlots() Size { return h.SlotsTotal - h.SlotsUsed - h.SlotsFrozen }

// HasFeature: whether this host's hostd can do something (older hostd reports nothing, so it has no features).
func (h *Host) HasFeature(f string) bool {
	for _, x := range h.Features {
		if x == f {
			return true
		}
	}
	return false
}

const (
	HostFeatureParkFrozen   = "parkFrozen"   // frozen boxes take no slot; a thaw finds a free slot (slot number and ports may change)
	HostFeatureExportFrozen = "exportFrozen" // parked boxes can be exported to S3 and thawed by importing from S3
	HostFeatureParkDead     = "parkDead"     // when the VM in a slot dies, hostd keeps its data disk and parks it (diskOnly) instead of removing it
	HostFeatureSnapshotV2   = "snapshotV2"   // import understands the chunked version-2 export, and export with format=2 saves version 2
)

const hostCols = `host_id, instance_id, private_ip, instance_type, availability_zone, image_id, slots_total, slots_used, slots_frozen,
	slots_parked, golden_ready, golden_sizes, features, state, last_heartbeat_at, retiring_at, created_at, updated_at, disk_free_bytes, disk_total_bytes, ami_id`

func scanHost(row interface{ Scan(...any) error }) (*Host, error) {
	var h Host
	var hb, retiring sql.NullTime
	var sizes pq.Float64Array
	var features pq.StringArray
	var diskFree, diskTotal sql.NullInt64
	err := row.Scan(&h.HostID, &h.InstanceID, &h.PrivateIP, &h.InstanceType, &h.AvailabilityZone, &h.ImageID, &h.SlotsTotal, &h.SlotsUsed,
		&h.SlotsFrozen, &h.SlotsParked, &h.GoldenReady, &sizes, &features, &h.State, &hb, &retiring, &h.CreatedAt, &h.UpdatedAt, &diskFree, &diskTotal, &h.AMIID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	for _, n := range sizes {
		h.GoldenSizes = append(h.GoldenSizes, Size(n))
	}
	h.Features = []string(features)
	h.LastHeartbeatAt = nullTime(hb)
	h.RetiringAt = nullTime(retiring)
	if diskFree.Valid {
		h.DiskFreeBytes = &diskFree.Int64
	}
	if diskTotal.Valid {
		h.DiskTotalBytes = &diskTotal.Int64
	}
	return &h, nil
}

// InsertHost registers a host; its token is signer.HostToken(hostID), placed in the host's hostd.env; control recomputes it at any time and does not store it.
func (s *Store) InsertHost(ctx context.Context, hostID string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO hosts (host_id) VALUES ($1)`, hostID)
	return err
}

func (s *Store) GetHost(ctx context.Context, hostID string) (*Host, error) {
	return scanHost(s.db.QueryRowContext(ctx, `SELECT `+hostCols+` FROM hosts WHERE host_id = $1`, hostID))
}

// HostReportInput is the part of a hostd registration/heartbeat control records; the full report is stored as JSON for people to read.
type HostReportInput struct {
	InstanceID   string
	PrivateIP    string
	InstanceType string
	AZ           string
	ImageID      string
	SlotsTotal   Size
	SlotsUsed    Size
	SlotsFrozen  Size
	SlotsParked  Size
	GoldenReady  bool
	GoldenSizes  []Size   // box sizes the host has golden snapshots for; older hostd does not report it and is treated as {1} only
	Features     []string // what hostd can do; older hostd does not report it
	Draining     bool     // the host received a spot notice: no new boxes
	// DiskFreeBytes, DiskTotalBytes are the disk space hostd reports; nil when not reported, stored as NULL (unknown does not block)
	DiskFreeBytes  *int64
	DiskTotalBytes *int64
	Report         any
}

func (s *Store) UpsertHostReport(ctx context.Context, hostID string, in HostReportInput) error {
	raw, err := json.Marshal(in.Report)
	if err != nil {
		return err
	}
	state := HostBooting
	switch {
	case in.Draining:
		state = HostDraining
	case in.GoldenReady && in.SlotsTotal > 0:
		state = HostReady
	}
	// A host that reports no sizes is treated as one slot only: older hostd starts 2 vCPU + 8 GiB whatever size it gets,
	// so giving it a large box would charge double for a single-size machine.
	sizes := in.GoldenSizes
	if len(sizes) == 0 {
		sizes = []Size{SizeOne}
	}
	arr := make(pq.Float64Array, 0, len(sizes))
	for _, n := range sizes {
		arr = append(arr, float64(n))
	}
	features := in.Features
	if features == nil {
		features = []string{}
	}
	_, err = s.db.ExecContext(ctx, `UPDATE hosts SET instance_id = $2, private_ip = $3, instance_type = $4, availability_zone = $5, image_id = $6,
		slots_total = $7, slots_used = $8, slots_frozen = $9, golden_ready = $10, golden_sizes = $11, report = $12, last_heartbeat_at = now(), updated_at = now(),
		state = CASE WHEN state = 'gone' THEN 'gone' ELSE $13 END, slots_parked = $14, features = $15, disk_free_bytes = $16, disk_total_bytes = $17 WHERE host_id = $1`,
		hostID, in.InstanceID, in.PrivateIP, in.InstanceType, in.AZ, in.ImageID, in.SlotsTotal, in.SlotsUsed, in.SlotsFrozen, in.GoldenReady, arr, raw, state,
		in.SlotsParked, pq.Array(features), in.DiskFreeBytes, in.DiskTotalBytes)
	return err
}

func (s *Store) SetHostState(ctx context.Context, hostID, state string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE hosts SET state = $2, updated_at = now() WHERE host_id = $1`, hostID, state)
	return err
}

// ListReadyHosts returns hosts with free slots >= size, fewest free slots (fullest) first; hosts with a heartbeat older
// than staleAfter, or being retired, are excluded.
// Free slots follow hostd's report (warm boxes count as used): warm-box refill uses this, so a warm box never crowds out
// another warm box. User boxes use ListPlaceableHosts (warm boxes can make way).
// Fill one host before using the next: if boxes were spread evenly, every host would keep one or two running boxes,
// none could be retired, and the host count would outgrow the number of running boxes.
func (s *Store) ListReadyHosts(ctx context.Context, staleAfter time.Duration, size Size) ([]*Host, error) {
	size = size.OrOne()
	rows, err := s.db.QueryContext(ctx, `SELECT `+hostCols+` FROM hosts WHERE state = 'ready' AND retiring_at IS NULL AND last_heartbeat_at > now() - $1::interval
		AND slots_total - slots_used - slots_frozen >= $2::numeric AND $2::numeric = ANY(golden_sizes)
		ORDER BY slots_total - slots_used - slots_frozen ASC, created_at`, staleAfter.String(), size)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Host
	for rows.Next() {
		h, err := scanHost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *Store) ListHosts(ctx context.Context) ([]*Host, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+hostCols+` FROM hosts WHERE state <> 'gone' ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Host
	for rows.Next() {
		h, err := scanHost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// LiveBoxIDsOnHost returns the ids of boxes on this host that control considers alive (for the reaper: hostd is told to tear down any VM it reports that is not in this set).
func (s *Store) LiveBoxIDsOnHost(ctx context.Context, hostID string) (map[string]bool, error) {
	// Warm boxes (spare) count as alive too: otherwise hostd would treat them as unknown VMs and destroy them after the grace period.
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM boxes WHERE placement_kind = 'microvm' AND placement_ref LIKE $1 || '/%'
		AND status IN ('spare', 'claimed', 'ready', 'takeover', 'frozen', 'stopping')`, hostID)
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

// RecordEgressCounters records the per-VM outbound traffic counters a host reports (key is the box id, value is the raw nft counter).
// When larger than last time, the difference is added to egress_bytes_total; when smaller, the counter was reset and is
// treated as counting again from 0 (the reported value is added), never subtracted or recomputed; when equal nothing is
// written. Only boxes that have reached ready accumulate; before that only the raw value is recorded.
// Only microVM boxes still alive on this host are accepted: a host cannot report boxes on other hosts or ones already reclaimed.
func (s *Store) RecordEgressCounters(ctx context.Context, hostID string, counters map[string]int64) error {
	if len(counters) == 0 {
		return nil
	}
	ids := make([]string, 0, len(counters))
	raws := make([]int64, 0, len(counters))
	for id, raw := range counters {
		ids = append(ids, id)
		raws = append(raws, raw)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE boxes b SET
			egress_bytes_total = b.egress_bytes_total + CASE
				WHEN b.ready_at IS NULL THEN 0
				WHEN r.raw >= b.egress_counter_raw THEN r.raw - b.egress_counter_raw
				ELSE r.raw END,
			egress_counter_raw = r.raw
		FROM unnest($2::text[], $3::bigint[]) AS r(id, raw)
		WHERE b.id = r.id AND b.placement_kind = 'microvm' AND b.placement_ref LIKE $1 || '/%'
			AND b.status IN ('spare', 'claimed', 'ready', 'takeover', 'frozen', 'stopping') AND r.raw <> b.egress_counter_raw`,
		hostID, pq.Array(ids), pq.Array(raws))
	return err
}

// RecordBurstCounters records the per-VM automatic burst totals a host reports (key is the box id, value is extra
// slot·milliseconds used), with the same rules as RecordEgressCounters: larger than last time adds the difference to
// burst_slot_ms_total, smaller (counting from 0 again after moving hosts) adds the reported value, equal writes nothing;
// only boxes that have reached ready accumulate.
func (s *Store) RecordBurstCounters(ctx context.Context, hostID string, counters map[string]int64) error {
	if len(counters) == 0 {
		return nil
	}
	ids := make([]string, 0, len(counters))
	raws := make([]int64, 0, len(counters))
	for id, raw := range counters {
		ids = append(ids, id)
		raws = append(raws, raw)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE boxes b SET
			burst_slot_ms_total = b.burst_slot_ms_total + CASE
				WHEN b.ready_at IS NULL THEN 0
				WHEN r.raw >= b.burst_counter_raw THEN r.raw - b.burst_counter_raw
				ELSE r.raw END,
			burst_counter_raw = r.raw
		FROM unnest($2::text[], $3::bigint[]) AS r(id, raw)
		WHERE b.id = r.id AND b.placement_kind = 'microvm' AND b.placement_ref LIKE $1 || '/%'
			AND b.status IN ('spare', 'claimed', 'ready', 'takeover', 'frozen', 'stopping') AND r.raw <> b.burst_counter_raw`,
		hostID, pq.Array(ids), pq.Array(raws))
	return err
}

// ListLiveOnHost returns the boxes still alive on this host (when the host disappears they go back to their exports on S3, or are interrupted without one; see lostOnHost). Warm boxes are included.
func (s *Store) ListLiveOnHost(ctx context.Context, hostID string) ([]*Box, error) {
	return scanBoxes(s.db.QueryContext(ctx, `SELECT `+boxCols+` FROM boxes WHERE placement_kind = 'microvm' AND placement_ref LIKE $1 || '/%'
		AND status IN ('spare', 'claimed', 'ready', 'takeover', 'frozen', 'stopping') ORDER BY created_at`, hostID))
}

// SetLostExport points a frozen box at an earlier export on S3 because the copy on its host is gone (lost_box.go). Only boxes still frozen are recorded.
func (s *Store) SetLostExport(ctx context.Context, id, uri, reason string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE boxes SET parked_uri = $2, status_reason = $3 WHERE id = $1 AND status = 'frozen'`, id, uri, reason)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SafeElsewhere: a frozen box that has been exported to S3 survives losing its host (the next thaw imports it from S3 onto another host).
func (b *Box) SafeElsewhere() bool { return b.Status == StatusFrozen && b.ParkedURI != "" }

// PinnedOnHost returns how many boxes on this host still depend on it: running, thawing or finishing, and frozen boxes not yet exported.
// Retiring a host with 0 loses nobody's data (exported frozen boxes move to another host on their next thaw).
func (s *Store) PinnedOnHost(ctx context.Context, hostID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM boxes WHERE placement_kind = 'microvm' AND placement_ref LIKE $1 || '/%'
		AND status IN ('claimed', 'ready', 'takeover', 'frozen', 'stopping') AND NOT (status = 'frozen' AND parked_uri <> '')`, hostID).Scan(&n)
	return n, err
}

// RecordParkedExports records the export locations a host reports (box id → S3 prefix): an export control requested
// finishes in the background and the next heartbeat carries it back.
// Only boxes on this host that are still frozen and not yet recorded are written; returns those recorded this time (box id → S3 prefix).
func (s *Store) RecordParkedExports(ctx context.Context, hostID string, exported map[string]string) (map[string]string, error) {
	if len(exported) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(exported))
	uris := make([]string, 0, len(exported))
	for id, uri := range exported {
		ids = append(ids, id)
		uris = append(uris, uri)
	}
	rows, err := s.db.QueryContext(ctx, `UPDATE boxes b SET parked_uri = r.uri
		FROM unnest($2::text[], $3::text[]) AS r(id, uri)
		WHERE b.id = r.id AND b.placement_kind = 'microvm' AND b.placement_ref LIKE $1 || '/%' AND b.status = 'frozen' AND b.parked_uri = ''
		RETURNING b.id, b.parked_uri`,
		hostID, pq.Array(ids), pq.Array(uris))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	recorded := map[string]string{}
	for rows.Next() {
		var id, uri string
		if err := rows.Scan(&id, &uri); err != nil {
			return nil, err
		}
		recorded[id] = uri
	}
	return recorded, rows.Err()
}

// ListExportCandidates returns parked boxes that should be exported to S3: those frozen longer than after (so they
// survive losing the host, and a thaw onto a full host need not wait for an export), plus those on a host that is
// draining, whose disk has less than tightBelow bytes free (only exported boxes can have their local copy dropped,
// hostdisk.go; 0 ignores the disk), or that no longer runs any user box (the host can be retired only once they are
// exported; warm boxes do not count, and hostd's reported slots_used includes them).
// Only hosts whose hostd can export are considered; draining hosts first, then tight-disk hosts.
func (s *Store) ListExportCandidates(ctx context.Context, after time.Duration, tightBelow int64, limit int) ([]*Box, error) {
	return scanBoxes(s.db.QueryContext(ctx, `SELECT `+boxCols+` FROM boxes WHERE status = 'frozen' AND placement_kind = 'microvm' AND parked_uri = ''
		AND EXISTS (SELECT 1 FROM hosts h WHERE h.host_id = split_part(boxes.placement_ref, '/', 1) AND h.state <> 'gone'
			AND $3 = ANY(h.features) AND (boxes.frozen_at < now() - $1::interval OR h.state = 'draining' OR h.disk_free_bytes < $4 OR NOT EXISTS (
				SELECT 1 FROM boxes u WHERE u.placement_kind = 'microvm' AND u.placement_ref LIKE h.host_id || '/%'
					AND u.status IN ('claimed', 'ready', 'takeover', 'stopping'))))
		ORDER BY (SELECT h.state = 'draining' FROM hosts h WHERE h.host_id = split_part(boxes.placement_ref, '/', 1)) DESC,
			(SELECT COALESCE(h.disk_free_bytes < $4, false) FROM hosts h WHERE h.host_id = split_part(boxes.placement_ref, '/', 1)) DESC, frozen_at
		LIMIT $2`, after.String(), limit, HostFeatureExportFrozen, tightBelow))
}

// ListOffloadable returns frozen boxes on this host whose local copy can be dropped: exported (parked_uri set) and,
// per the host's latest heartbeat, still parked on it (running in a slot does not count); boxes with no waiting review
// first, then longest frozen first, at most limit; with withReviews false, boxes waiting for review are excluded.
// Used by hostdisk.go when the disk is tight.
func (s *Store) ListOffloadable(ctx context.Context, hostID string, withReviews bool, limit int) ([]*Box, error) {
	return scanBoxes(s.db.QueryContext(ctx, `SELECT `+boxCols+` FROM boxes
		CROSS JOIN LATERAL (SELECT EXISTS (SELECT 1 FROM reviews r WHERE r.box_id = boxes.id AND r.status = 'waiting') AS waiting) w
		WHERE status = 'frozen' AND placement_kind = 'microvm' AND parked_uri <> ''
		AND split_part(placement_ref, '/', 1) = $1 AND ($3 OR NOT w.waiting)
		AND EXISTS (SELECT 1 FROM hosts h WHERE h.host_id = $1 AND h.state <> 'gone'
			AND h.report->'vms' @> jsonb_build_array(jsonb_build_object('vmId', boxes.id, 'parked', true)))
		ORDER BY w.waiting, frozen_at NULLS FIRST LIMIT $2`, hostID, limit, withReviews))
}

// SetHostInstance records the machine the host pool launched (hostd registration overwrites everything but the AMI again); ami is the AMI the machine booted from.
func (s *Store) SetHostInstance(ctx context.Context, hostID, instanceID, instanceType, az, privateIP, ami string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE hosts SET instance_id = $2, instance_type = $3, availability_zone = $4, private_ip = $5, ami_id = $6, updated_at = now() WHERE host_id = $1`,
		hostID, instanceID, instanceType, az, privateIP, ami)
	return err
}

// LastMicroVMBoxCreated returns the last time anyone in the whole host pool got a microVM box (claim time: cold start,
// start from snapshot and warm-box claims all count); zero if never.
// It does not use created_at: warm-box refills also create rows, so using creation time would reset the "someone
// started a box recently" timer on every refill.
func (s *Store) LastMicroVMBoxCreated(ctx context.Context) (time.Time, error) {
	var t sql.NullTime
	if err := s.db.QueryRowContext(ctx, `SELECT max(claimed_at) FROM boxes WHERE placement_kind = 'microvm' AND tenant_id IS NOT NULL`).Scan(&t); err != nil {
		return time.Time{}, err
	}
	if !t.Valid {
		return time.Time{}, nil
	}
	return t.Time, nil
}

// LastBoxCreatedOnHost returns the last time anyone got a box on this host (claim time; warm-box refills do not count); zero if never.
func (s *Store) LastBoxCreatedOnHost(ctx context.Context, hostID string) (time.Time, error) {
	var t sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT max(claimed_at) FROM boxes WHERE placement_kind = 'microvm' AND placement_ref LIKE $1 || '/%' AND tenant_id IS NOT NULL`, hostID).Scan(&t)
	if err != nil {
		return time.Time{}, err
	}
	if !t.Valid {
		return time.Time{}, nil
	}
	return t.Time, nil
}
