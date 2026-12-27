// Package keys creates, lists and revokes API keys.
//
// Scope: /v1/keys. The plaintext is returned once, in the create response; the table stores only the SHA-256 and
// the prefix. It verifies keys for MCP and REST; a successful check returns the tenant and updates last_used_at.
//
// Out of scope: the api_keys table's column definitions (frozen in the schema).
package keys
