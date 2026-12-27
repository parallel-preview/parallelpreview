// Package jwtpeek reads a JWT's header and payload without verifying the signature.
//
// Use it only where a forged token lets no one through: reading token fields (aud, employee, exp) after the member
// service has verified the signature, picking which member service to verify with (the header's kid), or logging.
package jwtpeek

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

// Header decodes the token's header into v; it returns false if the token is not a three-part JWT or won't decode.
func Header(token string, v any) bool { return part(token, 0, v) }

// Payload decodes the token's payload into v; it returns false if the token is not a three-part JWT or won't decode.
func Payload(token string, v any) bool { return part(token, 1, v) }

// Expiry returns the payload's exp; it returns false if the token is not a JWT or has no exp.
func Expiry(token string) (time.Time, bool) {
	var claims struct {
		Exp float64 `json:"exp"`
	}
	if !Payload(token, &claims) || claims.Exp <= 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(claims.Exp), 0).UTC(), true
}

func part(token string, i int, v any) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[i], "="))
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, v) == nil
}
