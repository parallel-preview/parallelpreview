package keys

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

// Prefix starts every API key; 40 base62 characters follow it.
const Prefix = "psbx_"

const (
	secretLength      = 40
	displayPrefixLen  = 8
	maxNameLength     = 64
	lastUsedThrottle  = time.Minute
	base62Alphabet    = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	idBytes           = 10
	revokedKeyMessage = "API key revoked"
)

var (
	ErrNotFound   = errors.New("API key not found")
	ErrInvalidKey = errors.New("invalid API key")
	ErrRevoked    = errors.New(revokedKeyMessage)
	ErrBadName    = fmt.Errorf("name is at most %d characters", maxNameLength)
)

type Key struct {
	ID         string     `json:"id"`
	TenantID   string     `json:"-"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
	RevokedAt  *time.Time `json:"revokedAt"`
}

// Generate makes a new key's plaintext: psbx_ plus 40 base62 characters (about 238 bits).
func Generate() (string, error) {
	buf := make([]byte, secretLength)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(Prefix)
	for _, c := range buf {
		b.WriteByte(base62Alphabet[int(c)%len(base62Alphabet)])
	}
	return b.String(), nil
}

// Hash is the value stored in the table: the SHA-256 hex of the whole plaintext.
func Hash(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// DisplayPrefix is the start shown in lists so people can tell keys apart: psbx_ plus the first 8 characters.
func DisplayPrefix(plaintext string) string {
	rest := strings.TrimPrefix(plaintext, Prefix)
	if len(rest) > displayPrefixLen {
		rest = rest[:displayPrefixLen]
	}
	return Prefix + rest
}

// Looks reports whether a Bearer value looks like an API key; auth uses it to tell session tokens from API keys.
func Looks(bearer string) bool {
	return strings.HasPrefix(bearer, Prefix)
}

type Store struct {
	DB *sql.DB
}

func newID() (string, error) {
	buf := make([]byte, idBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// Create makes a key; the plaintext is returned only here, once.
func (s *Store) Create(ctx context.Context, tenantID, name string) (Key, string, error) {
	name = strings.TrimSpace(name)
	if len(name) > maxNameLength {
		return Key{}, "", ErrBadName
	}
	plaintext, err := Generate()
	if err != nil {
		return Key{}, "", err
	}
	id, err := newID()
	if err != nil {
		return Key{}, "", err
	}
	k := Key{ID: id, TenantID: tenantID, Name: name, Prefix: DisplayPrefix(plaintext)}
	err = s.DB.QueryRowContext(ctx, `
		INSERT INTO api_keys (id, tenant_id, name, prefix, key_hash)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING created_at`, k.ID, tenantID, name, k.Prefix, Hash(plaintext)).Scan(&k.CreatedAt)
	if err != nil {
		return Key{}, "", fmt.Errorf("create api_key: %w", err)
	}
	return k, plaintext, nil
}

// List lists the keys the tenant created by hand, including revoked ones (revoked_at set); keys issued by OAuth
// grants are not listed.
func (s *Store) List(ctx context.Context, tenantID string) ([]Key, error) {
	rows, err := s.DB.QueryContext(ctx, `
		SELECT id, tenant_id, name, prefix, created_at, last_used_at, revoked_at
		FROM api_keys WHERE tenant_id = $1 AND client_id IS NULL
		ORDER BY created_at DESC`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Key{}
	for rows.Next() {
		var k Key
		var lastUsed, revoked sql.NullTime
		if err := rows.Scan(&k.ID, &k.TenantID, &k.Name, &k.Prefix, &k.CreatedAt, &lastUsed, &revoked); err != nil {
			return nil, err
		}
		if lastUsed.Valid {
			t := lastUsed.Time
			k.LastUsedAt = &t
		}
		if revoked.Valid {
			t := revoked.Time
			k.RevokedAt = &t
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// Revoke revokes one of the tenant's own keys; revoking an already revoked key succeeds.
// A key issued by OAuth is revoked together with its whole grant, or the refresh token could still mint new ones.
func (s *Store) Revoke(ctx context.Context, tenantID, id string) error {
	var grant sql.NullString
	err := s.DB.QueryRowContext(ctx, `
		UPDATE api_keys SET revoked_at = COALESCE(revoked_at, now())
		WHERE id = $1 AND tenant_id = $2 RETURNING grant_id`, id, tenantID).Scan(&grant)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil || !grant.Valid {
		return err
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE oauth_grants SET revoked_at = COALESCE(revoked_at, now()) WHERE id = $1`, grant.String); err != nil {
		return err
	}
	return s.RevokeGrant(ctx, nil, grant.String)
}

// Authenticate finds a key by its plaintext and returns the tenant id and key id; last_used_at is written only when
// it is more than a minute old.
func (s *Store) Authenticate(ctx context.Context, plaintext string) (tenantID, keyID string, err error) {
	if !Looks(plaintext) || len(plaintext) != len(Prefix)+secretLength {
		return "", "", ErrInvalidKey
	}
	var revoked, lastUsed, expires sql.NullTime
	err = s.DB.QueryRowContext(ctx, `
		SELECT id, tenant_id, revoked_at, last_used_at, expires_at FROM api_keys WHERE key_hash = $1`,
		Hash(plaintext)).Scan(&keyID, &tenantID, &revoked, &lastUsed, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrInvalidKey
	}
	if err != nil {
		return "", "", err
	}
	if revoked.Valid {
		return "", "", ErrRevoked
	}
	if expires.Valid && !expires.Time.After(time.Now()) {
		return "", "", ErrInvalidKey
	}
	if !lastUsed.Valid || time.Since(lastUsed.Time) > lastUsedThrottle {
		if _, err := s.DB.ExecContext(ctx, `UPDATE api_keys SET last_used_at = now() WHERE id = $1`, keyID); err != nil {
			log.Printf("[keys] update last_used_at failed key=%s: %v", keyID, err)
		}
	}
	return tenantID, keyID, nil
}

// Queryer is the one method *sql.DB and *sql.Tx share, so CreateOAuth can run inside the caller's transaction.
type Queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// CreateOAuth issues an OAuth access token: same format as a manual key (psbx_ plus 40 characters), plus a client,
// grant and expiry.
func (s *Store) CreateOAuth(ctx context.Context, q Queryer, tenantID, clientName, clientID, grantID string, ttl time.Duration) (Key, string, error) {
	if q == nil {
		q = s.DB
	}
	name := []rune(strings.TrimSpace(clientName))
	if len(name) > maxNameLength {
		name = name[:maxNameLength]
	}
	plaintext, err := Generate()
	if err != nil {
		return Key{}, "", err
	}
	id, err := newID()
	if err != nil {
		return Key{}, "", err
	}
	k := Key{ID: id, TenantID: tenantID, Name: string(name), Prefix: DisplayPrefix(plaintext)}
	err = q.QueryRowContext(ctx, `
		INSERT INTO api_keys (id, tenant_id, name, prefix, key_hash, client_id, grant_id, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, now() + $8 * interval '1 second')
		RETURNING created_at`, k.ID, tenantID, k.Name, k.Prefix, Hash(plaintext), clientID, grantID, int64(ttl/time.Second)).Scan(&k.CreatedAt)
	if err != nil {
		return Key{}, "", fmt.Errorf("create oauth key: %w", err)
	}
	return k, plaintext, nil
}

// RevokeGrant revokes every access key under one grant.
func (s *Store) RevokeGrant(ctx context.Context, q interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, grantID string) error {
	if q == nil {
		q = s.DB
	}
	_, err := q.ExecContext(ctx, `UPDATE api_keys SET revoked_at = COALESCE(revoked_at, now()) WHERE grant_id = $1`, grantID)
	return err
}
