package oauth

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

type client struct {
	ID, Name string
	URIs     []string
}

func (s *Service) client(c *gin.Context, id string) (client, error) {
	cl := client{ID: id}
	err := s.DB.QueryRowContext(c.Request.Context(),
		`SELECT client_name, redirect_uris FROM oauth_clients WHERE client_id = $1`, id).Scan(&cl.Name, pq.Array(&cl.URIs))
	return cl, err
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// redirectWith appends the parameters to redirect_uri.
func redirectWith(base string, params map[string]string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func (s *Service) authorize(c *gin.Context) {
	q := c.Request.URL.Query()
	bad := func(msg string) { c.String(http.StatusBadRequest, "invalid authorization request: "+msg) }
	cl, err := s.client(c, q.Get("client_id"))
	if errors.Is(err, sql.ErrNoRows) {
		bad("unknown client_id")
		return
	}
	if err != nil {
		c.String(http.StatusInternalServerError, "server error")
		return
	}
	redirectURI := q.Get("redirect_uri")
	given := redirectURI != ""
	if !given && len(cl.URIs) == 1 {
		redirectURI = cl.URIs[0]
	}
	if !contains(cl.URIs, redirectURI) {
		bad("redirect_uri does not match the registered one")
		return
	}
	state := q.Get("state")
	fail := func(code, desc string) {
		c.Redirect(http.StatusFound, redirectWith(redirectURI, map[string]string{"error": code, "error_description": desc, "state": state}))
	}
	if q.Get("response_type") != "code" {
		fail("unsupported_response_type", "response_type must be code")
		return
	}
	challenge := q.Get("code_challenge")
	if challenge == "" || q.Get("code_challenge_method") != "S256" {
		fail("invalid_request", "PKCE with code_challenge_method=S256 is required")
		return
	}
	scope := strings.TrimSpace(q.Get("scope"))
	if scope != "" && scope != scopeSandbox {
		fail("invalid_scope", "only scope sandbox is supported")
		return
	}
	if r := q.Get("resource"); r != "" && !s.Cfg.sameOrigin(r) {
		fail("invalid_target", "unknown resource")
		return
	}
	// Clean up expired requests and authorization codes while we're here (there is no separate job for it).
	_, _ = s.DB.ExecContext(c.Request.Context(), `DELETE FROM oauth_requests WHERE expires_at < now()`)
	_, _ = s.DB.ExecContext(c.Request.Context(), `DELETE FROM oauth_codes WHERE expires_at < now() - interval '1 day'`)
	id := randHex(16)
	if _, err := s.DB.ExecContext(c.Request.Context(), `
		INSERT INTO oauth_requests (id, client_id, redirect_uri, redirect_given, state, scope, code_challenge, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, id, cl.ID, redirectURI, given, state, scopeSandbox, challenge, time.Now().Add(requestTTL)); err != nil {
		fail("server_error", "try again")
		return
	}
	c.Redirect(http.StatusFound, strings.TrimRight(s.Cfg.AppURL, "/")+"/oauth/consent?request="+id)
}
