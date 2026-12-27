package boxes

import (
	"net/url"
	"strings"
	"unicode"
)

// origin.go — a box's origin: the address of the AI conversation that opened it. A client that starts
// boxes from its own app sends X-Psbx-Origin-Url on every request (for example
// myapp://session/<sessionId>?agent=<agentId>), and the app uses it for a "back to the conversation" button
// that returns the person to that conversation in one tap. It is recorded once when the box opens
// (boxes.origin_url) and later requests do not change it.

// OriginHeader is the header a client uses to send its origin address.
const OriginHeader = "X-Psbx-Origin-Url"

// originURLMax is the longest origin address accepted, in bytes; a longer one is treated as absent.
const originURLMax = 512

// OriginSchemes are the URL schemes accepted as an origin, in lower case. The app only ever sends people
// back to these apps: never to a web page or any other scheme. It is empty by default, so no origin is
// recorded; a deployment whose own apps start boxes registers their schemes here at startup.
var OriginSchemes = map[string]bool{}

// CleanOriginURL returns the origin address to store. Anything whose scheme is not in OriginSchemes,
// that is longer than 512 bytes, contains whitespace or control characters, or does not parse returns
// "" (treated as absent).
func CleanOriginURL(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" || len(v) > originURLMax {
		return ""
	}
	if strings.ContainsFunc(v, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return ""
	}
	scheme, rest, ok := strings.Cut(v, "://")
	if !ok || !OriginSchemes[strings.ToLower(scheme)] || rest == "" {
		return ""
	}
	if _, err := url.Parse(v); err != nil {
		return ""
	}
	return v
}
