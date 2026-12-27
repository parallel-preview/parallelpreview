package usage

import (
	"context"
	"math"
	"testing"
	"time"
)

// Cold snapshot storage: each archived box gets one artifact_storage event per hour, recorded on the box from
// cold_bytes, at the same rate as artifact storage (25 credits per GB per month). Boxes of staff accounts are charged;
// other users' boxes get credits 0 with cost still recorded. The account-level artifact storage event for the same
// hour is still written once; the two don't block each other.
func TestMeterColdSnapshotsAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 19, 12, 30, 0, 0, time.UTC)
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t1', 1, 'one')`)
	mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, instance_id, scene_host, box_token, terminated_at, cold_uri, cold_bytes, employee)
		VALUES ('coldemployee', 't1', 'terminated', 'snapshot', 'spot', 'coldemployee', 'coldemployee.box.test', 'tok1', $1, 's3://b/cold/coldemployee/x/', $2, true),
		       ('coldperson01', 't1', 'terminated', 'snapshot', 'spot', 'coldperson01', 'coldperson01.box.test', 'tok2', $1, 's3://b/cold/coldperson01/x/', $3, false),
		       ('plainstopped', 't1', 'terminated', 'snapshot', 'spot', 'plainstopped', 'plainstopped.box.test', 'tok3', $1, '', 0, true)`,
		now.Add(-time.Hour), int64(2<<30), int64(1<<30))
	rates := SeedRates
	m := NewMeter(pool, rates, nil, fakeStorage{sizes: map[string]int64{"tenants/t1/": 3 << 20}})
	m.now = func() time.Time { return now }
	m.StorageChanged(ctx, "t1", 0)
	for range 2 {
		if err := m.MeterStorage(ctx); err != nil {
			t.Fatal(err)
		}
		if err := m.MeterColdSnapshots(ctx); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := pool.Query(`SELECT COALESCE(box_id, ''), quantity, unit, cost_usd, credits, at FROM usage_events WHERE kind = 'artifact_storage' ORDER BY box_id NULLS FIRST`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type ev struct {
		box           string
		qty           float64
		unit          string
		cost, credits float64
		at            time.Time
	}
	var got []ev
	for rows.Next() {
		var e ev
		if err := rows.Scan(&e.box, &e.qty, &e.unit, &e.cost, &e.credits, &e.at); err != nil {
			t.Fatal(err)
		}
		got = append(got, e)
	}
	if len(got) != 3 {
		t.Fatalf("one tenant storage event and one per archived box, once per hour: %+v", got)
	}
	tenant, employee, person := got[0], got[1], got[2]
	if tenant.box != "" || tenant.qty != float64(3<<20) {
		t.Fatalf("tenant storage: %+v", tenant)
	}
	if employee.box != "coldemployee" || employee.qty != float64(2<<30) || employee.unit != UnitByteHour || !employee.at.Equal(now.Truncate(time.Hour)) {
		t.Fatalf("employee box cold snapshot: %+v", employee)
	}
	// 25 credits per GB per month: 2 GiB for one hour = 2 × 25 / 730
	if want := 2 * 25.0 / 730; math.Abs(employee.credits-want) > want*0.05 || employee.cost <= 0 {
		t.Fatalf("2 GiB for an hour costs %v credits, want about %v", employee.credits, want)
	}
	if person.box != "coldperson01" || person.qty != float64(1<<30) || person.credits != 0 || person.cost <= 0 {
		t.Fatalf("a person's box is free (credits 0, cost kept): %+v", person)
	}
	_, month, err := rates.Cost(ctx, KindArtifactStorage, float64(1<<30)*730)
	if err != nil || math.Abs(month-25) > 1 {
		t.Fatalf("1 GiB for a month is 25 credits: %v %v", month, err)
	}
}
