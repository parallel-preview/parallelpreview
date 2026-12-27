package box

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// takeover.go — takeover tokens. Control issues them, the box verifies them:
//   v1.<boxId>.<exp unix>.<nonce>.<sig>   sig = base64url(HMAC-SHA256(key, "v1.<boxId>.<exp>.<nonce>"))
// Single use: a nonce can be redeemed for one takeover session only; the session id it yields is then passed as /_sbx/screencast?s= and /_sbx/input?s=.

const takeoverTokenVersion = "v1"

var (
	ErrTakeoverTokenFormat  = errors.New("takeover token is malformed")
	ErrTakeoverTokenBox     = errors.New("takeover token is for another box")
	ErrTakeoverTokenExpired = errors.New("takeover token has expired")
	ErrTakeoverTokenSig     = errors.New("takeover token signature does not match")
	ErrTakeoverTokenUsed    = errors.New("takeover token was already used")
	ErrTakeoverSession      = errors.New("takeover session is invalid or has ended")
)

type TakeoverToken struct {
	BoxID string
	Exp   time.Time
	Nonce string
}

func takeoverPayload(boxID string, exp time.Time, nonce string) string {
	return takeoverTokenVersion + "." + boxID + "." + strconv.FormatInt(exp.Unix(), 10) + "." + nonce
}

func takeoverSign(key []byte, payload string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func MakeTakeoverToken(key []byte, boxID string, exp time.Time, nonce string) string {
	p := takeoverPayload(boxID, exp, nonce)
	return p + "." + takeoverSign(key, p)
}

func NewNonce() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func VerifyTakeoverToken(key []byte, boxID, token string, now time.Time) (TakeoverToken, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 5 || parts[0] != takeoverTokenVersion || parts[1] == "" || parts[3] == "" || parts[4] == "" {
		return TakeoverToken{}, ErrTakeoverTokenFormat
	}
	expUnix, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return TakeoverToken{}, ErrTakeoverTokenFormat
	}
	t := TakeoverToken{BoxID: parts[1], Exp: time.Unix(expUnix, 0), Nonce: parts[3]}
	want := takeoverSign(key, takeoverPayload(t.BoxID, t.Exp, t.Nonce))
	if subtle.ConstantTimeCompare([]byte(want), []byte(parts[4])) != 1 {
		return t, ErrTakeoverTokenSig
	}
	if t.BoxID != boxID {
		return t, ErrTakeoverTokenBox
	}
	if !now.Before(t.Exp) {
		return t, ErrTakeoverTokenExpired
	}
	return t, nil
}

type takeoverSession struct {
	nonce string
	exp   time.Time
}

// sessionStore remembers used nonces and the sessions they yielded; both live until the token expires.
type sessionStore struct {
	key      []byte
	boxID    string
	mu       sync.Mutex
	used     map[string]time.Time
	sessions map[string]takeoverSession
}

func newSessionStore(key []byte, boxID string) *sessionStore {
	return &sessionStore{key: key, boxID: boxID, used: map[string]time.Time{}, sessions: map[string]takeoverSession{}}
}

func (s *sessionStore) Redeem(token string, now time.Time) (string, time.Time, error) {
	t, err := VerifyTakeoverToken(s.key, s.boxID, token, now)
	if err != nil {
		return "", time.Time{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcLocked(now)
	if _, dup := s.used[t.Nonce]; dup {
		return "", time.Time{}, ErrTakeoverTokenUsed
	}
	s.used[t.Nonce] = t.Exp
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	id := base64.RawURLEncoding.EncodeToString(b)
	s.sessions[id] = takeoverSession{nonce: t.Nonce, exp: t.Exp}
	return id, t.Exp, nil
}

func (s *sessionStore) Valid(id string, now time.Time) bool {
	if id == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[id]
	return ok && now.Before(sess.exp)
}

func (s *sessionStore) End(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, id)
}

func (s *sessionStore) EndAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions = map[string]takeoverSession{}
}

func (s *sessionStore) gcLocked(now time.Time) {
	for n, exp := range s.used {
		if !now.Before(exp) {
			delete(s.used, n)
		}
	}
	for id, sess := range s.sessions {
		if !now.Before(sess.exp) {
			delete(s.sessions, id)
		}
	}
}

func DecodeTakeoverKey(raw string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		key, err = base64.RawURLEncoding.DecodeString(strings.TrimSpace(raw))
	}
	if err != nil {
		return nil, fmt.Errorf("takeoverKey is not base64: %w", err)
	}
	if len(key) < 16 {
		return nil, fmt.Errorf("takeoverKey must be at least 16 bytes")
	}
	return key, nil
}
