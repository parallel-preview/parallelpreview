package oauth

import (
	"database/sql"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/parallel-preview/parallelpreview/server/keys"
)

func (s *Service) token(c *gin.Context) {
	switch c.PostForm("grant_type") {
	case "authorization_code":
		s.codeGrant(c)
	case "refresh_token":
		s.refreshGrant(c)
	default:
		oauthErr(c, http.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code or refresh_token")
	}
}

func invalidGrant(c *gin.Context) {
	oauthErr(c, http.StatusBadRequest, "invalid_grant", "the code or refresh token is invalid, expired or already used")
}

func serverErr(c *gin.Context, err error) {
	log.Printf("[oauth] %v", err)
	oauthErr(c, http.StatusInternalServerError, "server_error", "try again")
}

func (s *Service) codeGrant(c *gin.Context) {
	ctx := c.Request.Context()
	hash := keys.Hash(c.PostForm("code"))
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		serverErr(c, err)
		return
	}
	defer tx.Rollback()
	var tenant, clientID, redirectURI, challenge string
	var redirectGiven bool
	err = tx.QueryRowContext(ctx, `UPDATE oauth_codes SET used_at = now()
		WHERE code_hash = $1 AND used_at IS NULL AND expires_at > now()
		RETURNING tenant_id, client_id, redirect_uri, redirect_given, code_challenge`, hash).Scan(&tenant, &clientID, &redirectURI, &redirectGiven, &challenge)
	if errors.Is(err, sql.ErrNoRows) {
		tx.Rollback()
		// A used code is being exchanged again: revoke the grant it issued.
		var grant sql.NullString
		if e := s.DB.QueryRowContext(ctx, `SELECT grant_id FROM oauth_codes WHERE code_hash = $1 AND used_at IS NOT NULL`, hash).Scan(&grant); e == nil && grant.Valid {
			s.revokeGrant(c, grant.String)
		}
		invalidGrant(c)
		return
	}
	if err != nil {
		serverErr(c, err)
		return
	}
	// RFC 6749 4.1.3: if /authorize had a redirect_uri, this request must carry the same one; if it had none, this one
	// may omit it (and if present it must still match).
	gotRedirect := c.PostForm("redirect_uri")
	redirectOK := gotRedirect == redirectURI || (!redirectGiven && gotRedirect == "")
	if c.PostForm("client_id") != clientID || !redirectOK || !verifyPKCE(c.PostForm("code_verifier"), challenge) {
		// Use up the code even when the check fails: the same code gets no second guess.
		if err := tx.Commit(); err != nil {
			log.Printf("[oauth] burn code: %v", err)
		}
		invalidGrant(c)
		return
	}
	grantID := randHex(16)
	if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_grants (id, tenant_id, client_id) VALUES ($1, $2, $3)`, grantID, tenant, clientID); err != nil {
		serverErr(c, err)
		return
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_codes SET grant_id = $2 WHERE code_hash = $1`, hash, grantID); err != nil {
		serverErr(c, err)
		return
	}
	resp, err := s.issue(c, tx, tenant, clientID, grantID)
	if err != nil {
		serverErr(c, err)
		return
	}
	if err := tx.Commit(); err != nil {
		serverErr(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	cors(c)
	c.JSON(http.StatusOK, resp)
}

// issue issues an access key plus a refresh token inside the caller's transaction.
func (s *Service) issue(c *gin.Context, tx *sql.Tx, tenant, clientID, grantID string) (gin.H, error) {
	ctx := c.Request.Context()
	var name string
	if err := tx.QueryRowContext(ctx, `SELECT client_name FROM oauth_clients WHERE client_id = $1`, clientID).Scan(&name); err != nil {
		return nil, err
	}
	_, access, err := s.Keys.CreateOAuth(ctx, tx, tenant, name, clientID, grantID, AccessTokenTTL)
	if err != nil {
		return nil, err
	}
	refresh := refreshPrefix + randHex(32)
	if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_refresh_tokens (token_hash, grant_id, expires_at) VALUES ($1, $2, $3)`,
		keys.Hash(refresh), grantID, time.Now().Add(RefreshTTL)); err != nil {
		return nil, err
	}
	return gin.H{"access_token": access, "token_type": "Bearer", "expires_in": int(AccessTokenTTL / time.Second), "refresh_token": refresh, "scope": scopeSandbox}, nil
}

func (s *Service) revokeGrant(c *gin.Context, grantID string) {
	ctx := c.Request.Context()
	if _, err := s.DB.ExecContext(ctx, `UPDATE oauth_grants SET revoked_at = COALESCE(revoked_at, now()) WHERE id = $1`, grantID); err != nil {
		log.Printf("[oauth] revoke grant: %v", err)
	}
	if err := s.Keys.RevokeGrant(ctx, nil, grantID); err != nil {
		log.Printf("[oauth] revoke grant keys: %v", err)
	}
}

// refreshGrant exchanges a refresh token for a new pair. The token is spent once that pair is used: until then the
// response may never have reached the client (a dropped connection, a computer that went to sleep), so the same token
// gets another pair, which replaces the unused one. Any other token that was exchanged before counts as leaked and
// revokes the grant, a replaced one included.
func (s *Service) refreshGrant(c *gin.Context) {
	ctx := c.Request.Context()
	hash := keys.Hash(c.PostForm("refresh_token"))
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		serverErr(c, err)
		return
	}
	defer tx.Rollback()
	// The exchanges of one grant run one after the other, so the next statement sees what the one before it left.
	var grantID, tenant, clientID string
	var revoked bool
	err = tx.QueryRowContext(ctx, `SELECT id, tenant_id, client_id, revoked_at IS NOT NULL FROM oauth_grants
		WHERE id = (SELECT grant_id FROM oauth_refresh_tokens WHERE token_hash = $1) FOR UPDATE`, hash).Scan(&grantID, &tenant, &clientID, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		invalidGrant(c)
		return
	}
	if err != nil {
		serverErr(c, err)
		return
	}
	var expired, spent bool
	err = tx.QueryRowContext(ctx, `SELECT t.expires_at <= now(), t.used_at IS NOT NULL AND (
			EXISTS (SELECT 1 FROM oauth_refresh_tokens later WHERE later.grant_id = t.grant_id AND later.used_at > t.used_at)
			OR NOT EXISTS (SELECT 1 FROM api_keys k WHERE k.grant_id = t.grant_id AND k.last_used_at IS NULL))
		FROM oauth_refresh_tokens t WHERE t.token_hash = $1`, hash).Scan(&expired, &spent)
	if err != nil {
		serverErr(c, err)
		return
	}
	if spent {
		tx.Rollback()
		s.revokeGrant(c, grantID)
		invalidGrant(c)
		return
	}
	if cid := c.PostForm("client_id"); revoked || expired || (cid != "" && cid != clientID) {
		invalidGrant(c)
		return
	}
	// The grant's unused token, if any besides this one, belongs to the pair being replaced: it is dated before this one.
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_refresh_tokens SET used_at = CASE WHEN token_hash = $2 THEN clock_timestamp() ELSE now() END
		WHERE grant_id = $1 AND (token_hash = $2 OR used_at IS NULL)`, grantID, hash); err != nil {
		serverErr(c, err)
		return
	}
	// Rotate: delete the old access key outright (so the table doesn't grow a row every hour), and clean up refresh
	// tokens used more than a week ago (reuse within a week is still detected).
	if _, err := tx.ExecContext(ctx, `DELETE FROM api_keys WHERE grant_id = $1`, grantID); err != nil {
		serverErr(c, err)
		return
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_refresh_tokens WHERE grant_id = $1 AND used_at < now() - interval '7 days'`, grantID); err != nil {
		serverErr(c, err)
		return
	}
	resp, err := s.issue(c, tx, tenant, clientID, grantID)
	if err != nil {
		serverErr(c, err)
		return
	}
	if err := tx.Commit(); err != nil {
		serverErr(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	cors(c)
	c.JSON(http.StatusOK, resp)
}
