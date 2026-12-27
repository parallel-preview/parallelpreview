// Package settings is what an account chooses for itself on any server, hosted or self-hosted: the language it is
// written to in, and which way its new boxes' screens are turned.
package settings

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/parallel-preview/parallelpreview/server/lang"
)

// ErrNoAccount: the account does not exist, or was deleted.
var ErrNoAccount = errors.New("account not found")

// Orientations a new box's screen can have.
var Orientations = []string{"portrait", "landscape"}

// Register adds the two settings under r (/v1/auth), for the person signed in: r's middleware lets only them
// through, and tenant names their account.
//
//	PUT /me/language            {language}     one of lang.Supported
//	PUT /me/screen-orientation  {orientation}  portrait or landscape
func Register(r gin.IRouter, db *sql.DB, tenant func(*gin.Context) (string, bool)) {
	r.PUT("/me/language", func(c *gin.Context) {
		var body struct {
			Language string `json:"language"`
		}
		if err := c.ShouldBindJSON(&body); err != nil || !slices.Contains(lang.Supported, body.Language) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_language", "detail": "language must be one of " + strings.Join(lang.Supported, ", ")})
			return
		}
		id, _ := tenant(c)
		if err := SetLanguage(c.Request.Context(), db, id, body.Language); err != nil {
			log.Printf("[settings] language of %s: %v", id, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "language_failed"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"language": body.Language})
	})
	r.PUT("/me/screen-orientation", func(c *gin.Context) {
		var body struct {
			Orientation string `json:"orientation"`
		}
		if err := c.ShouldBindJSON(&body); err != nil || !slices.Contains(Orientations, body.Orientation) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_orientation"})
			return
		}
		id, _ := tenant(c)
		if err := set(c.Request.Context(), db, id, "screen_orientation", body.Orientation); err != nil {
			log.Printf("[settings] screen orientation of %s: %v", id, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "orientation_failed"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"orientation": body.Orientation})
	})
}

// SetLanguage keeps the account's language (one of lang.Supported).
func SetLanguage(ctx context.Context, db *sql.DB, tenantID, language string) error {
	return set(ctx, db, tenantID, "language", language)
}

func set(ctx context.Context, db *sql.DB, tenantID, column, value string) error {
	res, err := db.ExecContext(ctx, `UPDATE tenants SET `+column+` = $2, updated_at = now() WHERE id = $1 AND deleted_at IS NULL`, tenantID, value)
	if err != nil {
		return fmt.Errorf("set %s: %w", column, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoAccount
	}
	return nil
}
