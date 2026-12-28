// Package oauth lets MCP clients (Claude Code and others) connect to /mcp over OAuth 2.1: dynamic client
// registration (RFC 7591), authorization code with PKCE (S256), refresh rotation, and protected-resource and
// authorization-server metadata.
//
// The consent page lives in the app (signed in through the member service); control only serves
// /v1/oauth/requests/* to session JWTs. An access token is simply an api_keys row with an expiry (psbx_ format), so
// verification in mcp, REST and the log service (via /internal/api-keys/verify) needs no changes. Its last_used_at also
// tells whether the client ever received the pair a refresh token was exchanged for (refreshGrant).
//
// Out of scope: /revoke and a page for managing authorized AIs.
package oauth
