package boxes

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func testSigner(t *testing.T) *Signer {
	t.Helper()
	s, err := NewSigner("unit-test-secret-at-least-16-chars")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSignerRejectsShortSecret(t *testing.T) {
	if _, err := NewSigner("short"); err == nil {
		t.Fatal("short secret must be rejected")
	}
}

func TestBootTokenIsStableAndPerBox(t *testing.T) {
	s := testSigner(t)
	a := s.BootToken("boxaaa111")
	if a != s.BootToken("boxaaa111") {
		t.Fatal("boot token must be deterministic")
	}
	if a == s.BootToken("boxbbb222") {
		t.Fatal("boot token must differ per box")
	}
	if !s.BootTokenMatches("boxaaa111", a) || s.BootTokenMatches("boxbbb222", a) || s.BootTokenMatches("boxaaa111", "") {
		t.Fatal("BootTokenMatches wrong")
	}
	other, _ := NewSigner("another-secret-also-long-enough")
	if other.BootToken("boxaaa111") == a {
		t.Fatal("boot token must depend on the secret")
	}
}

func TestBoxTakeoverKeyIsPerBox(t *testing.T) {
	s := testSigner(t)
	if len(s.BoxTakeoverKey("b1")) != 32 {
		t.Fatal("takeover key must be 32 bytes")
	}
	if string(s.BoxTakeoverKey("b1")) == string(s.BoxTakeoverKey("b2")) {
		t.Fatal("takeover key must differ per box")
	}
	if s.BoxTakeoverKeyBase64("b1") == "" {
		t.Fatal("base64 key empty")
	}
}

func TestTakeoverTokenRoundTrip(t *testing.T) {
	s := testSigner(t)
	now := time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)
	exp := now.Add(30 * time.Minute)
	tok := s.MintTakeoverToken("box123456", exp, "takeover1")
	if !strings.HasPrefix(tok, "v1.box123456.") || strings.Count(tok, ".") != 4 {
		t.Fatalf("token format: %s", tok)
	}
	got, err := s.VerifyTakeoverToken("box123456", tok, now)
	if err != nil || got.BoxID != "box123456" || got.Nonce != "takeover1" || !got.Exp.Equal(exp) {
		t.Fatalf("valid token rejected: %v %+v", err, got)
	}
	other, _ := NewSigner("another-secret-also-long-enough")
	cases := []struct {
		name  string
		token string
		box   string
		now   time.Time
		want  error
	}{
		{"other box", tok, "box654321", now, ErrTokenBox},
		{"expired", tok, "box123456", exp, ErrTokenExpired},
		{"tampered", tok[:len(tok)-2] + "zz", "box123456", now, ErrTokenSig},
		{"garbage", "hello", "box123456", now, ErrTokenFormat},
		{"bad exp", "v1.box123456.notanumber.n1.sig", "box123456", now, ErrTokenFormat},
		{"other secret", other.MintTakeoverToken("box123456", exp, "takeover1"), "box123456", now, ErrTokenSig},
		{"forged for other box key", strings.Replace(tok, "v1.box123456.", "v1.box654321.", 1), "box654321", now, ErrTokenSig},
	}
	for _, c := range cases {
		if _, err := s.VerifyTakeoverToken(c.box, c.token, c.now); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v want %v", c.name, err, c.want)
		}
	}
}

func TestIDs(t *testing.T) {
	id := NewBoxID()
	if len(id) != 12 || strings.ToLower(id) != id {
		t.Fatalf("box id %q", id)
	}
	if NewBoxID() == id {
		t.Fatal("ids must be random")
	}
	if len(NewBoxToken()) != 48 || len(NewID()) != 20 {
		t.Fatal("token or id length")
	}
}
