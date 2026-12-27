package boxes

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// file_link.go — download URLs handed to the agent: control's own short URL (<ControlURL>/v1/files/<token>), which signs a
// few-minute S3 URL and redirects to it only when opened.
//
// Why not hand out S3 presigned URLs directly (from sandbox_get, sandbox_shot, sandbox_exec outputUrl): control runs on
// temporary ECS credentials, so a presigned URL carries an X-Amz-Security-Token over a thousand characters long. It would land
// in the agent's conversation and final reply every time, wasting tokens and breaking tasks that must not print tokens.
// The token is HMAC-signed (with a file key derived from TAKEOVER_HMAC_SECRET) and not stored in any table;
// like a presigned URL, whoever has the URL can download that one file until it expires, and nothing else.

const (
	fileLinkVersion = "f1"
	// fileRedirectTTL is how long the S3 URL signed when the short URL is opened stays valid: it is used right away, so a few minutes is enough.
	fileRedirectTTL = 5 * time.Minute
)

var errFileLink = errors.New("this download link is invalid or has expired; fetch the file again with sandbox_get")

// FileToken is the short-URL token for one object: f1.<base64url(key)>.<expiry unix, base 36>.<first 16 bytes of the signature>.
func (s *Signer) FileToken(key string, exp time.Time) string {
	p := fileLinkVersion + "." + base64.RawURLEncoding.EncodeToString([]byte(key)) + "." + strconv.FormatInt(exp.Unix(), 36)
	return p + "." + s.fileSig(p)
}

func (s *Signer) fileSig(payload string) string {
	sig := signPayload(s.derive("file-link", ""), payload)
	return sig[:22]
}

// VerifyFileToken checks the signature and expiry and returns the object key.
func (s *Signer) VerifyFileToken(token string, now time.Time) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 4 || parts[0] != fileLinkVersion {
		return "", errFileLink
	}
	p := strings.Join(parts[:3], ".")
	if subtle.ConstantTimeCompare([]byte(s.fileSig(p)), []byte(parts[3])) != 1 {
		return "", errFileLink
	}
	exp, err := strconv.ParseInt(parts[2], 36, 64)
	if err != nil || now.Unix() > exp {
		return "", errFileLink
	}
	key, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(key) == 0 {
		return "", errFileLink
	}
	return string(key), nil
}

// handOverURL returns the download URL handed to the agent and when it actually stops working. With FilesBaseURL set it is a
// short URL (the S3 URL is signed only when opened, so signing-credential expiry does not matter and it lasts exactly ttl);
// otherwise it is an S3 presigned URL (tests, local runs) whose expiry follows the signing credentials (presignGetUntil).
func (s *Service) handOverURL(ctx context.Context, key string, ttl time.Duration) (string, time.Time, error) {
	if s.filesBaseURL == "" || s.signer == nil {
		return s.presignGetUntil(ctx, key, ttl)
	}
	until := s.now().Add(ttl)
	return s.filesBaseURL + "/v1/files/" + s.signer.FileToken(key, until), until, nil
}

// fileLink serves GET /v1/files/:token: no identity required (the URL itself is the permission, as with a presigned URL); once verified it 302s to a few-minute S3 URL.
func (a *REST) fileLink(c *gin.Context) {
	if a.svc.signer == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": errFileLink.Error()})
		return
	}
	key, err := a.svc.signer.VerifyFileToken(c.Param("token"), a.svc.now())
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	// presignGetUntil refreshes the signing credentials first if they would not last these few minutes, so the redirect target never 403s on open.
	u, _, err := a.svc.presignGetUntil(c.Request.Context(), key, fileRedirectTTL)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Redirect(http.StatusFound, u)
}
