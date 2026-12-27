// Package leader picks one control instance among several to run the loops only one may run (spare pool, host pool,
// reaper), using a Postgres session advisory lock.
package leader

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"log"
	"strconv"
	"time"
)

// leader.go — the lock is tied to one dedicated connection, so losing the connection loses the lock:
//   - The leader runs a query on that connection every Check; if it doesn't return within Check, the leader assumes it
//     is no longer leader, stops lead, then discards the connection.
//   - That connection sets idle_session_timeout = Lease: if the leader hangs, its task is killed, or the network drops
//     so queries can't be sent, the database ends the session and releases the lock within Lease.
//   - Other instances try pg_try_advisory_lock every Retry; after getting it they wait 2×Check (the longest the previous
//     leader takes to notice it lost its connection) before starting, so even when the database releases the lock
//     first (restart, failover, idle session reaped) two instances never run at once.
// The lock key is derived from current_schema() plus the name, so different schemas on the same database (e.g. tests)
// don't interfere.

type Elector struct {
	db    *sql.DB
	name  string
	Retry time.Duration
	Check time.Duration
	Lease time.Duration
}

func New(db *sql.DB, name string) *Elector {
	return &Elector{db: db, name: name, Retry: 5 * time.Second, Check: 5 * time.Second, Lease: 30 * time.Second}
}

// Run keeps electing until ctx ends. When elected it calls lead; on stepping down (connection lost, lead returned on
// its own, ctx ended) it cancels lead's ctx and waits for it to return before releasing the lock.
func (e *Elector) Run(ctx context.Context, lead func(ctx context.Context)) {
	for ctx.Err() == nil {
		conn, err := e.acquire(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("[leader] %s: acquiring lock failed: %v", e.name, err)
		}
		if conn != nil {
			e.serve(ctx, conn, lead)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(e.Retry):
		}
	}
}

// acquire returns the dedicated connection holding the lock, or nil if another instance holds it.
func (e *Elector) acquire(ctx context.Context) (*sql.Conn, error) {
	conn, err := e.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var got bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtextextended(current_schema() || '/' || $1, 0))`, e.name).Scan(&got); err != nil {
		discard(conn)
		return nil, err
	}
	if !got {
		conn.Close()
		return nil, nil
	}
	if _, err := conn.ExecContext(ctx, `SELECT set_config('idle_session_timeout', $1, false)`, strconv.FormatInt(e.Lease.Milliseconds(), 10)); err != nil {
		discard(conn)
		return nil, err
	}
	return conn, nil
}

func (e *Elector) serve(ctx context.Context, conn *sql.Conn, lead func(context.Context)) {
	leadCtx, cancel := context.WithCancel(ctx)
	var done chan struct{}
	start := time.NewTimer(2 * e.Check)
	defer start.Stop()
	check := time.NewTicker(e.Check)
	defer check.Stop()
	healthy := true
	reason := "ctx done"
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-start.C:
			log.Printf("[leader] %s elected", e.name)
			done = make(chan struct{})
			go func() {
				defer close(done)
				lead(leadCtx)
			}()
		case <-done:
			reason = "lead returned"
			break loop
		case <-check.C:
			if err := e.ping(conn); err != nil {
				healthy, reason = false, "lock connection failed: "+err.Error()
				break loop
			}
		}
	}
	cancel()
	if done != nil {
		<-done
		log.Printf("[leader] %s stepped down (%s)", e.name, reason)
	}
	// A healthy connection is discarded right away, releasing the lock at once. A broken one may still have a query
	// stuck on it, and discarding waits for that query, so don't wait for it here.
	if healthy {
		discard(conn)
	} else {
		go discard(conn)
	}
}

// ping runs a query on the lock connection. When the network drops, lib/pq queries don't always honor ctx, so it
// keeps its own timer.
func (e *Elector) ping(conn *sql.Conn) error {
	res := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), e.Check)
		defer cancel()
		_, err := conn.ExecContext(ctx, `SELECT 1`)
		res <- err
	}()
	select {
	case err := <-res:
		return err
	case <-time.After(e.Check):
		return context.DeadlineExceeded
	}
}

// discard closes the connection without returning it to the pool: once the session ends its advisory lock is
// released, and the changed idle_session_timeout doesn't leak into other queries.
func discard(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}
