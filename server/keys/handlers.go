package keys

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
)

// TenantResolver takes the authenticated tenant id from the request; the auth middleware provides it.
type TenantResolver func(c *gin.Context) (tenantID string, ok bool)

type createRequest struct {
	Name string `json:"name"`
}

// Register mounts /v1/keys: create (the plaintext is returned only this once), list and revoke. requireSession lets
// only app sessions through, so an API key cannot be used to manage API keys.
func Register(r gin.IRouter, store *Store, requireSession gin.HandlerFunc, tenant TenantResolver) {
	g := r.Group("/v1/keys", requireSession)
	g.POST("", func(c *gin.Context) {
		tenantID, ok := tenant(c)
		if !ok {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthenticated"})
			return
		}
		var req createRequest
		body, err := io.ReadAll(io.LimitReader(c.Request.Body, 4096))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
			return
		}
		if len(bytes.TrimSpace(body)) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
				return
			}
		}
		key, plaintext, err := store.Create(c.Request.Context(), tenantID, req.Name)
		if errors.Is(err, ErrBadName) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "name_too_long"})
			return
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "create_failed"})
			return
		}
		c.JSON(http.StatusCreated, struct {
			Key
			Secret string `json:"key"`
		}{key, plaintext})
	})
	g.GET("", func(c *gin.Context) {
		tenantID, ok := tenant(c)
		if !ok {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthenticated"})
			return
		}
		list, err := store.List(c.Request.Context(), tenantID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "list_failed"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"keys": list})
	})
	g.DELETE("/:id", func(c *gin.Context) {
		tenantID, ok := tenant(c)
		if !ok {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthenticated"})
			return
		}
		err := store.Revoke(c.Request.Context(), tenantID, c.Param("id"))
		if errors.Is(err, ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
			return
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "revoke_failed"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
}
