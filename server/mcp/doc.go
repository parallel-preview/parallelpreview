// Package mcp is the MCP Streamable HTTP endpoint /mcp.
//
// Scope: after Bearer API key authentication it maps the sandbox_* tools onto boxes and usage; sandbox_takeover
// blocks until the person hands back or 30 minutes pass; when a box is interrupted the agent is told in the next
// tool response; logs_* tools are forwarded to the log service (definitions come from the log service's
// tools/list, see logs.go). The stdio adapter on npm (parallelpreview-mcp) only bridges stdio to this endpoint;
// the tool list here is authoritative.
//
// Out of scope: the REST /v1 endpoints (their own packages) and key creation and revocation (keys).
package mcp
