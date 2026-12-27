package db

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/parallel-preview/parallelpreview/server/migrations"
)

func TestLoadEmbeddedMigrations(t *testing.T) {
	list, err := Load(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"core"}
	if list[0].SkipIfExists != "tenants" {
		t.Errorf("baseline should declare skip-if-exists: tenants, got %q", list[0].SkipIfExists)
	}
	if len(list) < len(want) {
		t.Fatalf("only %d embedded migrations, want at least %d", len(list), len(want))
	}
	for i, name := range want {
		if list[i].Version != i+1 || list[i].Name != name {
			t.Errorf("migration %d should be %03d_%s, got %03d_%s", i+1, i+1, name, list[i].Version, list[i].Name)
		}
	}
}

func TestLoadRejectsGapDuplicateAndBadName(t *testing.T) {
	cases := map[string]fstest.MapFS{
		"gap": {
			"001_a.sql": {Data: []byte("select 1;")},
			"003_c.sql": {Data: []byte("select 1;")},
		},
		"duplicate": {
			"001_a.sql": {Data: []byte("select 1;")},
			"001_b.sql": {Data: []byte("select 1;")},
		},
		"bad name": {
			"1_a.sql": {Data: []byte("select 1;")},
		},
		"empty": {
			"001_a.sql": {Data: nil},
		},
		"not from one": {
			"002_a.sql": {Data: []byte("select 1;")},
		},
	}
	for name, fsys := range cases {
		if _, err := Load(fsys); err == nil {
			t.Errorf("%s should be rejected", name)
		}
	}
}

func TestOpenRejectsBadSchema(t *testing.T) {
	if _, err := Open(context.Background(), "postgres://u:p@localhost/x", "Control;drop"); err == nil || !strings.Contains(err.Error(), "schema") {
		t.Fatalf("invalid schema name should fail: %v", err)
	}
}

// TestMigrateAgainstPostgres needs TEST_POSTGRES_URI pointing at a usable Postgres; it is skipped otherwise.
// It runs twice to confirm idempotency, then checks every table exists and the status enums and unique keys hold.
func TestMigrateAgainstPostgres(t *testing.T) {
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	ctx := context.Background()
	schema := "control_test"
	pool, err := Open(ctx, uri, schema)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.ExecContext(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := Migrate(ctx, pool, schema, migrations.FS); err != nil {
			t.Fatalf("migrate run %d: %v", i+1, err)
		}
	}
	var n int
	if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations_core`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	list, _ := Load(migrations.FS)
	if n != len(list) {
		t.Fatalf("schema_migrations has %d rows, but there are %d migrations", n, len(list))
	}
	for _, table := range []string{"tenants", "api_keys", "boxes", "box_versions", "secrets", "takeovers", "usage_events", "relay_viewers"} {
		var exists bool
		if err := pool.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = $1 AND table_name = $2)`, schema, table).Scan(&exists); err != nil || !exists {
			t.Errorf("table %s was not created: %v", table, err)
		}
	}
	for _, table := range []string{"sessions", "tenant_identities", "wallet_cutover_state"} {
		var exists bool
		if err := pool.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = $1 AND table_name = $2)`, schema, table).Scan(&exists); err != nil || exists {
			t.Errorf("table %s should not be in the core baseline: %v", table, err)
		}
	}

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustFail := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.ExecContext(ctx, q, args...); err == nil {
			t.Fatalf("should be rejected by a constraint: %s", q)
		}
	}
	mustExec(`INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t1', 1, 'alice')`)
	mustFail(`INSERT INTO tenants (id, github_user_id, github_login, plan) VALUES ('t2', 2, 'bob', 'gold')`)
	mustExec(`INSERT INTO boxes (id, status, lifecycle, scene_host, box_token) VALUES ('abc123', 'spare', 'spot', 'abc123.box.example.com', 'tok1')`)
	mustFail(`INSERT INTO boxes (id, status, lifecycle, scene_host, box_token) VALUES ('ABC', 'spare', 'spot', 'x', 'tok2')`)
	mustFail(`INSERT INTO boxes (id, tenant_id, status, lifecycle, scene_host, box_token) VALUES ('def456', 't1', 'spare', 'spot', 'y', 'tok3')`)
	mustFail(`INSERT INTO boxes (id, status, lifecycle, scene_host, box_token) VALUES ('def456', 'running', 'spot', 'y', 'tok3')`)
	mustFail(`UPDATE boxes SET status = 'claimed' WHERE id = 'abc123'`)
	mustExec(`UPDATE boxes SET tenant_id = 't1', status = 'claimed', started_from = 'spare', claimed_at = now() WHERE id = 'abc123'`)
	mustExec(`INSERT INTO boxes (id, status, lifecycle, scene_host, box_token) VALUES ('spare2', 'spare', 'spot', 'spare2.box.example.com', 'tok4')`)
	mustExec(`UPDATE boxes SET status = 'interrupted', status_reason = 'spot reclaimed', terminated_at = now() WHERE id = 'spare2'`)
	mustExec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, scene_host, box_token, claimed_at) VALUES ('cold01', 't1', 'claimed', 'cold', 'on_demand', 'cold01.box.example.com', 'tok5', now())`)
	mustExec(`INSERT INTO usage_events (tenant_id, box_id, kind, quantity, unit, cost_usd, credits, at) VALUES ('t1', 'abc123', 'box_runtime_spot', 1, 'minute', 0.00111, 1.665, now())`)
	mustFail(`INSERT INTO usage_events (tenant_id, box_id, kind, quantity, unit, cost_usd, credits, at) VALUES ('t1', 'abc123', 'box_runtime_spot', 1, 'byte', 0.00111, 1.665, now())`)
	mustFail(`INSERT INTO usage_events (tenant_id, kind, quantity, unit, cost_usd, credits, at) VALUES ('t1', 'box_egress', 1, 'byte', 0, 0, now())`)
	mustExec(`INSERT INTO usage_events (tenant_id, kind, quantity, unit, cost_usd, credits, at) VALUES ('t1', 'log_write', 1024, 'byte', 0.0000008, 0.0012, now())`)
	// artifact_storage has at most one row per tenant per hour; log_storage, which the log service writes once per
	// project, is not limited.
	mustExec(`INSERT INTO usage_events (tenant_id, kind, quantity, unit, cost_usd, credits, at) VALUES ('t1', 'artifact_storage', 1, 'byte_hour', 0, 0, '2026-09-18T12:00:00Z')`)
	mustFail(`INSERT INTO usage_events (tenant_id, kind, quantity, unit, cost_usd, credits, at) VALUES ('t1', 'artifact_storage', 2, 'byte_hour', 0, 0, '2026-09-18T12:00:00Z')`)
	mustExec(`INSERT INTO usage_events (tenant_id, kind, quantity, unit, cost_usd, credits, at) VALUES ('t1', 'log_storage', 1, 'byte_hour', 0, 0, '2026-09-18T12:00:00Z')`)
	mustExec(`INSERT INTO usage_events (tenant_id, kind, quantity, unit, cost_usd, credits, at) VALUES ('t1', 'log_storage', 1, 'byte_hour', 0, 0, '2026-09-18T12:00:00Z')`)
	mustExec(`UPDATE boxes SET claim_lease_until = now() + interval '3 minutes' WHERE id = 'abc123'`)
	mustExec(`INSERT INTO relay_viewers (id, box_id) VALUES ('v1', 'abc123')`)
	mustFail(`INSERT INTO relay_viewers (id, box_id) VALUES ('v2', 'nosuchbox1')`)
	mustExec(`INSERT INTO takeovers (id, box_id, tenant_id, status, expires_at) VALUES ('tk1', 'abc123', 't1', 'waiting', now() + interval '30 minutes')`)
	mustFail(`INSERT INTO takeovers (id, box_id, tenant_id, status, expires_at) VALUES ('tk2', 'abc123', 't1', 'waiting', now() + interval '30 minutes')`)
	mustFail(`INSERT INTO takeovers (id, box_id, tenant_id, status, expires_at) VALUES ('tk3', 'cold01', 't1', 'active', now())`)
	mustExec(`INSERT INTO takeovers (id, box_id, tenant_id, status, expires_at, taken_at) VALUES ('tk4', 'cold01', 't1', 'active', now() + interval '30 minutes', now())`)
	mustExec(`UPDATE takeovers SET status = 'expired' WHERE id = 'tk4'`)
	mustFail(`UPDATE takeovers SET status = 'returned' WHERE id = 'tk4'`)
	mustExec(`UPDATE takeovers SET status = 'cancelled' WHERE id = 'tk1'`)
	mustExec(`INSERT INTO secrets (tenant_id, name, ciphertext) VALUES ('t1', 'GITHUB_TOKEN', '\x00'::bytea)`)
	mustFail(`INSERT INTO secrets (tenant_id, name, ciphertext) VALUES ('t1', 'github token', '\x00'::bytea)`)

	var lockedName string
	if err := pool.QueryRowContext(ctx, `SELECT name FROM schema_migrations_core WHERE version = 1`).Scan(&lockedName); err != nil || lockedName != "core" {
		t.Fatalf("schema_migrations_core version 1 should be core: %q %v", lockedName, err)
	}
	renamed := fstest.MapFS{"001_renamed.sql": {Data: []byte("select 1;")}}
	if err := Migrate(ctx, pool, schema, renamed); err == nil || !strings.Contains(err.Error(), "was applied as") {
		t.Fatalf("renaming an applied version should fail: %v", err)
	}
	_ = sql.ErrNoRows
}

// On a database whose tables already exist, the baseline is only recorded as applied; another set (the hosted
// version's billing tables) numbers and records on its own.
func TestMigrateSkipIfExistsAndSetsAgainstPostgres(t *testing.T) {
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	ctx := context.Background()
	schema := "control_test_sets"
	pool, err := Open(ctx, uri, schema)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.ExecContext(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`) })
	if _, err := pool.ExecContext(ctx, `CREATE SCHEMA `+schema+`; CREATE TABLE `+schema+`.already (id int)`); err != nil {
		t.Fatal(err)
	}
	base := fstest.MapFS{
		"001_base.sql": {Data: []byte("-- skip-if-exists: already\nCREATE TABLE already (id int); CREATE TABLE never (id int);")},
		"002_next.sql": {Data: []byte("CREATE TABLE next_one (id int);")},
	}
	if err := Migrate(ctx, pool, schema, base); err != nil {
		t.Fatalf("baseline should be skipped when the table exists: %v", err)
	}
	var never, next bool
	if err := pool.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL, to_regclass($2) IS NOT NULL`, schema+".never", schema+".next_one").Scan(&never, &next); err != nil {
		t.Fatal(err)
	}
	if never || !next {
		t.Fatalf("baseline should not run and the next version should: never=%v next=%v", never, next)
	}
	other := fstest.MapFS{"001_other.sql": {Data: []byte("CREATE TABLE other_set (id int);")}}
	if err := MigrateSet(ctx, pool, schema, "billing", other); err != nil {
		t.Fatalf("another set numbered from 001 should apply: %v", err)
	}
	var n int
	if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations_billing`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("schema_migrations_billing should have 1 row: %d %v", n, err)
	}
	if err := MigrateSet(ctx, pool, schema, "Bad;set", other); err == nil {
		t.Fatal("invalid set name should be rejected")
	}
}
