// Package usage writes usage events.
//
// Scope: every minute, for each box in ready, takeover or stopping, write one box_runtime_spot or
// box_runtime_on_demand event from ready_at on; credits scale with the slots the box takes (boxes.size), while
// quantity stays in minutes. boxes.metered_until is the watermark: when a box is terminated or interrupted it is
// metered up to its end, and when it is frozen, up to frozen_at inside the freeze transaction; a box that never
// reached ready gets nothing. Egress is written as box_egress with egress_bytes_metered as the watermark (for EC2
// boxes the cumulative value is CloudWatch NetworkOut; for microVM boxes it is egress_bytes_total, accumulated from
// host heartbeats, counting only bytes sent on connections the box opened, not replies on connections edge or
// control opened into the box). Artifact storage is written hourly as artifact_storage. cost_usd comes from the rate
// lookup interface, and credits = cost_usd / 0.001. The rate table is maintained by the credits package; this
// package only defines the lookup interface.
// Every control task runs metering: moving a watermark is a compare-and-set and runtime is metered to the whole
// minute, so each span is written only once.
//
// Out of scope: charging credits and resetting balances (credits), and log write and storage volume (the log service
// records and computes those itself; control writes no log_write or log_storage, and the rate table has neither).
package usage
