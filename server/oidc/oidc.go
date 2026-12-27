// Package oidc is ParallelPreview's own OpenID Connect issuer: a box gets a short-lived identity token and exchanges
// it for temporary credentials of a role in the customer's AWS account (AssumeRoleWithWebIdentity). No long-lived
// keys are involved, and ParallelPreview itself holds no access to the customer's account: the trust lives on the
// customer's own IAM role.
//
// Two public endpoints (AWS fetches them when an OIDC provider is created):
//
//	GET <issuer>/.well-known/openid-configuration
//	GET <issuer>/jwks
//
// The issuer is a deployment setting (OIDC_ISSUER) and does not follow control's public URL: customers' IAM providers
// and role trust policies name this URL, and changing it breaks all of them.
// Aliases (OIDC_ISSUER_ALIASES) are issuers on other domains of the same control server: discovery from such a domain
// returns that domain's own issuer and jwks_uri, with the same keys. A customer can first make the role trust both
// issuers; once OIDC_ISSUER is switched to the alias, tokens are signed with it, and customers don't all have to
// change on the same day.
//
// The signing key (RSA 2048, RS256, the only one AWS accepts) is stored in oidc_keys, with the private key encrypted
// by SECRETS_KEY; all control servers share the same key.
package oidc

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// Cipher is the SECRETS_KEY symmetric key (boxes.Cipher implements it).
type Cipher interface {
	Encrypt(plaintext string) ([]byte, error)
	Decrypt(ciphertext []byte) (string, error)
}

type Issuer struct {
	db      *sql.DB
	cipher  Cipher
	url     string   // issuer that signs identity tokens, e.g. https://api.parallelsandbox.com/oidc
	aliases []string // issuers that also answer discovery, e.g. https://api.parallelpreview.com/oidc

	mu   sync.Mutex
	kid  string
	key  *rsa.PrivateKey
	keys []publicKey // all public keys; old ones stay during key rotation
	now  func() time.Time
}

type publicKey struct {
	kid string
	pub *rsa.PublicKey
}

// New: issuer signs identity tokens (including /oidc); aliases are issuers that also answer discovery.
func New(db *sql.DB, cipher Cipher, issuer string, aliases []string) *Issuer {
	i := &Issuer{db: db, cipher: cipher, url: strings.TrimRight(issuer, "/"), now: time.Now}
	for _, a := range aliases {
		if a = strings.TrimRight(a, "/"); a != "" && a != i.url {
			i.aliases = append(i.aliases, a)
		}
	}
	return i
}

// issuerFor returns the issuer for this Host: the alias if the host is an alias domain, the signing issuer otherwise.
func (i *Issuer) issuerFor(host string) string {
	host = strings.ToLower(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	for _, a := range i.aliases {
		if u, err := url.Parse(a); err == nil && strings.EqualFold(u.Hostname(), host) {
			return a
		}
	}
	return i.url
}

// URL is the issuer: the URL customers enter when creating the OIDC provider in AWS.
func (i *Issuer) URL() string { return i.url }

// Subject is the identity on the token: which environment of which tenant. Customers' role trust policies use it to
// limit scope.
func Subject(tenantID, environment string) string {
	return "tenant:" + tenantID + ":env:" + environment
}

const tokenTTL = 10 * time.Minute

// Mint signs an identity token for a box. aud is always sts.amazonaws.com (AWS requires it).
func (i *Issuer) Mint(ctx context.Context, subject, boxID string) (string, time.Time, error) {
	kid, key, err := i.signingKey(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	now := i.now().UTC()
	exp := now.Add(tokenTTL)
	header := map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid}
	claims := map[string]any{
		"iss": i.url,
		"sub": subject,
		"aud": "sts.amazonaws.com",
		"iat": now.Unix(),
		"nbf": now.Add(-30 * time.Second).Unix(),
		"exp": exp.Unix(),
		"box": boxID,
	}
	signing, err := joinSegments(header, claims)
	if err != nil {
		return "", time.Time{}, err
	}
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", time.Time{}, err
	}
	return signing + "." + b64(sig), exp, nil
}

func joinSegments(header, claims map[string]any) (string, error) {
	h, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	c, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	return b64(h) + "." + b64(c), nil
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// Register mounts the two public endpoints. AWS fetches discovery without credentials, so neither goes through
// tenant auth.
func (i *Issuer) Register(r gin.IRoutes) {
	r.GET("/oidc/.well-known/openid-configuration", i.discovery)
	r.GET("/oidc/jwks", i.jwks)
}

func (i *Issuer) discovery(c *gin.Context) {
	iss := i.issuerFor(c.Request.Host)
	c.JSON(http.StatusOK, gin.H{
		"issuer":                                iss,
		"jwks_uri":                              iss + "/jwks",
		"response_types_supported":              []string{"id_token"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"claims_supported":                      []string{"iss", "sub", "aud", "iat", "exp", "box"},
	})
}

func (i *Issuer) jwks(c *gin.Context) {
	keys, err := i.publicKeys(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	out := make([]gin.H, 0, len(keys))
	for _, k := range keys {
		out = append(out, gin.H{
			"kty": "RSA",
			"use": "sig",
			"alg": "RS256",
			"kid": k.kid,
			"n":   b64(k.pub.N.Bytes()),
			"e":   b64(big.NewInt(int64(k.pub.E)).Bytes()),
		})
	}
	c.Header("Cache-Control", "public, max-age=300")
	c.JSON(http.StatusOK, gin.H{"keys": out})
}

// signingKey returns the current key: read the table first, and generate and insert one if there is none (when several
// control servers start at once, a unique index stops the extras and they read back the key another one wrote).
func (i *Issuer) signingKey(ctx context.Context) (string, *rsa.PrivateKey, error) {
	i.mu.Lock()
	if i.key != nil {
		kid, key := i.kid, i.key
		i.mu.Unlock()
		return kid, key, nil
	}
	i.mu.Unlock()

	kid, key, err := i.loadNewest(ctx)
	if err != nil {
		return "", nil, err
	}
	if key == nil {
		kid, key, err = i.generate(ctx)
		if err != nil {
			return "", nil, err
		}
	}
	i.mu.Lock()
	i.kid, i.key = kid, key
	i.mu.Unlock()
	return kid, key, nil
}

func (i *Issuer) loadNewest(ctx context.Context) (string, *rsa.PrivateKey, error) {
	var kid string
	var enc []byte
	err := i.db.QueryRowContext(ctx, `SELECT kid, private_key FROM oidc_keys ORDER BY created_at DESC LIMIT 1`).Scan(&kid, &enc)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("read oidc_keys: %w", err)
	}
	key, err := i.decodeKey(enc)
	if err != nil {
		return "", nil, err
	}
	return kid, key, nil
}

func (i *Issuer) generate(ctx context.Context) (string, *rsa.PrivateKey, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", nil, err
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	enc, err := i.cipher.Encrypt(string(pemBytes))
	if err != nil {
		return "", nil, err
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(pubDER)
	kid := b64(sum[:])
	if _, err := i.db.ExecContext(ctx,
		`INSERT INTO oidc_keys (kid, private_key) VALUES ($1, $2) ON CONFLICT (kid) DO NOTHING`, kid, enc); err != nil {
		return "", nil, fmt.Errorf("write oidc_keys: %w", err)
	}
	// On a simultaneous start another server's key may have gone in first; the newest in the table always wins.
	gotKid, got, err := i.loadNewest(ctx)
	if err != nil || got == nil {
		return kid, key, err
	}
	return gotKid, got, nil
}

func (i *Issuer) decodeKey(enc []byte) (*rsa.PrivateKey, error) {
	pemText, err := i.cipher.Decrypt(enc)
	if err != nil {
		return nil, fmt.Errorf("decrypt oidc private key: %w", err)
	}
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("oidc private key is not PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("oidc private key is not RSA")
	}
	return key, nil
}

func (i *Issuer) publicKeys(ctx context.Context) ([]publicKey, error) {
	rows, err := i.db.QueryContext(ctx, `SELECT kid, private_key FROM oidc_keys ORDER BY created_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("read oidc_keys: %w", err)
	}
	defer rows.Close()
	var out []publicKey
	for rows.Next() {
		var kid string
		var enc []byte
		if err := rows.Scan(&kid, &enc); err != nil {
			return nil, err
		}
		key, err := i.decodeKey(enc)
		if err != nil {
			return nil, err
		}
		out = append(out, publicKey{kid: kid, pub: &key.PublicKey})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		if _, _, err := i.signingKey(ctx); err != nil {
			return nil, err
		}
		i.mu.Lock()
		out = append(out, publicKey{kid: i.kid, pub: &i.key.PublicKey})
		i.mu.Unlock()
	}
	return out, nil
}
