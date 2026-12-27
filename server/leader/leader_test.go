package leader

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/db"
)

// leader_test.go — two control instances (separate pools, same schema) compete for one lock; skipped without
// TEST_POSTGRES_URI.

func openPools(t *testing.T, n int) (string, []*sql.DB) {
	t.Helper()
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	ctx := context.Background()
	schema := fmt.Sprintf("leader_test_%d", time.Now().UnixNano()%1_000_000_000)
	var pools []*sql.DB
	for i := 0; i < n; i++ {
		p, err := db.Open(ctx, uri, schema)
		if err != nil {
			t.Fatal(err)
		}
		pools = append(pools, p)
	}
	// current_schema() is NULL unless this schema exists; in production the migration creates it.
	if _, err := pools[0].Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pools[0].Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		for _, p := range pools {
			p.Close()
		}
	})
	return schema, pools
}

func fast(e *Elector) *Elector {
	e.Retry, e.Check, e.Lease = 50*time.Millisecond, 150*time.Millisecond, 2*time.Second
	return e
}

// holder returns the backend pid holding this lock, or 0 if nobody does.
func holder(t *testing.T, pool *sql.DB, schema, name string) int {
	t.Helper()
	var pid int
	err := pool.QueryRow(`SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND granted AND objsubid = 1
		AND ((classid::bigint << 32) | objid::bigint) = hashtextextended($1 || '/' || $2, 0)`, schema, name).Scan(&pid)
	if err == sql.ErrNoRows {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

// term records each leader's start and end, to check terms don't overlap.
type term struct {
	who        string
	start, end time.Time
}

type recorder struct {
	mu      sync.Mutex
	terms   []*term
	running int
	overlap bool
}

func (r *recorder) lead(who string) func(ctx context.Context) {
	return func(ctx context.Context) {
		r.mu.Lock()
		r.running++
		if r.running > 1 {
			r.overlap = true
		}
		tm := &term{who: who, start: time.Now()}
		r.terms = append(r.terms, tm)
		r.mu.Unlock()
		<-ctx.Done()
		r.mu.Lock()
		r.running--
		tm.end = time.Now()
		r.mu.Unlock()
	}
}

// waitTerm waits until term n starts and returns who holds it.
func (r *recorder) waitTerm(t *testing.T, n int, within time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		if len(r.terms) >= n && r.terms[n-1].end.IsZero() {
			who := r.terms[n-1].who
			r.mu.Unlock()
			return who
		}
		r.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("term %[2]d did not start within %[1]s", within, n)
	return ""
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.terms)
}

func (r *recorder) check(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.overlap {
		t.Fatal("two instances ran lead at the same time")
	}
	for i := 1; i < len(r.terms); i++ {
		prev, next := r.terms[i-1], r.terms[i]
		if prev.end.IsZero() || !prev.end.Before(next.start) {
			t.Fatalf("term %d (%s) started before the previous term (%s) ended", i+1, next.who, prev.who)
		}
	}
}

func TestOneLeaderAndGracefulHandoff(t *testing.T) {
	_, pools := openPools(t, 2)
	rec := &recorder{}
	ctxs := map[string]context.CancelFunc{}
	var wg sync.WaitGroup
	for i, who := range []string{"a", "b"} {
		ctx, cancel := context.WithCancel(context.Background())
		ctxs[who] = cancel
		e := fast(New(pools[i], "loops"))
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.Run(ctx, rec.lead(who))
		}()
	}
	t.Cleanup(func() {
		for _, c := range ctxs {
			c()
		}
		wg.Wait()
	})

	first := rec.waitTerm(t, 1, 3*time.Second)
	// Once one is elected, the other keeps failing to get the lock.
	time.Sleep(600 * time.Millisecond)
	if n := rec.count(); n != 1 {
		t.Fatalf("leader should not change, but there have been %d terms", n)
	}
	// The stopped instance (SIGTERM) shuts lead down before releasing the lock, and the other takes over.
	ctxs[first]()
	if second := rec.waitTerm(t, 2, 3*time.Second); second == first {
		t.Fatal("the stopped instance must not be elected again")
	}
	rec.check(t)
}

// When the database kills the lock connection (restart, failover, pg_terminate_backend), the leader must notice and
// stop on its own, and the next term must start only after the previous one stopped.
func TestLeaderStepsDownWhenLockSessionDies(t *testing.T) {
	schema, pools := openPools(t, 3)
	admin := pools[2]
	rec := &recorder{}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for i, who := range []string{"a", "b"} {
		e := fast(New(pools[i], "loops"))
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.Run(ctx, rec.lead(who))
		}()
	}
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})

	rec.waitTerm(t, 1, 3*time.Second)
	pid := holder(t, admin, schema, "loops")
	if pid == 0 {
		t.Fatal("leader should hold the lock")
	}
	if _, err := admin.Exec(`SELECT pg_terminate_backend($1)`, pid); err != nil {
		t.Fatal(err)
	}
	// The next term may go to the other instance or back to the original leader; either way it must start after the
	// previous term stopped, on a new session.
	rec.waitTerm(t, 2, 3*time.Second)
	if pid2 := holder(t, admin, schema, "loops"); pid2 == 0 || pid2 == pid {
		t.Fatalf("the new term should hold a new session: %d → %d", pid, pid2)
	}
	rec.check(t)
}

// When the leader goes silent on the lock connection (hung, network down, task killed), the database ends that
// session after Lease and the lock is released with it.
func TestLeaseReleasesLockOfSilentLeader(t *testing.T) {
	schema, pools := openPools(t, 3)
	ctx := context.Background()
	silent := New(pools[0], "loops")
	silent.Lease = 300 * time.Millisecond
	conn, err := silent.acquire(ctx)
	if err != nil || conn == nil {
		t.Fatalf("the first instance should get the lock: %v", err)
	}
	defer discard(conn)
	other := New(pools[1], "loops")
	if c, err := other.acquire(ctx); err != nil || c != nil {
		t.Fatalf("the second instance should not get the lock while the first holds it: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for holder(t, pools[2], schema, "loops") != 0 {
		if time.Now().After(deadline) {
			t.Fatal("a session idle longer than Lease should be ended by the database")
		}
		time.Sleep(50 * time.Millisecond)
	}
	c, err := other.acquire(ctx)
	if err != nil || c == nil {
		t.Fatalf("the second instance should get the lock once released: %v", err)
	}
	discard(c)
	// The instance that failed to get the lock doesn't leave a reconfigured connection in the pool.
	var timeout string
	if err := pools[1].QueryRow(`SHOW idle_session_timeout`).Scan(&timeout); err != nil || timeout != "0" {
		t.Fatalf("pooled connections should not carry idle_session_timeout: %q %v", timeout, err)
	}
}
