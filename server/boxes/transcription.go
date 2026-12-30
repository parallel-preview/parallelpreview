package boxes

import (
	"context"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/parallel-preview/parallelpreview/server/lang"
)

// transcription.go — speech to text for the app (dictation into a text box, the transcript of a review):
// GET /v1/transcription?t=<speech token>, or r=<review token> for someone who came by a review link, a WebSocket.
// mode=preview is a second connection for the words of the sentence being said right now.
//
// This file checks who is asking, keeps checking a review link's token while the connection is open, and works out
// what the person may be speaking. Turning audio into text is Speech's: a self-hosted server uses server/speech with
// the person's own key.

// Speech serves one app connection of audio events until either side closes it. languages are what the person may be
// speaking, likeliest first (lang.Spoken describes them), none to let the model tell. The events are the OpenAI
// Realtime ones for transcription (server/speech describes them).
type Speech interface {
	Relay(ctx context.Context, client *websocket.Conn, tenantID string, languages []string, preview bool) error
}

// spokenLanguages are what the person talking may be speaking, likeliest first. A wrong first guess costs whole
// sentences: over a phone's microphone Arabic comes back as made-up English.
//
// The language an account chose is what its owner speaks, except English, which the app also saves for everyone whose
// language it has no words in. Someone else, who came by a link, speaks it too unless their browser is set to other
// languages. Everyone else is taken at their browser's word.
func spokenLanguages(account string, owner bool, acceptLanguage string) []string {
	browser := lang.Spoken(acceptLanguage)
	if account != "" && account != lang.En {
		onlyEnglish := !slices.ContainsFunc(browser, func(l string) bool { return l != lang.En })
		if owner || onlyEnglish || slices.Contains(browser, account) {
			return []string{account}
		}
	}
	if len(browser) == 0 && account != "" {
		return []string{account}
	}
	return browser
}

// SetTranscription connects speech to text; without it /v1/transcription answers 503.
func (r *Relay) SetTranscription(s Speech) { r.transcription = s }

// Transcription is GET /v1/transcription.
func (r *Relay) Transcription(c *gin.Context) {
	if !websocket.IsWebSocketUpgrade(c.Request) {
		c.JSON(http.StatusUpgradeRequired, gin.H{"error": "transcription is a WebSocket endpoint"})
		return
	}
	if r.transcription == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "transcription is not configured"})
		return
	}
	reviewToken := c.Query("r")
	var tenantID string
	var owner bool
	var err error
	if reviewToken != "" {
		b, _, reviewErr := r.svc.AuthorizeReviewAccessToken(c.Request.Context(), reviewTokenBoxID(reviewToken), reviewToken)
		err = reviewErr
		if err == nil {
			tenantID = b.TenantID
		}
	} else {
		tenantID, owner, err = r.svc.signer.VerifyTranscriptionToken(c.Query("t"), r.svc.now())
	}
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized", "detail": err.Error()})
		return
	}
	account, err := r.svc.store.TenantLanguage(c.Request.Context(), tenantID)
	if err != nil {
		WriteError(c, err)
		return
	}
	languages := spokenLanguages(account, owner, c.GetHeader("Accept-Language"))
	conn, err := r.upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()
	if reviewToken != "" {
		go func() {
			ticker := time.NewTicker(relaySweep)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if _, _, err := r.svc.AuthorizeReviewAccessToken(ctx, reviewTokenBoxID(reviewToken), reviewToken); err != nil {
						closeWith(conn, closeUnauthorized, "review access expired or unavailable")
						_ = conn.Close()
						cancel()
						return
					}
				}
			}
		}()
	}
	preview := c.Query("mode") == "preview"
	started := time.Now()
	if err := r.transcription.Relay(ctx, conn, tenantID, languages, preview); err != nil {
		log.Printf("[transcription] tenant=%s preview=%v: %v", tenantID, preview, err)
		closeWith(conn, websocket.CloseInternalServerErr, "transcription unavailable")
		return
	}
	log.Printf("[transcription] tenant=%s languages=%q preview=%v %s", tenantID, strings.Join(languages, ","), preview, time.Since(started).Round(time.Second))
}

// designTranscriptionToken is POST /v1/designs/:id/transcription/token: a one-minute speech token for someone giving
// feedback on a design page without signing in, on the account that drew it. Someone signed in uses their own.
func (a *REST) designTranscriptionToken(c *gin.Context) {
	tenantID, err := a.svc.store.designTenant(c.Request.Context(), c.Param("id"))
	if err != nil {
		WriteError(c, err)
		return
	}
	exp := a.svc.now().Add(TranscriptionTokenTTL)
	c.JSON(http.StatusOK, gin.H{
		"token":     a.svc.Signer().MintTranscriptionToken(tenantID, false, exp),
		"expiresAt": fmtTime(&exp),
	})
}

// transcriptionToken is POST /v1/transcription/token: a one-minute speech token.
func (a *REST) transcriptionToken(c *gin.Context) {
	if g, guest := reviewGuest(c.Request.Context()); guest {
		c.JSON(http.StatusOK, gin.H{"token": g.token, "expiresAt": fmtTime(&g.claims.Exp)})
		return
	}
	p := principal(c)
	exp := a.svc.now().Add(TranscriptionTokenTTL)
	c.JSON(http.StatusOK, gin.H{
		"token":     a.svc.Signer().MintTranscriptionToken(p.TenantID, true, exp),
		"expiresAt": fmtTime(&exp),
	})
}
