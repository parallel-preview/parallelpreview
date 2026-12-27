package usage

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/db"
	"github.com/parallel-preview/parallelpreview/server/migrations"
)

// meter_db_test.go checks against a real Postgres that usage events match how long boxes were alive (skipped when
// TEST_POSTGRES_URI is not set). Rates are the values the hosted service seeds into usage_rates (SeedRates).

func openTestDB(t *testing.T) *sql.DB {
	return openTestDBs(t, 1)[0]
}

// openTestDBs opens n pools to the same new schema, each standing in for one control task.
func openTestDBs(t *testing.T, n int) []*sql.DB {
	t.Helper()
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	schema := fmt.Sprintf("usage_test_%d", time.Now().UnixNano()%1_000_000_000)
	ctx := context.Background()
	var pools []*sql.DB
	for i := 0; i < n; i++ {
		pool, err := db.Open(ctx, uri, schema)
		if err != nil {
			t.Fatal(err)
		}
		pools = append(pools, pool)
	}
	if err := db.Migrate(ctx, pools[0], schema, migrations.FS); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pools[0].Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		for _, p := range pools {
			p.Close()
		}
	})
	return pools
}

type fakeEgress struct{ bytes map[string]int64 }

func (f fakeEgress) NetworkOutBytes(_ context.Context, instanceID string, _, _ time.Time) (int64, error) {
	return f.bytes[instanceID], nil
}

type fakeStorage struct{ sizes map[string]int64 }

func (f fakeStorage) SizeUnder(_ context.Context, prefix string) (int64, error) {
	return f.sizes[prefix], nil
}

func TestMeterAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t1', 1, 'one'), ('t2', 2, 'two')`)
	// running: claimed 4 minutes ago, ready 3 minutes ago, never metered; claim to ready doesn't count.
	mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, instance_id, scene_host, box_token, claimed_at, ready_at)
		VALUES ('runningbox01', 't1', 'ready', 'spare', 'spot', 'i-run', 'runningbox01.box.test', 'tok1', $1, $2)`, now.Add(-4*time.Minute), now.Add(-3*time.Minute))
	// on-demand: claimed 12 minutes ago, ready 10 minutes ago, metered up to 4 minutes ago.
	mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, instance_id, scene_host, box_token, claimed_at, ready_at, metered_until)
		VALUES ('ondemandbox1', 't1', 'ready', 'cold', 'on_demand', 'i-od', 'ondemandbox1.box.test', 'tok2', $1, $2, $3)`, now.Add(-12*time.Minute), now.Add(-10*time.Minute), now.Add(-4*time.Minute))
	// interrupted: ready 30 minutes ago, reclaimed 5 minutes ago, metered up to 8 minutes ago; must be filled up to terminated_at.
	mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, instance_id, scene_host, box_token, claimed_at, ready_at, metered_until, terminated_at)
		VALUES ('interruptbox', 't2', 'interrupted', 'spare', 'spot', 'i-int', 'interruptbox.box.test', 'tok3', $1, $2, $3, $4)`, now.Add(-31*time.Minute), now.Add(-30*time.Minute), now.Add(-8*time.Minute), now.Add(-5*time.Minute))
	// terminated and fully metered: no more events.
	mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, instance_id, scene_host, box_token, claimed_at, ready_at, metered_until, terminated_at)
		VALUES ('donebox00001', 't2', 'terminated', 'spare', 'spot', 'i-done', 'donebox00001.box.test', 'tok4', $1, $1, $2, $2)`, now.Add(-60*time.Minute), now.Add(-20*time.Minute))
	// 4-slot box: quantity is still minutes, money × 4.
	mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, placement_kind, size, instance_id, scene_host, box_token, claimed_at, ready_at)
		VALUES ('bigbox000001', 't1', 'ready', 'snapshot', 'spot', 'microvm', 4, 'i-big', 'bigbox000001.box.test', 'tok7', $1, $2)`, now.Add(-4*time.Minute), now.Add(-3*time.Minute))
	// half-slot box (cloud browser): quantity is still minutes, money is half of one slot.
	mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, placement_kind, size, instance_id, scene_host, box_token, claimed_at, ready_at)
		VALUES ('halfbox00001', 't1', 'ready', 'snapshot', 'spot', 'microvm', 0.5, 'i-half', 'halfbox00001.box.test', 'tok8', $1, $2)`, now.Add(-4*time.Minute), now.Add(-3*time.Minute))
	// stopped after claim without ever reaching ready (the platform's own failure): nothing is metered.
	mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, instance_id, scene_host, box_token, claimed_at, terminated_at)
		VALUES ('failedbox001', 't2', 'terminated', 'cold', 'spot', 'i-fail', 'failedbox001.box.test', 'tok6', $1, $2)`, now.Add(-6*time.Minute), now.Add(-5*time.Minute))
	// spare: no tenant, not metered.
	mustExec(`INSERT INTO boxes (id, status, lifecycle, instance_id, scene_host, box_token) VALUES ('sparebox0001', 'spare', 'spot', 'i-spare', 'sparebox0001.box.test', 'tok5')`)
	// Using boxes is free for regular users: only boxes opened by staff accounts get credits. interruptbox is opened by a
	// regular user, so cost is recorded and credits are 0.
	mustExec(`UPDATE boxes SET employee = true WHERE id IN ('runningbox01', 'ondemandbox1', 'bigbox000001', 'halfbox00001', 'donebox00001')`)

	rates := SeedRates
	if _, spotHour, err := rates.Cost(ctx, KindBoxRuntimeSpot, 60); err != nil || math.Abs(spotHour-66.6) > 1e-6 {
		t.Fatalf("seeded spot rate must be 66.6 credits per hour: %v %v", spotHour, err)
	}
	if _, odHour, err := rates.Cost(ctx, KindBoxRuntimeOnDemand, 60); err != nil || math.Abs(odHour-213.9) > 1e-6 {
		t.Fatalf("seeded on-demand rate must be 213.9 credits per hour: %v %v", odHour, err)
	}
	m := NewMeter(pool, rates, fakeEgress{bytes: map[string]int64{"i-run": 5 << 20, "i-od": 0}}, fakeStorage{sizes: map[string]int64{"tenants/t1/": 3 << 20}})
	m.now = func() time.Time { return now }
	if err := m.MeterRuntime(ctx); err != nil {
		t.Fatal(err)
	}
	type row struct {
		box      string
		kind     string
		quantity float64
		cost     float64
		credits  float64
		at       time.Time
	}
	read := func() []row {
		rows, err := pool.Query(`SELECT COALESCE(box_id, ''), kind, quantity, cost_usd, credits, at FROM usage_events ORDER BY box_id, kind, at`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.box, &r.kind, &r.quantity, &r.cost, &r.credits, &r.at); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		return out
	}
	got := read()
	want := map[string]struct {
		kind string
		qty  float64
		at   time.Time
	}{
		"runningbox01": {KindBoxRuntimeSpot, 3, now},
		"ondemandbox1": {KindBoxRuntimeOnDemand, 4, now},
		"interruptbox": {KindBoxRuntimeSpot, 3, now.Add(-5 * time.Minute)},
		"bigbox000001": {KindBoxRuntimeMicroVM, 3, now},
		"halfbox00001": {KindBoxRuntimeMicroVM, 3, now},
	}
	if len(got) != len(want) {
		t.Fatalf("expected %d events, got %+v", len(want), got)
	}
	for _, r := range got {
		w, ok := want[r.box]
		if !ok || r.kind != w.kind || math.Abs(r.quantity-w.qty) > 1e-6 || !r.at.Equal(w.at) {
			t.Errorf("event %+v does not match %+v", r, w)
		}
		cost, cr, _ := rates.Cost(ctx, r.kind, r.quantity)
		if r.box == "bigbox000001" { // 4 slots: same minutes, four times the money
			cost, cr = cost*4, cr*4
		}
		if r.box == "halfbox00001" { // half slot: same minutes, half the money
			cost, cr = cost/2, cr/2
		}
		if r.box == "interruptbox" { // opened by a regular user: no credits
			cr = 0
		}
		if math.Abs(r.cost-cost) > 1e-8 || math.Abs(r.credits-cr) > 1e-4 {
			t.Errorf("cost %v credits %v for %+v, rates say %v %v", r.cost, r.credits, r, cost, cr)
		}
	}
	var meteredUntil time.Time
	if err := pool.QueryRow(`SELECT metered_until FROM boxes WHERE id = 'interruptbox'`).Scan(&meteredUntil); err != nil || !meteredUntil.Equal(now.Add(-5*time.Minute)) {
		t.Fatalf("interrupted box watermark must stop at terminated_at: %v %v", meteredUntil, err)
	}

	// Rerun at the same moment: the running box has from == to and gets no event, the others are filled, so the count is unchanged.
	if err := m.MeterRuntime(ctx); err != nil {
		t.Fatal(err)
	}
	if again := read(); len(again) != len(got) {
		t.Fatalf("rerun at the same instant must not add events: %+v", again)
	}
	// One minute later: each of the two still-running boxes gets one more 1-minute event; the totals equal the minutes
	// alive from each watermark (running 3+1, on-demand 4+1), and finished boxes don't grow (interrupted stays at 3,
	// terminated was fully metered at 0).
	m.now = func() time.Time { return now.Add(time.Minute) }
	if err := m.MeterRuntime(ctx); err != nil {
		t.Fatal(err)
	}
	sum := map[string]float64{}
	count := map[string]int{}
	for _, r := range read() {
		sum[r.box] += r.quantity
		count[r.box]++
	}
	if math.Abs(sum["bigbox000001"]-4) > 1e-6 {
		t.Fatalf("a 4-slot box's quantity should still be minutes: %v", sum["bigbox000001"])
	}
	if math.Abs(sum["runningbox01"]-4) > 1e-6 || math.Abs(sum["ondemandbox1"]-5) > 1e-6 || math.Abs(sum["interruptbox"]-3) > 1e-6 || sum["donebox00001"] != 0 || sum["sparebox0001"] != 0 || sum["failedbox001"] != 0 {
		t.Fatalf("minute totals must equal lifetime since the watermark: %v", sum)
	}
	if count["runningbox01"] != 2 || count["ondemandbox1"] != 2 || count["interruptbox"] != 1 {
		t.Fatalf("one event per metering round: %v", count)
	}

	// Egress: watermark goes from 0 to 5 MiB, writes one box_egress and updates the watermark; the second run has a 0 difference and writes nothing.
	if err := m.MeterEgress(ctx); err != nil {
		t.Fatal(err)
	}
	var egressEvents int
	var watermark int64
	var egressCredits float64
	_ = pool.QueryRow(`SELECT COUNT(*), COALESCE(SUM(credits), 0) FROM usage_events WHERE kind = 'box_egress'`).Scan(&egressEvents, &egressCredits)
	_ = pool.QueryRow(`SELECT egress_bytes_metered FROM boxes WHERE id = 'runningbox01'`).Scan(&watermark)
	if _, wantCredits, _ := rates.Cost(ctx, KindBoxEgress, 5<<20); egressEvents != 1 || watermark != 5<<20 || math.Abs(egressCredits-wantCredits) > 1e-4 || wantCredits <= 0 {
		t.Fatalf("egress events %d watermark %d credits %v (staff boxes are charged)", egressEvents, watermark, egressCredits)
	}
	if err := m.MeterEgress(ctx); err != nil {
		t.Fatal(err)
	}
	_ = pool.QueryRow(`SELECT COUNT(*) FROM usage_events WHERE kind = 'box_egress'`).Scan(&egressEvents)
	if egressEvents != 1 {
		t.Fatalf("no new egress event expected, got %d", egressEvents)
	}

	// Artifact storage: t1 has 3 MiB, t2 none; rerunning in the same hour doesn't duplicate.
	m.StorageChanged(ctx, "t1", 0)
	m.StorageChanged(ctx, "t2", 0)
	if err := m.MeterStorage(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.MeterStorage(ctx); err != nil {
		t.Fatal(err)
	}
	var storageEvents int
	var qty, storageCost, storageCredits float64
	_ = pool.QueryRow(`SELECT COUNT(*), COALESCE(SUM(quantity), 0), COALESCE(SUM(cost_usd), 0), COALESCE(SUM(credits), 0) FROM usage_events WHERE kind = 'artifact_storage'`).Scan(&storageEvents, &qty, &storageCost, &storageCredits)
	if storageEvents != 1 || qty != float64(3<<20) || storageCost <= 0 || storageCredits != 0 {
		t.Fatalf("storage events %d qty %v cost %v credits %v (artifact storage can't be attributed to a box: no credits, cost recorded)", storageEvents, qty, storageCost, storageCredits)
	}
}

// recordingEgress is a CloudWatch that records which instances it was asked about.
type recordingEgress struct {
	bytes map[string]int64
	asked *[]string
}

func (f recordingEgress) NetworkOutBytes(_ context.Context, instanceID string, _, _ time.Time) (int64, error) {
	*f.asked = append(*f.asked, instanceID)
	return f.bytes[instanceID], nil
}

// microVM box egress uses egress_bytes_total accumulated from host reports, not CloudWatch; whatever is not yet
// metered after a freeze or stop must still be written, and nothing more once it is. EC2 boxes still use CloudWatch
// and ignore egress_bytes_total.
func TestMeterMicroVMEgressAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t1', 1, 'one')`)
	insert := func(id, status, kind string, ready bool, total, metered int64) {
		t.Helper()
		var readyAt any
		if ready {
			readyAt = now.Add(-time.Hour)
		}
		instance := id
		if kind == "ec2" {
			instance = "i-" + id
		}
		mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, placement_kind, placement_ref, instance_id, scene_host, box_token,
			claimed_at, ready_at, frozen_at, terminated_at, egress_bytes_total, egress_bytes_metered)
			VALUES ($1, 't1', $2, 'snapshot', 'spot', $3, CASE WHEN $3 = 'microvm' THEN 'h1/0' ELSE '' END, $4, $1 || '.box.test', 'tok-' || $1,
			$5, $6, CASE WHEN $2 = 'frozen' THEN $5::timestamptz END, CASE WHEN $2 = 'terminated' THEN $5::timestamptz END, $7, $8)`,
			id, status, kind, instance, now.Add(-2*time.Hour), readyAt, total, metered)
	}
	insert("mvready00001", "ready", "microvm", true, 5000, 1000)
	insert("mvfrozen0001", "frozen", "microvm", true, 300, 0)
	insert("mvdone000001", "terminated", "microvm", true, 800, 500)
	insert("mvclaimed001", "claimed", "microvm", false, 0, 0)
	insert("mvsettled001", "ready", "microvm", true, 700, 700)
	insert("ec2box000001", "ready", "ec2", true, 999, 0) // EC2 ignores this column
	// Rates check: only boxes opened by staff accounts get credits
	mustExec(`UPDATE boxes SET employee = true`)

	var asked []string
	m := NewMeter(pool, SeedRates, recordingEgress{bytes: map[string]int64{"i-ec2box000001": 2000}, asked: &asked}, nil)
	m.now = func() time.Time { return now }
	if err := m.MeterEgress(ctx); err != nil {
		t.Fatal(err)
	}
	if strings.Join(asked, ",") != "i-ec2box000001" {
		t.Fatalf("only EC2 boxes should ask CloudWatch; a microVM box's instance_id is the box id and would always get 0: %v", asked)
	}
	events := func() map[string]float64 {
		t.Helper()
		rows, err := pool.Query(`SELECT box_id, SUM(quantity), COUNT(*) FROM usage_events WHERE kind = 'box_egress' GROUP BY box_id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]float64{}
		for rows.Next() {
			var id string
			var qty float64
			var n int
			if err := rows.Scan(&id, &qty, &n); err != nil {
				t.Fatal(err)
			}
			out[id] = qty
			out[id+"#"] = float64(n)
		}
		return out
	}
	want := map[string]float64{
		"mvready00001": 4000, "mvready00001#": 1,
		"mvfrozen0001": 300, "mvfrozen0001#": 1,
		"mvdone000001": 300, "mvdone000001#": 1,
		"ec2box000001": 2000, "ec2box000001#": 1,
	}
	if got := events(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("box_egress events:\n got %v\nwant %v", got, want)
	}
	var unit string
	var cost, cr, qty float64
	if err := pool.QueryRow(`SELECT unit, cost_usd, credits, quantity FROM usage_events WHERE box_id = 'mvready00001'`).Scan(&unit, &cost, &cr, &qty); err != nil {
		t.Fatal(err)
	}
	wantCost, wantCredits, _ := SeedRates.Cost(ctx, KindBoxEgress, qty)
	if unit != UnitByte || math.Abs(cost-wantCost) > 1e-8 || math.Abs(cr-wantCredits) > 1e-4 {
		t.Fatalf("rate and unit should follow box_egress: unit=%s cost=%v credits=%v, rate table says %v %v", unit, cost, cr, wantCost, wantCredits)
	}
	for id, w := range map[string]int64{"mvready00001": 5000, "mvfrozen0001": 300, "mvdone000001": 800, "mvsettled001": 700, "ec2box000001": 2000} {
		var metered int64
		if err := pool.QueryRow(`SELECT egress_bytes_metered FROM boxes WHERE id = $1`, id).Scan(&metered); err != nil || metered != w {
			t.Fatalf("%s watermark should move to %d, got %d %v", id, w, metered, err)
		}
	}

	// Run again five minutes later: the cumulative value hasn't changed, so nothing more is written (stopped boxes are not filled forever)
	m.now = func() time.Time { return now.Add(5 * time.Minute) }
	if err := m.MeterEgress(ctx); err != nil {
		t.Fatal(err)
	}
	if got := events(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("no new traffic should write nothing: %v", got)
	}

	// With no CloudWatch (EgressSource is nil) microVM boxes are still metered
	mustExec(`UPDATE boxes SET egress_bytes_total = 5600 WHERE id = 'mvready00001'`)
	m2 := NewMeter(pool, SeedRates, nil, nil)
	m2.now = func() time.Time { return now.Add(10 * time.Minute) }
	if err := m2.MeterEgress(ctx); err != nil {
		t.Fatal(err)
	}
	if got := events(); got["mvready00001"] != 4600 || got["mvready00001#"] != 2 {
		t.Fatalf("microVM egress should not depend on CloudWatch: %v", got)
	}
}

// The log service writes control.usage_events directly with its own search_path: the trigger
// (usage_events_charge_employee_only) still keeps credits only for boxes opened by staff accounts; boxes opened by
// regular users and logs without a box get 0, with cost_usd still recorded.
func TestUsageEventsFromOtherSchemaChargeOnlyEmployeesAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	ctx := context.Background()
	var schema string
	if err := pool.QueryRow(`SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t1', 1, 'one')`)
	mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, instance_id, scene_host, box_token, claimed_at, ready_at, employee)
		VALUES ('employeebox1', 't1', 'ready', 'spare', 'spot', 'i-e', 'employeebox1.box.test', 'tok1', now(), now(), true),
		       ('humanbox0001', 't1', 'ready', 'spare', 'spot', 'i-h', 'humanbox0001.box.test', 'tok2', now(), now(), false)`)
	logPool, err := db.Open(ctx, os.Getenv("TEST_POSTGRES_URI"), "public")
	if err != nil {
		t.Fatal(err)
	}
	defer logPool.Close()
	at := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
	for i, box := range []any{"employeebox1", "humanbox0001", nil} {
		if _, err := logPool.Exec(`INSERT INTO `+schema+`.usage_events (tenant_id, box_id, kind, quantity, unit, cost_usd, credits, at)
			VALUES ('t1', $1, 'log_write', 1048576, 'byte', 0.00076, 0.76, $2)`, box, at.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatalf("log service write %v: %v", box, err)
		}
	}
	rows, err := pool.Query(`SELECT COALESCE(box_id, ''), cost_usd, credits FROM usage_events ORDER BY at`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	want := map[string]float64{"employeebox1": 0.76, "humanbox0001": 0, "": 0}
	n := 0
	for rows.Next() {
		var box string
		var cost, cr float64
		if err := rows.Scan(&box, &cost, &cr); err != nil {
			t.Fatal(err)
		}
		n++
		if math.Abs(cr-want[box]) > 1e-9 || math.Abs(cost-0.00076) > 1e-12 {
			t.Errorf("box %q: credits=%v cost=%v, want credits=%v with cost recorded", box, cr, cost, want[box])
		}
	}
	if n != 3 {
		t.Fatalf("want 3 rows, got %d", n)
	}
}

// A box with a dedicated egress gets a separate egress_ip event for the same span as its runtime (same minutes, not
// multiplied by slots), also filled at the moment of freezing; a box on the shared egress has none. A box opened by
// a regular user still gets credits 0 (the usage_events trigger).
func TestMeterEgressIPWithRuntimeAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t1', 1, 'one'), ('t2', 2, 'two')`)
	// half slot, dedicated egress, opened by staff: ready 10 minutes ago
	mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, placement_kind, size, egress, employee, instance_id, scene_host, box_token, claimed_at, ready_at)
		VALUES ('dedicated001', 't1', 'ready', 'snapshot', 'spot', 'microvm', 0.5, 'dedicated', true, 'i-d', 'dedicated001.box.test', 'tok1', $1, $1)`, now.Add(-10*time.Minute))
	// shared egress: runtime only
	mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, placement_kind, size, employee, instance_id, scene_host, box_token, claimed_at, ready_at)
		VALUES ('shared000001', 't1', 'ready', 'snapshot', 'spot', 'microvm', 1, true, 'i-s', 'shared000001.box.test', 'tok2', $1, $1)`, now.Add(-10*time.Minute))
	// dedicated-egress box opened by a regular user (another account: one account records only once per minute): cost recorded, credits 0
	mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, placement_kind, size, egress, instance_id, scene_host, box_token, claimed_at, ready_at)
		VALUES ('humanded0001', 't2', 'ready', 'snapshot', 'spot', 'microvm', 1, 'dedicated', 'i-h', 'humanded0001.box.test', 'tok3', $1, $1)`, now.Add(-10*time.Minute))
	rates := SeedRates
	m := NewMeter(pool, rates, fakeEgress{}, fakeStorage{})
	m.now = func() time.Time { return now }
	if err := m.MeterRuntime(ctx); err != nil {
		t.Fatal(err)
	}
	type ev struct {
		quantity, cost, credits float64
	}
	get := func(box, kind string) (ev, bool) {
		var e ev
		err := pool.QueryRow(`SELECT quantity, cost_usd, credits FROM usage_events WHERE box_id = $1 AND kind = $2`, box, kind).Scan(&e.quantity, &e.cost, &e.credits)
		return e, err == nil
	}
	ip, ok := get("dedicated001", KindEgressIP)
	if !ok || math.Abs(ip.quantity-10) > 1e-6 || math.Abs(ip.cost-10*0.005/60) > 1e-7 || math.Abs(ip.credits-10*0.005/60/0.001) > 1e-3 {
		t.Fatalf("egress_ip of a dedicated half box: %+v ok=%v", ip, ok)
	}
	if rt, ok := get("dedicated001", KindBoxRuntimeMicroVM); !ok || math.Abs(rt.quantity-10) > 1e-6 {
		t.Fatalf("runtime still written: %+v %v", rt, ok)
	}
	if _, ok := get("shared000001", KindEgressIP); ok {
		t.Fatal("a shared-egress box has no egress_ip event")
	}
	if h, ok := get("humanded0001", KindEgressIP); !ok || h.credits != 0 || h.cost <= 0 {
		t.Fatalf("a person's dedicated box: cost recorded, credits 0: %+v %v", h, ok)
	}
	// The freeze transaction fills up to frozen_at: both events together
	mustExec(`UPDATE boxes SET status = 'frozen', frozen_at = $1 WHERE id = 'dedicated001'`, now.Add(5*time.Minute))
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.MeterUntilFrozen(ctx, tx, "dedicated001"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pool.QueryRow(`SELECT count(*) FROM usage_events WHERE box_id = 'dedicated001' AND kind = 'egress_ip'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("freeze adds the last egress_ip piece: %d %v", n, err)
	}
}

// While the account's dedicated IP is on hold (included in the member's plan on the hosted service): a dedicated box
// still records runtime but not egress_ip; once the hold is over it records as usual.
func TestMeterSkipsEgressIPWhileHeldAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t-hold', 11, 'hold')`)
	mustExec(`INSERT INTO egress_ips (allocation_id, tenant_id, public_ip, hold_until) VALUES ('eipalloc-hold', 't-hold', '203.0.113.9', $1)`, now.Add(time.Hour))
	mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, placement_kind, size, egress, employee, instance_id, scene_host, box_token, claimed_at, ready_at)
		VALUES ('heldbox00001', 't-hold', 'ready', 'snapshot', 'spot', 'microvm', 1, 'dedicated', true, 'i-hb', 'heldbox00001.box.test', 'tokh', $1, $1)`, now.Add(-10*time.Minute))
	m := NewMeter(pool, SeedRates, fakeEgress{}, fakeStorage{})
	m.now = func() time.Time { return now }
	if err := m.MeterRuntime(ctx); err != nil {
		t.Fatal(err)
	}
	count := func(kind string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(`SELECT count(*) FROM usage_events WHERE box_id = 'heldbox00001' AND kind = $1`, kind).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count(KindBoxRuntimeMicroVM) != 1 || count(KindEgressIP) != 0 {
		t.Fatalf("held: runtime %d, egress_ip %d (want 1, 0)", count(KindBoxRuntimeMicroVM), count(KindEgressIP))
	}
	// Hold is over (not extended because the plan ended): the next span is recorded
	mustExec(`UPDATE egress_ips SET hold_until = $1 WHERE allocation_id = 'eipalloc-hold'`, now.Add(-time.Minute))
	m.now = func() time.Time { return now.Add(10 * time.Minute) }
	if err := m.MeterRuntime(ctx); err != nil {
		t.Fatal(err)
	}
	if count(KindBoxRuntimeMicroVM) != 2 || count(KindEgressIP) != 1 {
		t.Fatalf("after the hold: runtime %d, egress_ip %d (want 2, 1)", count(KindBoxRuntimeMicroVM), count(KindEgressIP))
	}
}

// countingStorage is a fake S3 that counts how many times each prefix was listed.
type countingStorage struct {
	mu    sync.Mutex
	sizes map[string]int64
	calls map[string]int
}

func (c *countingStorage) SizeUnder(_ context.Context, prefix string) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls[prefix]++
	return c.sizes[prefix], nil
}

func (c *countingStorage) listed(prefix string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[prefix]
}

func (c *countingStorage) set(prefix string, size int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sizes[prefix] = size
}

// Artifact storage re-lists S3 only after a change (an account never measured is measured once first): unchanged
// accounts get one event per hour from the stored amount; when two control servers measure at once, a changed
// account is listed only once. An account that was issued an upload URL is re-listed every round until the URL
// expires (there's no telling when the upload finishes); once everything is deleted nothing more is recorded.
// Recording changes and starting a measurement use the database clock: each round moves both timestamps in the
// table back an hour, as if an hour had passed.
func TestStorageListsOnlyChangedTenantsAgainstPostgres(t *testing.T) {
	pools := openTestDBs(t, 2)
	ctx := context.Background()
	mustExecOn(t, pools[0], `INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t1', 1, 'one'), ('t2', 2, 'two'), ('t3', 3, 'three')`)
	storage := &countingStorage{sizes: map[string]int64{"tenants/t1/": 3 << 20, "tenants/t2/": 5 << 20}, calls: map[string]int{}}
	a := NewMeter(pools[0], SeedRates, nil, storage)
	b := NewMeter(pools[1], SeedRates, nil, storage)
	hour := time.Date(2026, 12, 14, 10, 30, 0, 0, time.UTC)
	round := func() {
		t.Helper()
		var wg sync.WaitGroup
		for _, m := range []*Meter{a, b} {
			m.now = func() time.Time { return hour }
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := m.MeterStorage(ctx); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
	}
	anHourLater := func() {
		t.Helper()
		hour = hour.Add(time.Hour)
		mustExecOn(t, pools[0], `UPDATE tenants SET storage_measured_at = storage_measured_at - interval '1 hour', storage_changed_until = storage_changed_until - interval '1 hour'`)
	}
	events := func(tenant string) (n int, qty float64) {
		t.Helper()
		if err := pools[0].QueryRow(`SELECT COUNT(*), COALESCE(SUM(quantity), 0) FROM usage_events WHERE kind = 'artifact_storage' AND tenant_id = $1`, tenant).Scan(&n, &qty); err != nil {
			t.Fatal(err)
		}
		return n, qty
	}

	a.StorageChanged(ctx, "t1", 0)
	a.StorageChanged(ctx, "t2", 0)
	round()
	if storage.listed("tenants/t1/") != 1 || storage.listed("tenants/t2/") != 1 || storage.listed("tenants/t3/") != 1 {
		t.Fatalf("each changed or never measured tenant is listed once across both tasks: %v", storage.calls)
	}
	if n, qty := events("t1"); n != 1 || qty != float64(3<<20) {
		t.Fatalf("t1 this hour: %d events %v bytes", n, qty)
	}

	// Next hour, no changes: S3 is not listed, one event each from the stored amount
	anHourLater()
	round()
	if storage.listed("tenants/t1/") != 1 || storage.listed("tenants/t2/") != 1 || storage.listed("tenants/t3/") != 1 {
		t.Fatalf("nothing changed, nothing listed: %v", storage.calls)
	}
	if n, qty := events("t2"); n != 2 || qty != float64(2*(5<<20)) {
		t.Fatalf("t2 is metered from its kept size: %d events %v bytes", n, qty)
	}

	// An hour later t1 is issued a one-hour upload URL: this round re-lists; an hour after that the upload is done and
	// the URL just expired, so one more listing measures the new size; after that no more listings
	anHourLater()
	a.StorageChanged(ctx, "t1", time.Hour)
	round()
	storage.set("tenants/t1/", 4<<20)
	anHourLater()
	round()
	if storage.listed("tenants/t1/") != 3 {
		t.Fatalf("a tenant with an open upload URL is listed once a round until it expires: %v", storage.calls)
	}
	var kept int64
	if err := pools[0].QueryRow(`SELECT storage_bytes FROM tenants WHERE id = 't1'`).Scan(&kept); err != nil || kept != 4<<20 {
		t.Fatalf("the upload is picked up: %d %v", kept, err)
	}
	anHourLater()
	round()
	if storage.listed("tenants/t1/") != 3 {
		t.Fatalf("the URL expired: no more listing: %v", storage.calls)
	}

	// t2 deleted everything: the re-listing measures 0 and nothing more is recorded (in the re-listing round, the other
	// server may have recorded this hour from the old amount first)
	storage.set("tenants/t2/", 0)
	a.StorageChanged(ctx, "t2", 0)
	anHourLater()
	round()
	n, _ := events("t2")
	anHourLater()
	round()
	if after, _ := events("t2"); after != n || storage.listed("tenants/t2/") != 2 {
		t.Fatalf("t2 is not metered once it is empty: %d events, then %d; listed %d", n, after, storage.listed("tenants/t2/"))
	}
}
