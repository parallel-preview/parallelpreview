package db

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"log"
	"regexp"
	"sort"
	"strconv"
	"time"
)

type Migration struct {
	Version int
	Name    string
	SQL     string
	// SkipIfExists is the table named on the file's first line, "-- skip-if-exists: <table>". If that table already
	// exists, this version is only recorded as applied, not run. The baseline (the squashed 001) uses it so that
	// databases whose tables were built by earlier migrations are left untouched.
	SkipIfExists string
}

// CoreSet is the set of migrations for the open-source core tables (server/migrations). Other sets (e.g. the hosted
// version's billing tables) number from 001 on their own and record what was applied in schema_migrations_<set>.
const CoreSet = "core"

var setNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,30}$`)

var skipIfExistsRe = regexp.MustCompile(`^-- skip-if-exists: ([a-z_][a-z0-9_]*)[ \t]*\r?\n`)

var fileNameRe = regexp.MustCompile(`^(\d{3})_([a-z0-9_]+)\.sql$`)

// migrateLockKey is the pg_advisory_lock key that serializes migrations when two control instances start at once.
const migrateLockKey = 0x70736278_0001

// Load reads NNN_name.sql from the root of fsys, checks the numbers run from 1 without gaps or duplicates, and
// returns them sorted by number.
func Load(fsys fs.FS) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	var out []Migration
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := fileNameRe.FindStringSubmatch(e.Name())
		if m == nil {
			return nil, fmt.Errorf("migration file name must be NNN_name.sql: %s", e.Name())
		}
		version, _ := strconv.Atoi(m[1])
		body, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			return nil, err
		}
		if len(body) == 0 {
			return nil, fmt.Errorf("migration is empty: %s", e.Name())
		}
		mig := Migration{Version: version, Name: m[2], SQL: string(body)}
		if sm := skipIfExistsRe.FindStringSubmatch(mig.SQL); sm != nil {
			mig.SkipIfExists = sm[1]
		}
		out = append(out, mig)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	for i, m := range out {
		if m.Version != i+1 {
			return nil, fmt.Errorf("migrations must be numbered consecutively from 001; file %d is %03d_%s", i+1, m.Version, m.Name)
		}
	}
	return out, nil
}

// Migrate applies the core set (CoreSet).
func Migrate(ctx context.Context, pool *sql.DB, schema string, fsys fs.FS) error {
	return MigrateSet(ctx, pool, schema, CoreSet, fsys)
}

// MigrateSet creates the schema, takes the advisory lock, and runs each not-yet-applied migration of set in its own
// transaction, recording it in schema_migrations_<set>.
// If an applied version's name doesn't match the file, it fails: a pushed migration must not be renamed or edited.
// A version with skip-if-exists is only recorded as applied when that table already exists.
func MigrateSet(ctx context.Context, pool *sql.DB, schema, set string, fsys fs.FS) error {
	migrations, err := Load(fsys)
	if err != nil {
		return err
	}
	if !schemaNameRe.MatchString(schema) {
		return fmt.Errorf("invalid schema name: %q", schema)
	}
	if !setNameRe.MatchString(set) {
		return fmt.Errorf("invalid migration set name: %q", set)
	}
	table := "schema_migrations_" + set
	conn, err := pool.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `CREATE SCHEMA IF NOT EXISTS `+schema); err != nil {
		return fmt.Errorf("create schema: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrateLockKey); err != nil {
		return fmt.Errorf("advisory lock: %w", err)
	}
	defer conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, migrateLockKey)

	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+schema+`.`+table+` (
		version    INTEGER PRIMARY KEY,
		name       TEXT NOT NULL,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
	)`); err != nil {
		return fmt.Errorf("%s: %w", table, err)
	}

	applied := map[int]string{}
	rows, err := conn.QueryContext(ctx, `SELECT version, name FROM `+schema+`.`+table)
	if err != nil {
		return err
	}
	for rows.Next() {
		var v int
		var n string
		if err := rows.Scan(&v, &n); err != nil {
			rows.Close()
			return err
		}
		applied[v] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, m := range migrations {
		if name, ok := applied[m.Version]; ok {
			if name != m.Name {
				return fmt.Errorf("migration %s %03d was applied as %q but the file is named %q", set, m.Version, name, m.Name)
			}
			continue
		}
		started := time.Now()
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		skip := false
		if m.SkipIfExists != "" {
			if err := tx.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, schema+"."+m.SkipIfExists).Scan(&skip); err != nil {
				tx.Rollback()
				return fmt.Errorf("migration %s %03d_%s: %w", set, m.Version, m.Name, err)
			}
		}
		if !skip {
			if _, err := tx.ExecContext(ctx, `SET LOCAL search_path TO `+schema); err != nil {
				tx.Rollback()
				return err
			}
			if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
				tx.Rollback()
				return fmt.Errorf("migration %s %03d_%s: %w", set, m.Version, m.Name, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+schema+`.`+table+` (version, name) VALUES ($1, $2)`, m.Version, m.Name); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s %03d_%s: record: %w", set, m.Version, m.Name, err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if skip {
			log.Printf("[migrate] %s %03d_%s: table %s already exists, recorded as applied", set, m.Version, m.Name, m.SkipIfExists)
		} else {
			log.Printf("[migrate] %s %03d_%s applied (%s)", set, m.Version, m.Name, time.Since(started).Round(time.Millisecond))
		}
	}
	return nil
}
