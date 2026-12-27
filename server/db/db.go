// Package db handles the control server's Postgres connection and SQL migrations.
// All tables live in the schema named by POSTGRES_SCHEMA (default control).
package db

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"regexp"
	"time"

	_ "github.com/lib/pq"
)

var schemaNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// Open connects to Postgres, pins search_path and application_name on the connection, and pings before returning.
func Open(ctx context.Context, uri, schema string) (*sql.DB, error) {
	if !schemaNameRe.MatchString(schema) {
		return nil, fmt.Errorf("invalid schema name: %q", schema)
	}
	u, err := url.Parse(uri)
	if err != nil || u.Scheme == "" {
		return nil, fmt.Errorf("POSTGRES_URI is not a valid postgres:// URL")
	}
	q := u.Query()
	q.Set("search_path", schema)
	q.Set("application_name", "control")
	u.RawQuery = q.Encode()

	pool, err := sql.Open("postgres", u.String())
	if err != nil {
		return nil, fmt.Errorf("sql.Open: %w", err)
	}
	pool.SetMaxOpenConns(20)
	pool.SetMaxIdleConns(4)
	pool.SetConnMaxLifetime(30 * time.Minute)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.PingContext(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return pool, nil
}
