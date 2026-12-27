package usage

import (
	"context"
	"database/sql"
	"math"
	"math/rand"
	"sync"
	"testing"
	"time"
)

// meter_multitask_test.go: production runs two or more control tasks, each running metering; a span of usage must be metered only once.

func mustExecOn(t *testing.T, pool *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

type eventRow struct {
	quantity float64
	at       time.Time
}

func eventsOf(t *testing.T, pool *sql.DB, boxID, kind string) []eventRow {
	t.Helper()
	rows, err := pool.Query(`SELECT quantity, at FROM usage_events WHERE box_id = $1 AND kind = $2 ORDER BY at`, boxID, kind)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []eventRow
	for rows.Next() {
		var e eventRow
		if err := rows.Scan(&e.quantity, &e.at); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func sumOf(events []eventRow) float64 {
	var s float64
	for _, e := range events {
		s += e.quantity
	}
	return s
}

// After one task reads the watermark and before it writes, another meters the same span first: the slow one writes
// with the old watermark, and nothing may get in.
func TestMeterWatermarkIsCompareAndSet(t *testing.T) {
	pools := openTestDBs(t, 2)
	ctx := context.Background()
	now := time.Date(2026, 9, 18, 12, 0, 30, 0, time.UTC)
	mustExecOn(t, pools[0], `INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t1', 1, 'one')`)
	mustExecOn(t, pools[0], `INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, instance_id, scene_host, box_token, claimed_at, ready_at)
		VALUES ('casbox000001', 't1', 'ready', 'spare', 'spot', 'i-cas', 'casbox000001.box.test', 'tok1', $1, $1)`, now.Add(-10*time.Minute))
	a := NewMeter(pools[0], SeedRates, nil, nil)
	b := NewMeter(pools[1], SeedRates, nil, nil)
	b.now = func() time.Time { return now.Add(20 * time.Second) }

	// A reads the watermark (never metered) and stalls; B meters 11:50:30 to 12:00 at 12:00:50.
	stale, err := a.runtimeRows(ctx)
	if err != nil || len(stale) != 1 {
		t.Fatalf("runtime rows: %v %v", stale, err)
	}
	if err := b.MeterRuntime(ctx); err != nil {
		t.Fatal(err)
	}
	// A writes 11:50:30 to 12:01 with the old watermark only at 12:01:10: it overlaps B's event, so none of it may be written.
	if err := a.meterRuntime(ctx, stale[0], now.Add(40*time.Second)); err != nil {
		t.Fatal(err)
	}
	got := eventsOf(t, pools[0], "casbox000001", KindBoxRuntimeSpot)
	if len(got) != 1 || math.Abs(got[0].quantity-9.5) > 1e-6 || !got[0].at.Equal(now.Truncate(time.Minute)) {
		t.Fatalf("the write with the old watermark must not get in; only B's 9.5-minute event should exist: %+v", got)
	}
	// A re-reads the watermark and meters again, continuing from B's watermark: 12:00 to 12:01.
	a.now = func() time.Time { return now.Add(40 * time.Second) }
	if err := a.MeterRuntime(ctx); err != nil {
		t.Fatal(err)
	}
	if got = eventsOf(t, pools[0], "casbox000001", KindBoxRuntimeSpot); len(got) != 2 || math.Abs(sumOf(got)-10.5) > 1e-6 {
		t.Fatalf("should continue from the watermark: %+v", got)
	}

	// Egress: B meters 0 -> 5000 first; A writes the same cumulative value with watermark 0 and must not add another event.
	if err := b.writeEgress(ctx, "t1", "casbox000001", 5000, 0, now); err != nil {
		t.Fatal(err)
	}
	if err := a.writeEgress(ctx, "t1", "casbox000001", 5000, 0, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	egress := eventsOf(t, pools[0], "casbox000001", KindBoxEgress)
	var watermark int64
	if err := pools[0].QueryRow(`SELECT egress_bytes_metered FROM boxes WHERE id = 'casbox000001'`).Scan(&watermark); err != nil {
		t.Fatal(err)
	}
	if len(egress) != 1 || egress[0].quantity != 5000 || watermark != 5000 {
		t.Fatalf("egress must be metered only once: %+v watermark=%d", egress, watermark)
	}
}

// The freeze transaction meters the span from the watermark to frozen_at (boxes.Store.Freeze calls MeterUntilFrozen):
// another task metering with a watermark read before the freeze fails its compare-and-set, so no span is metered
// twice; if the other task metered to the whole minute first, the freeze continues from that watermark; a box
// never metered counts from ready_at. After the freeze, metering writes nothing more.
func TestMeterUntilFrozenAcrossTasks(t *testing.T) {
	pools := openTestDBs(t, 2)
	ctx := context.Background()
	frozenAt := time.Date(2026, 9, 18, 12, 0, 40, 0, time.UTC)
	mustExecOn(t, pools[0], `INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t1', 1, 'one')`)
	insert := func(id string, readyAt time.Time, meteredUntil any) {
		t.Helper()
		mustExecOn(t, pools[0], `INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, placement_kind, placement_ref, size, instance_id, scene_host, box_token, claimed_at, ready_at, metered_until)
			VALUES ($1, 't1', 'ready', 'snapshot', 'spot', 'microvm', 'h1/0', 2, $1, $1 || '.box.test', 'tok-' || $1, $2, $2, $3)`, id, readyAt, meteredUntil)
		mustExecOn(t, pools[0], `UPDATE boxes SET employee = true WHERE id = $1`, id) // rates check: only boxes opened by staff accounts get credits
	}
	insert("frzstale0001", frozenAt.Add(-10*time.Minute), frozenAt.Add(-100*time.Second))
	insert("frzafter0001", frozenAt.Add(-130*time.Second), nil)
	insert("frzfresh0001", frozenAt.Add(-30*time.Second), nil)
	rates := SeedRates
	a := NewMeter(pools[0], rates, nil, nil)
	b := NewMeter(pools[1], SeedRates, nil, nil)
	// freeze follows boxes.Store.Freeze's transaction: move to frozen, write frozen_at, meter in the same transaction.
	freeze := func(id string) {
		t.Helper()
		tx, err := pools[0].BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `UPDATE boxes SET status = 'frozen', frozen_at = $2 WHERE id = $1`, id, frozenAt); err != nil {
			t.Fatal(err)
		}
		if err := a.MeterUntilFrozen(ctx, tx, id); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(id string, minutes ...float64) {
		t.Helper()
		got := eventsOf(t, pools[0], id, KindBoxRuntimeMicroVM)
		if len(got) != len(minutes) {
			t.Fatalf("%s want %d events %v, got %+v", id, len(minutes), minutes, got)
		}
		for i, m := range minutes {
			if math.Abs(got[i].quantity-m) > 1e-6 {
				t.Fatalf("%s event %d want %v minutes, got %+v", id, i, m, got)
			}
		}
		if last := got[len(got)-1]; !last.at.Equal(frozenAt) {
			t.Fatalf("%s the freeze event's at should be frozen_at: %v", id, last.at)
		}
		var watermark time.Time
		if err := pools[0].QueryRow(`SELECT metered_until FROM boxes WHERE id = $1`, id).Scan(&watermark); err != nil || !watermark.Equal(frozenAt) {
			t.Fatalf("%s watermark should move to frozen_at: %v %v", id, watermark, err)
		}
	}

	// B reads watermark 11:59:00 before the freeze; A meters 11:59:00 to 12:00:40 at the freeze; B writes 11:59:00 to
	// 12:01:00 with the old watermark only at 12:01:10, and none of it is written.
	stale, err := b.runtimeRows(ctx)
	if err != nil {
		t.Fatal(err)
	}
	freeze("frzstale0001")
	for _, r := range stale {
		if r.id == "frzstale0001" {
			if err := b.meterRuntime(ctx, r, frozenAt.Add(30*time.Second)); err != nil {
				t.Fatal(err)
			}
		}
	}
	expect("frzstale0001", 100.0/60)
	var cost, cr float64
	if err := pools[0].QueryRow(`SELECT cost_usd, credits FROM usage_events WHERE box_id = 'frzstale0001'`).Scan(&cost, &cr); err != nil {
		t.Fatal(err)
	}
	wantCost, wantCredits, _ := rates.Cost(ctx, KindBoxRuntimeMicroVM, 100.0/60)
	if math.Abs(cost-2*wantCost) > 1e-8 || math.Abs(cr-2*wantCredits) > 1e-4 {
		t.Fatalf("a 2-slot box's money should be × 2: %v %v, rate table says %v %v", cost, cr, 2*wantCost, 2*wantCredits)
	}

	// B meters to the whole minute first (11:58:30 to 12:00:00); A's freeze continues from the watermark, 12:00:00 to 12:00:40.
	b.now = func() time.Time { return frozenAt.Add(-20 * time.Second) }
	if err := b.MeterRuntime(ctx); err != nil {
		t.Fatal(err)
	}
	freeze("frzafter0001")
	expect("frzafter0001", 1.5, 40.0/60)

	// Never metered: counted from ready_at.
	freeze("frzfresh0001")
	expect("frzfresh0001", 0.5)

	// Metering after the freeze: not a single extra event.
	b.now = func() time.Time { return frozenAt.Add(10 * time.Minute) }
	if err := b.MeterRuntime(ctx); err != nil {
		t.Fatal(err)
	}
	expect("frzstale0001", 100.0/60)
	expect("frzafter0001", 1.5, 40.0/60)
	expect("frzfresh0001", 0.5)
}

// Two tasks run metering for many rounds at once (each at a random time within the same minute): runtime and
// emulators get one event per minute adding up to the time alive, egress adds up to the cumulative value, and
// artifact storage gets one event per hour.
func TestMeterAcrossTasksAgainstPostgres(t *testing.T) {
	pools := openTestDBs(t, 2)
	ctx := context.Background()
	t0 := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	readyAt := t0.Add(-30 * time.Second)
	mustExecOn(t, pools[0], `INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t1', 1, 'one')`)
	mustExecOn(t, pools[0], `INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, instance_id, scene_host, box_token, claimed_at, ready_at)
		VALUES ('runbox000001', 't1', 'ready', 'spare', 'spot', 'i-run', 'runbox000001.box.test', 'tok1', $1, $1)`, readyAt)
	mustExecOn(t, pools[0], `INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, placement_kind, placement_ref, instance_id, scene_host, box_token, claimed_at, ready_at)
		VALUES ('mvbox0000001', 't1', 'ready', 'snapshot', 'spot', 'microvm', 'h1/0', 'mvbox0000001', 'mvbox0000001.box.test', 'tok2', $1, $1)`, readyAt)
	mustExecOn(t, pools[0], `INSERT INTO device_hosts (host_id, kind, platforms, slots_total, slots_used, state) VALUES ('dh1', 'metal', 'android', 4, 1, 'ready')`)
	mustExecOn(t, pools[0], `INSERT INTO devices (id, tenant_id, box_id, host_id, platform, status, ready_at) VALUES ('dev1', 't1', 'runbox000001', 'dh1', 'android', 'ready', $1)`, readyAt)

	cloudwatch := fakeEgress{bytes: map[string]int64{}}
	storage := fakeStorage{sizes: map[string]int64{"tenants/t1/": 3 << 20}}
	meters := []*Meter{
		NewMeter(pools[0], SeedRates, cloudwatch, storage),
		NewMeter(pools[1], SeedRates, cloudwatch, storage),
	}
	rnd := rand.New(rand.NewSource(1))
	const rounds = 20
	for r := 0; r < rounds; r++ {
		// Between rounds: the CloudWatch and host-reported cumulative values each grow by 1000.
		cloudwatch.bytes["i-run"] = int64(1000 * (r + 1))
		mustExecOn(t, pools[0], `UPDATE boxes SET egress_bytes_total = $1 WHERE id = 'mvbox0000001'`, 1000*(r+1))
		base := t0.Add(time.Duration(r) * time.Minute)
		for _, m := range meters {
			at := base.Add(time.Duration(rnd.Intn(60_000)) * time.Millisecond)
			m.now = func() time.Time { return at }
		}
		var wg sync.WaitGroup
		errs := make(chan error, 3*len(meters))
		for _, m := range meters {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- m.MeterRuntime(ctx)
				errs <- m.MeterDevices(ctx)
				errs <- m.MeterEgress(ctx)
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("round %d: %v", r, err)
			}
		}
	}

	wantMinutes := 0.5 + float64(rounds-1)
	for _, c := range []struct{ box, kind string }{
		{"runbox000001", KindBoxRuntimeSpot},
		{"mvbox0000001", KindBoxRuntimeMicroVM},
		{"runbox000001", KindDeviceRuntimeAndroid},
	} {
		got := eventsOf(t, pools[0], c.box, c.kind)
		if len(got) != rounds || math.Abs(sumOf(got)-wantMinutes) > 1e-6 {
			t.Fatalf("%s %s: want %d events totaling %v minutes, got %d events, %v", c.box, c.kind, rounds, wantMinutes, len(got), sumOf(got))
		}
		for i, e := range got {
			if !e.at.Equal(t0.Add(time.Duration(i) * time.Minute)) {
				t.Fatalf("%s %s event %d at should be on a whole minute: %v", c.box, c.kind, i, e.at)
			}
		}
	}
	for _, box := range []string{"runbox000001", "mvbox0000001"} {
		got := eventsOf(t, pools[0], box, KindBoxEgress)
		var watermark int64
		if err := pools[0].QueryRow(`SELECT egress_bytes_metered FROM boxes WHERE id = $1`, box).Scan(&watermark); err != nil {
			t.Fatal(err)
		}
		if sumOf(got) != 1000*rounds || watermark != 1000*rounds {
			t.Fatalf("%s egress total should equal the cumulative value %d: events %v, watermark %d", box, 1000*rounds, sumOf(got), watermark)
		}
	}

	// Artifact storage: both tasks measure several times in the same hour; one event per tenant per hour.
	meters[0].StorageChanged(ctx, "t1", 0)
	for i := 0; i < 5; i++ {
		var wg sync.WaitGroup
		for _, m := range meters {
			m.now = func() time.Time { return t0.Add(30 * time.Minute) }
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
	var n int
	var qty float64
	if err := pools[0].QueryRow(`SELECT COUNT(*), COALESCE(SUM(quantity), 0) FROM usage_events WHERE kind = 'artifact_storage'`).Scan(&n, &qty); err != nil {
		t.Fatal(err)
	}
	if n != 1 || qty != float64(3<<20) {
		t.Fatalf("artifact storage should be one event per hour: %d events %v", n, qty)
	}
}
