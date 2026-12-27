package usage

import (
	"context"
	"database/sql"
	"math"
	"testing"
	"time"
)

// meter_egress_ip_test.go: egress_ip is metered per account, the minutes during which the account has a dedicated
// box running, counted once however many boxes run at the same time. Checked against a real Postgres (skipped when
// TEST_POSTGRES_URI is not set).

// egressIPBase is minute 0 of each scenario; boxes count back from it by how many minutes ago they became ready,
// and runAt's minutes count from it too.
var egressIPBase = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

type egressIPCase struct {
	t    *testing.T
	pool *sql.DB
	m    *Meter
	now  time.Time
}

func newEgressIPCase(t *testing.T) *egressIPCase {
	pool := openTestDB(t)
	c := &egressIPCase{t: t, pool: pool, now: egressIPBase}
	c.exec(`INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t1', 1, 'one'), ('t2', 2, 'two')`)
	c.m = NewMeter(pool, SeedRates, fakeEgress{}, fakeStorage{})
	c.m.now = func() time.Time { return c.now }
	return c
}

func (c *egressIPCase) exec(q string, args ...any) {
	c.t.Helper()
	if _, err := c.pool.Exec(q, args...); err != nil {
		c.t.Fatalf("%s: %v", q, err)
	}
}

// box opens a ready microVM box that became ready ago minutes ago and was never metered.
func (c *egressIPCase) box(id, tenant, egress string, ago int) {
	c.t.Helper()
	c.exec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, placement_kind, size, egress, employee, instance_id, scene_host, box_token, claimed_at, ready_at)
		VALUES ($1, $2, 'ready', 'snapshot', 'spot', 'microvm', 2, $3, true, 'i-'||$1, $1||'.box.test', 'tok-'||$1, $4, $4)`,
		id, tenant, egress, c.now.Add(-time.Duration(ago)*time.Minute))
}

func (c *egressIPCase) runAt(minutes float64) {
	c.t.Helper()
	c.now = egressIPBase.Add(time.Duration(minutes * float64(time.Minute)))
	if err := c.m.MeterRuntime(context.Background()); err != nil {
		c.t.Fatal(err)
	}
}

// freeze does what boxes.Store.Freeze does: in one transaction, move to frozen, write frozen_at, meter up to frozen_at.
func (c *egressIPCase) freeze(id string, at time.Time) {
	c.t.Helper()
	ctx := context.Background()
	tx, err := c.pool.BeginTx(ctx, nil)
	if err != nil {
		c.t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE boxes SET status = 'frozen', frozen_at = $2 WHERE id = $1`, id, at); err != nil {
		c.t.Fatal(err)
	}
	if err := c.m.MeterUntilFrozen(ctx, tx, id); err != nil {
		c.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		c.t.Fatal(err)
	}
}

// sum is the total quantity of one kind of event for an account (or a box).
func (c *egressIPCase) sum(where, kind string, arg string) float64 {
	c.t.Helper()
	var q float64
	if err := c.pool.QueryRow(`SELECT COALESCE(sum(quantity), 0) FROM usage_events WHERE `+where+` = $1 AND kind = $2`, arg, kind).Scan(&q); err != nil {
		c.t.Fatal(err)
	}
	return q
}

func (c *egressIPCase) tenantIP(tenant string) float64 {
	return c.sum("tenant_id", KindEgressIP, tenant)
}

func (c *egressIPCase) boxRuntime(box string) float64 {
	return c.sum("box_id", KindBoxRuntimeMicroVM, box)
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

// A single box as before: egress_ip covers the same minutes as runtime, not multiplied by slots.
func TestEgressIPOneBoxAgainstPostgres(t *testing.T) {
	c := newEgressIPCase(t)
	c.box("onebox000001", "t1", "dedicated", 10)
	c.box("sharedbox001", "t1", "", 10)
	c.runAt(0)
	c.runAt(5)
	if got := c.tenantIP("t1"); !near(got, 15) {
		t.Fatalf("egress_ip %v, want 15", got)
	}
	if got := c.sum("box_id", KindEgressIP, "onebox000001"); !near(got, 15) {
		t.Fatalf("recorded on the box %v, want 15", got)
	}
	var cost float64
	if err := c.pool.QueryRow(`SELECT sum(cost_usd) FROM usage_events WHERE kind = 'egress_ip'`).Scan(&cost); err != nil || !near(cost, 15*0.005/60) {
		t.Fatalf("a 2-slot box's egress_ip should not be multiplied by slots: cost %v %v", cost, err)
	}
}

// Two fully overlapping boxes: counted once; runtime is still recorded per box. Another account's box is counted on its own.
func TestEgressIPTwoBoxesFullOverlapAgainstPostgres(t *testing.T) {
	c := newEgressIPCase(t)
	c.box("overlapbox01", "t1", "dedicated", 10)
	c.box("overlapbox02", "t1", "dedicated", 10)
	c.box("otherbox0001", "t2", "dedicated", 10)
	c.runAt(0)
	c.runAt(1)
	c.runAt(7)
	if got := c.tenantIP("t1"); !near(got, 17) {
		t.Fatalf("t1 egress_ip %v, want 17 (two boxes count once)", got)
	}
	if got := c.tenantIP("t2"); !near(got, 17) {
		t.Fatalf("t2 egress_ip %v, want 17", got)
	}
	if a, b := c.boxRuntime("overlapbox01"), c.boxRuntime("overlapbox02"); !near(a, 17) || !near(b, 17) {
		t.Fatalf("runtime should be recorded per box: %v %v", a, b)
	}
}

// Partial overlap: only the union is recorded. A runs from -10 and ends at -2.5, B starts at -5; metering in one round
// (A's last span ends before B's) and metering every minute both give the 10 minutes of [-10, 0].
func TestEgressIPPartialOverlapAgainstPostgres(t *testing.T) {
	for _, everyMinute := range []bool{false, true} {
		c := newEgressIPCase(t)
		c.box("partialbox01", "t1", "dedicated", 10)
		c.box("partialbox02", "t1", "dedicated", 5)
		end := func() {
			c.exec(`UPDATE boxes SET status = 'terminated', terminated_at = $1 WHERE id = 'partialbox01'`, egressIPBase.Add(-150*time.Second))
		}
		if everyMinute {
			for i := -9; i <= -3; i++ {
				c.runAt(float64(i))
			}
			end() // ends at -2.5
			c.runAt(-2)
			c.runAt(-1)
			c.runAt(0)
		} else {
			end()
			c.runAt(0)
		}
		if got := c.tenantIP("t1"); !near(got, 10) {
			t.Fatalf("everyMinute=%v: egress_ip %v, want the union 10", everyMinute, got)
		}
		if a, b := c.boxRuntime("partialbox01"), c.boxRuntime("partialbox02"); !near(a, 7.5) || !near(b, 5) {
			t.Fatalf("everyMinute=%v: runtime %v %v, want 7.5, 5", everyMinute, a, b)
		}
	}
}

// One frozen, one running: at the freeze, A's [-10, -6] is metered first, then B records only [-6, 0]; after that A
// stays frozen and is not metered, and B alone keeps recording.
func TestEgressIPOneFrozenOneRunningAgainstPostgres(t *testing.T) {
	c := newEgressIPCase(t)
	c.box("frozenbox001", "t1", "dedicated", 10)
	c.box("runningbox01", "t1", "dedicated", 10)
	c.freeze("frozenbox001", c.now.Add(-6*time.Minute))
	c.runAt(0)
	if got := c.tenantIP("t1"); !near(got, 10) {
		t.Fatalf("egress_ip %v, want 10", got)
	}
	if got := c.sum("box_id", KindEgressIP, "frozenbox001"); !near(got, 4) {
		t.Fatalf("the freeze should record A's 4 minutes, got %v", got)
	}
	c.runAt(5)
	if got := c.tenantIP("t1"); !near(got, 15) {
		t.Fatalf("A frozen, B still recording: egress_ip %v, want 15", got)
	}
	if got := c.boxRuntime("frozenbox001"); !near(got, 4) {
		t.Fatalf("a frozen box should record no more runtime: %v", got)
	}
}

// Nothing is recorded during a hold (for neither box) and the watermark still moves: after the hold, one share is
// recorded starting from the round after the hold ended, without going back to fill the hold period.
func TestEgressIPHoldAgainstPostgres(t *testing.T) {
	c := newEgressIPCase(t)
	c.exec(`INSERT INTO egress_ips (allocation_id, tenant_id, public_ip, hold_until) VALUES ('eipalloc-h', 't1', '203.0.113.7', $1)`, c.now.Add(time.Hour))
	c.box("holdbox00001", "t1", "dedicated", 10)
	c.box("holdbox00002", "t1", "dedicated", 10)
	c.runAt(0)
	if got := c.tenantIP("t1"); got != 0 {
		t.Fatalf("nothing should be recorded during the hold: %v", got)
	}
	var w time.Time
	if err := c.pool.QueryRow(`SELECT metered_until FROM egress_ip_meter WHERE tenant_id = 't1'`).Scan(&w); err != nil || !w.Equal(c.now) {
		t.Fatalf("watermark should still move to %v during the hold: %v %v", c.now, w, err)
	}
	c.exec(`UPDATE egress_ips SET hold_until = $1 WHERE allocation_id = 'eipalloc-h'`, c.now.Add(-time.Minute))
	// The second box is behind (say the task metering it last round failed): the hold period is not back-filled because of it
	c.exec(`UPDATE boxes SET metered_until = $1 WHERE id = 'holdbox00002'`, c.now.Add(-5*time.Minute))
	c.runAt(5)
	if got := c.tenantIP("t1"); !near(got, 5) {
		t.Fatalf("after the hold: egress_ip %v, want 5", got)
	}
}

// Metering out of order (later start first, a late freeze span): it may under-record but never exceeds the union.
func TestEgressIPOutOfOrderNeverOvercountsAgainstPostgres(t *testing.T) {
	c := newEgressIPCase(t)
	c.box("orderbox0001", "t1", "dedicated", 10)
	c.box("orderbox0002", "t1", "dedicated", 3)
	ctx := context.Background()
	rows, err := c.m.runtimeRows(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows %d %v", len(rows), err)
	}
	// Deliberately reversed: the later-starting orderbox0002 ([-3, 0]) is metered first and the watermark reaches 0;
	// orderbox0001's [-10, 0] falls entirely before the watermark
	for i := len(rows) - 1; i >= 0; i-- {
		if err := c.m.meterRuntime(ctx, rows[i], c.now); err != nil {
			t.Fatal(err)
		}
	}
	if got := c.tenantIP("t1"); got > 10+1e-6 || !near(got, 3) {
		t.Fatalf("reversed: egress_ip %v, want 3 (under-records, never above the union 10)", got)
	}
	// A late freeze: after orderbox0001 is metered to 0, another task meters the same span again with the old watermark;
	// the compare-and-set fails and nothing is written
	if err := c.m.meterRuntime(ctx, rows[0], c.now); err != nil {
		t.Fatal(err)
	}
	// A freeze span that ended before the watermark (frozen_at earlier than the account watermark): not recorded
	c.exec(`UPDATE boxes SET metered_until = $1 WHERE id = 'orderbox0002'`, c.now.Add(-2*time.Minute))
	c.freeze("orderbox0002", c.now.Add(-1*time.Minute))
	if got := c.tenantIP("t1"); !near(got, 3) {
		t.Fatalf("a late span should not add more: egress_ip %v, want 3", got)
	}
	// Back to normal: only orderbox0001 is running, and [0, 4] records 4 minutes
	c.runAt(4)
	if got := c.tenantIP("t1"); !near(got, 7) {
		t.Fatalf("back to normal: egress_ip %v, want 7", got)
	}
}

// Two control tasks meter two boxes of the same account at once: the account watermark is locked and the total is still one share.
func TestEgressIPConcurrentTasksAgainstPostgres(t *testing.T) {
	pools := openTestDBs(t, 2)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	if _, err := pools[0].Exec(`INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t1', 1, 'one')`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"concbox00001", "concbox00002", "concbox00003"} {
		if _, err := pools[0].Exec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, placement_kind, size, egress, employee, instance_id, scene_host, box_token, claimed_at, ready_at)
			VALUES ($1, 't1', 'ready', 'snapshot', 'spot', 'microvm', 1, 'dedicated', true, 'i-'||$1, $1||'.box.test', 'tok-'||$1, $2, $2)`, id, now.Add(-10*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	for round := 0; round < 5; round++ {
		at := now.Add(time.Duration(round) * time.Minute)
		errs := make(chan error, len(pools))
		for _, p := range pools {
			m := NewMeter(p, SeedRates, fakeEgress{}, fakeStorage{})
			m.now = func() time.Time { return at }
			go func() { errs <- m.MeterRuntime(context.Background()) }()
		}
		for range pools {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
	}
	var ip, rt float64
	if err := pools[0].QueryRow(`SELECT COALESCE(sum(quantity) FILTER (WHERE kind = 'egress_ip'), 0), COALESCE(sum(quantity) FILTER (WHERE kind = $1), 0) FROM usage_events`, KindBoxRuntimeMicroVM).Scan(&ip, &rt); err != nil {
		t.Fatal(err)
	}
	if !near(ip, 14) || !near(rt, 42) {
		t.Fatalf("egress_ip %v (want 14), runtime %v (want 3×14)", ip, rt)
	}
}

func TestDifferentResourcesAreMeteredSeparatelyButSharedResourceIsChargedOnce(t *testing.T) {
	c := newEgressIPCase(t)
	c.box("sameaa", "t1", "dedicated", 5)
	c.box("samebb", "t1", "dedicated", 5)
	c.box("otherc", "t1", "dedicated", 5)
	c.exec(`UPDATE boxes SET egress_id='second' WHERE id='otherc'`)
	c.runAt(0)
	var minutes float64
	if err := c.pool.QueryRow(`SELECT COALESCE(sum(quantity),0) FROM usage_events WHERE kind='egress_ip' AND tenant_id='t1'`).Scan(&minutes); err != nil {
		t.Fatal(err)
	}
	if math.Abs(minutes-10) > 0.001 {
		t.Fatalf("two IP resources for five minutes, regardless of three browsers: %v", minutes)
	}
}
