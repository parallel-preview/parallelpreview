package boxes

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// tokens.go — the three tokens control issues, all derived from TAKEOVER_HMAC_SECRET with different prefixes and never stored:
//   boot token      put in user-data when the box boots; boxd uses it to check in with control, and control uses it to call /claim; HMAC("boot:"+boxId).
//   box takeover key per-box key handed to boxd at claim time, which boxd uses to verify one-time takeover tokens; HMAC("takeover-key:"+boxId).
//   takeover token  for a person taking over: v1.<boxId>.<exp unix>.<nonce>.<sig>, sig = base64url(HMAC-SHA256(boxKey, payload)).
//                   nonce is takeovers.id, so both control and boxd can verify it; boxd redeems each nonce for only one session.
// The boxToken issued to boxd at claim time is random and stored in boxes.box_token.

const takeoverTokenVersion = "v1"

var (
	ErrTokenFormat  = errors.New("takeover token format is invalid")
	ErrTokenBox     = errors.New("takeover token is for another box")
	ErrTokenExpired = errors.New("takeover token has expired")
	ErrTokenSig     = errors.New("takeover token signature is invalid")
)

type Signer struct {
	secret []byte
}

func NewSigner(secret string) (*Signer, error) {
	if len(secret) < 16 {
		return nil, errors.New("TAKEOVER_HMAC_SECRET must be at least 16 characters")
	}
	return &Signer{secret: []byte(secret)}, nil
}

func (s *Signer) derive(purpose, boxID string) []byte {
	m := hmac.New(sha256.New, s.secret)
	m.Write([]byte(purpose + ":" + boxID))
	return m.Sum(nil)
}

// BootToken is the token in this box's user-data; control can recompute it any time, so it is not stored.
func (s *Signer) BootToken(boxID string) string {
	return base64.RawURLEncoding.EncodeToString(s.derive("boot", boxID))
}

func (s *Signer) BootTokenMatches(boxID, presented string) bool {
	want := s.BootToken(boxID)
	return presented != "" && subtle.ConstantTimeCompare([]byte(want), []byte(presented)) == 1
}

// HostToken is the microVM host's hostd token (put in the host's hostd.env): control sends it when calling hostd and hostd sends it when calling control, so neither side stores it.
func (s *Signer) HostToken(hostID string) string {
	return base64.RawURLEncoding.EncodeToString(s.derive("host", hostID))
}

func (s *Signer) HostTokenMatches(hostID, presented string) bool {
	want := s.HostToken(hostID)
	return presented != "" && subtle.ConstantTimeCompare([]byte(want), []byte(presented)) == 1
}

// BoxTakeoverKey is the per-box takeover key (32 bytes) handed to boxd at claim time, sent as standard base64.
func (s *Signer) BoxTakeoverKey(boxID string) []byte {
	return s.derive("takeover-key", boxID)
}

func (s *Signer) BoxTakeoverKeyBase64(boxID string) string {
	return base64.StdEncoding.EncodeToString(s.BoxTakeoverKey(boxID))
}

type TakeoverToken struct {
	BoxID string
	Exp   time.Time
	Nonce string
}

func takeoverPayload(boxID string, exp time.Time, nonce string) string {
	return takeoverTokenVersion + "." + boxID + "." + strconv.FormatInt(exp.Unix(), 10) + "." + nonce
}

func signPayload(key []byte, payload string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// MintTakeoverToken issues a takeover token; nonce is takeovers.id and exp is takeovers.expires_at.
func (s *Signer) MintTakeoverToken(boxID string, exp time.Time, nonce string) string {
	p := takeoverPayload(boxID, exp, nonce)
	return p + "." + signPayload(s.BoxTakeoverKey(boxID), p)
}

// VerifyTakeoverToken checks the signature, box and expiry, and returns the token's contents.
func (s *Signer) VerifyTakeoverToken(boxID, token string, now time.Time) (TakeoverToken, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 5 || parts[0] != takeoverTokenVersion || parts[1] == "" || parts[3] == "" || parts[4] == "" {
		return TakeoverToken{}, ErrTokenFormat
	}
	expUnix, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return TakeoverToken{}, ErrTokenFormat
	}
	t := TakeoverToken{BoxID: parts[1], Exp: time.Unix(expUnix, 0), Nonce: parts[3]}
	want := signPayload(s.BoxTakeoverKey(t.BoxID), takeoverPayload(t.BoxID, t.Exp, t.Nonce))
	if subtle.ConstantTimeCompare([]byte(want), []byte(parts[4])) != 1 {
		return t, ErrTokenSig
	}
	if t.BoxID != boxID {
		return t, ErrTokenBox
	}
	if !now.Before(t.Exp) {
		return t, ErrTokenExpired
	}
	return t, nil
}

// NewBoxID generates a box id: 12 lowercase alphanumerics, which is the first segment of the scene URL.
func NewBoxID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// NewID generates a general-purpose id (takeovers, box_versions): 20 hex characters.
func NewID() string {
	return randHex(10)
}

// NewBoxToken is the token issued to boxd at claim time, kept only in boxes.box_token and the box's memory.
func NewBoxToken() string {
	return randHex(24)
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	return hex.EncodeToString(b)
}

// ---- View tokens ----
// A browser WebSocket cannot carry an Authorization header, so the live thumbnails in the box list use this short-lived token (?v=).
// View only: the relay always treats ?v= as read-only viewing, never starts a takeover, and the input endpoint does not accept this token.

const viewTokenVersion = "vw1"

// ViewTokenTTL is a view token's lifetime: long enough for an open list page; the frontend requests another before it expires.
const ViewTokenTTL = 10 * time.Minute

func viewPayload(boxID string, exp time.Time) string {
	return viewTokenVersion + "." + boxID + "." + strconv.FormatInt(exp.Unix(), 10)
}

func (s *Signer) MintViewToken(boxID string, exp time.Time) string {
	p := viewPayload(boxID, exp)
	return p + "." + signPayload(s.derive("view", boxID), p)
}

// VerifyViewToken checks the signature, box and expiry.
func (s *Signer) VerifyViewToken(boxID, token string, now time.Time) error {
	parts := strings.Split(token, ".")
	if len(parts) != 4 || parts[0] != viewTokenVersion || parts[1] == "" || parts[3] == "" {
		return ErrTokenFormat
	}
	expUnix, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return ErrTokenFormat
	}
	exp := time.Unix(expUnix, 0)
	want := signPayload(s.derive("view", parts[1]), viewPayload(parts[1], exp))
	if subtle.ConstantTimeCompare([]byte(want), []byte(parts[3])) != 1 {
		return ErrTokenSig
	}
	if parts[1] != boxID {
		return ErrTokenBox
	}
	if !now.Before(exp) {
		return ErrTokenExpired
	}
	return nil
}

// Review capabilities are separate from takeover, view and account tokens.
const reviewAccessTokenVersion = "rv1"
const ReviewAccessTTL = 7 * 24 * time.Hour

type ReviewAccessToken struct {
	BoxID    string
	ReviewID string
	Exp      time.Time
}

func reviewAccessPayload(boxID, reviewID string, exp time.Time) string {
	return reviewAccessTokenVersion + "." + boxID + "." + reviewID + "." + strconv.FormatInt(exp.Unix(), 10)
}

func (s *Signer) MintReviewAccessToken(boxID, reviewID string, exp time.Time) string {
	p := reviewAccessPayload(boxID, reviewID, exp)
	return p + "." + signPayload(s.derive("review-access", boxID), p)
}

// VerifyReviewAccessToken verifies only the capability. Its live review must also be checked.
func (s *Signer) VerifyReviewAccessToken(boxID, token string, now time.Time) (ReviewAccessToken, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 5 || parts[0] != reviewAccessTokenVersion || parts[1] == "" || parts[2] == "" || parts[4] == "" {
		return ReviewAccessToken{}, ErrTokenFormat
	}
	exp, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil {
		return ReviewAccessToken{}, ErrTokenFormat
	}
	t := ReviewAccessToken{BoxID: parts[1], ReviewID: parts[2], Exp: time.Unix(exp, 0)}
	p := reviewAccessPayload(t.BoxID, t.ReviewID, t.Exp)
	want := signPayload(s.derive("review-access", t.BoxID), p)
	if subtle.ConstantTimeCompare([]byte(want), []byte(parts[4])) != 1 {
		return ReviewAccessToken{}, ErrTokenSig
	}
	if t.BoxID != boxID {
		return ReviewAccessToken{}, ErrTokenBox
	}
	if !now.Before(t.Exp) {
		return ReviewAccessToken{}, ErrTokenExpired
	}
	return t, nil
}

// ---- Tokens for links sent out for testing ----
// The sender gives this link to testers: it opens what the box currently has handed over (following new versions), and reports go to the sender, not the AI.
// No expiry: it stops working once the published test is closed (publishes.closed_at), checked against the database every time.

const publishAccessTokenVersion = "pb1"

func publishAccessPayload(boxID, publishID string) string {
	return publishAccessTokenVersion + "." + boxID + "." + publishID
}

func (s *Signer) MintPublishAccessToken(boxID, publishID string) string {
	p := publishAccessPayload(boxID, publishID)
	return p + "." + signPayload(s.derive("publish-access", boxID), p)
}

// VerifyPublishAccessToken checks only the signature and box and returns the id of the published entry; whether it is still open must be checked separately.
func (s *Signer) VerifyPublishAccessToken(boxID, token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 4 || parts[0] != publishAccessTokenVersion || parts[1] == "" || parts[2] == "" || parts[3] == "" {
		return "", ErrTokenFormat
	}
	want := signPayload(s.derive("publish-access", parts[1]), publishAccessPayload(parts[1], parts[2]))
	if subtle.ConstantTimeCompare([]byte(want), []byte(parts[3])) != 1 {
		return "", ErrTokenSig
	}
	if parts[1] != boxID {
		return "", ErrTokenBox
	}
	return parts[2], nil
}

// ---- Unsubscribe tokens for hand-over reminder mails ----
// Carried by the "stop sending" link in the mail: it can only turn off this account's hand-over reminder mails and never expires (unsubscribe links must keep working).

const reviewMailOffTokenVersion = "mo1"

func (s *Signer) MintReviewMailOffToken(tenantID string) string {
	p := reviewMailOffTokenVersion + "." + tenantID
	return p + "." + signPayload(s.derive("review-mail-off", tenantID), p)
}

// VerifyReviewMailOffToken checks the signature and returns which account the token belongs to.
func (s *Signer) VerifyReviewMailOffToken(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != reviewMailOffTokenVersion || parts[1] == "" || parts[2] == "" {
		return "", ErrTokenFormat
	}
	p := parts[0] + "." + parts[1]
	if subtle.ConstantTimeCompare([]byte(signPayload(s.derive("review-mail-off", parts[1]), p)), []byte(parts[2])) != 1 {
		return "", ErrTokenSig
	}
	return parts[1], nil
}

// ---- Speech-to-text tokens ----
// A browser WebSocket cannot carry an Authorization header: the app first exchanges its session for a one-minute token, then opens /v1/transcription with it.

// Its version says who is talking: the account's owner, or someone else it lets talk (a design page opened without
// signing in).
const (
	transcriptionOwnerVersion = "tr1"
	transcriptionGuestVersion = "tg1"
)

// TranscriptionTokenTTL is a speech-to-text token's lifetime: the connection is opened right after getting it.
const TranscriptionTokenTTL = time.Minute

func (s *Signer) MintTranscriptionToken(tenantID string, owner bool, exp time.Time) string {
	version := transcriptionGuestVersion
	if owner {
		version = transcriptionOwnerVersion
	}
	p := version + "." + tenantID + "." + strconv.FormatInt(exp.Unix(), 10)
	return p + "." + signPayload(s.derive("transcription", tenantID), p)
}

// VerifyTranscriptionToken checks the signature and expiry and returns which tenant the token was issued to, and
// whether to its owner.
func (s *Signer) VerifyTranscriptionToken(token string, now time.Time) (tenantID string, owner bool, err error) {
	parts := strings.Split(token, ".")
	if len(parts) != 4 || (parts[0] != transcriptionOwnerVersion && parts[0] != transcriptionGuestVersion) || parts[1] == "" || parts[3] == "" {
		return "", false, ErrTokenFormat
	}
	expUnix, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return "", false, ErrTokenFormat
	}
	want := signPayload(s.derive("transcription", parts[1]), strings.Join(parts[:3], "."))
	if subtle.ConstantTimeCompare([]byte(want), []byte(parts[3])) != 1 {
		return "", false, ErrTokenSig
	}
	if !now.Before(time.Unix(expUnix, 0)) {
		return "", false, ErrTokenExpired
	}
	return parts[1], parts[0] == transcriptionOwnerVersion, nil
}
