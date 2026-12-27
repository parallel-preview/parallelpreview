package localauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/db"
	"github.com/parallel-preview/parallelpreview/server/keys"
	"github.com/parallel-preview/parallelpreview/server/migrations"
)

func request(remote, bearer string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/x", nil)
	r.RemoteAddr = remote
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	return r
}

func TestOnlyTheOwnerTokenIsTheOwner(t *testing.T) {
	o := &Owner{Token: "owner-secret"}
	for _, tc := range []struct {
		name string
		r    *http.Request
		want bool
	}{
		{"owner token", request("192.168.1.9:5000", "owner-secret"), true},
		{"this computer without it", request("127.0.0.1:5000", ""), false},
		{"wrong token", request("127.0.0.1:5000", "nope"), false},
	} {
		if got := o.session(tc.r); got != tc.want {
			t.Errorf("%s: session = %v, want %v", tc.name, got, tc.want)
		}
	}
	if (&Owner{}).session(request("127.0.0.1:5000", "")) {
		t.Error("a server without an owner token has no owner session")
	}
	p, err := o.Authenticate(request("192.168.1.9:5000", "owner-secret"))
	if err != nil || p.TenantID != DefaultTenantID || p.Plan != boxes.PlanFree {
		t.Fatalf("Authenticate = %+v, %v", p, err)
	}
	if _, err := o.Authenticate(request("127.0.0.1:5000", "")); err != boxes.ErrUnauthorized {
		t.Fatalf("no token: %v", err)
	}
}

func TestMiddlewareAgainstPostgres(t *testing.T) {
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	ctx := context.Background()
	schema := "localauth_test"
	pool, err := db.Open(ctx, uri, schema)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	pool.ExecContext(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
	t.Cleanup(func() { pool.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`) })
	if err := db.Migrate(ctx, pool, schema, migrations.FS); err != nil {
		t.Fatal(err)
	}
	o := &Owner{DB: pool, Keys: &keys.Store{DB: pool}, Token: "owner-secret"}
	for i := 0; i < 2; i++ {
		if err := o.Ensure(ctx); err != nil {
			t.Fatalf("Ensure #%d: %v", i+1, err)
		}
	}
	_, apiKey, err := o.Keys.Create(ctx, DefaultTenantID, "test")
	if err != nil {
		t.Fatal(err)
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	tenant := func(c *gin.Context) { id, _ := TenantID(c); c.JSON(200, gin.H{"tenant": id}) }
	r.GET("/any", o.Require(), tenant)
	r.GET("/session", o.RequireSession(), tenant)
	call := func(path, remote, bearer string) (int, string, string) {
		w := httptest.NewRecorder()
		req := request(remote, bearer)
		req.URL.Path = path
		r.ServeHTTP(w, req)
		var out struct{ Tenant, Error string }
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.Tenant, out.Error
	}
	for _, tc := range []struct {
		path, remote, bearer string
		code                 int
		tenant, err          string
	}{
		{"/any", "127.0.0.1:1", "owner-secret", 200, DefaultTenantID, ""},
		{"/any", "10.0.0.2:1", apiKey, 200, DefaultTenantID, ""},
		{"/any", "10.0.0.2:1", "", 401, "", "unauthenticated"},
		{"/session", "127.0.0.1:1", "owner-secret", 200, DefaultTenantID, ""},
		{"/session", "127.0.0.1:1", "", 401, "", "unauthenticated"},
		{"/session", "127.0.0.1:1", apiKey, 403, "", "session_required"},
		{"/session", "10.0.0.2:1", "psbx_not-a-real-key", 401, "", "unauthenticated"},
	} {
		code, tenant, e := call(tc.path, tc.remote, tc.bearer)
		if code != tc.code || tenant != tc.tenant || e != tc.err {
			t.Errorf("%s from %s (key=%v): %d %q %q, want %d %q %q", tc.path, tc.remote, tc.bearer != "", code, tenant, e, tc.code, tc.tenant, tc.err)
		}
	}
}

func TestAccountAndSettings(t *testing.T) {
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI is not set")
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, uri, "localauth_settings_test")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool, "localauth_settings_test", migrations.FS); err != nil {
		t.Fatal(err)
	}
	o := &Owner{DB: pool, Keys: &keys.Store{DB: pool}, Token: "owner-secret"}
	if err := o.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	o.Register(router)
	call := func(method, path, token, body string) (int, map[string]any) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	for _, tc := range []struct {
		path, token, body string
		want              int
	}{
		{"/v1/auth/me/language", "owner-secret", `{"language":"ja"}`, 200},
		{"/v1/auth/me/language", "owner-secret", `{"language":"xx"}`, 400},
		{"/v1/auth/me/language", "", `{"language":"en"}`, 401},
		{"/v1/auth/me/screen-orientation", "owner-secret", `{"orientation":"landscape"}`, 200},
		{"/v1/auth/me/screen-orientation", "owner-secret", `{"orientation":"sideways"}`, 400},
	} {
		if code, out := call(http.MethodPut, tc.path, tc.token, tc.body); code != tc.want {
			t.Errorf("PUT %s %s = %d %v, want %d", tc.path, tc.body, code, out, tc.want)
		}
	}
	code, out := call(http.MethodGet, "/v1/auth/me", "owner-secret", "")
	me, _ := out["tenant"].(map[string]any)
	if code != 200 || me["id"] != DefaultTenantID || me["language"] != "ja" || me["screenOrientation"] != "landscape" {
		t.Fatalf("me = %d %v", code, out)
	}
	if code, _ := call(http.MethodGet, "/v1/auth/me", "", ""); code != 401 {
		t.Fatalf("me signed out = %d", code)
	}
}
