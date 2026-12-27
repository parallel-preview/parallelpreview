// Package localauth signs in the one person a self-hosted server belongs to. There is no sign-up: the server
// makes an owner token on its first start and prints a link that carries it. AI clients use API keys (keys
// package, the ones MCP clients get through OAuth). Where a request comes from never signs anyone in: web
// pages open on this computer and programs inside a box can reach the server too.
//
// The hosted service signs people in with its own accounts instead and does not use this package.
package localauth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/keys"
	"github.com/parallel-preview/parallelpreview/server/settings"
)

// DefaultTenantID is the owner's account id when Owner.TenantID is empty.
const DefaultTenantID = "owner"

const ctxTenant = "localauth.tenant"

// Owner implements boxes.Authenticator and boxes.KeyVerifier, and the gin middleware the oauth and
// keys packages take (Require, RequireSession, TenantID).
type Owner struct {
	DB   *sql.DB
	Keys *keys.Store
	// TenantID is the owner's account (tenants.id); empty means DefaultTenantID.
	TenantID string
	// Token signs the owner in (Authorization: Bearer <Token>).
	Token string
}

func (o *Owner) tenant() string {
	if o.TenantID == "" {
		return DefaultTenantID
	}
	return o.TenantID
}

// Ensure creates the owner's account the first time the server starts.
func (o *Owner) Ensure(ctx context.Context) error {
	_, err := o.DB.ExecContext(ctx, `INSERT INTO tenants (id, display_name) VALUES ($1, 'Owner') ON CONFLICT (id) DO NOTHING`, o.tenant())
	return err
}

// Register adds the account's own endpoints: GET /v1/auth/me, and its settings (settings.Register).
func (o *Owner) Register(r gin.IRouter) {
	r.GET("/v1/auth/me", o.Require(), o.me)
	settings.Register(r.Group("/v1/auth", o.RequireSession()), o.DB, TenantID)
}

func (o *Owner) me(c *gin.Context) {
	id, _ := TenantID(c)
	var name, language, orientation string
	if err := o.DB.QueryRowContext(c.Request.Context(), `SELECT display_name, language, screen_orientation FROM tenants WHERE id = $1`, id).
		Scan(&name, &language, &orientation); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "account_failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"tenant": gin.H{"id": id, "display_name": name, "github_login": "", "language": language, "screenOrientation": orientation}})
}

func (o *Owner) owner() boxes.Principal {
	return boxes.Principal{TenantID: o.tenant(), Plan: boxes.PlanFree}
}

// session reports whether r is the owner's own session.
func (o *Owner) session(r *http.Request) bool {
	token := boxes.BearerToken(r)
	return token != "" && o.Token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(o.Token)) == 1
}

// Authenticate is boxes.Authenticator: the owner's session, or one of the owner's API keys.
func (o *Owner) Authenticate(r *http.Request) (boxes.Principal, error) {
	if o.session(r) {
		return o.owner(), nil
	}
	token := boxes.BearerToken(r)
	if token == "" || !keys.Looks(token) {
		return boxes.Principal{}, boxes.ErrUnauthorized
	}
	return o.VerifyKey(r.Context(), token)
}

// VerifyKey is boxes.KeyVerifier.
func (o *Owner) VerifyKey(ctx context.Context, key string) (boxes.Principal, error) {
	if o.Keys == nil {
		return boxes.Principal{}, boxes.ErrUnauthorized
	}
	tenantID, keyID, err := o.Keys.Authenticate(ctx, key)
	if errors.Is(err, keys.ErrInvalidKey) || errors.Is(err, keys.ErrRevoked) {
		return boxes.Principal{}, boxes.ErrUnauthorized
	}
	if err != nil {
		return boxes.Principal{}, err
	}
	p := o.owner()
	p.TenantID, p.KeyID = tenantID, keyID
	return p, nil
}

// Require lets the owner's session and API keys through.
func (o *Owner) Require() gin.HandlerFunc {
	return func(c *gin.Context) {
		p, err := o.Authenticate(c.Request)
		if err != nil {
			status, msg := http.StatusUnauthorized, "unauthenticated"
			if !errors.Is(err, boxes.ErrUnauthorized) {
				status, msg = http.StatusServiceUnavailable, "auth unavailable"
			}
			c.AbortWithStatusJSON(status, gin.H{"error": msg})
			return
		}
		c.Set(ctxTenant, p.TenantID)
		c.Next()
	}
}

// RequireSession lets only the owner's session through: an API key cannot approve an OAuth client or
// make more keys.
func (o *Owner) RequireSession() gin.HandlerFunc {
	return func(c *gin.Context) {
		if o.session(c.Request) {
			c.Set(ctxTenant, o.tenant())
			c.Next()
			return
		}
		if token := boxes.BearerToken(c.Request); token != "" && keys.Looks(token) {
			if _, err := o.VerifyKey(c.Request.Context(), token); err == nil {
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "session_required"})
				return
			}
		}
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthenticated"})
	}
}

// TenantID is the resolver the oauth and keys packages take.
func TenantID(c *gin.Context) (string, bool) {
	v, ok := c.Get(ctxTenant)
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok && s != ""
}

var (
	_ boxes.Authenticator = (*Owner)(nil)
	_ boxes.KeyVerifier   = (*Owner)(nil)
)
