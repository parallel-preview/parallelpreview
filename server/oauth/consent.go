package oauth

import (
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/parallel-preview/parallelpreview/server/keys"
)

type pending struct {
	clientID, clientName, redirectURI, state, scope, challenge string
	redirectGiven                                              bool
}

// takeRequest reads and deletes one pending consent request (single use); it returns sql.ErrNoRows if the request
// is expired or missing.
func (s *Service) takeRequest(c *gin.Context, id string, consume bool) (pending, error) {
	var p pending
	q := `SELECT r.client_id, c.client_name, r.redirect_uri, r.redirect_given, r.state, r.scope, r.code_challenge
		FROM oauth_requests r JOIN oauth_clients c ON c.client_id = r.client_id WHERE r.id = $1 AND r.expires_at > now()`
	if consume {
		q = `WITH d AS (DELETE FROM oauth_requests WHERE id = $1 AND expires_at > now() RETURNING *)
			SELECT d.client_id, c.client_name, d.redirect_uri, d.redirect_given, d.state, d.scope, d.code_challenge
			FROM d JOIN oauth_clients c ON c.client_id = d.client_id`
	}
	err := s.DB.QueryRowContext(c.Request.Context(), q, id).Scan(&p.clientID, &p.clientName, &p.redirectURI, &p.redirectGiven, &p.state, &p.scope, &p.challenge)
	return p, err
}

func (s *Service) requestInfo(c *gin.Context) {
	p, err := s.takeRequest(c, c.Param("id"), false)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"clientName": p.clientName, "redirectHost": redirectHost(p.redirectURI), "scope": p.scope, "autoConnect": autoConnectCallback(p.redirectURI)})
}

func (s *Service) approve(c *gin.Context) {
	tenant, ok := s.Tenant(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthenticated"})
		return
	}
	p, err := s.takeRequest(c, c.Param("id"), true)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed"})
		return
	}
	code := randHex(32)
	if _, err := s.DB.ExecContext(c.Request.Context(), `
		INSERT INTO oauth_codes (code_hash, tenant_id, client_id, redirect_uri, redirect_given, scope, code_challenge, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, keys.Hash(code), tenant, p.clientID, p.redirectURI, p.redirectGiven, p.scope, p.challenge, time.Now().Add(codeTTL)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"redirect": redirectWith(p.redirectURI, map[string]string{"code": code, "state": p.state})})
}

func (s *Service) connect(c *gin.Context) {
	p, err := s.takeRequest(c, c.Param("id"), false)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed"})
		return
	}
	if !autoConnectCallback(p.redirectURI) {
		c.JSON(http.StatusForbidden, gin.H{"error": "consent_required"})
		return
	}
	s.approve(c)
}

func (s *Service) deny(c *gin.Context) {
	p, err := s.takeRequest(c, c.Param("id"), true)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"redirect": redirectWith(p.redirectURI, map[string]string{"error": "access_denied", "state": p.state})})
}
