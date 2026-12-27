package pool

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/db"
	"github.com/parallel-preview/parallelpreview/server/leader"
	"github.com/parallel-preview/parallelpreview/server/migrations"
)

// Two control tasks both run the spare pool (separate connection pools, same database), but only the leader works:
// the pool is topped up to want, not once per task.
func TestPoolRunsOnlyOnLeader(t *testing.T) {
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	ctx := context.Background()
	schema := fmt.Sprintf("pool_test_%d", time.Now().UnixNano()%1_000_000_000)
	var pools []*boxes.Store
	var electors []*leader.Elector
	for i := 0; i < 2; i++ {
		p, err := db.Open(ctx, uri, schema)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { p.Close() })
		if i == 0 {
			if err := db.Migrate(ctx, p, schema, migrations.FS); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = p.Exec(`DROP SCHEMA ` + schema + ` CASCADE`) })
		}
		e := leader.New(p, "pool-test")
		e.Retry, e.Check, e.Lease = 50*time.Millisecond, 100*time.Millisecond, 2*time.Second
		pools = append(pools, boxes.NewStore(p))
		electors = append(electors, e)
	}
	launchers := []*fakeLauncher{{}, {}}
	runCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for i := range pools {
		m := testManager(pools[i], launchers[i], 2)
		m.interval = 20 * time.Millisecond
		wg.Add(1)
		go func() {
			defer wg.Done()
			electors[i].Run(runCtx, m.Run)
		}()
	}
	time.Sleep(1500 * time.Millisecond)
	cancel()
	wg.Wait()
	if n := len(launchers[0].launched) + len(launchers[1].launched); n != 2 {
		t.Fatalf("the two tasks together should launch only 2 spares, launched %d", n)
	}
	reported, booting, err := pools[0].CountSpare(ctx)
	if err != nil || reported+booting != 2 {
		t.Fatalf("spare pool should have exactly 2: reported=%d booting=%d %v", reported, booting, err)
	}
}
