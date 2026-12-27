package jwtpeek

import (
	"encoding/base64"
	"testing"
	"time"
)

func seg(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

func TestHeaderPayloadExpiry(t *testing.T) {
	tok := seg(`{"alg":"HS256","kid":"k1"}`) + "." + seg(`{"sub":"7","exp":1793619300}`) + ".sig"
	var h struct {
		Kid string `json:"kid"`
	}
	if !Header(tok, &h) || h.Kid != "k1" {
		t.Fatalf("header: %+v", h)
	}
	var p struct {
		Sub string `json:"sub"`
	}
	if !Payload(tok, &p) || p.Sub != "7" {
		t.Fatalf("payload: %+v", p)
	}
	if exp, ok := Expiry(tok); !ok || !exp.Equal(time.Unix(1793619300, 0)) {
		t.Fatalf("exp: %v %v", exp, ok)
	}
	// Padded with = still reads
	if exp, ok := Expiry("h." + base64.URLEncoding.EncodeToString([]byte(`{"exp":1793619300}`)) + ".s"); !ok || exp.Unix() != 1793619300 {
		t.Fatalf("padded exp: %v %v", exp, ok)
	}
	for _, bad := range []string{"", "not-a-jwt", "a.b", "a.b.c.d", "h.%%%.s", "h." + seg(`{"sub":"7"}`) + ".s", "h." + seg(`{"exp":"soon"}`) + ".s"} {
		if _, ok := Expiry(bad); ok {
			t.Errorf("Expiry(%q) should not read", bad)
		}
	}
	if Header("%%%.b.c", &h) || Payload("a.%%%.c", &p) {
		t.Fatal("a broken segment must return false")
	}
}
