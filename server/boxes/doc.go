// Package boxes is the authoritative state machine for boxes and the proxy to boxd.
//
// Scope: reads and writes of the boxes, box_versions and secrets tables; claiming a warm box or cold-launching a new one
// (EC2 RunInstances via a launch template, tagged psbx:box=<id>); injecting tenant settings and decrypted secrets into boxd on claim;
// forwarding exec, sync, get, wire and shot to boxd; stopping on idle timeout and sandbox_stop; reaping orphaned machines tagged psbx:box;
// marking a box interrupted on a spot interruption notice (EventBridge → control); takeover relay and the blocking wait of
// sandbox_takeover (takeovers table); per-tenant ECR login tokens (STS session policy scoped to parallelsandbox/tenant-<id>).
//
// Out of scope: creating tenants and API keys (auth, keys), credits (credits, billing), refilling the warm pool (pool), usage events (usage).
package boxes
