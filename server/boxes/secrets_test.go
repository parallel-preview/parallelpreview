package boxes

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
)

func TestCipherRoundTrip(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	c, err := NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := c.Encrypt("hunter2")
	if err != nil {
		t.Fatal(err)
	}
	ct2, _ := c.Encrypt("hunter2")
	if string(ct) == string(ct2) {
		t.Fatal("nonce must differ per encryption")
	}
	got, err := c.Decrypt(ct)
	if err != nil || got != "hunter2" {
		t.Fatalf("decrypt: %q %v", got, err)
	}
	ct[len(ct)-1] ^= 1
	if _, err := c.Decrypt(ct); err == nil {
		t.Fatal("tampered ciphertext must fail")
	}
	if _, err := c.Decrypt([]byte("short")); err == nil {
		t.Fatal("short ciphertext must fail")
	}
	other, _ := NewCipher(base64.StdEncoding.EncodeToString([]byte("01234567890123456789012345678901")))
	if _, err := other.Decrypt(ct2); err == nil {
		t.Fatal("other key must fail")
	}
}

func TestCipherRejectsBadKey(t *testing.T) {
	for _, k := range []string{"", "not base64!", base64.StdEncoding.EncodeToString([]byte("too short"))} {
		if _, err := NewCipher(k); err == nil {
			t.Errorf("key %q must be rejected", k)
		}
	}
}

// Starting a box with a secret that does not exist: the error lists the names the account has and points to the app's Settings → Secrets (keys held by people never pass through the conversation).
func TestMissingSecretsErrorListsWhatTheAccountHas(t *testing.T) {
	pool, _ := openTestDB(t)
	p, _ := seedTenant(t, pool, "tenant-sec", PlanPro, 4101)
	svc := NewService(Deps{Store: NewStore(pool)})
	ctx := context.Background()
	e := svc.missingSecretsError(ctx, p.TenantID, []string{"VITE_GOOGLE_MAPS_API_KEY"})
	if e.Status != 400 || !strings.Contains(e.Msg, "secrets not found: VITE_GOOGLE_MAPS_API_KEY (this account has no secrets yet)") || !strings.Contains(e.Msg, "Settings → Secrets") {
		t.Fatalf("no secrets yet: %s", e.Msg)
	}
	for _, n := range []string{"GITHUB_TOKEN", "SENTRY_AUTH_TOKEN"} {
		if err := svc.store.UpsertSecret(ctx, p.TenantID, n, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	e = svc.missingSecretsError(ctx, p.TenantID, []string{"github_token"})
	if !strings.Contains(e.Msg, "this account has: GITHUB_TOKEN, SENTRY_AUTH_TOKEN") || !strings.Contains(e.Msg, "case-sensitive") || strings.Contains(e.Msg, "\"x\"") {
		t.Fatalf("lists the names it has, never a value: %s", e.Msg)
	}
}
