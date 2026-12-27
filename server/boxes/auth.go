package boxes

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/parallel-preview/parallelpreview/server/brand"
	"github.com/parallel-preview/parallelpreview/server/jwtpeek"
)

// auth.go — the tenant identity interface. MCP and /v1 both take Authorization: Bearer, whose value is an API key (psbx_, keys package)
// or a member JWT signed by the account service (auth package); cmd/control combines the two into one Authenticator and passes it in,
// so this package does not query the api_keys table.

var ErrUnauthorized = errors.New("unauthorized")

type Authenticator interface {
	Authenticate(r *http.Request) (Principal, error)
}

// KeyVerifier verifies API keys only, for /internal/api-keys/verify (used by the log service).
type KeyVerifier interface {
	VerifyKey(ctx context.Context, key string) (Principal, error)
}

func BearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// Chain tries each Authenticator in order; the first that recognizes a tenant wins. If all fail it returns ErrUnauthorized.
type Chain []Authenticator

func (c Chain) Authenticate(r *http.Request) (Principal, error) {
	for _, a := range c {
		p, err := a.Authenticate(r)
		if err == nil {
			return p, nil
		}
		if !errors.Is(err, ErrUnauthorized) {
			return Principal{}, err
		}
	}
	return Principal{}, ErrUnauthorized
}

type principalKey struct{}

func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok && p.TenantID != ""
}

// ---- Auth upstream failures: reuse a recent verification, otherwise return a clear 503 ----

// Verification depends on upstream: each API key check asks the account service whether the member still has ParallelPreview,
// a member JWT is resolved by the account service, and both hit the database. When upstream fails, every tool call (even
// sandbox_stop) would fail, so we reuse a recent result for the same token, or return a 503 that tells the agent whether it is
// maintenance or an upstream fault, that the call did not run, and when to retry, and we log it.

const (
	// AuthReasonMaintenance: upstream says it is under maintenance (503 with Retry-After).
	AuthReasonMaintenance = "maintenance"
	// AuthReasonUpstream: upstream did not answer, timed out, or answered something it should not (404 for a missing route, 5xx).
	AuthReasonUpstream = "upstream_auth"

	authCacheTTL = 5 * time.Minute
	authCacheMax = 10000
	// authRetryAfter is how long clients wait after an upstream fault: short blips clear quickly, and the adapter backs off and retries on it.
	authRetryAfter    = 15 * time.Second
	authRetryAfterMax = 5 * time.Minute
)

// AuthUnavailableError means the auth upstream failed and there is no verification of the same token within authCacheTTL to reuse.
type AuthUnavailableError struct {
	Reason     string        // AuthReasonMaintenance or AuthReasonUpstream
	RetryAfter time.Duration // Retry-After sent to the client
	Cause      string        // short note for the agent on what upstream answered; empty if unknown
	Err        error
}

func (e *AuthUnavailableError) Error() string { return "auth unavailable: " + e.Err.Error() }
func (e *AuthUnavailableError) Unwrap() error { return e.Err }

// Message is the 503 error field: it says the call did not run, the boxes are fine, and when to retry.
func (e *AuthUnavailableError) Message() string {
	what := "auth unavailable: " + brand.Name + " could not verify this token right now"
	if e.Reason == AuthReasonMaintenance {
		what = "auth unavailable: the account service, which verifies " + brand.Name + " sign-ins and API keys, is under maintenance"
	} else if e.Cause != "" {
		what += " (the account service " + e.Cause + ")"
	}
	return fmt.Sprintf("%s. This call did not run and your boxes keep running; retry after %ds.", what, int(e.RetryAfter/time.Second))
}

// authUnavailable classifies auth upstream errors: the upstream error (membercenter.StatusError) reports what it answered and whether it is maintenance.
func authUnavailable(err error) *AuthUnavailableError {
	var ue *AuthUnavailableError
	if errors.As(err, &ue) {
		return ue
	}
	ue = &AuthUnavailableError{Reason: AuthReasonUpstream, RetryAfter: authRetryAfter, Err: err}
	var maint interface{ Maintenance() (time.Duration, bool) }
	if errors.As(err, &maint) {
		if d, ok := maint.Maintenance(); ok {
			ue.Reason, ue.RetryAfter = AuthReasonMaintenance, min(max(d, authRetryAfter), authRetryAfterMax)
		}
	}
	var status interface{ HTTPStatus() int }
	switch {
	case errors.As(err, &status):
		ue.Cause = fmt.Sprintf("answered HTTP %d", status.HTTPStatus())
	case errors.Is(err, context.DeadlineExceeded):
		ue.Cause = "did not answer in time"
	}
	return ue
}

// TokenKind is the token type for logs, without printing the token. Prefixes follow keys.Prefix and cmd/control's tenantAuth.
func TokenKind(token string) string {
	switch {
	case token == "":
		return "none"
	case strings.HasPrefix(token, "psbx_"):
		return "api-key"
	case strings.Count(token, ".") == 2:
		return "member-jwt"
	}
	return "other"
}

// TokenExpiry returns the expiry a member JWT claims (reads only the payload's exp, without verifying the signature; for logs only);
// false if it is not a JWT or has no exp. 401 logs include it to tell a truly expired token, a refresh race (used right after
// expiring), and an unrecognized token apart.
func TokenExpiry(token string) (time.Time, bool) { return jwtpeek.Expiry(token) }

// WriteAuthUnavailable writes the 503 for an auth upstream failure: Retry-After, JSON with reason (maintenance/upstream_auth) and
// retryAfterSec, plus one log line (error, path, token kind). REST, MCP and takeover hand-back all use it.
func WriteAuthUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	ue := authUnavailable(err)
	sec := int(ue.RetryAfter / time.Second)
	log.Printf("[auth] auth unavailable %s %s token=%s reason=%s retryAfter=%ds: %v", r.Method, r.URL.Path, TokenKind(BearerToken(r)), ue.Reason, sec, ue.Err)
	w.Header().Set("Retry-After", strconv.Itoa(sec))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": ue.Message(), "reason": ue.Reason, "retryAfterSec": sec})
}

// AuthCache wraps the real verification (cmd/control's tenantAuth): it remembers results for verified tokens (keyed by the token's
// SHA-256 only). When upstream fails, a token verified within authCacheTTL reuses that result, so one upstream blip does not block every tool.
// Tokens never verified, or explicitly rejected (ErrUnauthorized, e.g. a revoked key), never pass this way: a rejection also drops the remembered result.
type AuthCache struct {
	inner Authenticator
	ttl   time.Duration
	max   int
	now   func() time.Time

	mu sync.Mutex
	ok map[[sha256.Size]byte]authCacheEntry
}

type authCacheEntry struct {
	p  Principal
	at time.Time // last successful upstream verification; reuse does not extend it
}

func NewAuthCache(inner Authenticator) *AuthCache {
	return &AuthCache{inner: inner, ttl: authCacheTTL, max: authCacheMax, now: time.Now, ok: map[[sha256.Size]byte]authCacheEntry{}}
}

func (a *AuthCache) Authenticate(r *http.Request) (Principal, error) {
	p, err := a.inner.Authenticate(r)
	token := BearerToken(r)
	if token == "" {
		return p, err
	}
	key := sha256.Sum256([]byte(token))
	switch {
	case err == nil:
		a.remember(key, p)
		return p, nil
	case errors.Is(err, ErrUnauthorized):
		a.forget(key)
		return p, err
	}
	if cached, age, ok := a.recent(key); ok {
		log.Printf("[auth] upstream auth failed for %s %s (token=%s), reusing the verification from %s ago: %v", r.Method, r.URL.Path, TokenKind(token), age.Round(time.Second), err)
		return cached, nil
	}
	return Principal{}, authUnavailable(err)
}

// Account returns the account this token was verified for on this task within authCacheTTL; the ingress rate limiter (cmd/control's
// middleware) uses it to attribute requests to an account without verifying again. Tokens never verified or rejected (forget) return false and are counted by IP.
func (a *AuthCache) Account(token string) (string, bool) {
	if token == "" {
		return "", false
	}
	p, _, ok := a.recent(sha256.Sum256([]byte(token)))
	return p.TenantID, ok && p.TenantID != ""
}

func (a *AuthCache) remember(key [sha256.Size]byte, p Principal) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if _, ok := a.ok[key]; !ok && len(a.ok) >= a.max {
		a.evictLocked(now)
	}
	a.ok[key] = authCacheEntry{p: p, at: now}
}

// evictLocked makes room when full: it drops expired entries first, then the oldest entry if still full.
func (a *AuthCache) evictLocked(now time.Time) {
	var oldest [sha256.Size]byte
	var oldestAt time.Time
	for k, e := range a.ok {
		if now.Sub(e.at) > a.ttl {
			delete(a.ok, k)
			continue
		}
		if oldestAt.IsZero() || e.at.Before(oldestAt) {
			oldest, oldestAt = k, e.at
		}
	}
	if len(a.ok) >= a.max && !oldestAt.IsZero() {
		delete(a.ok, oldest)
	}
}

func (a *AuthCache) forget(key [sha256.Size]byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.ok, key)
}

func (a *AuthCache) recent(key [sha256.Size]byte) (Principal, time.Duration, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.ok[key]
	if !ok {
		return Principal{}, 0, false
	}
	age := a.now().Sub(e.at)
	if age > a.ttl {
		delete(a.ok, key)
		return Principal{}, 0, false
	}
	return e.p, age, true
}
