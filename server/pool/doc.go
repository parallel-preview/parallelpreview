// Package pool keeps the pool of spare boxes.
//
// Scope: keep POOL_SPARE_COUNT boxes with status=spare, launching new machines from the launch template when short;
// once booted, boxd checks in and the instance and IP are recorded. When spot capacity is unavailable it launches
// on-demand and records lifecycle=on_demand. Boxes that are claimed or interrupted are replaced right away.
// With several control tasks it runs only on the leader (cmd/control wraps it with internal/leader), so two tasks
// never both refill.
//
// Out of scope: claiming itself (boxes.Claim) and billing (usage).
package pool
