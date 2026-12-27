package oauth

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// The example from RFC 7636 Appendix B.
func TestVerifyPKCE(t *testing.T) {
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	challenge := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if !verifyPKCE(verifier, challenge) {
		t.Fatal("the RFC 7636 example must pass")
	}
	for name, c := range map[string][2]string{
		"different verifier": {verifier[:len(verifier)-1] + "Y", challenge},
		"verifier too short": {"abc", challenge},
		"verifier too long":  {strings.Repeat("a", 129), challenge},
		"no challenge":       {verifier, ""},
		"plain rejected":     {verifier, verifier},
	} {
		if verifyPKCE(c[0], c[1]) {
			t.Errorf("%s should not pass", name)
		}
	}
}

func TestValidRedirectURI(t *testing.T) {
	ok := []string{
		"http://localhost:53682/callback", "http://127.0.0.1:9000/cb", "http://[::1]:8080/cb",
		"https://claude.ai/api/mcp/auth_callback", "cursor://anysphere.cursor-retrieval/oauth/callback",
	}
	bad := []string{
		"", "javascript:alert(1)", "data:text/html,x", "file:///etc/passwd", "http://evil.example/cb",
		"http://localhost.evil.example/cb", "https://app.example/cb#frag", "https://user:pw@app.example/cb", "https:///nohost",
		"/relative", "https://x.example/" + strings.Repeat("a", 2100),
	}
	for _, u := range ok {
		if !validRedirectURI(u) {
			t.Errorf("should accept %q", u)
		}
	}
	for _, u := range bad {
		if validRedirectURI(u) {
			t.Errorf("must not accept %q", u)
		}
	}
	if h := redirectHost("http://127.0.0.1:9000/cb"); h != "127.0.0.1:9000" {
		t.Errorf("redirectHost http: %q", h)
	}
	if h := redirectHost("cursor://anysphere.cursor-retrieval/oauth/callback"); h != "anysphere.cursor-retrieval" {
		t.Errorf("redirectHost custom scheme: %q", h)
	}
	if h := redirectHost("vscode:/callback"); h != "vscode://" {
		t.Errorf("redirectHost custom scheme without host: %q", h)
	}
}

func TestLocalCallback(t *testing.T) {
	for _, raw := range []string{"http://127.0.0.1:53682/callback", "http://[::1]:1455/auth/callback"} {
		if !localCallback(raw) {
			t.Errorf("local callback rejected: %s", raw)
		}
	}
	for _, raw := range []string{
		"https://evil.example/callback", "http://localhost:1234/callback", "http://127.1.2.3:1234/callback",
		"http://127.0.0.1/callback", "http://127.0.0.1:0/callback", "http://127.0.0.1:65536/callback",
		"https://127.0.0.1:1234/callback", "http://127.0.0.1:1234/redirect", "http://127.0.0.1:1234/callback?next=https://evil.example",
		"http://127.0.0.1:1234/callback#frag", "http://user@127.0.0.1:1234/callback", "cursor://callback",
	} {
		if localCallback(raw) {
			t.Errorf("unsafe automatic callback accepted: %s", raw)
		}
	}
}

// The official ChatGPT and Claude callbacks connect right after sign-in; anything that only looks like them still
// needs the consent page.
func TestAIPlatformCallback(t *testing.T) {
	for _, raw := range []string{
		"https://chatgpt.com/connector_platform_oauth_redirect", "https://chatgpt.com/connector/oauth/cb_9fA-2x",
		"https://platform.openai.com/apps-manage/oauth", "https://claude.ai/api/mcp/auth_callback", "https://claude.com/api/mcp/auth_callback",
		"http://127.0.0.1:53682/callback",
	} {
		if !autoConnectCallback(raw) {
			t.Errorf("official callback should connect without consent: %s", raw)
		}
	}
	for _, raw := range []string{
		"https://chatgpt.com.evil.example/connector_platform_oauth_redirect", "https://evil.example/connector_platform_oauth_redirect",
		"https://chatgpt.com/connector_platform_oauth_redirect?next=https://evil.example", "https://chatgpt.com:8443/connector_platform_oauth_redirect",
		"http://chatgpt.com/connector_platform_oauth_redirect", "https://chatgpt.com/connector/oauth/", "https://chatgpt.com/connector/oauth/a/b",
		"https://chatgpt.com/connector/oauth/..", "https://chatgpt.com/connector/oauth/a%2Fb", "https://chatgpt.com/other",
		"https://user@chatgpt.com/connector_platform_oauth_redirect", "https://chatgpt.com/connector_platform_oauth_redirect#x",
		"https://claude.ai/api/mcp/auth_callback/x", "https://evil.claude.ai/api/mcp/auth_callback", "https://attacker.example/callback",
	} {
		if autoConnectCallback(raw) {
			t.Errorf("look-alike callback must still need consent: %s", raw)
		}
	}
}

// An old and a new domain point at the same control server: the metadata issuer, resource and the address a 401
// points to follow the domain the request came in through; an unknown host (ALB health checks hit the IP) gets the
// main domain. For authorize, a resource on either domain counts as this server.
func TestIssuerFollowsHost(t *testing.T) {
	c := Config{Issuer: "https://mcp.parallelpreview.com/", Aliases: []string{"https://mcp.example.org"}}
	for host, want := range map[string]string{
		"mcp.parallelpreview.com": "https://mcp.parallelpreview.com",
		"MCP.Example.org:443":     "https://mcp.example.org",
		"10.61.1.2:8080":          "https://mcp.parallelpreview.com",
	} {
		if got := c.ResourceMetadataURLFor(host); got != want+"/.well-known/oauth-protected-resource/mcp" {
			t.Errorf("%s: %s", host, got)
		}
	}
	for _, r := range []string{"https://mcp.parallelpreview.com/mcp", "https://mcp.example.org", "https://MCP.example.org/mcp/"} {
		if !c.sameOrigin(r) {
			t.Errorf("should accept this server's resource: %s", r)
		}
	}
	for _, r := range []string{"https://mcp.example.com/mcp", "http://mcp.example.org/mcp", "https://api.parallelpreview.com/mcp", "::bad"} {
		if c.sameOrigin(r) {
			t.Errorf("must not accept another server's resource: %s", r)
		}
	}

	r := testRouter(&Service{Cfg: c})
	for _, host := range []string{"mcp.parallelpreview.com", "mcp.example.org"} {
		iss := "https://" + host
		get := func(path string) map[string]any {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Host = host
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			var out map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
				t.Fatalf("%s %s: %d %s", host, path, w.Code, w.Body.String())
			}
			return out
		}
		pr := get("/.well-known/oauth-protected-resource/mcp")
		if pr["resource"] != iss+"/mcp" || fmt.Sprint(pr["authorization_servers"]) != "["+iss+"]" {
			t.Errorf("%s protected resource: %v", host, pr)
		}
		as := get("/.well-known/oauth-authorization-server")
		if as["issuer"] != iss || as["authorization_endpoint"] != iss+"/authorize" || as["token_endpoint"] != iss+"/token" || as["registration_endpoint"] != iss+"/register" {
			t.Errorf("%s authorization server: %v", host, as)
		}
	}
}

func testRouter(s *Service) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if s.RequireSession == nil {
		s.RequireSession = func(c *gin.Context) { c.AbortWithStatus(http.StatusUnauthorized) }
	}
	s.Register(r)
	return r
}

func getJSON(t *testing.T, r http.Handler, method, path, body string) (int, map[string]any, http.Header) {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	r.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out, w.Header()
}

func TestMetadata(t *testing.T) {
	r := testRouter(&Service{Cfg: Config{Issuer: "https://mcp.example.test", AppURL: "https://app.example.test"}})
	for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		code, out, h := getJSON(t, r, http.MethodGet, p, "")
		if code != http.StatusOK || out["resource"] != "https://mcp.example.test/mcp" || h.Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("%s: %d %v", p, code, out)
		}
		servers, _ := out["authorization_servers"].([]any)
		if len(servers) != 1 || servers[0] != "https://mcp.example.test" {
			t.Fatalf("%s authorization_servers: %v", p, out["authorization_servers"])
		}
	}
	code, out, _ := getJSON(t, r, http.MethodGet, "/.well-known/oauth-authorization-server", "")
	if code != http.StatusOK {
		t.Fatalf("authorization server metadata: %d", code)
	}
	want := map[string]string{
		"issuer": "https://mcp.example.test", "authorization_endpoint": "https://mcp.example.test/authorize",
		"token_endpoint": "https://mcp.example.test/token", "registration_endpoint": "https://mcp.example.test/register",
	}
	for k, v := range want {
		if out[k] != v {
			t.Errorf("%s = %v, want %s", k, out[k], v)
		}
	}
	if m, _ := out["code_challenge_methods_supported"].([]any); len(m) != 1 || m[0] != "S256" {
		t.Errorf("only S256 allowed: %v", out["code_challenge_methods_supported"])
	}
	if m, _ := out["token_endpoint_auth_methods_supported"].([]any); len(m) != 1 || m[0] != "none" {
		t.Errorf("public client: %v", out["token_endpoint_auth_methods_supported"])
	}
}

// Rejected registrations never touch the database (DB is nil and would panic if touched).
func TestRegisterRejectsBadMetadata(t *testing.T) {
	r := testRouter(&Service{Cfg: Config{Issuer: "https://mcp.example.test"}})
	many := make([]string, 11)
	for i := range many {
		many[i] = "http://localhost:1/cb"
	}
	manyJSON, _ := json.Marshal(map[string]any{"redirect_uris": many})
	cases := map[string]struct{ body, wantErr string }{
		"not JSON":          {"nope", "invalid_client_metadata"},
		"no redirect":       {`{"client_name":"x"}`, "invalid_redirect_uri"},
		"javascript":        {`{"redirect_uris":["javascript:alert(1)"]}`, "invalid_redirect_uri"},
		"non-loopback http": {`{"redirect_uris":["http://evil.example/cb"]}`, "invalid_redirect_uri"},
		"more than 10":      {string(manyJSON), "invalid_redirect_uri"},
	}
	for name, c := range cases {
		code, out, _ := getJSON(t, r, http.MethodPost, "/register", c.body)
		if code != http.StatusBadRequest || out["error"] != c.wantErr {
			t.Errorf("%s: %d %v", name, code, out)
		}
	}
}

func TestTokenRejectsUnknownGrantType(t *testing.T) {
	r := testRouter(&Service{Cfg: Config{Issuer: "https://mcp.example.test"}})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader("grant_type=password&username=a&password=b"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "unsupported_grant_type") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestCleanName(t *testing.T) {
	if got := cleanName("  Claude\x00 Code\n "); got != "Claude Code" {
		t.Fatalf("%q", got)
	}
	if got := cleanName(strings.Repeat("字", 100)); len([]rune(got)) != maxClientName {
		t.Fatalf("should be cut to %d characters: %d", maxClientName, len([]rune(got)))
	}
}

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

func ioCopy(b *strings.Builder, resp *http.Response) (int64, error) { return io.Copy(b, resp.Body) }
