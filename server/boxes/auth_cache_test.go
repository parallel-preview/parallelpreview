package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// auth_cache_test.go — when the auth upstream (account service, database) fails: a token verified within 5 minutes reuses that result,
// tokens never verified or rejected are still blocked, and the 503 for a blocked call carries Retry-After and a reason.

// scriptedAuth returns a prearranged result per token.
type scriptedAuth struct {
	result map[string]error
	calls  int
}

func (s *scriptedAuth) Authenticate(r *http.Request) (Principal, error) {
	s.calls++
	token := BearerToken(r)
	if err, ok := s.result[token]; ok && err != nil {
		return Principal{}, err
	}
	if _, ok := s.result[token]; !ok {
		return Principal{}, ErrUnauthorized
	}
	return Principal{TenantID: "tenant-" + token, KeyID: "key-" + token}, nil
}

// upstreamDown is a non-2xx answer from the account service (shaped like membercenter.StatusError: HTTPStatus, Maintenance).
type upstreamDown struct {
	status int
	retry  time.Duration
}

func (e upstreamDown) Error() string   { return fmt.Sprintf("account service HTTP %d", e.status) }
func (e upstreamDown) HTTPStatus() int { return e.status }
func (e upstreamDown) Maintenance() (time.Duration, bool) {
	return e.retry, e.status == http.StatusServiceUnavailable && e.retry > 0
}

func bearer(token string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return r
}

func TestAuthCacheReusesRecentSuccessOnlyForThatToken(t *testing.T) {
	inner := &scriptedAuth{result: map[string]error{"psbx_a": nil, "psbx_b": nil}}
	cache := NewAuthCache(inner)
	now := time.Date(2026, 9, 28, 11, 29, 0, 0, time.UTC)
	cache.now = func() time.Time { return now }

	p, err := cache.Authenticate(bearer("psbx_a"))
	if err != nil || p.TenantID != "tenant-psbx_a" {
		t.Fatalf("first verification: %+v %v", p, err)
	}
	// upstream is down: a was verified, b was not
	down := fmt.Errorf("member access: %w", upstreamDown{status: 404})
	inner.result["psbx_a"], inner.result["psbx_b"] = down, down
	now = now.Add(4 * time.Minute)
	if p, err := cache.Authenticate(bearer("psbx_a")); err != nil || p.TenantID != "tenant-psbx_a" || p.KeyID != "key-psbx_a" {
		t.Fatalf("a token verified 4 minutes ago must keep working while upstream is down: %+v %v", p, err)
	}
	var ue *AuthUnavailableError
	if _, err := cache.Authenticate(bearer("psbx_b")); !errors.As(err, &ue) || errors.Is(err, ErrUnauthorized) {
		t.Fatalf("a token never verified must not pass: %v", err)
	}
	if ue.Reason != AuthReasonUpstream || ue.RetryAfter != authRetryAfter || !strings.Contains(ue.Message(), "answered HTTP 404") {
		t.Fatalf("upstream classification: %+v %q", ue, ue.Message())
	}
	// reuse does not extend: it expires 5 minutes after the last real successful verification
	now = now.Add(61 * time.Second)
	if _, err := cache.Authenticate(bearer("psbx_a")); !errors.As(err, &ue) {
		t.Fatalf("the reuse window counts from the last real verification: %v", err)
	}

	// a rejection (revoked) drops the remembered result: it is not reused when upstream fails again
	inner.result["psbx_a"] = nil
	if _, err := cache.Authenticate(bearer("psbx_a")); err != nil {
		t.Fatal(err)
	}
	inner.result["psbx_a"] = ErrUnauthorized
	if _, err := cache.Authenticate(bearer("psbx_a")); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked: %v", err)
	}
	inner.result["psbx_a"] = down
	if _, err := cache.Authenticate(bearer("psbx_a")); !errors.As(err, &ue) {
		t.Fatalf("a token rejected after its last success must not be reused: %v", err)
	}
	if _, err := cache.Authenticate(bearer("")); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("no token: %v", err)
	}
}

// The ingress rate limiter attributes requests to accounts via Account: only tokens verified on this task within 5 minutes map to an
// account; rejected, never verified and expired ones are counted by IP.
func TestAuthCacheAccountKnowsOnlyRecentlyVerifiedTokens(t *testing.T) {
	inner := &scriptedAuth{result: map[string]error{"psbx_a": nil}}
	cache := NewAuthCache(inner)
	now := time.Date(2026, 10, 27, 5, 0, 0, 0, time.UTC)
	cache.now = func() time.Time { return now }
	if _, ok := cache.Account("psbx_a"); ok {
		t.Fatal("not verified yet")
	}
	if _, err := cache.Authenticate(bearer("psbx_a")); err != nil {
		t.Fatal(err)
	}
	if account, ok := cache.Account("psbx_a"); !ok || account != "tenant-psbx_a" {
		t.Fatalf("verified token: %q %v", account, ok)
	}
	if _, ok := cache.Account("psbx_guess"); ok {
		t.Fatal("a token never verified")
	}
	if _, ok := cache.Account(""); ok {
		t.Fatal("no token")
	}
	now = now.Add(authCacheTTL + time.Second)
	if _, ok := cache.Account("psbx_a"); ok {
		t.Fatal("expired verification")
	}
	if _, err := cache.Authenticate(bearer("psbx_a")); err != nil {
		t.Fatal(err)
	}
	inner.result["psbx_a"] = ErrUnauthorized
	_, _ = cache.Authenticate(bearer("psbx_a"))
	if _, ok := cache.Account("psbx_a"); ok {
		t.Fatal("a rejected token goes back to the IP limit")
	}
}

func TestAuthCacheIsBounded(t *testing.T) {
	inner := &scriptedAuth{result: map[string]error{}}
	cache := NewAuthCache(inner)
	cache.max = 3
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	cache.now = func() time.Time { return now }
	for i := range 5 {
		token := fmt.Sprintf("psbx_%d", i)
		inner.result[token] = nil
		if _, err := cache.Authenticate(bearer(token)); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Second)
	}
	if len(cache.ok) != 3 {
		t.Fatalf("cache holds %d entries, max 3", len(cache.ok))
	}
	for i := range 5 {
		inner.result[fmt.Sprintf("psbx_%d", i)] = upstreamDown{status: 502}
	}
	for i, want := range []bool{false, false, true, true, true} {
		_, err := cache.Authenticate(bearer(fmt.Sprintf("psbx_%d", i)))
		if (err == nil) != want {
			t.Fatalf("token %d reused=%v want %v (the oldest entries are evicted first)", i, err == nil, want)
		}
	}
}

func TestAuthUnavailableResponseCarriesReasonAndRetryAfter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, c := range []struct {
		name   string
		err    error
		reason string
		retry  string
		says   string
	}{
		{"missing route", fmt.Errorf("member access: %w", upstreamDown{status: 404}), AuthReasonUpstream, "15", "answered HTTP 404"},
		{"maintenance", upstreamDown{status: 503, retry: 120 * time.Second}, AuthReasonMaintenance, "120", "under maintenance"},
		{"maintenance too long", upstreamDown{status: 503, retry: time.Hour}, AuthReasonMaintenance, "300", "under maintenance"},
		{"timeout", fmt.Errorf("resolve: %w", context.DeadlineExceeded), AuthReasonUpstream, "15", "did not answer in time"},
		{"database", errors.New("pq: connection refused"), AuthReasonUpstream, "15", "could not verify this token"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := gin.New()
			r.GET("/v1/boxes", TenantMiddleware(&scriptedAuth{result: map[string]error{"psbx_x": c.err}}), func(c *gin.Context) { c.Status(200) })
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/v1/boxes", nil)
			req.Header.Set("Authorization", "Bearer psbx_x")
			r.ServeHTTP(w, req)
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != c.retry {
				t.Fatalf("status %d Retry-After %q", w.Code, w.Header().Get("Retry-After"))
			}
			var body struct {
				Error         string `json:"error"`
				Reason        string `json:"reason"`
				RetryAfterSec int    `json:"retryAfterSec"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Reason != c.reason || fmt.Sprint(body.RetryAfterSec) != c.retry || !strings.HasPrefix(body.Error, "auth unavailable: ") ||
				!strings.Contains(body.Error, c.says) || !strings.Contains(body.Error, "did not run") {
				t.Fatalf("body %+v", body)
			}
		})
	}
}

func TestTokenKindNeverLogsTheToken(t *testing.T) {
	for token, want := range map[string]string{"": "none", "psbx_secret": "api-key", "h.p.s": "member-jwt", "rv1.x": "other"} {
		if got := TokenKind(token); got != want {
			t.Errorf("TokenKind(%q) = %q, want %q", token, got, want)
		}
	}
}
