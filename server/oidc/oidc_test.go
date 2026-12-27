package oidc

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"database/sql"

	"github.com/gin-gonic/gin"
	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/db"
	"github.com/parallel-preview/parallelpreview/server/migrations"
)

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	schema := fmt.Sprintf("oidc_test_%d", time.Now().UnixNano()%1_000_000_000)
	ctx := context.Background()
	pool, err := db.Open(ctx, uri, schema)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, pool, schema, migrations.FS); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		pool.Close()
	})
	return pool
}

func testIssuer(t *testing.T) *Issuer {
	t.Helper()
	cipher, err := boxes.NewCipher(base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")))
	if err != nil {
		t.Fatal(err)
	}
	return New(openTestDB(t), cipher, "https://api.parallelpreview.com/oidc/", []string{"https://api.example.com/oidc"})
}

// A minted identity token must verify with the public key in JWKS, with the claims AWS trust policies look at.
func TestMintAndVerify(t *testing.T) {
	i := testIssuer(t)
	if i.URL() != "https://api.parallelpreview.com/oidc" {
		t.Fatalf("issuer=%q", i.URL())
	}
	token, exp, err := i.Mint(context.Background(), Subject("t1", "dev"), "box1")
	if err != nil {
		t.Fatal(err)
	}
	if time.Until(exp) > tokenTTL+time.Minute || time.Until(exp) < time.Minute {
		t.Fatalf("expiry %v", exp)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", token)
	}
	var header struct{ Alg, Typ, Kid string }
	decodeSeg(t, parts[0], &header)
	if header.Alg != "RS256" || header.Typ != "JWT" || header.Kid == "" {
		t.Fatalf("header: %+v", header)
	}
	var claims struct {
		Iss, Sub, Aud, Box string
		Exp, Iat           int64
	}
	decodeSeg(t, parts[1], &claims)
	if claims.Iss != i.URL() || claims.Sub != "tenant:t1:env:dev" || claims.Aud != "sts.amazonaws.com" || claims.Box != "box1" {
		t.Fatalf("claims: %+v", claims)
	}

	// Verify the signature with the public key from JWKS (as AWS does).
	gin.SetMode(gin.TestMode)
	r := gin.New()
	i.Register(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/oidc/jwks", nil))
	if w.Code != 200 {
		t.Fatalf("jwks HTTP %d", w.Code)
	}
	var jwks struct {
		Keys []struct{ Kty, Use, Alg, Kid, N, E string } `json:"keys"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &jwks); err != nil {
		t.Fatal(err)
	}
	if len(jwks.Keys) != 1 || jwks.Keys[0].Kid != header.Kid || jwks.Keys[0].Alg != "RS256" || jwks.Keys[0].Kty != "RSA" {
		t.Fatalf("jwks: %+v", jwks)
	}
	nBytes, err := base64.RawURLEncoding.DecodeString(jwks.Keys[0].N)
	if err != nil {
		t.Fatal(err)
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(jwks.Keys[0].E)
	if err != nil {
		t.Fatal(err)
	}
	pub := &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: int(new(big.Int).SetBytes(eBytes).Int64())}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("signature verification failed: %v", err)
	}
}

// Discovery must point at the same issuer and jwks URL (AWS fetches it when creating an OIDC provider).
func TestDiscovery(t *testing.T) {
	i := testIssuer(t)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	i.Register(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/oidc/.well-known/openid-configuration", nil))
	if w.Code != 200 {
		t.Fatalf("HTTP %d", w.Code)
	}
	var doc struct {
		Issuer  string   `json:"issuer"`
		JWKSURI string   `json:"jwks_uri"`
		Algs    []string `json:"id_token_signing_alg_values_supported"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Issuer != i.URL() || doc.JWKSURI != i.URL()+"/jwks" || len(doc.Algs) != 1 || doc.Algs[0] != "RS256" {
		t.Fatalf("discovery: %+v", doc)
	}
}

// Both issuers work: discovery from the alias domain returns the alias's own issuer and jwks_uri (AWS fetches by the
// provider URL), with the same keys in JWKS; identity tokens and ALB health checks use OIDC_ISSUER.
func TestDiscoveryPerIssuer(t *testing.T) {
	i := testIssuer(t)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	i.Register(r)
	get := func(host, path string) []byte {
		req := httptest.NewRequest("GET", path, nil)
		req.Host = host
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("%s%s: HTTP %d", host, path, w.Code)
		}
		return w.Body.Bytes()
	}
	for host, want := range map[string]string{
		"api.parallelpreview.com": "https://api.parallelpreview.com/oidc",
		"API.Example.com:443":     "https://api.example.com/oidc",
		"10.61.1.2:8080":          "https://api.parallelpreview.com/oidc",
	} {
		var doc struct {
			Issuer  string `json:"issuer"`
			JWKSURI string `json:"jwks_uri"`
		}
		if err := json.Unmarshal(get(host, "/oidc/.well-known/openid-configuration"), &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Issuer != want || doc.JWKSURI != want+"/jwks" {
			t.Errorf("%s: %+v", host, doc)
		}
	}
	if string(get("api.example.com", "/oidc/jwks")) != string(get("api.parallelpreview.com", "/oidc/jwks")) {
		t.Fatal("both domains' JWKS must hold the same keys")
	}
	token, _, err := i.Mint(context.Background(), Subject("t1", "dev"), "box1")
	if err != nil {
		t.Fatal(err)
	}
	var claims struct{ Iss string }
	decodeSeg(t, strings.Split(token, ".")[1], &claims)
	if claims.Iss != "https://api.parallelpreview.com/oidc" {
		t.Fatalf("identity token should be signed as OIDC_ISSUER: %q", claims.Iss)
	}
}

// During a rolling update two control servers use their own issuers and the same signing key.
func TestSigningKeyShared(t *testing.T) {
	i := testIssuer(t)
	first, _, err := i.Mint(context.Background(), Subject("t1", "dev"), "box1")
	if err != nil {
		t.Fatal(err)
	}
	other := New(i.db, i.cipher, "https://api.example.com/oidc", []string{i.URL()})
	second, _, err := other.Mint(context.Background(), Subject("t1", "dev"), "box2")
	if err != nil {
		t.Fatal(err)
	}
	if kid(t, first) != kid(t, second) {
		t.Fatal("both control servers should use the same key")
	}
	for issuer, token := range map[string]string{i.URL(): first, other.URL(): second} {
		var claims struct{ Iss string }
		decodeSeg(t, strings.Split(token, ".")[1], &claims)
		if claims.Iss != issuer {
			t.Fatalf("iss=%q, want %q", claims.Iss, issuer)
		}
	}
}

func kid(t *testing.T, token string) string {
	t.Helper()
	var header struct{ Kid string }
	decodeSeg(t, strings.Split(token, ".")[0], &header)
	return header.Kid
}

func decodeSeg(t *testing.T, seg string, v any) {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatal(err)
	}
}
