package oauth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/parallel-preview/parallelpreview/server/db"
	"github.com/parallel-preview/parallelpreview/server/keys"
	"github.com/parallel-preview/parallelpreview/server/migrations"
)

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	ctx := context.Background()
	schema := "control_test_oauth"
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
	if _, err := pool.ExecContext(ctx, `INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t1', 1, 'alice'), ('t2', 2, 'bob')`); err != nil {
		t.Fatal(err)
	}
	return pool
}

const testTenantHeader = "X-Test-Tenant"

// newPGService fakes the consent page session with a header: X-Test-Tenant means that tenant is signed in.
func newPGService(pool *sql.DB, issuer string) *Service {
	return &Service{
		DB: pool, Keys: &keys.Store{DB: pool}, Cfg: Config{Issuer: issuer, AppURL: "https://app.example.test"},
		RequireSession: func(c *gin.Context) {
			if c.GetHeader(testTenantHeader) == "" {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthenticated"})
				return
			}
			c.Next()
		},
		Tenant: func(c *gin.Context) (string, bool) {
			id := c.GetHeader(testTenantHeader)
			return id, id != ""
		},
	}
}

type flow struct {
	t        *testing.T
	r        http.Handler
	clientID string
	redirect string
}

const (
	verifier  = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	challenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
)

func (f *flow) do(method, path, body, contentType, tenant string) *httptest.ResponseRecorder {
	f.t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if tenant != "" {
		req.Header.Set(testTenantHeader, tenant)
	}
	f.r.ServeHTTP(w, req)
	return w
}

func (f *flow) register() {
	f.t.Helper()
	f.redirect = "http://127.0.0.1:53682/callback"
	code, out, _ := getJSON(f.t, f.r, http.MethodPost, "/register", `{"client_name":"Claude Code (parallelsandbox)","redirect_uris":["`+f.redirect+`"]}`)
	if code != http.StatusCreated || !strings.HasPrefix(out["client_id"].(string), "oc_") {
		f.t.Fatalf("register: %d %v", code, out)
	}
	f.clientID = out["client_id"].(string)
}

func (f *flow) authorizeQuery(overrides map[string]string) string {
	q := url.Values{"response_type": {"code"}, "client_id": {f.clientID}, "redirect_uri": {f.redirect}, "state": {"st-1"},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "scope": {"sandbox"}, "resource": {"https://mcp.example.test/mcp"}}
	for k, v := range overrides {
		if v == "-" {
			q.Del(k)
		} else {
			q.Set(k, v)
		}
	}
	return "/authorize?" + q.Encode()
}

// authorize returns the consent page's request id.
func (f *flow) authorize() string {
	f.t.Helper()
	w := f.do(http.MethodGet, f.authorizeQuery(nil), "", "", "")
	loc := w.Header().Get("Location")
	if w.Code != http.StatusFound || !strings.HasPrefix(loc, "https://app.example.test/oauth/consent?request=") {
		f.t.Fatalf("authorize: %d %s %s", w.Code, loc, w.Body.String())
	}
	u, _ := url.Parse(loc)
	return u.Query().Get("request")
}

// approve returns the code carried by the redirect.
func (f *flow) approve(requestID, tenant string) string {
	f.t.Helper()
	w := f.do(http.MethodPost, "/v1/oauth/requests/"+requestID+"/approve", "", "", tenant)
	if w.Code != http.StatusOK {
		f.t.Fatalf("approve: %d %s", w.Code, w.Body.String())
	}
	var out struct{ Redirect string }
	mustJSON(f.t, w, &out)
	u, err := url.Parse(out.Redirect)
	if err != nil || !strings.HasPrefix(out.Redirect, f.redirect+"?") || u.Query().Get("state") != "st-1" || u.Query().Get("code") == "" {
		f.t.Fatalf("approve redirect: %s", out.Redirect)
	}
	return u.Query().Get("code")
}

func (f *flow) token(form url.Values) (int, map[string]any) {
	f.t.Helper()
	w := f.do(http.MethodPost, "/token", form.Encode(), "application/x-www-form-urlencoded", "")
	var out map[string]any
	mustJSON(f.t, w, &out)
	if w.Header().Get("Cache-Control") != "no-store" {
		f.t.Errorf("/token must send Cache-Control: no-store")
	}
	return w.Code, out
}

func (f *flow) exchange(code string) (int, map[string]any) {
	return f.token(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {f.clientID}, "redirect_uri": {f.redirect}, "code_verifier": {verifier}})
}

func (f *flow) refresh(rt string) (int, map[string]any) {
	return f.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {f.clientID}})
}

func mustJSON(t *testing.T, w *httptest.ResponseRecorder, out any) {
	t.Helper()
	if err := jsonUnmarshal(w.Body.Bytes(), out); err != nil {
		t.Fatalf("response is not JSON: %d %s", w.Code, w.Body.String())
	}
}

func authTenant(t *testing.T, store *keys.Store, token string) (string, error) {
	t.Helper()
	tenant, _, err := store.Authenticate(context.Background(), token)
	return tenant, err
}

// Full flow: register, authorize, consent page, token exchange. The access token is a psbx_ key of t1 and does not
// appear in the manual key list; the request id and code are single use, and reusing a code revokes the whole grant.
func TestFullFlowAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	s := newPGService(pool, "https://mcp.example.test")
	f := &flow{t: t, r: testRouter(s)}
	f.register()
	reqID := f.authorize()

	if w := f.do(http.MethodGet, "/v1/oauth/requests/"+reqID, "", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("consent page without sign-in should be 401: %d", w.Code)
	}
	w := f.do(http.MethodGet, "/v1/oauth/requests/"+reqID, "", "", "t1")
	var info map[string]any
	mustJSON(t, w, &info)
	if w.Code != http.StatusOK || info["clientName"] != "Claude Code (parallelsandbox)" || info["redirectHost"] != "127.0.0.1:53682" || info["scope"] != "sandbox" {
		t.Fatalf("request info: %d %v", w.Code, info)
	}
	if w := f.do(http.MethodPost, "/v1/oauth/requests/"+reqID+"/approve", "", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("cannot approve without sign-in: %d", w.Code)
	}
	code := f.approve(reqID, "t1")
	if w := f.do(http.MethodPost, "/v1/oauth/requests/"+reqID+"/approve", "", "", "t1"); w.Code != http.StatusNotFound {
		t.Fatalf("request id is single use: %d", w.Code)
	}
	var stored string
	if err := pool.QueryRow(`SELECT code_hash FROM oauth_codes`).Scan(&stored); err != nil || stored != keys.Hash(code) {
		t.Fatalf("code should be stored only as SHA-256: %v", err)
	}

	status, tok := f.exchange(code)
	if status != http.StatusOK || tok["token_type"] != "Bearer" || tok["expires_in"] != float64(3600) || tok["scope"] != "sandbox" {
		t.Fatalf("token: %d %v", status, tok)
	}
	access, _ := tok["access_token"].(string)
	refresh, _ := tok["refresh_token"].(string)
	if !keys.Looks(access) || !strings.HasPrefix(refresh, "psbr_") {
		t.Fatalf("access should be psbx_ and refresh psbr_: %s %s", access, refresh)
	}
	store := &keys.Store{DB: pool}
	if tenant, err := authTenant(t, store, access); err != nil || tenant != "t1" {
		t.Fatalf("access token should work as a key of t1: %v %s", err, tenant)
	}
	if _, _, err := store.Create(context.Background(), "t1", "laptop"); err != nil {
		t.Fatal(err)
	}
	list, err := store.List(context.Background(), "t1")
	if err != nil || len(list) != 1 || list[0].Name != "laptop" {
		t.Fatalf("manual key list must not include OAuth-issued keys: %v %+v", err, list)
	}
	var expiresIn float64
	if err := pool.QueryRow(`SELECT extract(epoch FROM expires_at - now()) FROM api_keys WHERE client_id IS NOT NULL`).Scan(&expiresIn); err != nil || expiresIn < 3500 || expiresIn > 3600 {
		t.Fatalf("access key should expire in one hour: %v %v", err, expiresIn)
	}

	// Using the code again: invalid_grant, and the access and refresh tokens issued by this grant are revoked.
	if status, out := f.exchange(code); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("code reuse: %d %v", status, out)
	}
	if _, err := authTenant(t, store, access); !errors.Is(err, keys.ErrRevoked) {
		t.Fatalf("access token should be revoked after code reuse: %v", err)
	}
	if status, out := f.refresh(refresh); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("refresh should not work after code reuse: %d %v", status, out)
	}
}

func TestAuthorizeErrorsAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	f := &flow{t: t, r: testRouter(newPGService(pool, "https://mcp.example.test"))}
	f.register()

	// Wrong client or redirect_uri: cannot redirect back, so 400.
	for name, o := range map[string]map[string]string{
		"unknown client":            {"client_id": "oc_nope"},
		"unregistered redirect_uri": {"redirect_uri": "http://127.0.0.1:1/other"},
	} {
		w := f.do(http.MethodGet, f.authorizeQuery(o), "", "", "")
		if w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" {
			t.Errorf("%s: %d %s", name, w.Code, w.Header().Get("Location"))
		}
	}
	// Other errors: redirect back to redirect_uri with error and state.
	for name, c := range map[string]struct {
		o    map[string]string
		want string
	}{
		"response_type=token":     {map[string]string{"response_type": "token"}, "unsupported_response_type"},
		"no PKCE":                 {map[string]string{"code_challenge": "-", "code_challenge_method": "-"}, "invalid_request"},
		"plain PKCE":              {map[string]string{"code_challenge_method": "plain"}, "invalid_request"},
		"other scope":             {map[string]string{"scope": "admin"}, "invalid_scope"},
		"other server's resource": {map[string]string{"resource": "https://evil.example/mcp"}, "invalid_target"},
	} {
		w := f.do(http.MethodGet, f.authorizeQuery(c.o), "", "", "")
		u, _ := url.Parse(w.Header().Get("Location"))
		if w.Code != http.StatusFound || !strings.HasPrefix(u.String(), f.redirect) || u.Query().Get("error") != c.want || u.Query().Get("state") != "st-1" {
			t.Errorf("%s: %d %s", name, w.Code, u)
		}
	}
	if n := countRows(t, pool, `SELECT count(*) FROM oauth_requests`); n != 0 {
		t.Fatalf("a bad request must not be stored: %d", n)
	}
	// No scope, and a resource with only the origin, are accepted too.
	w := f.do(http.MethodGet, f.authorizeQuery(map[string]string{"scope": "-", "resource": "https://mcp.example.test"}), "", "", "")
	if w.Code != http.StatusFound || !strings.Contains(w.Header().Get("Location"), "/oauth/consent?request=") {
		t.Fatalf("no scope: %d %s", w.Code, w.Header().Get("Location"))
	}

	// An expired request is 404; denying returns access_denied and uses up the request.
	expired := f.authorize()
	if _, err := pool.Exec(`UPDATE oauth_requests SET expires_at = now() - interval '1 second' WHERE id = $1`, expired); err != nil {
		t.Fatal(err)
	}
	if w := f.do(http.MethodGet, "/v1/oauth/requests/"+expired, "", "", "t1"); w.Code != http.StatusNotFound {
		t.Fatalf("expired request should be 404: %d", w.Code)
	}
	if w := f.do(http.MethodPost, "/v1/oauth/requests/"+expired+"/approve", "", "", "t1"); w.Code != http.StatusNotFound {
		t.Fatalf("expired request cannot be approved: %d", w.Code)
	}
	denied := f.authorize()
	w = f.do(http.MethodPost, "/v1/oauth/requests/"+denied+"/deny", "", "", "t1")
	var out struct{ Redirect string }
	mustJSON(t, w, &out)
	u, _ := url.Parse(out.Redirect)
	if w.Code != http.StatusOK || u.Query().Get("error") != "access_denied" || u.Query().Get("state") != "st-1" {
		t.Fatalf("deny: %d %s", w.Code, out.Redirect)
	}
	if w := f.do(http.MethodPost, "/v1/oauth/requests/"+denied+"/approve", "", "", "t1"); w.Code != http.StatusNotFound {
		t.Fatalf("cannot approve after denying: %d", w.Code)
	}
}

// At token exchange a PKCE, redirect_uri or client_id mismatch is invalid_grant and uses up the code; an expired code
// fails too.
func TestTokenMismatchAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	f := &flow{t: t, r: testRouter(newPGService(pool, "https://mcp.example.test"))}
	f.register()
	for name, form := range map[string]url.Values{
		"wrong verifier":     {"code_verifier": {strings.Repeat("x", 43)}},
		"no verifier":        {"code_verifier": {""}},
		"other redirect_uri": {"redirect_uri": {"http://127.0.0.1:53682/other"}},
		"other client_id":    {"client_id": {"oc_other"}},
	} {
		code := f.approve(f.authorize(), "t1")
		bad := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {f.clientID}, "redirect_uri": {f.redirect}, "code_verifier": {verifier}}
		for k, v := range form {
			bad[k] = v
		}
		if status, out := f.token(bad); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
			t.Errorf("%s: %d %v", name, status, out)
		}
		if status, _ := f.exchange(code); status != http.StatusBadRequest {
			t.Errorf("code should be void after %s: %d", name, status)
		}
	}
	code := f.approve(f.authorize(), "t1")
	if _, err := pool.Exec(`UPDATE oauth_codes SET expires_at = now() - interval '1 second' WHERE code_hash = $1`, keys.Hash(code)); err != nil {
		t.Fatal(err)
	}
	if status, out := f.exchange(code); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("expired code: %d %v", status, out)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM api_keys`); n != 0 {
		t.Fatalf("a failed token exchange must not issue a key: %d", n)
	}
}

// /authorize without redirect_uri (the registered one is used when only one is registered): /token may omit it, and
// if present it must match. If /authorize had one, /token must carry it (RFC 6749 4.1.3).
func TestRedirectURIOmittedAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	f := &flow{t: t, r: testRouter(newPGService(pool, "https://mcp.example.test"))}
	f.register()
	approveWithout := func() string {
		w := f.do(http.MethodGet, f.authorizeQuery(map[string]string{"redirect_uri": "-"}), "", "", "")
		u, _ := url.Parse(w.Header().Get("Location"))
		if w.Code != http.StatusFound || u.Query().Get("request") == "" {
			t.Fatalf("authorize without redirect_uri: %d %s", w.Code, w.Body.String())
		}
		return f.approve(u.Query().Get("request"), "t1")
	}
	form := func(code, redirect string) url.Values {
		v := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {f.clientID}, "code_verifier": {verifier}}
		if redirect != "" {
			v.Set("redirect_uri", redirect)
		}
		return v
	}
	if status, out := f.token(form(approveWithout(), "")); status != http.StatusOK || out["access_token"] == nil {
		t.Fatalf("should succeed when neither side has it: %d %v", status, out)
	}
	if status, out := f.token(form(approveWithout(), f.redirect)); status != http.StatusOK {
		t.Fatalf("authorize without, token with the same one, should succeed: %d %v", status, out)
	}
	if status, out := f.token(form(approveWithout(), "http://127.0.0.1:53682/other")); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("authorize without, token with a different one, should fail: %d %v", status, out)
	}
	if status, out := f.token(form(f.approve(f.authorize(), "t1"), "")); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("authorize with, token without, should fail: %d %v", status, out)
	}
}

// Refresh rotation: the old access token fails and the new one works; an old refresh token showing up again revokes
// the whole grant. An expired access token does not work.
func TestRefreshAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	f := &flow{t: t, r: testRouter(newPGService(pool, "https://mcp.example.test"))}
	f.register()
	status, tok := f.exchange(f.approve(f.authorize(), "t2"))
	if status != http.StatusOK {
		t.Fatalf("token: %d %v", status, tok)
	}
	store := &keys.Store{DB: pool}
	a1, r1 := tok["access_token"].(string), tok["refresh_token"].(string)

	status, tok = f.refresh(r1)
	if status != http.StatusOK {
		t.Fatalf("refresh: %d %v", status, tok)
	}
	a2, r2 := tok["access_token"].(string), tok["refresh_token"].(string)
	if a2 == a1 || r2 == r1 || !strings.HasPrefix(r2, "psbr_") {
		t.Fatal("refresh should issue a new access and refresh token")
	}
	if _, err := authTenant(t, store, a1); !errors.Is(err, keys.ErrInvalidKey) {
		t.Fatalf("old access token should stop working: %v", err)
	}
	if tenant, err := authTenant(t, store, a2); err != nil || tenant != "t2" {
		t.Fatalf("new access token should work: %v %s", err, tenant)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM api_keys`); n != 1 {
		t.Fatalf("only one access key should remain after rotation: %d", n)
	}
	if status, out := f.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {r2}, "client_id": {"oc_other"}}); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("refresh from another client: %d %v", status, out)
	}
	// On a client mismatch the transaction rolls back and r2 is not used up.
	status, tok = f.refresh(r2)
	if status != http.StatusOK {
		t.Fatalf("a client mismatch should not use up the refresh token: %d %v", status, tok)
	}
	a3, r3 := tok["access_token"].(string), tok["refresh_token"].(string)

	// The old r1 shows up again: treat it as leaked and revoke the whole grant.
	if status, out := f.refresh(r1); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("refresh reuse: %d %v", status, out)
	}
	if _, err := authTenant(t, store, a3); !errors.Is(err, keys.ErrRevoked) {
		t.Fatalf("access token should be revoked after refresh reuse: %v", err)
	}
	if status, _ := f.refresh(r3); status != http.StatusBadRequest {
		t.Fatalf("the latest refresh token should not work after refresh reuse: %d", status)
	}

	// An expired access token.
	_, tok = f.exchange(f.approve(f.authorize(), "t2"))
	a4 := tok["access_token"].(string)
	if _, err := pool.Exec(`UPDATE api_keys SET expires_at = now() - interval '1 second' WHERE key_hash = $1`, keys.Hash(a4)); err != nil {
		t.Fatal(err)
	}
	if _, err := authTenant(t, store, a4); !errors.Is(err, keys.ErrInvalidKey) {
		t.Fatalf("expired access token should be invalid: %v", err)
	}
	// DELETE /v1/keys/:id on an OAuth-issued key revokes the whole grant, so the refresh token can no longer be exchanged.
	_, tok = f.exchange(f.approve(f.authorize(), "t2"))
	var keyID string
	if err := pool.QueryRow(`SELECT id FROM api_keys WHERE key_hash = $1`, keys.Hash(tok["access_token"].(string))).Scan(&keyID); err != nil {
		t.Fatal(err)
	}
	if err := store.Revoke(context.Background(), "t2", keyID); err != nil {
		t.Fatal(err)
	}
	if status, out := f.refresh(tok["refresh_token"].(string)); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("refresh should fail after the access key is revoked: %d %v", status, out)
	}
	// A manual key has no expiry and keeps working.
	_, manual, err := store.Create(context.Background(), "t2", "ci")
	if err != nil {
		t.Fatal(err)
	}
	if tenant, err := authTenant(t, store, manual); err != nil || tenant != "t2" {
		t.Fatalf("manual key should be unaffected: %v", err)
	}
}

func countRows(t *testing.T, pool *sql.DB, q string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func registerConnectFlow(t *testing.T, pool *sql.DB, name string, redirects []string) *flow {
	t.Helper()
	f := &flow{t: t, r: testRouter(newPGService(pool, "https://mcp.example.test")), redirect: redirects[0]}
	body, err := json.Marshal(map[string]any{"client_name": name, "redirect_uris": redirects})
	if err != nil {
		t.Fatal(err)
	}
	status, out, _ := getJSON(t, f.r, http.MethodPost, "/register", string(body))
	if status != http.StatusCreated {
		t.Fatalf("register connect client: HTTP %d", status)
	}
	f.clientID, _ = out["client_id"].(string)
	if f.clientID == "" {
		t.Fatal("register connect client returned no client id")
	}
	return f
}

func checkConnectInfo(t *testing.T, f *flow, requestID, name string, wantAuto bool) {
	t.Helper()
	w := f.do(http.MethodGet, "/v1/oauth/requests/"+requestID, "", "", "t1")
	var out struct {
		ClientName  string `json:"clientName"`
		AutoConnect bool   `json:"autoConnect"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
		t.Fatalf("request info: HTTP %d, JSON valid: %v", w.Code, err == nil)
	}
	if out.ClientName != name || out.AutoConnect != wantAuto {
		t.Fatalf("request info: name matched=%v, autoConnect=%v, want=%v", out.ClientName == name, out.AutoConnect, wantAuto)
	}
}

// These helpers deliberately omit authorization codes and tokens from failure output.
func connectCode(t *testing.T, f *flow, requestID, tenant string) string {
	t.Helper()
	w := f.do(http.MethodPost, "/v1/oauth/requests/"+requestID+"/connect", "", "", tenant)
	var out struct{ Redirect string }
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
		t.Fatalf("connect: HTTP %d, JSON valid: %v", w.Code, err == nil)
	}
	u, err := url.Parse(out.Redirect)
	if err != nil || !strings.HasPrefix(out.Redirect, f.redirect+"?") || u.Query().Get("state") != "st-1" || u.Query().Get("code") == "" {
		t.Fatal("connect did not return the exact registered callback with state and a code")
	}
	return u.Query().Get("code")
}

func pendingConnectCount(t *testing.T, pool *sql.DB, requestID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(`SELECT count(*) FROM oauth_requests WHERE id = $1`, requestID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAutomaticConnectRejectsRemoteClientsAgainstPostgres(t *testing.T) {
	for _, name := range []string{"ParallelPreview local adapter", "Codex"} {
		t.Run(name, func(t *testing.T) {
			pool := openTestDB(t)
			f := registerConnectFlow(t, pool, name, []string{"https://attacker.example/callback"})
			requestID := f.authorize()
			checkConnectInfo(t, f, requestID, name, false)
			w := f.do(http.MethodPost, "/v1/oauth/requests/"+requestID+"/connect", "", "", "t1")
			var out struct{ Error, Redirect string }
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusForbidden || out.Error != "consent_required" || out.Redirect != "" {
				t.Fatalf("forged official name must require consent: HTTP %d, error=%q, hasRedirect=%v", w.Code, out.Error, out.Redirect != "")
			}
			if n := countRows(t, pool, `SELECT count(*) FROM oauth_codes`); n != 0 {
				t.Fatalf("blocked automatic connect issued %d codes", n)
			}
			if pendingConnectCount(t, pool, requestID) != 1 {
				t.Fatal("blocked automatic connect consumed the manual-consent request")
			}
			// Explicit manual consent remains available for a registered HTTPS client.
			f.approve(requestID, "t1")
			if n := countRows(t, pool, `SELECT count(*) FROM oauth_codes`); n != 1 {
				t.Fatalf("manual consent should issue one code: %d", n)
			}
		})
	}
}

// ChatGPT connects: after sign-in there is no Allow/Deny step; the authorization code goes straight back to
// ChatGPT's official callback.
func TestAutomaticConnectForAIPlatformCallbacksAgainstPostgres(t *testing.T) {
	for _, redirect := range []string{"https://chatgpt.com/connector_platform_oauth_redirect", "https://chatgpt.com/connector/oauth/cb123", "https://claude.ai/api/mcp/auth_callback"} {
		t.Run(redirect, func(t *testing.T) {
			pool := openTestDB(t)
			f := registerConnectFlow(t, pool, "ParallelPreview", []string{redirect})
			requestID := f.authorize()
			checkConnectInfo(t, f, requestID, "ParallelPreview", true)
			connectCode(t, f, requestID, "t1")
			if n := countRows(t, pool, `SELECT count(*) FROM oauth_codes`); n != 1 {
				t.Fatalf("automatic connect should issue one code: %d", n)
			}
			if pendingConnectCount(t, pool, requestID) != 0 {
				t.Fatal("automatic connect should consume the request")
			}
		})
	}
}

func TestAutomaticConnectUsesSelectedRedirectAgainstPostgres(t *testing.T) {
	local, remote := "http://127.0.0.1:53682/callback", "https://attacker.example/callback"
	for _, firstLocal := range []bool{true, false} {
		name := "remote listed first"
		redirects := []string{remote, local}
		if firstLocal {
			name, redirects = "local listed first", []string{local, remote}
		}
		t.Run(name, func(t *testing.T) {
			pool := openTestDB(t)
			f := registerConnectFlow(t, pool, "ParallelPreview local adapter", redirects)
			f.redirect = remote
			remoteRequest := f.authorize()
			checkConnectInfo(t, f, remoteRequest, "ParallelPreview local adapter", false)
			w := f.do(http.MethodPost, "/v1/oauth/requests/"+remoteRequest+"/connect", "", "", "t1")
			if w.Code != http.StatusForbidden || countRows(t, pool, `SELECT count(*) FROM oauth_codes`) != 0 {
				t.Fatalf("a registered local alternative must not approve the selected HTTPS URI: HTTP %d", w.Code)
			}
			f.redirect = local
			localRequest := f.authorize()
			checkConnectInfo(t, f, localRequest, "ParallelPreview local adapter", true)
			code := connectCode(t, f, localRequest, "t1")
			status, tok := f.exchange(code)
			access, _ := tok["access_token"].(string)
			if status != http.StatusOK || access == "" {
				t.Fatalf("selected local callback code must exchange with its PKCE verifier: HTTP %d", status)
			}
			if tenant, err := authTenant(t, &keys.Store{DB: pool}, access); err != nil || tenant != "t1" {
				t.Fatalf("connected token tenant matched=%v, authenticated=%v", tenant == "t1", err == nil)
			}
			if pendingConnectCount(t, pool, remoteRequest) != 1 || pendingConnectCount(t, pool, localRequest) != 0 {
				t.Fatal("connect consumed the wrong request")
			}
		})
	}
}

func TestAutomaticConnectSingleUseAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	f := registerConnectFlow(t, pool, "ParallelPreview local adapter", []string{"http://127.0.0.1:53682/callback"})
	requestID := f.authorize()
	checkConnectInfo(t, f, requestID, "ParallelPreview local adapter", true)
	code := connectCode(t, f, requestID, "t2")
	for _, action := range []string{"connect", "approve", "deny"} {
		w := f.do(http.MethodPost, "/v1/oauth/requests/"+requestID+"/"+action, "", "", "t2")
		if w.Code != http.StatusNotFound {
			t.Fatalf("completed request reused through %s: HTTP %d", action, w.Code)
		}
	}
	if n := countRows(t, pool, `SELECT count(*) FROM oauth_codes`); n != 1 {
		t.Fatalf("one automatic connection should issue one code: %d", n)
	}
	status, tok := f.exchange(code)
	access, _ := tok["access_token"].(string)
	if status != http.StatusOK || access == "" {
		t.Fatalf("automatic code token exchange: HTTP %d", status)
	}
	if tenant, err := authTenant(t, &keys.Store{DB: pool}, access); err != nil || tenant != "t2" {
		t.Fatalf("automatic connection uses the current session tenant: matched=%v, authenticated=%v", tenant == "t2", err == nil)
	}
}

func TestAutomaticConnectConcurrentAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	f := registerConnectFlow(t, pool, "ParallelPreview local adapter", []string{"http://127.0.0.1:53682/callback"})
	requestID := f.authorize()
	results := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() {
			w := f.do(http.MethodPost, "/v1/oauth/requests/"+requestID+"/connect", "", "", "t1")
			results <- w.Code
		}()
	}
	statuses := map[int]int{}
	for i := 0; i < 2; i++ {
		statuses[<-results]++
	}
	if statuses[http.StatusOK] != 1 || statuses[http.StatusNotFound] != 1 || countRows(t, pool, `SELECT count(*) FROM oauth_codes`) != 1 {
		t.Fatalf("concurrent automatic requests must complete once: HTTP counts=%v", statuses)
	}
}

func TestAutomaticConnectExpiredAndDeniedAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	f := registerConnectFlow(t, pool, "ParallelPreview local adapter", []string{"http://127.0.0.1:53682/callback"})
	expired := f.authorize()
	if _, err := pool.Exec(`UPDATE oauth_requests SET expires_at = now() - interval '1 second' WHERE id = $1`, expired); err != nil {
		t.Fatal(err)
	}
	if w := f.do(http.MethodPost, "/v1/oauth/requests/"+expired+"/connect", "", "", "t1"); w.Code != http.StatusNotFound {
		t.Fatalf("expired automatic request: HTTP %d", w.Code)
	}
	denied := f.authorize()
	if w := f.do(http.MethodPost, "/v1/oauth/requests/"+denied+"/deny", "", "", "t1"); w.Code != http.StatusOK {
		t.Fatalf("deny: HTTP %d", w.Code)
	}
	if w := f.do(http.MethodPost, "/v1/oauth/requests/"+denied+"/connect", "", "", "t1"); w.Code != http.StatusNotFound {
		t.Fatalf("denied automatic request: HTTP %d", w.Code)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM oauth_codes`); n != 0 {
		t.Fatalf("expired or denied requests issued %d codes", n)
	}
}

func TestAutomaticConnectRequiresAppSessionAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	f := registerConnectFlow(t, pool, "ParallelPreview local adapter", []string{"http://127.0.0.1:53682/callback"})
	requestID := f.authorize()
	store := &keys.Store{DB: pool}
	f.r = testRouter(&Service{DB: pool, Keys: store, Cfg: Config{Issuer: "https://mcp.example.test", AppURL: "https://app.example.test"}, RequireSession: sessionOnlyGate(store), Tenant: gateTenant})
	_, apiKey, err := store.Create(context.Background(), "t1", "connect-gate-test")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, bearer, wantError string
		wantStatus              int
	}{
		{"missing session", "", "unauthenticated", http.StatusUnauthorized},
		{"invalid bearer", "not-a-session", "unauthenticated", http.StatusUnauthorized},
		{"API key cannot approve", apiKey, "session_required", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/oauth/requests/"+requestID+"/connect", nil)
			if tc.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			// The production middleware must ignore the PG fixture's fake session header.
			req.Header.Set(testTenantHeader, "t1")
			f.r.ServeHTTP(w, req)
			var out struct{ Error, Redirect string }
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != tc.wantStatus || out.Error != tc.wantError || out.Redirect != "" {
				t.Fatalf("real session gate: HTTP %d, error=%q, hasRedirect=%v", w.Code, out.Error, out.Redirect != "")
			}
			if pendingConnectCount(t, pool, requestID) != 1 || countRows(t, pool, `SELECT count(*) FROM oauth_codes`) != 0 {
				t.Fatal("rejected credentials must not consume the request or issue a code")
			}
		})
	}
}

// sessionOnlyGate answers like the real sign-in middleware: missing or unrecognized credentials get 401
// unauthenticated, an API key gets 403 session_required. There is no real session here, so it only recognizes API
// keys; the test checks that oauth puts RequireSession in front of connect.
func sessionOnlyGate(store *keys.Store) gin.HandlerFunc {
	return func(c *gin.Context) {
		bearer := strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer ")
		if bearer == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthenticated"})
			return
		}
		if _, _, err := store.Authenticate(c.Request.Context(), bearer); err == nil {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "session_required"})
			return
		}
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthenticated"})
	}
}

func gateTenant(c *gin.Context) (string, bool) { return "", false }

// A refresh whose response never reached the client: as long as nobody used the pair it gave out, the same refresh token
// gets another pair in its place. A replaced token that shows up, or a token whose pair was used, revokes the whole grant.
func TestRefreshAgainAfterALostResponse(t *testing.T) {
	pool := openTestDB(t)
	f := &flow{t: t, r: testRouter(newPGService(pool, "https://mcp.example.test"))}
	f.register()
	store := &keys.Store{DB: pool}
	pair := func(status int, tok map[string]any) (string, string) {
		t.Helper()
		if status != http.StatusOK {
			t.Fatalf("token: %d %v", status, tok)
		}
		return tok["access_token"].(string), tok["refresh_token"].(string)
	}
	works := func(access string) {
		t.Helper()
		if tenant, err := authTenant(t, store, access); err != nil || tenant != "t2" {
			t.Fatalf("access token should work: %v %s", err, tenant)
		}
	}
	refused := func(what, refresh string) {
		t.Helper()
		if status, out := f.refresh(refresh); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
			t.Fatalf("%s: %d %v", what, status, out)
		}
	}

	// Lost twice in a row, a week apart: the third answer arrives, and the sign-in goes on from it.
	a1, r1 := pair(f.exchange(f.approve(f.authorize(), "t2")))
	works(a1)
	a2, _ := pair(f.refresh(r1))
	if _, err := pool.Exec(`UPDATE oauth_refresh_tokens SET used_at = used_at - interval '8 days' WHERE used_at IS NOT NULL`); err != nil {
		t.Fatal(err)
	}
	a3, _ := pair(f.refresh(r1))
	if status, out := f.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {r1}, "client_id": {"oc_other"}}); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("refresh from another client: %d %v", status, out)
	}
	a4, r4 := pair(f.refresh(r1))
	for _, lost := range []string{a2, a3} {
		if _, err := authTenant(t, store, lost); !errors.Is(err, keys.ErrInvalidKey) {
			t.Fatalf("a replaced access token should not work: %v", err)
		}
	}
	works(a4)
	a5, r5 := pair(f.refresh(r4))
	works(a5)

	// r4's pair was used: r4 is spent, and showing it again revokes the grant.
	refused("reuse after the pair was used", r4)
	if _, err := authTenant(t, store, a5); !errors.Is(err, keys.ErrRevoked) {
		t.Fatalf("the grant should be revoked: %v", err)
	}
	refused("the latest token of a revoked grant", r5)

	// The replaced pair was not lost after all but in someone else's hands: its refresh token revokes the grant.
	_, r1 = pair(f.exchange(f.approve(f.authorize(), "t2")))
	_, copied := pair(f.refresh(r1))
	a3, r3 := pair(f.refresh(r1))
	refused("a replaced refresh token", copied)
	if _, err := authTenant(t, store, a3); !errors.Is(err, keys.ErrRevoked) {
		t.Fatalf("the grant should be revoked: %v", err)
	}
	refused("the token that replaced it", r3)

	// The pair's refresh token was used, its access token never: the token before it is spent too.
	_, r1 = pair(f.exchange(f.approve(f.authorize(), "t2")))
	_, r2 := pair(f.refresh(r1))
	pair(f.refresh(r2))
	refused("a token two exchanges back", r1)

	// A client that gave up waiting asks again while its first request still runs: both are answered, and one pair is left.
	_, r1 = pair(f.exchange(f.approve(f.authorize(), "t2")))
	type answer struct {
		status int
		access string
	}
	answers := make(chan answer, 4)
	for range cap(answers) {
		go func() {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {r1}, "client_id": {f.clientID}}.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			f.r.ServeHTTP(w, req)
			var out map[string]any
			_ = json.Unmarshal(w.Body.Bytes(), &out)
			access, _ := out["access_token"].(string)
			answers <- answer{w.Code, access}
		}()
	}
	var given []string
	for range cap(answers) {
		got := <-answers
		if got.status != http.StatusOK {
			t.Fatalf("a repeated request should be answered: %d", got.status)
		}
		given = append(given, got.access)
	}
	left := 0
	for _, access := range given {
		if _, err := authTenant(t, store, access); err == nil {
			left++
		}
	}
	if left != 1 {
		t.Fatalf("one access token should be left: %d", left)
	}
}
