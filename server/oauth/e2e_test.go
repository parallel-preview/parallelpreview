package oauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/keys"
	psmcp "github.com/parallel-preview/parallelpreview/server/mcp"
)

// keyAuth verifies the Bearer with keys.Store, like control's tenantAuth (without asking the member service).
type keyAuth struct{ store *keys.Store }

func (a keyAuth) Authenticate(r *http.Request) (boxes.Principal, error) {
	tenant, keyID, err := a.store.Authenticate(r.Context(), boxes.BearerToken(r))
	if err != nil {
		return boxes.Principal{}, boxes.ErrUnauthorized
	}
	return boxes.Principal{TenantID: tenant, Plan: "free", KeyID: keyID}, nil
}

// Walk through with mcp-go's own OAuth client: /mcp without a token returns 401 pointing at the metadata, the client
// finds the authorization server, registers dynamically, authorizes with PKCE (consent approved with a session),
// exchanges the code, calls an MCP tool with the token, and after a refresh the old token fails and the new one works.
func TestMCPClientOAuthEndToEndAgainstPostgres(t *testing.T) {
	pool := openTestDB(t)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	srv := httptest.NewServer(router)
	defer srv.Close()

	store := &keys.Store{DB: pool}
	svc := newPGService(pool, srv.URL)
	svc.Register(router)
	mcpServer := psmcp.New(nil, keyAuth{store}, psmcp.NewLogsForwarder("", "", "test"), "test")
	mcpServer.SetResourceMetadataURL(svc.Cfg.ResourceMetadataURLFor)
	router.Any("/mcp", gin.WrapH(mcpServer))
	ctx := context.Background()

	// 1. No token: 401 with WWW-Authenticate pointing at the protected-resource metadata.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	wantChallenge := `Bearer resource_metadata="` + srv.URL + `/.well-known/oauth-protected-resource/mcp"`
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != wantChallenge {
		t.Fatalf("401: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}

	// 2. mcp-go client: no token, so authorization is required.
	const redirect = "http://127.0.0.1:53682/callback"
	tokens := mcpclient.NewMemoryTokenStore()
	c, err := mcpclient.NewOAuthStreamableHttpClient(srv.URL+"/mcp", mcpclient.OAuthConfig{
		RedirectURI: redirect, Scopes: []string{"sandbox"}, PKCEEnabled: true, TokenStore: tokens,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{Name: "e2e", Version: "1"}
	_, err = c.Initialize(ctx, initReq)
	if !mcpclient.IsOAuthAuthorizationRequiredError(err) {
		t.Fatalf("no token should require authorization: %v", err)
	}
	h := mcpclient.GetOAuthHandler(err)

	// 3. Find the metadata, register dynamically, build the authorization URL.
	meta, err := h.GetServerMetadata(ctx)
	if err != nil || meta.TokenEndpoint != srv.URL+"/token" || meta.RegistrationEndpoint != srv.URL+"/register" {
		t.Fatalf("metadata: %v %+v", err, meta)
	}
	if err := h.RegisterClient(ctx, "Claude Code (parallelsandbox)"); err != nil {
		t.Fatalf("register: %v", err)
	}
	verifier, err := mcpclient.GenerateCodeVerifier()
	if err != nil {
		t.Fatal(err)
	}
	state, _ := mcpclient.GenerateState()
	authURL, err := h.GetAuthorizationURL(ctx, state, mcpclient.GenerateCodeChallenge(verifier))
	if err != nil {
		t.Fatal(err)
	}

	// 4. The browser opens the authorization URL -> redirected to the app's consent page -> the signed-in person
	// approves -> redirected back to the client's redirect_uri.
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err = noFollow.Get(authURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	consent, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || consent.Host != "app.example.test" || consent.Path != "/oauth/consent" {
		t.Fatalf("authorize should redirect to the consent page: %d %s", resp.StatusCode, consent)
	}
	approveReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/oauth/requests/"+consent.Query().Get("request")+"/approve", nil)
	approveReq.Header.Set(testTenantHeader, "t1")
	resp, err = http.DefaultClient.Do(approveReq)
	if err != nil {
		t.Fatal(err)
	}
	var approved struct{ Redirect string }
	if err := decodeBody(resp, &approved); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("approve: %d %v", resp.StatusCode, err)
	}
	back, _ := url.Parse(approved.Redirect)
	if !strings.HasPrefix(approved.Redirect, redirect+"?") {
		t.Fatalf("should redirect back to the client: %s", approved.Redirect)
	}
	if err := h.ProcessAuthorizationResponse(ctx, back.Query().Get("code"), back.Query().Get("state"), verifier); err != nil {
		t.Fatalf("exchange token: %v", err)
	}

	// 5. Use MCP with the token.
	if _, err := c.Initialize(ctx, initReq); err != nil {
		t.Fatalf("initialize with token: %v", err)
	}
	listed, err := c.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil || !hasTool(listed, "sandbox_start") {
		t.Fatalf("tools/list: %v", err)
	}
	first, _ := tokens.GetToken(ctx)

	// 6. Refresh: the old access token gets 401, the new one works.
	if _, err := h.RefreshToken(ctx, first.RefreshToken); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	second, _ := tokens.GetToken(ctx)
	if second.AccessToken == first.AccessToken || second.RefreshToken == first.RefreshToken {
		t.Fatal("refresh should issue a new pair")
	}
	if _, err := c.ListTools(ctx, mcp.ListToolsRequest{}); err != nil {
		t.Fatalf("tools/list after refresh: %v", err)
	}
	if _, _, err := store.Authenticate(ctx, first.AccessToken); !errors.Is(err, keys.ErrInvalidKey) {
		t.Fatalf("old access token should stop working: %v", err)
	}
}

func hasTool(res *mcp.ListToolsResult, name string) bool {
	if res == nil {
		return false
	}
	for _, tl := range res.Tools {
		if tl.Name == name {
			return true
		}
	}
	return false
}

func decodeBody(resp *http.Response, v any) error {
	defer resp.Body.Close()
	b := new(strings.Builder)
	if _, err := ioCopy(b, resp); err != nil {
		return err
	}
	return jsonUnmarshal([]byte(b.String()), v)
}
