package oauth

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

const maxRedirectURIs = 10

func (s *Service) register(c *gin.Context) {
	var req struct {
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		oauthErr(c, http.StatusBadRequest, "invalid_client_metadata", "body must be JSON")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > maxRedirectURIs {
		oauthErr(c, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris is required")
		return
	}
	for _, u := range req.RedirectURIs {
		if !validRedirectURI(u) {
			oauthErr(c, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uri not allowed: "+cleanName(u))
			return
		}
	}
	name := cleanName(req.ClientName)
	if name == "" {
		name = "MCP client"
	}
	id := "oc_" + randHex(16)
	if _, err := s.DB.ExecContext(c.Request.Context(),
		`INSERT INTO oauth_clients (client_id, client_name, redirect_uris) VALUES ($1, $2, $3)`, id, name, pq.Array(req.RedirectURIs)); err != nil {
		oauthErr(c, http.StatusInternalServerError, "server_error", "register failed")
		return
	}
	cors(c)
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusCreated, gin.H{
		"client_id": id, "client_name": name, "redirect_uris": req.RedirectURIs,
		"token_endpoint_auth_method": "none",
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
	})
}
