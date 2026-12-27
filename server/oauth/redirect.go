package oauth

import (
	"net"
	"net/url"
	"strconv"
	"strings"
)

// autoConnectCallback reports callbacks that complete the connection right after sign-in, without pressing Allow:
// an AI on the person's own computer (localCallback), or the official ChatGPT and Claude callbacks
// (aiPlatformCallback). The authorization code goes only there, so no other site can get it.
// Other remote callbacks still need the person to confirm on the consent page: the name a client registers with
// proves nothing, since any site can call itself ChatGPT.
func autoConnectCallback(raw string) bool {
	return localCallback(raw) || aiPlatformCallback(raw)
}

// aiPlatformCallback accepts only the fixed callback URLs of official AI platforms (https, default port, exact path,
// no query). ChatGPT: the stable /connector_platform_oauth_redirect, or /connector/oauth/{callback_id};
// platform.openai.com is used during app review. Claude: /api/mcp/auth_callback on claude.ai / claude.com.
func aiPlatformCallback(raw string) bool {
	if !validRedirectURI(raw) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Port() != "" || u.RawQuery != "" || u.ForceQuery || u.RawPath != "" {
		return false
	}
	switch u.Host {
	case "chatgpt.com":
		if u.Path == "/connector_platform_oauth_redirect" {
			return true
		}
		id, ok := strings.CutPrefix(u.Path, "/connector/oauth/")
		return ok && callbackID(id)
	case "platform.openai.com":
		return u.Path == "/apps-manage/oauth"
	case "claude.ai", "claude.com":
		return u.Path == "/api/mcp/auth_callback"
	}
	return false
}

// callbackID checks the last segment of a ChatGPT callback path: only letters, digits, underscore and hyphen; no
// slashes or dots, so it cannot reach another path.
func callbackID(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// Only callbacks to the user's own machine may complete without a separate consent screen.
// A dynamically registered name does not establish trust in a remote callback.
func localCallback(raw string) bool {
	if !validRedirectURI(raw) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.RawQuery != "" || u.ForceQuery {
		return false
	}
	if u.Hostname() != "127.0.0.1" && u.Hostname() != "::1" {
		return false
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && port > 0 && port <= 65535 && (u.Path == "/callback" || u.Path == "/auth/callback") && u.RawPath == ""
}

// validRedirectURI accepts https, loopback http (any port) and custom schemes; it rejects javascript, data and the
// like, and non-loopback http.
func validRedirectURI(raw string) bool {
	if raw == "" || len(raw) > 2048 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Fragment != "" || u.User != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "javascript", "data", "file", "vbscript", "blob", "about", "ftp", "ws", "wss":
		return false
	case "https":
		return u.Host != ""
	case "http":
		h := u.Hostname()
		if h == "localhost" {
			return true
		}
		ip := net.ParseIP(h)
		return ip != nil && ip.IsLoopback()
	}
	return true
}

// redirectHost is shown on the consent page: the host for http(s), scheme:// for a custom scheme.
func redirectHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if u.Host != "" {
		return u.Host
	}
	return u.Scheme + "://"
}
