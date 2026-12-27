package boxes

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// Push devices belong only to the app's signed-in session; API keys are for agents and cannot register a phone on a person's behalf.
func (a *REST) putPushDevice(c *gin.Context) {
	p := principal(c)
	if p.KeyID != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": "push devices belong to app sessions, not API keys"})
		return
	}
	var body struct {
		Token    string `json:"token"`
		Platform string `json:"platform"`
		// Locale is the app's current locale (zh-Hant, ja, en…); pushes pick their language from it. Older apps do not send it.
		Locale string `json:"locale"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body: " + err.Error()})
		return
	}
	if len(body.Token) < 20 || len(body.Token) > 4096 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "token must be 20 to 4096 characters"})
		return
	}
	if body.Platform != "ios" && body.Platform != "android" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "platform must be ios or android"})
		return
	}
	if !validPushLocale(body.Locale) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "locale must be a language tag like zh-Hant, ja or en"})
		return
	}
	if err := a.svc.store.UpsertPushDevice(c.Request.Context(), p.TenantID, body.Token, body.Platform, body.Locale); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (a *REST) unregisterPushDevice(c *gin.Context) {
	var body struct {
		Token string `json:"token"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Token == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "token is required"})
		return
	}
	if err := a.svc.store.DeletePushDevice(c.Request.Context(), principal(c).TenantID, body.Token); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// validPushLocale: empty (older apps) or something that looks like a locale tag (letters, digits, -, _, at most 35 characters).
func validPushLocale(l string) bool {
	if len(l) > 35 {
		return false
	}
	for _, r := range l {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}
