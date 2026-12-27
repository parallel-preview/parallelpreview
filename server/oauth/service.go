package oauth

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/parallel-preview/parallelpreview/server/keys"
)

const (
	scopeSandbox   = "sandbox"
	requestTTL     = 10 * time.Minute
	codeTTL        = 60 * time.Second
	AccessTokenTTL = time.Hour
	RefreshTTL     = 90 * 24 * time.Hour
	refreshPrefix  = "psbr_"
	maxClientName  = 64
)

// Config: Issuer is the MCP OAuth issuer (https://mcp.<domain>) and also the resource origin.
// Aliases are other domains of the same control server (an old and a new domain pointing at the same service): for a
// request from one of them, the issuer, endpoints and resource in the metadata are that domain's own. MCP clients
// check that the resource is the URL they connected to and the issuer is the URL they fetched metadata from, so a
// client that came in through the old domain and got the new domain's metadata would treat it as a different server
// and fail to sign in.
type Config struct {
	Issuer  string
	Aliases []string
	AppURL  string
}

// issuerFor returns the issuer for this Host (the request's Host header, possibly with a port): the alias if the host
// is an alias domain, Issuer otherwise.
func (c Config) issuerFor(host string) string {
	host = strings.ToLower(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	for _, a := range c.Aliases {
		if u, err := url.Parse(a); err == nil && strings.EqualFold(u.Hostname(), host) {
			return strings.TrimRight(a, "/")
		}
	}
	return strings.TrimRight(c.Issuer, "/")
}

// sameOrigin: an RFC 8707 resource only has to point at this server (clients may send /mcp, /mcp/ or just the
// origin); every domain of this server counts.
func (c Config) sameOrigin(resource string) bool {
	r, err := url.Parse(resource)
	if err != nil {
		return false
	}
	for _, iss := range append([]string{c.Issuer}, c.Aliases...) {
		if i, err := url.Parse(iss); err == nil && strings.EqualFold(r.Scheme, i.Scheme) && strings.EqualFold(r.Host, i.Host) {
			return true
		}
	}
	return false
}

// ResourceMetadataURLFor is the address a 401's WWW-Authenticate points to: the metadata on whichever domain the
// request came in through.
func (c Config) ResourceMetadataURLFor(host string) string {
	return c.issuerFor(host) + "/.well-known/oauth-protected-resource/mcp"
}

type Service struct {
	DB   *sql.DB
	Keys *keys.Store
	Cfg  Config
	// RequireSession lets only app sign-ins through; Tenant extracts the tenant id.
	RequireSession gin.HandlerFunc
	Tenant         func(c *gin.Context) (string, bool)
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func (s *Service) Register(r gin.IRouter) {
	r.GET("/.well-known/oauth-protected-resource", s.protectedResource)
	r.GET("/.well-known/oauth-protected-resource/mcp", s.protectedResource)
	r.GET("/.well-known/oauth-authorization-server", s.authServer)
	r.POST("/register", s.register)
	r.GET("/authorize", s.authorize)
	r.POST("/token", s.token)
	g := r.Group("/v1/oauth/requests", s.RequireSession)
	g.GET("/:id", s.requestInfo)
	g.POST("/:id/connect", s.connect)
	g.POST("/:id/approve", s.approve)
	g.POST("/:id/deny", s.deny)
}

func cors(c *gin.Context) { c.Header("Access-Control-Allow-Origin", "*") }

func (s *Service) protectedResource(c *gin.Context) {
	cors(c)
	iss := s.Cfg.issuerFor(c.Request.Host)
	c.JSON(http.StatusOK, gin.H{
		"resource":                 iss + "/mcp",
		"authorization_servers":    []string{iss},
		"bearer_methods_supported": []string{"header"},
		"scopes_supported":         []string{scopeSandbox},
	})
}

func (s *Service) authServer(c *gin.Context) {
	cors(c)
	iss := s.Cfg.issuerFor(c.Request.Host)
	c.JSON(http.StatusOK, gin.H{
		"issuer":                                iss,
		"authorization_endpoint":                iss + "/authorize",
		"token_endpoint":                        iss + "/token",
		"registration_endpoint":                 iss + "/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported":                      []string{scopeSandbox},
	})
}

func cleanName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	rs := []rune(strings.TrimSpace(b.String()))
	if len(rs) > maxClientName {
		rs = rs[:maxClientName]
	}
	return string(rs)
}

func oauthErr(c *gin.Context, status int, code, desc string) {
	c.Header("Cache-Control", "no-store")
	cors(c)
	c.JSON(status, gin.H{"error": code, "error_description": desc})
}
