package keys

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/parallel-preview/parallelpreview/server/db"
	"github.com/parallel-preview/parallelpreview/server/migrations"
)

func TestGenerateHashPrefix(t *testing.T) {
	a, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Generate()
	if a == b {
		t.Fatal("two keys must not be equal")
	}
	if !strings.HasPrefix(a, Prefix) || len(a) != len(Prefix)+secretLength {
		t.Fatalf("wrong format: %s", a)
	}
	for _, c := range strings.TrimPrefix(a, Prefix) {
		if !strings.ContainsRune(base62Alphabet, c) {
			t.Fatalf("contains a non-base62 character: %q", c)
		}
	}
	if Hash(a) == Hash(b) || len(Hash(a)) != 64 {
		t.Fatal("hash must be 64 hex characters and differ between keys")
	}
	if Hash(a) != Hash(a) {
		t.Fatal("hash must be reproducible")
	}
	if strings.Contains(Hash(a), strings.TrimPrefix(a, Prefix)[:8]) {
		t.Fatal("hash must not reveal the plaintext")
	}
	if p := DisplayPrefix(a); p != a[:len(Prefix)+displayPrefixLen] {
		t.Fatalf("prefix should be the first %d characters: %s", displayPrefixLen, p)
	}
	if !Looks(a) || Looks("pss_abc") {
		t.Fatal("Looks gave the wrong answer")
	}
}

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	ctx := context.Background()
	schema := "control_test_keys"
	pool, err := db.Open(ctx, uri, schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	if _, err := pool.ExecContext(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, pool, schema, migrations.FS); err != nil {
		t.Fatal(err)
	}
	return pool
}

func TestStoreAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	ctx := context.Background()
	if _, err := pool.ExecContext(ctx, `INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t1', 1, 'alice'), ('t2', 2, 'bob')`); err != nil {
		t.Fatal(err)
	}
	store := &Store{DB: pool}

	key, plaintext, err := store.Create(ctx, "t1", "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if key.Prefix != DisplayPrefix(plaintext) || key.Name != "laptop" {
		t.Fatalf("wrong key returned: %+v", key)
	}
	var stored string
	if err := pool.QueryRowContext(ctx, `SELECT key_hash FROM api_keys WHERE id = $1`, key.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != Hash(plaintext) || stored == plaintext {
		t.Fatal("the table must store only the SHA-256")
	}

	tenantID, keyID, err := store.Authenticate(ctx, plaintext)
	if err != nil || tenantID != "t1" || keyID != key.ID {
		t.Fatalf("authentication failed: %v %s %s", err, tenantID, keyID)
	}
	list, err := store.List(ctx, "t1")
	if err != nil || len(list) != 1 || list[0].LastUsedAt == nil {
		t.Fatalf("list should have one key with last_used_at updated: %v %+v", err, list)
	}
	tampered := plaintext[:len(plaintext)-1] + "x"
	if plaintext[len(plaintext)-1] == 'x' {
		tampered = plaintext[:len(plaintext)-1] + "y"
	}
	if _, _, err := store.Authenticate(ctx, tampered); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("a key with one character changed should be invalid: %v", err)
	}
	if _, _, err := store.Authenticate(ctx, "psbx_short"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("a key of the wrong length should be invalid: %v", err)
	}

	if err := store.Revoke(ctx, "t2", key.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another tenant must not be able to revoke: %v", err)
	}
	if err := store.Revoke(ctx, "t1", key.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Authenticate(ctx, plaintext); !errors.Is(err, ErrRevoked) {
		t.Fatalf("key should stop working after revoke: %v", err)
	}
	if err := store.Revoke(ctx, "t1", key.ID); err != nil {
		t.Fatalf("revoking twice should succeed: %v", err)
	}
	if _, _, err := store.Create(ctx, "t1", strings.Repeat("n", maxNameLength+1)); !errors.Is(err, ErrBadName) {
		t.Fatalf("a name that is too long should be rejected: %v", err)
	}
}
