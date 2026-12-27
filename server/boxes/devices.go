package boxes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
)

// devices.go — the device pool: device_hosts (machines that run emulators) and devices (one emulator provisioned to a box).
// Boxes have no /dev/kvm, so emulators must run on other machines; a box pulls that machine's adbd to a local port over
// an SSH tunnel, so from inside the box it looks like a local emulator. Device hosts never share a machine with customer
// boxes: they run QEMU and Simulator, whose attack surface is much larger than Firecracker's.

const (
	DeviceHostMetal = "metal"
	DeviceHostMac   = "mac"

	// Pooled Android device hosts are stopped while unused (DeviceHostPool) and started again when someone needs a phone
	// or a frozen phone has to be thawed (wakeDeviceHosts). stopped and waking hosts send no heartbeats by design, so the
	// reaper does not mark them gone and the offline alert stays quiet.
	DeviceHostStopped = "stopped"
	DeviceHostWaking  = "waking"

	PlatformAndroid = "android"
	PlatformIOS     = "ios"

	DeviceStarting  = "starting"
	DeviceReady     = "ready"
	DeviceFreezing  = "freezing" // deviced was told to freeze it; the emulator is still running: holds a slot, billed as usual
	DeviceFrozen    = "frozen"   // only a snapshot on the device host's disk remains: no slot, not billed
	DeviceThawing   = "thawing"  // holds a slot on its original host; deviced is bringing it back
	DeviceReleasing = "releasing"
	DeviceReleased  = "released"
	DeviceFailed    = "failed"

	// DeviceHostFeatureFreeze: deviced can freeze and thaw phones. Hosts without it release phones after they sit idle.
	DeviceHostFeatureFreeze = "freeze"

	// devices.kind (migration 117): phone is a phone (Android emulator or iPhone simulator);
	// build is an iOS build-only lease: a per-lease user on the Mac for psbx-ios sync and xcodebuild, with no simulator and no phone slot.
	DeviceKindPhone = "phone"
	DeviceKindBuild = "build"
)

// Devices not yet finished (to be returned when the box ends, still holding something on the device host); deviceSlotStatuses are those holding a host slot.
const (
	deviceOpenStatuses = `('starting', 'ready', 'freezing', 'frozen', 'thawing', 'releasing')`
	deviceSlotStatuses = `('starting', 'ready', 'freezing', 'thawing', 'releasing')`
)

// ErrNoDeviceCapacity wraps every error returned to the agent when no device can be provisioned, followed by the reason noDeviceCapacity found.
var ErrNoDeviceCapacity = errors.New("no device capacity")

// deviceHostAsleepError: the host for this platform (or the one holding the frozen phone) is stopped or starting; once woken and checked in it has room. Wraps ErrNoDeviceCapacity.
type deviceHostAsleepError struct {
	platform string
	hostID   string // the host holding the frozen phone; empty for new devices, which can go to any host
}

func (e *deviceHostAsleepError) Error() string {
	return fmt.Sprintf("%s: the %s device host is stopped while unused and is starting; try again in a few minutes", ErrNoDeviceCapacity, e.platform)
}

func (e *deviceHostAsleepError) Unwrap() error { return ErrNoDeviceCapacity }

// ValidPlatform accepts only android and ios; anything else is rejected before the MCP layer.
func ValidPlatform(p string) bool { return p == PlatformAndroid || p == PlatformIOS }

// DeviceRateKey is the billing kind for this platform, matching the two usage_rates rows from migrations/021.
func DeviceRateKey(platform string) string { return "device_runtime_" + platform }

type DeviceHost struct {
	HostID          string
	Kind            string
	Address         string
	SSHUser         string
	Platforms       []string
	SlotsTotal      int
	SlotsUsed       int
	State           string
	Features        []string
	LastHeartbeatAt *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
	// StartFailedAt: when EC2 last refused to start it (e.g. no capacity); cleared when deviced checks in (migration 105).
	StartFailedAt *time.Time
	// BuildSlotsTotal: concurrent iOS build-only leases (deviced's DEVICED_BUILD_SLOTS), separate from phone slots; 0 means none (migration 117).
	BuildSlotsTotal int
}

func (h *DeviceHost) FreeSlots() int { return h.SlotsTotal - h.SlotsUsed }

func (h *DeviceHost) Has(feature string) bool {
	for _, f := range h.Features {
		if f == feature {
			return true
		}
	}
	return false
}

func (h *DeviceHost) Supports(platform string) bool {
	for _, p := range h.Platforms {
		if p == platform {
			return true
		}
	}
	return false
}

type Device struct {
	ID           string
	TenantID     string
	BoxID        string
	HostID       string
	Platform     string
	OSVersion    string
	Model        string
	Serial       string
	DevicePort   int
	SSHPublicKey string
	// User the box SSHes into the device host as, reported by deviced when ready: a per-lease user on iOS, the host's service account on Android.
	SSHUser    string
	Status     string
	FailReason string
	// Local port of the tunnel on the box side (adb on Android); reused on thaw so the serial inside the box stays the same.
	BoxPort      int
	ReadyAt      *time.Time
	FrozenAt     *time.Time
	MeteredUntil *time.Time
	ReleasedAt   *time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
	// Kind: DeviceKindPhone or DeviceKindBuild (iOS build-only lease, migration 117).
	Kind string
	// UsedAt is the last use boxd reported; WantedAt is when the box asked for this frozen phone (migration 119, see device_wake.go).
	UsedAt   *time.Time
	WantedAt *time.Time
}

// Live reports whether the device still holds a pool slot and is billed.
func (d *Device) Live() bool { return d.Status == DeviceStarting || d.Status == DeviceReady }

// BuildOnly reports an iOS build-only lease: no simulator, no phone slot; the box only gets psbx-ios sync and xcodebuild.
func (d *Device) BuildOnly() bool { return d.Kind == DeviceKindBuild }

const deviceHostCols = `host_id, kind, address, ssh_user, platforms, slots_total, slots_used, state, features, last_heartbeat_at, created_at, updated_at, start_failed_at, build_slots_total`

func scanDeviceHost(row interface{ Scan(...any) error }) (*DeviceHost, error) {
	var h DeviceHost
	var platforms string
	var hb, startFailed sql.NullTime
	err := row.Scan(&h.HostID, &h.Kind, &h.Address, &h.SSHUser, &platforms, &h.SlotsTotal, &h.SlotsUsed, &h.State, pq.Array(&h.Features), &hb, &h.CreatedAt, &h.UpdatedAt, &startFailed, &h.BuildSlotsTotal)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	h.Platforms = splitPlatforms(platforms)
	h.LastHeartbeatAt = nullTime(hb)
	h.StartFailedAt = nullTime(startFailed)
	return &h, nil
}

func splitPlatforms(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

const deviceCols = `id, tenant_id, box_id, host_id, platform, os_version, model, serial, device_port, ssh_public_key, ssh_user, status, fail_reason,
	box_port, ready_at, frozen_at, metered_until, released_at, created_at, updated_at, kind, used_at, wanted_at`

func scanDevice(row interface{ Scan(...any) error }) (*Device, error) {
	var d Device
	var ready, frozen, metered, released, used, wanted sql.NullTime
	err := row.Scan(&d.ID, &d.TenantID, &d.BoxID, &d.HostID, &d.Platform, &d.OSVersion, &d.Model, &d.Serial, &d.DevicePort,
		&d.SSHPublicKey, &d.SSHUser, &d.Status, &d.FailReason, &d.BoxPort, &ready, &frozen, &metered, &released, &d.CreatedAt, &d.UpdatedAt, &d.Kind,
		&used, &wanted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	d.ReadyAt, d.FrozenAt, d.MeteredUntil, d.ReleasedAt = nullTime(ready), nullTime(frozen), nullTime(metered), nullTime(released)
	d.UsedAt, d.WantedAt = nullTime(used), nullTime(wanted)
	return &d, nil
}

// DeviceHostReportInput is the part of a deviced check-in/heartbeat that control records.
type DeviceHostReportInput struct {
	Kind       string
	Address    string
	SSHUser    string
	Platforms  []string
	SlotsTotal int
	// BuildSlots: concurrent iOS build-only leases; deviced versions that don't report it send 0 (none).
	BuildSlots int
	Draining   bool
	Features   []string
	Report     any
}

// UpsertDeviceHost lets deviced register itself: created on first sight, updated on every heartbeat.
// slots_used is not reported by the host; it is the number control has provisioned, and control is authoritative.
func (s *Store) UpsertDeviceHost(ctx context.Context, hostID string, in DeviceHostReportInput) error {
	report, err := json.Marshal(in.Report)
	if err != nil {
		return fmt.Errorf("marshal device host report: %w", err)
	}
	state := DeviceHostStateFor(in.Draining)
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO device_hosts (host_id, kind, address, ssh_user, platforms, slots_total, state, report, features, build_slots_total, last_heartbeat_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, now(), now())
		ON CONFLICT (host_id) DO UPDATE SET
			kind = EXCLUDED.kind, address = EXCLUDED.address, ssh_user = EXCLUDED.ssh_user,
			platforms = EXCLUDED.platforms, slots_total = EXCLUDED.slots_total, features = EXCLUDED.features,
			build_slots_total = EXCLUDED.build_slots_total,
			-- Unlike microVM hosts, gone only means heartbeats stopped once; the machine is still there (long-lived).
			-- When deviced checks in again it comes back; control already reaped its devices, and the next reconcile cleans them up.
			-- stopped means control told it to shut down: the last heartbeats during shutdown must not flip it back to ready
			-- (or phones would be provisioned onto a stopping machine), and updated_at stays at the shutdown moment, which the
			-- host pool uses to judge whether shutdown succeeded. waking turns ready on check-in.
			-- A check-in proves it can start: clear the start-refused mark (start_failed_at). Not while stopped: the last
			-- heartbeats during shutdown do not count as having started.
			state = CASE WHEN device_hosts.state = 'stopped' THEN device_hosts.state ELSE EXCLUDED.state END,
			report = EXCLUDED.report, last_heartbeat_at = now(),
			updated_at = CASE WHEN device_hosts.state = 'stopped' THEN device_hosts.updated_at ELSE now() END,
			start_failed_at = CASE WHEN device_hosts.state = 'stopped' THEN device_hosts.start_failed_at ELSE NULL END`,
		hostID, in.Kind, in.Address, in.SSHUser, strings.Join(in.Platforms, ","), in.SlotsTotal, state, report, pq.Array(nonNil(in.Features)), max(in.BuildSlots, 0))
	return err
}

func DeviceHostStateFor(draining bool) string {
	if draining {
		return HostDraining
	}
	return HostReady
}

func (s *Store) GetDeviceHost(ctx context.Context, hostID string) (*DeviceHost, error) {
	return scanDeviceHost(s.db.QueryRowContext(ctx, `SELECT `+deviceHostCols+` FROM device_hosts WHERE host_id = $1`, hostID))
}

// DeviceHostReports returns the latest check-in body (report column) of these hosts, keyed by host id:
// boot progress, restart count, available OS versions and egress IP live only there, with no separate columns. Unparseable ones are skipped.
func (s *Store) DeviceHostReports(ctx context.Context, hostIDs []string) (map[string]*DeviceHostReportBody, error) {
	out := map[string]*DeviceHostReportBody{}
	if len(hostIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT host_id, report FROM device_hosts WHERE host_id = ANY($1)`, pq.Array(hostIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var rep DeviceHostReportBody
		if json.Unmarshal(raw, &rep) == nil {
			out[id] = &rep
		}
	}
	return out, rows.Err()
}

func (s *Store) ListDeviceHosts(ctx context.Context) ([]*DeviceHost, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+deviceHostCols+` FROM device_hosts WHERE state <> 'gone' ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*DeviceHost
	for rows.Next() {
		h, err := scanDeviceHost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ListDeviceHostsSeenSince returns hosts not marked gone, or that checked in after since: used by the offline alert and the host status in sandbox_device list.
// Hosts are marked gone after 90 seconds without a heartbeat, so looking only at non-gone hosts would miss exactly the offline ones.
func (s *Store) ListDeviceHostsSeenSince(ctx context.Context, since time.Time) ([]*DeviceHost, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+deviceHostCols+` FROM device_hosts
		WHERE state <> 'gone' OR last_heartbeat_at > $1 ORDER BY created_at`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*DeviceHost
	for rows.Next() {
		h, err := scanDeviceHost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ClaimDeviceSlot picks, in one transaction, a ready host with a free slot for this platform, increments slots_used and inserts the devices row.
// SELECT ... FOR UPDATE keeps two concurrent requests from getting the same slot. Build-only leases go through claimBuildSlot and never touch phone slots.
func (s *Store) ClaimDeviceSlot(ctx context.Context, d *Device) error {
	if d.BuildOnly() {
		return s.claimBuildSlot(ctx, d)
	}
	d.Kind = DeviceKindPhone
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var hostID string
	err = tx.QueryRowContext(ctx, `
		SELECT host_id FROM device_hosts
		WHERE state = 'ready' AND slots_used < slots_total AND $1 = ANY(string_to_array(platforms, ','))
		ORDER BY slots_total - slots_used DESC, host_id
		LIMIT 1 FOR UPDATE`, d.Platform).Scan(&hostID)
	if errors.Is(err, sql.ErrNoRows) {
		return noDeviceCapacity(ctx, tx, d.Platform)
	}
	if err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `UPDATE device_hosts SET slots_used = slots_used + 1, updated_at = now() WHERE host_id = $1`, hostID); err != nil {
		return err
	}
	d.HostID = hostID
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO devices (id, tenant_id, box_id, host_id, platform, os_version, model, ssh_public_key, box_port, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'starting')`,
		d.ID, d.TenantID, d.BoxID, hostID, d.Platform, d.OSVersion, d.Model, d.SSHPublicKey, d.BoxPort); err != nil {
		return err
	}
	return tx.Commit()
}

// claimBuildSlot provisions an iOS build-only lease: it locks the online iOS hosts that take such leases, counts the build leases holding
// slots on each, and picks the one with the most free. The in-use count is not stored: every claim locks the host row first, so only one
// counts at a time per host and the next sees the previous after it commits. Releases don't lock the host (they only lower the count), so
// a late count at worst under-provisions by one. Phone slots (slots_used) are untouched.
func (s *Store) claimBuildSlot(ctx context.Context, d *Device) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	type candidate struct {
		hostID string
		total  int
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT host_id, build_slots_total FROM device_hosts
		WHERE state = 'ready' AND build_slots_total > 0 AND 'ios' = ANY(string_to_array(platforms, ','))
		ORDER BY host_id FOR UPDATE`)
	if err != nil {
		return err
	}
	var hosts []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.hostID, &c.total); err != nil {
			rows.Close()
			return err
		}
		hosts = append(hosts, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	best, bestFree, used := "", 0, 0
	for _, h := range hosts {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM devices WHERE host_id = $1 AND kind = 'build' AND status IN `+deviceSlotStatuses, h.hostID).Scan(&n); err != nil {
			return err
		}
		used += n
		if free := h.total - n; free > bestFree {
			best, bestFree = h.hostID, free
		}
	}
	if best == "" {
		return noBuildCapacity(ctx, tx, used)
	}
	d.HostID, d.Kind, d.Platform = best, DeviceKindBuild, PlatformIOS
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO devices (id, tenant_id, box_id, host_id, kind, platform, ssh_public_key, status)
		VALUES ($1, $2, $3, $4, 'build', 'ios', $5, 'starting')`,
		d.ID, d.TenantID, d.BoxID, best, d.SSHPublicKey); err != nil {
		return err
	}
	return tx.Commit()
}

// errBuildSlotsFull: hosts taking build-only leases are online but all slots are in use. AttachIOSBuild waits and retries on it; other reasons (no host, offline) don't wait.
type errBuildSlotsFull struct{ used int }

func (e *errBuildSlotsFull) Error() string {
	return fmt.Sprintf("%s: all %d iOS build slots are in use (iPhone simulators are counted apart); a build lease frees when its box releases it, stops, or leaves it unused for %s",
		ErrNoDeviceCapacity, e.used, humanDuration(buildLeaseIdleRelease))
}

func (e *errBuildSlotsFull) Unwrap() error { return ErrNoDeviceCapacity }

// noBuildCapacity finds why no build-only lease could be provisioned: no host takes them, the hosts are offline, or all slots are full.
func noBuildCapacity(ctx context.Context, tx *sql.Tx, used int) error {
	var hosts, ready int
	var lastHeartbeat sql.NullTime
	err := tx.QueryRowContext(ctx, `
		SELECT count(*), count(*) FILTER (WHERE state = 'ready'), max(last_heartbeat_at)
		FROM device_hosts WHERE build_slots_total > 0 AND 'ios' = ANY(string_to_array(platforms, ','))`).
		Scan(&hosts, &ready, &lastHeartbeat)
	if err != nil {
		return err
	}
	switch {
	case hosts == 0:
		return fmt.Errorf("%w: no iOS device host takes build-only leases yet; attach an iPhone simulator (platform ios without buildOnly) and build on its Mac", ErrNoDeviceCapacity)
	case ready == 0:
		last := "never"
		if lastHeartbeat.Valid {
			last = lastHeartbeat.Time.UTC().Format(time.RFC3339)
		}
		return fmt.Errorf("%w: the iOS device host is offline (last heartbeat %s); try again later", ErrNoDeviceCapacity, last)
	default:
		return &errBuildSlotsFull{used: used}
	}
}

// noDeviceCapacity finds why no device could be provisioned: no host for this platform, the host is offline, or all slots are full.
func noDeviceCapacity(ctx context.Context, tx *sql.Tx, platform string) error {
	var hosts, ready, asleep, slotsTotal int
	var lastHeartbeat sql.NullTime
	err := tx.QueryRowContext(ctx, `
		SELECT count(*), count(*) FILTER (WHERE state = 'ready'), count(*) FILTER (WHERE state IN ('stopped', 'waking')),
			COALESCE(sum(slots_total) FILTER (WHERE state = 'ready'), 0), max(last_heartbeat_at)
		FROM device_hosts WHERE $1 = ANY(string_to_array(platforms, ','))`, platform).
		Scan(&hosts, &ready, &asleep, &slotsTotal, &lastHeartbeat)
	if err != nil {
		return err
	}
	switch {
	case asleep > 0:
		// A host is stopped (or starting): waking it is more useful than reporting "offline" or "full"; AttachDevice waits for its check-in and retries.
		return &deviceHostAsleepError{platform: platform}
	case hosts == 0:
		return fmt.Errorf("%w: no device host serves %s", ErrNoDeviceCapacity, platform)
	case ready == 0:
		last := "never"
		if lastHeartbeat.Valid {
			last = lastHeartbeat.Time.UTC().Format(time.RFC3339)
		}
		return fmt.Errorf("%w: the %s device host is offline (last heartbeat %s); try again later", ErrNoDeviceCapacity, platform, last)
	default:
		return fmt.Errorf("%w: all %d %s device slots are in use; try again later or release a device with sandbox_device release", ErrNoDeviceCapacity, slotsTotal, platform)
	}
}

func (s *Store) GetDevice(ctx context.Context, id string) (*Device, error) {
	return scanDevice(s.db.QueryRowContext(ctx, `SELECT `+deviceCols+` FROM devices WHERE id = $1`, id))
}

// ListDevicesForBox returns the box's running phones (starting, ready, freezing, thawing): while any exist the box is not frozen. Frozen ones are excluded.
// The ListXxxDevicesForBox functions only look at phones (kind phone): handoff, freezing, the takeover screen and phone replacement all concern phones;
// build-only leases are listed by ListBuildLeasesForBox and don't keep a box from freezing (they are released when idle, see ReleaseIdleBuildLeases).
func (s *Store) ListDevicesForBox(ctx context.Context, boxID string) ([]*Device, error) {
	return s.listDevices(ctx, `WHERE box_id = $1 AND kind = 'phone' AND status IN ('starting', 'ready', 'freezing', 'thawing') ORDER BY created_at`, boxID)
}

// ListOpenDevicesForBox returns the box's unreturned phones, frozen ones included: these count toward the limit, determine box-side ports, are listed to the agent, and are returned when the box ends.
func (s *Store) ListOpenDevicesForBox(ctx context.Context, boxID string) ([]*Device, error) {
	return s.listDevices(ctx, `WHERE box_id = $1 AND kind = 'phone' AND status IN `+deviceOpenStatuses+` ORDER BY created_at`, boxID)
}

// ListFailedDevicesForBox returns the box's phones that failed after since (emulator crash, host lost, freeze failed...):
// they are no longer open, but sandbox_device list still shows them with the reason so the agent knows why they disappeared.
func (s *Store) ListFailedDevicesForBox(ctx context.Context, boxID string, since time.Time) ([]*Device, error) {
	return s.listDevices(ctx, `WHERE box_id = $1 AND kind = 'phone' AND status = 'failed' AND updated_at > $2 ORDER BY created_at`, boxID, since)
}

// ListFrozenDevicesForBox returns the box's frozen phones, which are brought back when the box resumes.
func (s *Store) ListFrozenDevicesForBox(ctx context.Context, boxID string) ([]*Device, error) {
	return s.listDevices(ctx, `WHERE box_id = $1 AND kind = 'phone' AND status = 'frozen' ORDER BY created_at`, boxID)
}

// ListBuildLeasesForBox returns the box's unreturned build-only leases plus those that failed after failedSince (with reasons, for sandbox_device list).
func (s *Store) ListBuildLeasesForBox(ctx context.Context, boxID string, failedSince time.Time) ([]*Device, error) {
	return s.listDevices(ctx, `WHERE box_id = $1 AND kind = 'build'
		AND (status IN `+deviceOpenStatuses+` OR (status = 'failed' AND updated_at > $2)) ORDER BY created_at`, boxID, failedSince)
}

// ListReadyBuildLeases returns all ready build-only leases; the reap loop releases them by the idle seconds deviced reports (ReleaseIdleBuildLeases).
func (s *Store) ListReadyBuildLeases(ctx context.Context) ([]*Device, error) {
	return s.listDevices(ctx, `WHERE kind = 'build' AND status = 'ready' ORDER BY created_at`)
}

// BuildLeasesPerHost returns the number of slot-holding build-only leases per host; hosts with none are absent.
func (s *Store) BuildLeasesPerHost(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT host_id, count(*) FROM devices WHERE kind = 'build' AND status IN `+deviceSlotStatuses+` GROUP BY host_id`)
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

func (s *Store) listDevices(ctx context.Context, where string, args ...any) ([]*Device, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+deviceCols+` FROM devices `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SetDeviceSerial sets serial to the name adb sees inside the box (after a successful attach).
func (s *Store) SetDeviceSerial(ctx context.Context, id, serial string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE devices SET serial = $2, updated_at = now() WHERE id = $1`, id, serial)
	return err
}

// MarkDeviceReady records what deviced reports once the emulator is up (or thawed): serial, version, model, and the port and user the box connects with.
// ready_at is also where billing starts, so boot time isn't billed, as with boxes; on thaw the meter jumps to now (the frozen and thawing time is not billed).
func (s *Store) MarkDeviceReady(ctx context.Context, id, serial, osVersion, model, sshUser string, port int) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE devices SET status = 'ready', serial = $2, os_version = $3, model = $4, ssh_user = $5, device_port = $6,
			ready_at = COALESCE(ready_at, now()), frozen_at = NULL, used_at = now(), wanted_at = NULL,
			metered_until = CASE WHEN status = 'thawing' THEN now() ELSE metered_until END, updated_at = now()
		WHERE id = $1 AND status IN ('starting', 'thawing')`, id, serial, osVersion, model, sshUser, port)
	return oneRow(res, err)
}

// MarkDeviceFreezing marks the moment control decides to freeze this device: deviced acts when it picks up freeze on its next round, and until frozen it still holds a slot and is billed.
// Only phones can be frozen; build-only leases have nothing to freeze (ErrNotFound) and are released when idle.
func (s *Store) MarkDeviceFreezing(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE devices SET status = 'freezing', updated_at = now() WHERE id = $1 AND status = 'ready' AND kind = 'phone'`, id)
	return oneRow(res, err)
}

// DeviceFreezeMeter meters the device up to frozen_at inside the transaction that marks it frozen (usage.Meter.MeterDeviceUntilFrozen).
type DeviceFreezeMeter func(ctx context.Context, tx *sql.Tx, deviceID string) error

// MarkDeviceFrozen handles deviced reporting the freeze done: status frozen, slot returned to the host, metered up to frozen_at, all in one transaction.
// The public key and port are cleared too: deviced revoked that key while freezing, and thawing uses a new one.
func (s *Store) MarkDeviceFrozen(ctx context.Context, id string, meter DeviceFreezeMeter) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var hostID string
	err = tx.QueryRowContext(ctx, `
		UPDATE devices SET status = 'frozen', frozen_at = now(), ssh_public_key = '', device_port = 0, updated_at = now()
		WHERE id = $1 AND status = 'freezing' AND kind = 'phone'
		RETURNING host_id`, id).Scan(&hostID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE device_hosts SET slots_used = GREATEST(slots_used - 1, 0), updated_at = now() WHERE host_id = $1`, hostID); err != nil {
		return err
	}
	if meter != nil {
		if err := meter(ctx, tx, id); err != nil {
			return fmt.Errorf("meter device %s until frozen: %w", id, err)
		}
	}
	return tx.Commit()
}

// ClaimDeviceThaw takes a slot on the frozen device's original host, installs this thaw's public key and sets thawing, in one transaction.
// The snapshot is only on that host's disk, so no other host can bring it back; if that host has no free slot or is offline it returns ErrNoDeviceCapacity and the device stays frozen.
// If it is no longer frozen (another request thawed it first, or it was released) it returns ErrNotFound.
// It also sets the reattach claim (attach_claimed_until): after deviced reports ready, boxd still has to attach; finishDeviceThaw releases the claim once attached or abandoned,
// and until then WakeState still counts the phone as thawing.
func (s *Store) ClaimDeviceThaw(ctx context.Context, id, publicKey string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var hostID, platform string
	err = tx.QueryRowContext(ctx, `SELECT host_id, platform FROM devices WHERE id = $1 AND status = 'frozen' FOR UPDATE`, id).Scan(&hostID, &platform)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	var used, total int
	var state string
	err = tx.QueryRowContext(ctx, `SELECT slots_used, slots_total, state FROM device_hosts WHERE host_id = $1 FOR UPDATE`, hostID).Scan(&used, &total, &state)
	if err != nil {
		return err
	}
	switch {
	case state == DeviceHostStopped || state == DeviceHostWaking:
		return &deviceHostAsleepError{platform: platform, hostID: hostID}
	case state != HostReady:
		return fmt.Errorf("%w: the %s device host holding this frozen device is %s; try again later", ErrNoDeviceCapacity, platform, state)
	case used >= total:
		return fmt.Errorf("%w: all %d %s device slots on the host holding this frozen device are in use; it resumes when one frees up", ErrNoDeviceCapacity, total, platform)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE device_hosts SET slots_used = slots_used + 1, updated_at = now() WHERE host_id = $1`, hostID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE devices SET status = 'thawing', ssh_public_key = $2, fail_reason = '', attach_claimed_until = now() + $3::interval, updated_at = now()
		WHERE id = $1`, id, publicKey, deviceAttachClaim.String()); err != nil {
		return err
	}
	return tx.Commit()
}

// ReleaseDeviceAttachClaim drops the reattach claim: boxd attached, or the thaw or attach failed (finishDeviceThaw cleans up).
func (s *Store) ReleaseDeviceAttachClaim(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE devices SET attach_claimed_until = NULL WHERE id = $1`, id)
	return err
}

// FailStuckDevices fails stuck transitions: deviced never finished a freeze (it doesn't know freeze, or failed without reporting),
// or never finished a thaw. Otherwise a box with a freezing device never freezes and a thawing one holds a slot forever. Returns the failed ids for logging.
func (s *Store) FailStuckDevices(ctx context.Context, freezingMax, thawingMax time.Duration) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, status FROM devices
		WHERE (status = 'freezing' AND updated_at < now() - $1::interval)
		   OR (status = 'thawing' AND updated_at < now() - $2::interval)`,
		fmt.Sprintf("%d seconds", int(freezingMax.Seconds())), fmt.Sprintf("%d seconds", int(thawingMax.Seconds())))
	if err != nil {
		return nil, err
	}
	type stuck struct{ id, status string }
	var list []stuck
	for rows.Next() {
		var x stuck
		if err := rows.Scan(&x.id, &x.status); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []string
	for _, x := range list {
		reason := "the device host did not finish freezing it; attach a new one"
		if x.status == DeviceThawing {
			reason = "the device host did not bring it back from frozen; attach a new one"
		}
		if err := s.finishDevice(ctx, x.id, DeviceFailed, reason); err != nil && !errors.Is(err, ErrNotFound) {
			return out, err
		}
		out = append(out, x.id)
	}
	return out, nil
}

func (s *Store) MarkDeviceFailed(ctx context.Context, id, reason string) error {
	return s.finishDevice(ctx, id, DeviceFailed, reason)
}

// ListDevicesOfEndedBoxes finds unreturned devices whose box has ended (terminated/interrupted).
func (s *Store) ListDevicesOfEndedBoxes(ctx context.Context) ([]*Device, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+deviceCols+` FROM devices
		WHERE status IN `+deviceOpenStatuses+`
		  AND box_id IN (SELECT id FROM boxes WHERE status IN ('terminated', 'interrupted'))
		ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListDevicesOfEndedBoxesForTenant is ListDevicesOfEndedBoxes for one tenant.
func (s *Store) ListDevicesOfEndedBoxesForTenant(ctx context.Context, tenantID string) ([]*Device, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+deviceCols+` FROM devices
		WHERE tenant_id = $1 AND status IN `+deviceOpenStatuses+`
		  AND box_id IN (SELECT id FROM boxes WHERE tenant_id = $1 AND status IN ('terminated', 'interrupted'))
		ORDER BY created_at`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ReleaseDevice releases the device and returns its slot to the host; both must happen in one transaction.
func (s *Store) ReleaseDevice(ctx context.Context, id string) error {
	return s.finishDevice(ctx, id, DeviceReleased, "")
}

func (s *Store) finishDevice(ctx context.Context, id, status, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var hostID, was, kind string
	err = tx.QueryRowContext(ctx, `SELECT host_id, status, kind FROM devices WHERE id = $1 AND status IN `+deviceOpenStatuses+` FOR UPDATE`, id).Scan(&hostID, &was, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	// Released while frozen (or thawing): frozen time is not billed, so the meter jumps to now.
	if _, err := tx.ExecContext(ctx, `
		UPDATE devices SET status = $2, fail_reason = $3, released_at = now(), updated_at = now(),
			metered_until = CASE WHEN status IN ('frozen', 'thawing') THEN now() ELSE metered_until END
		WHERE id = $1`, id, status, reason); err != nil {
		return err
	}
	// A frozen device already returned its slot, so don't decrement again; build-only leases hold no phone slot (their slots are counted, so updating this row frees it).
	if was != DeviceFrozen && kind == DeviceKindPhone {
		if _, err := tx.ExecContext(ctx, `
			UPDATE device_hosts SET slots_used = GREATEST(slots_used - 1, 0), updated_at = now() WHERE host_id = $1`, hostID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func oneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListDevicesOnHost returns the unreturned devices on this device host (frozen, snapshot-only ones included), for reconciling deviced's report.
func (s *Store) ListDevicesOnHost(ctx context.Context, hostID string) ([]*Device, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+deviceCols+` FROM devices
		WHERE host_id = $1 AND status IN `+deviceOpenStatuses+` ORDER BY created_at`, hostID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// InsertDeviceHost registers a device host; as with microVM hosts the token is signer.HostToken(hostID) and is not stored.
func (s *Store) InsertDeviceHost(ctx context.Context, hostID, kind string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO device_hosts (host_id, kind) VALUES ($1, $2)`, hostID, kind)
	return err
}

func (s *Store) SetDeviceHostState(ctx context.Context, hostID, state string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE device_hosts SET state = $2, updated_at = now() WHERE host_id = $1`, hostID, state)
	return err
}

// MarkStaleDeviceHostsGone marks device hosts whose heartbeat stopped too long ago as gone and fails all their devices.
// Without it a host whose deviced died stays ready, and control keeps provisioning devices onto a dead machine.
// Returns failed device ids for logging.
func (s *Store) MarkStaleDeviceHostsGone(ctx context.Context, deadline time.Duration) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// stopped and waking hosts send no heartbeats by design: the host pool stopped them, they are not lost, and their frozen phones must wait for them to come back.
	rows, err := tx.QueryContext(ctx, `
		UPDATE device_hosts SET state = 'gone', slots_used = 0, updated_at = now()
		WHERE state NOT IN ('gone', 'stopped', 'waking') AND last_heartbeat_at IS NOT NULL
		  AND last_heartbeat_at < now() - $1::interval
		RETURNING host_id`, fmt.Sprintf("%d seconds", int(deadline.Seconds())))
	if err != nil {
		return nil, err
	}
	var hostIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		hostIDs = append(hostIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(hostIDs) == 0 {
		return nil, tx.Commit()
	}
	deviceIDs, err := failDevicesOnHosts(ctx, tx, hostIDs, "device host heartbeat lost")
	if err != nil {
		return nil, err
	}
	return deviceIDs, tx.Commit()
}

// MarkDeviceHostGone retires a host (the machine no longer exists) and fails its unreturned devices, frozen ones included. Returns failed device ids for logging.
func (s *Store) MarkDeviceHostGone(ctx context.Context, hostID, reason string) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE device_hosts SET state = 'gone', slots_used = 0, updated_at = now() WHERE host_id = $1`, hostID); err != nil {
		return nil, err
	}
	deviceIDs, err := failDevicesOnHosts(ctx, tx, []string{hostID}, reason)
	if err != nil {
		return nil, err
	}
	return deviceIDs, tx.Commit()
}

// SleepDeviceHost marks the host stopped just before shutdown: it must still be ready, with no slot-holding phones and no phone activity within quiet (recent releases and freezes count).
// This row is the one ClaimDeviceSlot's SELECT ... FOR UPDATE locks, so a concurrent provision and shutdown can't both succeed. false means it can't be stopped now.
func (s *Store) SleepDeviceHost(ctx context.Context, hostID string, quiet time.Duration) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE device_hosts h SET state = 'stopped', updated_at = now()
		WHERE h.host_id = $1 AND h.state = 'ready' AND h.slots_used = 0
		  AND NOT EXISTS (SELECT 1 FROM devices d WHERE d.host_id = h.host_id
		      AND (d.status IN `+deviceSlotStatuses+` OR d.updated_at > now() - $2::interval))`,
		hostID, fmt.Sprintf("%d seconds", int(quiet.Seconds())))
	if err := oneRow(res, err); err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// SetDeviceHostStateIf changes the host to to only if it is currently from, and reports whether it did: claiming stopped→waking (only the winner calls EC2),
// reverting after a failed start or stop, and returning to stopped after a start that never checked in must not overwrite a concurrent transition.
func (s *Store) SetDeviceHostStateIf(ctx context.Context, hostID, from, to string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE device_hosts SET state = $3, updated_at = now() WHERE host_id = $1 AND state = $2`, hostID, from, to)
	if err := oneRow(res, err); err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// TouchStoppedDeviceHost claims a host before the host pool stops it again: only if still stopped with updated_at == seen (if someone started it meanwhile, don't stop it).
func (s *Store) TouchStoppedDeviceHost(ctx context.Context, hostID string, seen time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE device_hosts SET updated_at = now() WHERE host_id = $1 AND state = 'stopped' AND updated_at = $2`, hostID, seen)
	if err := oneRow(res, err); err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// MarkDeviceHostStartFailed records that EC2 refused to start this host (e.g. no capacity). State is unchanged: a waking host stays waking, and waiting attaches keep waiting for the replacement the host pool launches.
func (s *Store) MarkDeviceHostStartFailed(ctx context.Context, hostID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE device_hosts SET start_failed_at = now() WHERE host_id = $1 AND state IN ('stopped', 'waking')`, hostID)
	return err
}

// ClearDeviceHostStartFailed clears the start-refused mark (this start succeeded).
func (s *Store) ClearDeviceHostStartFailed(ctx context.Context, hostID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE device_hosts SET start_failed_at = NULL WHERE host_id = $1`, hostID)
	return err
}

// WakeDeviceHost claims stopped→waking and reports whether it won (only the winner asks EC2 to start it).
func (s *Store) WakeDeviceHost(ctx context.Context, hostID string) (bool, error) {
	return s.updateDeviceHostIf(ctx, `UPDATE device_hosts SET state = 'waking', updated_at = now()
		WHERE host_id = $1 AND state = 'stopped'`, hostID)
}

// updateDeviceHostIf runs a conditional UPDATE and reports whether it changed a row.
func (s *Store) updateDeviceHostIf(ctx context.Context, q string, args ...any) (bool, error) {
	res, err := s.db.ExecContext(ctx, q, args...)
	if err := oneRow(res, err); err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// RetireStoppedDeviceHost marks a stopped host with no phones at all (not even frozen) as gone and reports whether it did.
// Condition and mark are one statement: a concurrent wake (waking) or a phone frozen onto it prevents retiring.
func (s *Store) RetireStoppedDeviceHost(ctx context.Context, hostID string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE device_hosts h SET state = 'gone', slots_used = 0, updated_at = now()
		WHERE h.host_id = $1 AND h.state = 'stopped'
		  AND NOT EXISTS (SELECT 1 FROM devices d WHERE d.host_id = h.host_id AND d.status IN `+deviceOpenStatuses+`)`, hostID)
	if err := oneRow(res, err); err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// OpenDevicesPerHost returns the number of unreturned phones per host (frozen included); hosts with none are absent.
func (s *Store) OpenDevicesPerHost(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT host_id, count(*) FROM devices WHERE status IN `+deviceOpenStatuses+` GROUP BY host_id`)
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

// DeleteDeviceHost deletes a host that never launched (the host pool registers before launching; used when EC2 failed): it has no phones, and keeping it would just leave a gone row.
func (s *Store) DeleteDeviceHost(ctx context.Context, hostID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM device_hosts WHERE host_id = $1 AND state = 'booting'
		AND NOT EXISTS (SELECT 1 FROM devices d WHERE d.host_id = device_hosts.host_id)`, hostID)
	return err
}

// AsleepDeviceHosts returns this platform's stopped or waking hosts.
func (s *Store) AsleepDeviceHosts(ctx context.Context, platform string) ([]*DeviceHost, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+deviceHostCols+` FROM device_hosts
		WHERE state IN ('stopped', 'waking') AND $1 = ANY(string_to_array(platforms, ',')) ORDER BY created_at`, platform)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*DeviceHost
	for rows.Next() {
		h, err := scanDeviceHost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// failDevicesOnHosts marks the unreturned devices on these hosts (frozen included) failed and returns their ids. Frozen ones have their meter jump to now.
func failDevicesOnHosts(ctx context.Context, tx *sql.Tx, hostIDs []string, reason string) ([]string, error) {
	devRows, err := tx.QueryContext(ctx, `
		UPDATE devices SET status = 'failed', fail_reason = $2, released_at = now(), updated_at = now(),
			metered_until = CASE WHEN status IN ('frozen', 'thawing') THEN now() ELSE metered_until END
		WHERE host_id = ANY($1) AND status IN `+deviceOpenStatuses+`
		RETURNING id`, pq.Array(hostIDs), reason)
	if err != nil {
		return nil, err
	}
	var deviceIDs []string
	for devRows.Next() {
		var id string
		if err := devRows.Scan(&id); err != nil {
			devRows.Close()
			return nil, err
		}
		deviceIDs = append(deviceIDs, id)
	}
	devRows.Close()
	return deviceIDs, devRows.Err()
}

// MarkDeviceWanted records that the box wants this frozen (or freezing, or thawing) phone; an existing mark keeps its original time, so requests queue in order.
func (s *Store) MarkDeviceWanted(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE devices SET wanted_at = COALESCE(wanted_at, now()), updated_at = now()
		WHERE id = $1 AND kind = 'phone' AND status IN ('freezing', 'frozen', 'thawing')`, id)
	return oneRow(res, err)
}

// MarkBoxPhonesWanted marks all of the box's frozen (or freezing) iPhones as wanted (someone wants to see the screen); returns how many.
func (s *Store) MarkBoxPhonesWanted(ctx context.Context, boxID string) (int, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE devices SET wanted_at = COALESCE(wanted_at, now()), updated_at = now()
		WHERE box_id = $1 AND kind = 'phone' AND platform = 'ios' AND status IN ('freezing', 'frozen')`, boxID)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// WantedAhead counts frozen phones on the same host that were wanted before this one.
func (s *Store) WantedAhead(ctx context.Context, id string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM devices o, devices d
		WHERE d.id = $1 AND d.wanted_at IS NOT NULL AND o.host_id = d.host_id AND o.id <> d.id
		  AND o.kind = 'phone' AND o.status = 'frozen' AND o.wanted_at < d.wanted_at`, id).Scan(&n)
	return n, err
}

// ListWantedDevices returns wanted phones that are still frozen, earliest first.
func (s *Store) ListWantedDevices(ctx context.Context) ([]*Device, error) {
	return s.listDevices(ctx, `WHERE kind = 'phone' AND status = 'frozen' AND wanted_at IS NOT NULL ORDER BY wanted_at, id`)
}

// DropStaleWants drops wanted marks older than ttl that were never fulfilled; returns how many.
func (s *Store) DropStaleWants(ctx context.Context, ttl time.Duration) (int, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE devices SET wanted_at = NULL, updated_at = now()
		WHERE wanted_at < now() - $1::bigint * interval '1 second'`, int64(ttl.Seconds()))
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// NoteDeviceUse records how many seconds boxd reports this phone idle: the last-used time only moves forward (a late heartbeat doesn't overwrite a newer one).
func (s *Store) NoteDeviceUse(ctx context.Context, boxID, id string, idleSec int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE devices SET used_at = GREATEST(used_at, now() - $3::bigint * interval '1 second')
		WHERE id = $1 AND box_id = $2 AND kind = 'phone' AND status = 'ready'`, id, boxID, int64(idleSec))
	return err
}

// NoteBoxPhonesUsed marks the box's ready iPhones as in use now: when the agent captures or records the box's screen, it is that phone.
func (s *Store) NoteBoxPhonesUsed(ctx context.Context, boxID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE devices SET used_at = now()
		WHERE box_id = $1 AND kind = 'phone' AND platform = 'ios' AND status = 'ready'`, boxID)
	return err
}

// ListUnusedPhones returns iPhones unused for longer than idle on awake boxes whose boxd wakes phones on its own (the ones ParkUnusedPhones freezes).
// Phones never reported are measured from when they became ready.
func (s *Store) ListUnusedPhones(ctx context.Context, idle time.Duration) ([]*Device, error) {
	return s.listDevices(ctx, `WHERE kind = 'phone' AND platform = 'ios' AND status = 'ready'
		AND COALESCE(used_at, ready_at, created_at) < now() - $1::bigint * interval '1 second'
		AND box_id IN (SELECT id FROM boxes WHERE status IN ('ready', 'takeover') AND $2 = ANY(boxd_features))
		ORDER BY created_at`, int64(idle.Seconds()), FeatureIOSPark)
}
