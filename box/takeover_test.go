package box

import (
	"errors"
	"testing"
	"time"
)

func TestTakeoverToken(t *testing.T) {
	key, _ := testTakeoverKey()
	now := time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)
	exp := now.Add(30 * time.Minute)
	tok := MakeTakeoverToken(key, "b1", exp, "n1")
	got, err := VerifyTakeoverToken(key, "b1", tok, now)
	if err != nil || got.BoxID != "b1" || got.Nonce != "n1" || !got.Exp.Equal(exp) {
		t.Fatalf("valid token rejected: %v %+v", err, got)
	}
	cases := []struct {
		name  string
		token string
		box   string
		now   time.Time
		key   []byte
		want  error
	}{
		{"other box", tok, "b2", now, key, ErrTakeoverTokenBox},
		{"expired", tok, "b1", exp, key, ErrTakeoverTokenExpired},
		{"wrong key", tok, "b1", now, []byte("another-key-another-key-another-"), ErrTakeoverTokenSig},
		{"tampered", tok[:len(tok)-2] + "zz", "b1", now, key, ErrTakeoverTokenSig},
		{"garbage", "hello", "b1", now, key, ErrTakeoverTokenFormat},
		{"bad exp", "v1.b1.notanumber.n1.sig", "b1", now, key, ErrTakeoverTokenFormat},
		{"forged exp", MakeTakeoverToken([]byte("attacker"), "b1", exp.Add(time.Hour), "n2"), "b1", now, key, ErrTakeoverTokenSig},
	}
	for _, c := range cases {
		_, err := VerifyTakeoverToken(c.key, c.box, c.token, c.now)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: got %v want %v", c.name, err, c.want)
		}
	}
}

func TestSessionStoreOneTime(t *testing.T) {
	key, _ := testTakeoverKey()
	now := time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)
	s := newSessionStore(key, "b1")
	tok := MakeTakeoverToken(key, "b1", now.Add(10*time.Minute), NewNonce())
	sid, exp, err := s.Redeem(tok, now)
	if err != nil || sid == "" || exp.IsZero() {
		t.Fatalf("redeem: %v", err)
	}
	if _, _, err := s.Redeem(tok, now); !errors.Is(err, ErrTakeoverTokenUsed) {
		t.Errorf("second redeem should fail as used, got %v", err)
	}
	if !s.Valid(sid, now) || s.Valid(sid, now.Add(11*time.Minute)) || s.Valid("nope", now) || s.Valid("", now) {
		t.Error("session validity wrong")
	}
	s.End(sid)
	if s.Valid(sid, now) {
		t.Error("ended session still valid")
	}
	tok2 := MakeTakeoverToken(key, "b1", now.Add(10*time.Minute), NewNonce())
	sid2, _, _ := s.Redeem(tok2, now)
	s.EndAll()
	if s.Valid(sid2, now) {
		t.Error("EndAll did not end session")
	}
	// the nonce is purged once expired, and a new token with the same nonce has expired too, so no session
	if _, _, err := s.Redeem(tok, now.Add(time.Hour)); !errors.Is(err, ErrTakeoverTokenExpired) {
		t.Errorf("expired reuse: %v", err)
	}
}

func TestDecodeTakeoverKey(t *testing.T) {
	if _, err := DecodeTakeoverKey("not base64!!"); err == nil {
		t.Error("bad base64 accepted")
	}
	if _, err := DecodeTakeoverKey("c2hvcnQ="); err == nil {
		t.Error("short key accepted")
	}
	_, b64 := testTakeoverKey()
	if k, err := DecodeTakeoverKey(b64); err != nil || len(k) != 32 {
		t.Errorf("valid key: %v", err)
	}
}
