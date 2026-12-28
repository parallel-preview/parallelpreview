// Package edge is the forwarding layer for <id>-<key>.box.<domain> (box URLs on both the current and the legacy domain are
// accepted), deployed as its own Fargate service, edge-<stage>.
//
// Scope: take the box id and scene key from Host, look the box up in the boxes table and forward the request (WebSocket
// included) to the box's private address. A box that isn't ready (stopped included) gets 503; a missing box gets 404, and a
// wrong key gets the exact same 404. When a person opens a page of a box that isn't up yet (frozen, archived, starting) in a
// browser, edge asks control to wake it and returns a 503 page that says so and reloads itself every few seconds; an account
// out of credits gets a 402 page. Background fetches, assets and WebSockets don't wake the box and still get a 503 JSON.
// When the account has a box URL IP allowlist (control's /v1/box-access), a correct key also needs the source IP (the
// rightmost X-Forwarded-For entry, the one the ALB adds) to be on the list; otherwise 403 (HTML for browser page loads, JSON
// with status ip_not_allowed for everything else), with no forwarding and no wake-up.
// Boxes opened before scene keys existed have no key and only answer on <id>.box; with SCENE_LEGACY_HOSTS=1 (a transition
// period) boxes with a key also answer on the old URL.
// Every scene response carries Referrer-Policy: same-origin (no Referer sent outside; not no-referrer, which makes same-site
// form POSTs send Origin: null) and X-Robots-Tag: noindex, nofollow.
// The takeover page, screencast and input are checked with an HMAC takeover token (box id and expiry) by the box and control;
// edge doesn't look at the token.
//
// Out of scope: the app, api and mcp domains (they go straight to control) and the log domain (the log service, run by the
// hosting operator).
package edge
