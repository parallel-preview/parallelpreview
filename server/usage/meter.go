package usage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/lib/pq"
)

// meter.go writes usage_events:
//   Box runtime    Every minute, for each box in ready, takeover or stopping, meter from metered_until (or
//                  ready_at) to the last whole minute and write one box_runtime_spot or box_runtime_on_demand event.
//                  quantity is minutes (may be fractional); cost and credits are multiplied by the slots the box takes
//                  (size; half a slot is 0.5). After a box is terminated or interrupted, a last event up to
//                  terminated_at is written, so the events add up to the time the box was usable. A box that never
//                  reached ready (claim or boot failed) has no ready_at and gets no events. When a microVM box is
//                  frozen, the freeze transaction writes an event up to frozen_at (MeterUntilFrozen); frozen time is
//                  not metered, and on leaving frozen (resume, stop, interrupt) the watermark jumps to that moment
//                  (boxes.Store state transitions).
//   Egress         Every 5 minutes, the cumulative outbound bytes minus egress_bytes_metered is written as box_egress.
//                  The cumulative value depends on placement: EC2 boxes sum CloudWatch NetworkOut from ready_at to now;
//                  microVM boxes have no ENI of their own and use egress_bytes_total, accumulated from the nft counters
//                  the host reports in heartbeats (bytes not yet metered when the box was stopped or frozen included).
//   Artifacts      Every hour, the bytes under each tenant's S3 prefix are written as one artifact_storage event
//                  (quantity in byte_hour, at on the hour). The bytes are kept in tenants.storage_bytes, and S3 is
//                  re-listed only for tenants whose prefix changed (StorageChanged).
//   Cold snapshots In the same round, each archived box gets one artifact_storage event for the size of its cold
//                  snapshot in S3 (boxes.cold_bytes), recorded on that box (box_id; whether credits are charged follows
//                  the trigger, as for runtime). Same rate: 25 credits per GB per month.
//   Egress IP      egress_ip is metered per account: the minutes during which the account has an egress: dedicated
//                  box running, counted once however many run at the same time (one IPv4).
//                  Each account has one watermark (egress_ip_meter.metered_until): in the transaction that meters a
//                  dedicated box's runtime span, only the part after the watermark is written as one egress_ip event
//                  (recorded on this box, not multiplied by slots), and the watermark moves to the end of the span.
//                  Frozen time is not metered. While the account's dedicated IP is on hold (included in the member's
//                  plan on the hosted service), the watermark still moves but nothing is recorded.
// (box_id, kind, at) is unique, so reruns don't duplicate. Rates computes cost_usd and credits; on insert the
// usage_events trigger (usage_events_charge_employee_only) decides whether credits are charged: boxes opened by
// staff accounts (boxes.employee) are charged; boxes opened for direct use are charged only when at is after
// direct_use_charge.charge_from (free before that); boxes opened for system work done on a member's behalf
// (boxes.system_work) and artifact storage get 0, with cost_usd still recorded.
// Every control task runs metering, and no span is metered twice: moving a watermark (metered_until,
// egress_bytes_metered) is a compare-and-set, and if the watermark no longer holds the value read (another task just
// metered it) the whole write is dropped; artifact storage allows one row per tenant per hour (unique index).
// Runtime is metered to the whole minute, so tasks in the same minute compute the same span and only one gets in;
// the number of events does not grow with the number of tasks.

const (
	RuntimeInterval = time.Minute
	EgressInterval  = 5 * time.Minute
	StorageInterval = time.Hour
)

type Event struct {
	TenantID string
	BoxID    string
	Kind     string
	Quantity float64
	Unit     string
	CostUSD  float64
	Credits  float64
	At       time.Time
}

// RuntimeMinutes returns a runtime span in minutes (six decimal places); it returns false when there is no positive span.
func RuntimeMinutes(from, to time.Time) (float64, bool) {
	minutes := to.Sub(from).Minutes()
	if minutes <= 0 {
		return 0, false
	}
	return math.Round(minutes*1e6) / 1e6, true
}

// EgressSource returns the bytes an instance sent over a period; production uses CloudWatch NetworkOut.
type EgressSource interface {
	NetworkOutBytes(ctx context.Context, instanceID string, from, to time.Time) (int64, error)
}

// StorageSource returns the total bytes under a prefix; production uses S3 ListObjectsV2.
type StorageSource interface {
	SizeUnder(ctx context.Context, prefix string) (int64, error)
}

type Meter struct {
	db      *sql.DB
	rates   Rates
	egress  EgressSource
	storage StorageSource
	now     func() time.Time
}

func NewMeter(db *sql.DB, rates Rates, egress EgressSource, storage StorageSource) *Meter {
	return &Meter{db: db, rates: rates, egress: egress, storage: storage, now: time.Now}
}

func (m *Meter) Run(ctx context.Context) {
	runtime := time.NewTicker(RuntimeInterval)
	egress := time.NewTicker(EgressInterval)
	storage := time.NewTicker(StorageInterval)
	defer runtime.Stop()
	defer egress.Stop()
	defer storage.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-runtime.C:
			if err := m.MeterRuntime(ctx); err != nil {
				log.Printf("[usage] runtime: %v", err)
			}
			if err := m.MeterDevices(ctx); err != nil {
				log.Printf("[usage] devices: %v", err)
			}
		case <-egress.C:
			if err := m.MeterEgress(ctx); err != nil {
				log.Printf("[usage] egress: %v", err)
			}
			if err := m.MeterBurst(ctx); err != nil {
				log.Printf("[usage] burst: %v", err)
			}
		case <-storage.C:
			if err := m.MeterStorage(ctx); err != nil {
				log.Printf("[usage] storage: %v", err)
			}
			if err := m.MeterColdSnapshots(ctx); err != nil {
				log.Printf("[usage] cold snapshots: %v", err)
			}
		}
	}
}

// event turns a quantity into money and credits with Rates and builds one event.
func (m *Meter) event(ctx context.Context, tenantID, boxID, kind string, quantity float64, at time.Time) (Event, error) {
	unit := UnitFor(kind)
	if unit == "" {
		// A kind without a unit hits the CHECK on insert into usage_events, and the metering loop would retry every
		// minute forever. Better to name the missing kind right here.
		return Event{}, fmt.Errorf("usage kind %q has no unit; add it to UnitFor", kind)
	}
	cost, credits, err := m.rates.Cost(ctx, kind, quantity)
	if err != nil {
		return Event{}, err
	}
	return Event{TenantID: tenantID, BoxID: boxID, Kind: kind, Quantity: quantity, Unit: unit, CostUSD: cost, Credits: credits, At: at.UTC()}, nil
}

// insert writes one event. Box events are unique on (box_id, kind, at); the only tenant-level events control writes
// are artifact storage, unique on (tenant_id, at).
func (m *Meter) insert(ctx context.Context, tx *sql.Tx, e Event) error {
	var err error
	if e.BoxID != "" {
		_, err = tx.ExecContext(ctx, `INSERT INTO usage_events (tenant_id, box_id, kind, quantity, unit, cost_usd, credits, at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT (box_id, kind, at) WHERE box_id IS NOT NULL DO NOTHING`,
			e.TenantID, e.BoxID, e.Kind, e.Quantity, e.Unit, e.CostUSD, e.Credits, e.At)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO usage_events (tenant_id, kind, quantity, unit, cost_usd, credits, at)
			VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (tenant_id, at) WHERE kind = 'artifact_storage' AND box_id IS NULL DO NOTHING`,
			e.TenantID, e.Kind, e.Quantity, e.Unit, e.CostUSD, e.Credits, e.At)
	}
	return err
}

// write moves a watermark and writes the event in one transaction. advance is the watermark's compare-and-set;
// false means another task already moved it (this span is metered), so the whole write is dropped. A nil advance
// means there is no watermark (artifact storage relies on the unique index). then runs next in the same
// transaction (the egress IP for a runtime span).
func (m *Meter) write(ctx context.Context, e Event, advance func(tx *sql.Tx) (bool, error), then ...func(tx *sql.Tx) error) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if advance != nil {
		moved, err := advance(tx)
		if err != nil || !moved {
			return err
		}
	}
	if err := m.insert(ctx, tx, e); err != nil {
		return err
	}
	for _, f := range then {
		if err := f(tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// advanced turns the result of a compare-and-set UPDATE into whether this write moved the watermark.
func advanced(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

type runtimeRow struct {
	id, tenant, lifecycle, placement, status, egress, egressID string
	size                                                       float64 // slots (boxes.size is numeric; half a slot is 0.5)
	readyAt                                                    time.Time
	meteredUntil, terminatedAt                                 sql.NullTime
}

// MeterRuntime meters each box that reached ready up to the last whole minute, or to when it ended. Spans are
// metered in order of their start, earliest first: that way the egress_ip watermark of an account with several
// dedicated-egress boxes covers exactly the union of their spans in one round (if a later-starting span went
// first, the part of an earlier span before the watermark would be lost).
func (m *Meter) MeterRuntime(ctx context.Context) error {
	list, err := m.runtimeRows(ctx)
	if err != nil {
		return err
	}
	now := m.now()
	var errs []error
	for _, r := range list {
		if err := m.meterRuntime(ctx, r, now); err != nil {
			errs = append(errs, fmt.Errorf("box %s: %w", r.id, err))
		}
	}
	return errors.Join(errs...)
}

func (m *Meter) runtimeRows(ctx context.Context) ([]runtimeRow, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT id, tenant_id, lifecycle, placement_kind, status, egress, size, ready_at, metered_until, terminated_at,egress_id FROM boxes
		WHERE tenant_id IS NOT NULL AND ready_at IS NOT NULL AND (
			status IN ('ready', 'takeover', 'stopping')
			OR (status IN ('terminated', 'interrupted') AND terminated_at IS NOT NULL AND (metered_until IS NULL OR metered_until < terminated_at))
		) ORDER BY COALESCE(metered_until, ready_at), id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []runtimeRow
	for rows.Next() {
		var r runtimeRow
		if err := rows.Scan(&r.id, &r.tenant, &r.lifecycle, &r.placement, &r.status, &r.egress, &r.size, &r.readyAt, &r.meteredUntil, &r.terminatedAt, &r.egressID); err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	return list, rows.Err()
}

// from is where this box's unmetered span starts: the watermark, or ready_at if never metered.
func (r runtimeRow) from() time.Time {
	if r.meteredUntil.Valid {
		return r.meteredUntil.Time
	}
	return r.readyAt
}

// runtimeEvent turns the box's runtime span [from, to] into one event; it returns false when there is no positive span.
func (m *Meter) runtimeEvent(ctx context.Context, r runtimeRow, from, to time.Time) (Event, bool, error) {
	minutes, ok := RuntimeMinutes(from, to)
	if !ok {
		return Event{}, false, nil
	}
	e, err := m.event(ctx, r.tenant, r.id, RuntimeKind(r.lifecycle, r.placement), minutes, to)
	if err != nil {
		return Event{}, false, err
	}
	// quantity keeps how many minutes the box ran, and the money is multiplied by slots: a 4-slot box costs 4
	// slot-minutes per minute, a half slot costs half.
	if r.size > 0 && r.size != 1 {
		e.CostUSD *= r.size
		e.Credits *= r.size
	}
	return e, true, nil
}

// meterEgressIP writes this span's egress IP inside the transaction that meters the box's runtime [from, to] (boxes
// on the shared egress have none). egress_ip is per account: lock the account's watermark, write only the part
// after it as one egress_ip event (not multiplied by slots, recorded on this box, at = to), and move the watermark
// to to. When several dedicated boxes of one account run at once, each minute is recorded only for the box metered
// first; the part of a later box before the watermark is not recorded (better to under-record than double-record).
// While the account's dedicated IP is on hold (included in the member's plan on the hosted service, POST
// /internal/egress-ips/hold): if the hold is still on at the end of this span, nothing is recorded and the
// watermark still moves, and spans other boxes have yet to meter are not back-filled into the hold period.
func (m *Meter) meterEgressIP(ctx context.Context, tx *sql.Tx, r runtimeRow, from, to time.Time) error {
	egressID := r.egressID
	if egressID == "" {
		egressID = "default"
	}
	if r.egress != "dedicated" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO egress_ip_meter (tenant_id,resource_id) VALUES ($1,$2) ON CONFLICT (tenant_id,resource_id) DO NOTHING`, r.tenant, egressID); err != nil {
		return err
	}
	var watermark sql.NullTime
	if err := tx.QueryRowContext(ctx, `SELECT metered_until FROM egress_ip_meter WHERE tenant_id = $1 AND resource_id=$2 FOR UPDATE`, r.tenant, egressID).Scan(&watermark); err != nil {
		return err
	}
	if watermark.Valid && !watermark.Time.Before(to) {
		return nil // the whole span is before the watermark: another box already metered these minutes
	}
	if _, err := tx.ExecContext(ctx, `UPDATE egress_ip_meter SET metered_until = $2 WHERE tenant_id = $1 AND resource_id=$3`, r.tenant, to, egressID); err != nil {
		return err
	}
	var held bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM egress_ips WHERE tenant_id = $1 AND resource_id=$3 AND released_at IS NULL AND hold_until >= $2)`,
		r.tenant, to, egressID).Scan(&held); err != nil {
		return err
	}
	if held {
		return nil
	}
	if watermark.Valid && watermark.Time.After(from) {
		from = watermark.Time
	}
	minutes, ok := RuntimeMinutes(from, to)
	if !ok {
		return nil
	}
	e, err := m.event(ctx, r.tenant, r.id, KindEgressIP, minutes, to)
	if err != nil {
		return err
	}
	return m.insert(ctx, tx, e)
}

// meterRuntime meters a box from the watermark it read up to to: a running box up to the whole minute before now,
// a finished box up to terminated_at.
func (m *Meter) meterRuntime(ctx context.Context, r runtimeRow, now time.Time) error {
	to := now.Truncate(RuntimeInterval)
	if r.terminatedAt.Valid && (r.status == "terminated" || r.status == "interrupted") {
		to = r.terminatedAt.Time
	}
	from := r.from()
	e, ok, err := m.runtimeEvent(ctx, r, from, to)
	if err != nil || !ok {
		return err
	}
	return m.write(ctx, e, func(tx *sql.Tx) (bool, error) {
		return advanced(tx.ExecContext(ctx, `UPDATE boxes SET metered_until = $2 WHERE id = $1 AND metered_until IS NOT DISTINCT FROM $3`,
			r.id, to, r.meteredUntil))
	}, func(tx *sql.Tx) error {
		return m.meterEgressIP(ctx, tx, r, from, to)
	})
}

// MeterUntilFrozen runs in the transaction that moves a box to frozen (boxes.Store.Freeze: the row is locked and
// frozen_at written). It writes one event from the watermark to frozen_at and moves the watermark to frozen_at.
// Frozen time is not metered: on leaving frozen (resume, stop, interrupt) the watermark jumps to that moment, so
// a span not metered at freeze time can never be metered. Another task metering with a watermark read before the
// freeze fails its compare-and-set, so no span is metered twice.
func (m *Meter) MeterUntilFrozen(ctx context.Context, tx *sql.Tx, boxID string) error {
	var r runtimeRow
	var frozenAt time.Time
	if err := tx.QueryRowContext(ctx, `SELECT id, tenant_id, lifecycle, placement_kind, status, egress, size, ready_at, metered_until, frozen_at FROM boxes WHERE id = $1`, boxID).
		Scan(&r.id, &r.tenant, &r.lifecycle, &r.placement, &r.status, &r.egress, &r.size, &r.readyAt, &r.meteredUntil, &frozenAt); err != nil {
		return err
	}
	from := r.from()
	e, ok, err := m.runtimeEvent(ctx, r, from, frozenAt)
	if err != nil || !ok {
		return err
	}
	if err := m.insert(ctx, tx, e); err != nil {
		return err
	}
	if err := m.meterEgressIP(ctx, tx, r, from, frozenAt); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE boxes SET metered_until = $2 WHERE id = $1`, boxID, frozenAt)
	return err
}

// MeterEgress writes the part of each box's cumulative outbound bytes above the watermark (egress_bytes_metered) as box_egress.
func (m *Meter) MeterEgress(ctx context.Context) error {
	var errs []error
	if m.egress != nil {
		errs = append(errs, m.meterEC2Egress(ctx))
	}
	errs = append(errs, m.meterMicroVMEgress(ctx))
	return errors.Join(errs...)
}

// meterEC2Egress: an EC2 box's cumulative value is CloudWatch NetworkOut (bytes the instance sent from ready_at to now).
func (m *Meter) meterEC2Egress(ctx context.Context) error {
	rows, err := m.db.QueryContext(ctx, `SELECT id, tenant_id, instance_id, ready_at, egress_bytes_metered FROM boxes
		WHERE tenant_id IS NOT NULL AND ready_at IS NOT NULL AND instance_id <> '' AND placement_kind = 'ec2' AND status IN ('ready', 'takeover', 'stopping')`)
	if err != nil {
		return err
	}
	type row struct {
		id, tenant, instance string
		readyAt              time.Time
		metered              int64
	}
	var list []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.tenant, &r.instance, &r.readyAt, &r.metered); err != nil {
			rows.Close()
			return err
		}
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	now := m.now()
	var errs []error
	for _, r := range list {
		total, err := m.egress.NetworkOutBytes(ctx, r.instance, r.readyAt, now)
		if err != nil {
			errs = append(errs, fmt.Errorf("box %s: %w", r.id, err))
			continue
		}
		if err := m.writeEgress(ctx, r.tenant, r.id, total, r.metered, now); err != nil {
			errs = append(errs, fmt.Errorf("box %s: %w", r.id, err))
		}
	}
	return errors.Join(errs...)
}

// meterMicroVMEgress: a microVM box's cumulative value is egress_bytes_total, accumulated from each host heartbeat
// (boxes.RecordEgressCounters). State is ignored: whatever the last report before a freeze or stop added that is not
// yet metered must still be written; the cumulative value stops changing afterwards, so the difference is written once.
func (m *Meter) meterMicroVMEgress(ctx context.Context) error {
	rows, err := m.db.QueryContext(ctx, `SELECT id, tenant_id, egress_bytes_total, egress_bytes_metered FROM boxes
		WHERE tenant_id IS NOT NULL AND ready_at IS NOT NULL AND placement_kind = 'microvm' AND egress_bytes_total > egress_bytes_metered`)
	if err != nil {
		return err
	}
	type row struct {
		id, tenant     string
		total, metered int64
	}
	var list []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.tenant, &r.total, &r.metered); err != nil {
			rows.Close()
			return err
		}
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	now := m.now()
	var errs []error
	for _, r := range list {
		if err := m.writeEgress(ctx, r.tenant, r.id, r.total, r.metered, now); err != nil {
			errs = append(errs, fmt.Errorf("box %s: %w", r.id, err))
		}
	}
	return errors.Join(errs...)
}

// MeterBurst meters the extra slots a box used when it scaled up automatically: the part of burst_slot_ms_total
// (accumulated from host heartbeats by boxes.RecordBurstCounters, in slot-milliseconds) above the watermark, recorded
// as one event at the box runtime rate (quantity in slot-minutes, not multiplied by slots again). Like
// meterMicroVMEgress, state is ignored and the difference is written once.
func (m *Meter) MeterBurst(ctx context.Context) error {
	rows, err := m.db.QueryContext(ctx, `SELECT id, tenant_id, burst_slot_ms_total, burst_slot_ms_metered FROM boxes
		WHERE tenant_id IS NOT NULL AND ready_at IS NOT NULL AND placement_kind = 'microvm' AND burst_slot_ms_total > burst_slot_ms_metered`)
	if err != nil {
		return err
	}
	type row struct {
		id, tenant     string
		total, metered int64
	}
	var list []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.tenant, &r.total, &r.metered); err != nil {
			rows.Close()
			return err
		}
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	now := m.now()
	var errs []error
	for _, r := range list {
		e, err := m.event(ctx, r.tenant, r.id, KindBoxRuntimeMicroVM, float64(r.total-r.metered)/60000, now)
		if err == nil {
			err = m.write(ctx, e, func(tx *sql.Tx) (bool, error) {
				return advanced(tx.ExecContext(ctx, `UPDATE boxes SET burst_slot_ms_metered = $2 WHERE id = $1 AND burst_slot_ms_metered = $3`, r.id, r.total, r.metered))
			})
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("box %s: %w", r.id, err))
		}
	}
	return errors.Join(errs...)
}

// writeEgress writes the cumulative value's excess over the watermark as one box_egress event, moving the watermark
// from metered to that value in the same transaction.
func (m *Meter) writeEgress(ctx context.Context, tenant, boxID string, total, metered int64, at time.Time) error {
	delta := total - metered
	if delta <= 0 {
		return nil
	}
	e, err := m.event(ctx, tenant, boxID, KindBoxEgress, float64(delta), at)
	if err != nil {
		return err
	}
	return m.write(ctx, e, func(tx *sql.Tx) (bool, error) {
		return advanced(tx.ExecContext(ctx, `UPDATE boxes SET egress_bytes_metered = $2 WHERE id = $1 AND egress_bytes_metered = $3`, boxID, total, metered))
	})
}

// MarkStorageChanged records that these accounts' stored bytes (under tenants/<account>/) may change from now
// until within from now (0 for a write or delete; an issued upload URL's lifetime), so MeterStorage re-lists them
// in the next round. Time comes from the database clock, the same clock measureChangedStorage compares against.
func MarkStorageChanged(ctx context.Context, db *sql.DB, within time.Duration, tenantIDs ...string) error {
	_, err := db.ExecContext(ctx, `UPDATE tenants SET storage_changed_until = GREATEST(storage_changed_until, now() + $2::interval) WHERE id = ANY($1)`,
		pq.Array(tenantIDs), within.String())
	return err
}

// StorageChanged is called by control's S3Artifacts when it writes, deletes or issues an upload URL under
// tenants/<account>/ (within is the URL's lifetime). A failure only logs; it does not block that write.
func (m *Meter) StorageChanged(ctx context.Context, tenantID string, within time.Duration) {
	if err := MarkStorageChanged(ctx, m.db, within, tenantID); err != nil {
		log.Printf("[usage] tenant %s storage changed: %v", tenantID, err)
	}
}

// MeterStorage writes the bytes each account holds under tenants/<account>/ this hour (artifact_storage, at on the
// hour), from tenants.storage_bytes. S3 is re-listed first only for accounts whose stored bytes may have changed
// (StorageChanged); accounts already written this hour are skipped.
func (m *Meter) MeterStorage(ctx context.Context) error {
	if m.storage == nil {
		return nil
	}
	errs := m.measureChangedStorage(ctx)
	at := m.now().UTC().Truncate(time.Hour)
	rows, err := m.db.QueryContext(ctx, `SELECT t.id, t.storage_bytes FROM tenants t WHERE t.storage_bytes > 0
		AND NOT EXISTS (SELECT 1 FROM usage_events ue WHERE ue.tenant_id = t.id AND ue.kind = 'artifact_storage' AND ue.box_id IS NULL AND ue.at = $1)`, at)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	type held struct {
		tenant string
		bytes  int64
	}
	var list []held
	for rows.Next() {
		var h held
		if err := rows.Scan(&h.tenant, &h.bytes); err != nil {
			rows.Close()
			return errors.Join(append(errs, err)...)
		}
		list = append(list, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, h := range list {
		e, err := m.event(ctx, h.tenant, "", KindArtifactStorage, float64(h.bytes), at)
		if err != nil {
			errs = append(errs, fmt.Errorf("tenant %s: %w", h.tenant, err))
			continue
		}
		if err := m.write(ctx, e, nil); err != nil {
			errs = append(errs, fmt.Errorf("tenant %s: %w", h.tenant, err))
		}
	}
	return errors.Join(errs...)
}

// storageRemeasureGap: the minimum time between two S3 listings of the same account. An account with an unexpired
// upload URL must be re-listed every round (there's no telling when the upload finishes), and the metering rounds
// of several control servers are staggered, so it is listed only once per round.
const storageRemeasureGap = StorageInterval / 2

// measureChangedStorage re-lists accounts whose stored bytes may have changed (their last listing started no later
// than storage_changed_until) and accounts never measured, and writes back storage_bytes. Before listing it sets
// storage_measured_at to now to claim the account, so another control task won't list it again in the same round;
// changes made while listing are picked up next round.
func (m *Meter) measureChangedStorage(ctx context.Context) []error {
	rows, err := m.db.QueryContext(ctx, `SELECT id FROM tenants
		WHERE storage_measured_at IS NULL OR (storage_measured_at <= storage_changed_until AND storage_measured_at <= now() - $1::interval)`,
		storageRemeasureGap.String())
	if err != nil {
		return []error{err}
	}
	var tenants []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return []error{err}
		}
		tenants = append(tenants, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return []error{err}
	}
	var errs []error
	for _, t := range tenants {
		var started time.Time
		err := m.db.QueryRowContext(ctx, `UPDATE tenants SET storage_measured_at = now() WHERE id = $1
			AND (storage_measured_at IS NULL OR (storage_measured_at <= storage_changed_until AND storage_measured_at <= now() - $2::interval))
			RETURNING storage_measured_at`, t, storageRemeasureGap.String()).Scan(&started)
		if errors.Is(err, sql.ErrNoRows) {
			continue // another control task just claimed it
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("tenant %s: %w", t, err))
			continue
		}
		size, err := m.storage.SizeUnder(ctx, "tenants/"+t+"/")
		if err != nil {
			// measurement failed: release the claim and list again next round
			if _, rerr := m.db.ExecContext(ctx, `UPDATE tenants SET storage_measured_at = NULL WHERE id = $1 AND storage_measured_at = $2`, t, started); rerr != nil {
				log.Printf("[usage] tenant %s: release the storage measurement: %v", t, rerr)
			}
			errs = append(errs, fmt.Errorf("tenant %s: %w", t, err))
			continue
		}
		if _, err := m.db.ExecContext(ctx, `UPDATE tenants SET storage_bytes = $2 WHERE id = $1 AND storage_measured_at = $3`, t, size, started); err != nil {
			errs = append(errs, fmt.Errorf("tenant %s: %w", t, err))
		}
	}
	return errs
}

// CloudWatchEgress sums the bytes an instance sent using EC2 NetworkOut (Sum, one point per 5 minutes).
type CloudWatchEgress struct {
	client *cloudwatch.Client
}

func NewCloudWatchEgress(client *cloudwatch.Client) *CloudWatchEgress {
	return &CloudWatchEgress{client: client}
}

func (c *CloudWatchEgress) NetworkOutBytes(ctx context.Context, instanceID string, from, to time.Time) (int64, error) {
	var total float64
	var token *string
	for {
		out, err := c.client.GetMetricData(ctx, &cloudwatch.GetMetricDataInput{
			StartTime: aws.Time(from.Add(-5 * time.Minute)),
			EndTime:   aws.Time(to),
			NextToken: token,
			MetricDataQueries: []cwtypes.MetricDataQuery{{
				Id: aws.String("out"),
				MetricStat: &cwtypes.MetricStat{
					Metric: &cwtypes.Metric{
						Namespace:  aws.String("AWS/EC2"),
						MetricName: aws.String("NetworkOut"),
						Dimensions: []cwtypes.Dimension{{Name: aws.String("InstanceId"), Value: aws.String(instanceID)}},
					},
					Period: aws.Int32(300),
					Stat:   aws.String("Sum"),
				},
			}},
		})
		if err != nil {
			return 0, err
		}
		for _, r := range out.MetricDataResults {
			for _, v := range r.Values {
				total += v
			}
		}
		if out.NextToken == nil {
			return int64(total), nil
		}
		token = out.NextToken
	}
}

type deviceRow struct {
	id, tenant, box, platform, status string
	readyAt                           time.Time
	meteredUntil, releasedAt          sql.NullTime
}

// MeterDevices meters each emulator that reached ready up to the last whole minute, or to when it was reclaimed.
// As with boxes, billing starts at ready_at: the twenty-odd seconds of boot are our cost, not the tenant's.
// Frozen and thawing devices are not metered: at freeze MeterDeviceUntilFrozen has already metered up to
// frozen_at, and on thaw the watermark jumps to the moment the device is ready.
func (m *Meter) MeterDevices(ctx context.Context) error {
	rows, err := m.db.QueryContext(ctx, `SELECT id, tenant_id, box_id, platform, status, ready_at, metered_until, released_at FROM devices
		WHERE ready_at IS NOT NULL AND (
			status IN ('ready', 'freezing', 'releasing')
			OR (status IN ('released', 'failed') AND released_at IS NOT NULL AND (metered_until IS NULL OR metered_until < released_at))
		)`)
	if err != nil {
		return err
	}
	var list []deviceRow
	for rows.Next() {
		var r deviceRow
		if err := rows.Scan(&r.id, &r.tenant, &r.box, &r.platform, &r.status, &r.readyAt, &r.meteredUntil, &r.releasedAt); err != nil {
			rows.Close()
			return err
		}
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	now := m.now()
	var errs []error
	for _, r := range list {
		from := r.readyAt
		if r.meteredUntil.Valid {
			from = r.meteredUntil.Time
		}
		to := now.Truncate(RuntimeInterval)
		if r.releasedAt.Valid && (r.status == "released" || r.status == "failed") {
			to = r.releasedAt.Time
		}
		minutes, ok := RuntimeMinutes(from, to)
		if !ok {
			continue
		}
		e, err := m.event(ctx, r.tenant, r.box, deviceKind(r.platform), minutes, to)
		if err != nil {
			errs = append(errs, fmt.Errorf("device %s: %w", r.id, err))
			continue
		}
		if err := m.write(ctx, e, func(tx *sql.Tx) (bool, error) {
			return advanced(tx.ExecContext(ctx, `UPDATE devices SET metered_until = $2 WHERE id = $1 AND metered_until IS NOT DISTINCT FROM $3`,
				r.id, to, r.meteredUntil))
		}); err != nil {
			errs = append(errs, fmt.Errorf("device %s: %w", r.id, err))
		}
	}
	return errors.Join(errs...)
}

// MeterDeviceUntilFrozen runs in the transaction that moves a device to frozen (boxes.Store.MarkDeviceFrozen: the
// row is locked and frozen_at written), writes one event from the watermark to frozen_at, and moves the watermark
// to frozen_at. As with the box's MeterUntilFrozen, frozen time is not metered.
func (m *Meter) MeterDeviceUntilFrozen(ctx context.Context, tx *sql.Tx, deviceID string) error {
	var r deviceRow
	var frozenAt time.Time
	if err := tx.QueryRowContext(ctx, `SELECT id, tenant_id, box_id, platform, status, ready_at, metered_until, frozen_at FROM devices WHERE id = $1`, deviceID).
		Scan(&r.id, &r.tenant, &r.box, &r.platform, &r.status, &r.readyAt, &r.meteredUntil, &frozenAt); err != nil {
		return err
	}
	from := r.readyAt
	if r.meteredUntil.Valid {
		from = r.meteredUntil.Time
	}
	if minutes, ok := RuntimeMinutes(from, frozenAt); ok {
		e, err := m.event(ctx, r.tenant, r.box, deviceKind(r.platform), minutes, frozenAt)
		if err != nil {
			return err
		}
		if err := m.insert(ctx, tx, e); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE devices SET metered_until = $2 WHERE id = $1`, deviceID, frozenAt)
	return err
}

// deviceKind maps a platform to a billing kind; both must exist in UnitFor and in the migrations' CHECK.
func deviceKind(platform string) string {
	if platform == "ios" {
		return KindDeviceRuntimeIOS
	}
	return KindDeviceRuntimeAndroid
}

// MeterColdSnapshots writes this hour's storage for each archived box (its cold snapshot still exists:
// boxes.cold_uri), with quantity cold_bytes (byte_hour), at on the hour, at the artifact_storage rate, recorded on
// the box. (box_id, kind, at) is unique, so several control tasks write only one per hour. A box being restored
// (claimed, cold snapshot not yet deleted) still counts: the copy in S3 is still there.
func (m *Meter) MeterColdSnapshots(ctx context.Context) error {
	at := m.now().UTC().Truncate(time.Hour)
	rows, err := m.db.QueryContext(ctx, `SELECT b.id, b.tenant_id, b.cold_bytes FROM boxes b
		WHERE b.cold_uri <> '' AND b.cold_bytes > 0 AND b.tenant_id IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM usage_events ue WHERE ue.box_id = b.id AND ue.kind = 'artifact_storage' AND ue.at = $1)`, at)
	if err != nil {
		return err
	}
	type cold struct {
		id, tenant string
		bytes      int64
	}
	var list []cold
	for rows.Next() {
		var c cold
		if err := rows.Scan(&c.id, &c.tenant, &c.bytes); err != nil {
			rows.Close()
			return err
		}
		list = append(list, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	for _, c := range list {
		e, err := m.event(ctx, c.tenant, c.id, KindArtifactStorage, float64(c.bytes), at)
		if err != nil {
			errs = append(errs, fmt.Errorf("box %s: %w", c.id, err))
			continue
		}
		if err := m.write(ctx, e, nil); err != nil {
			errs = append(errs, fmt.Errorf("box %s: %w", c.id, err))
		}
	}
	return errors.Join(errs...)
}
