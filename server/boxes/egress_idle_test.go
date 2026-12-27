package boxes

import (
	"context"
	"errors"
	"testing"
	"time"
)

// egress_idle_test.go — an account's dedicated egress IP is released back to AWS after it sits idle too long (EGRESS_IP_IDLE_RELEASE_DAYS; idle means no boxes and no proxy traffic),
// checked against a real Postgres and a fake EC2 address API (skipped without TEST_POSTGRES_URI; never calls real AWS):
//   - connecting and ending a dedicated box both record last_used_at. An account with a dedicated box that has not ended keeps its IP, so does one within the limit; 0 keeps IPs forever.
//   - proxy traffic reported by the gateway also counts as use.
//   - past the limit the IP is released (detached from the gateway, returned to AWS, released_at recorded; the row stays and the gateway slot frees up), and a new one is allocated on next use.

func TestIdleEgressIPIsReleasedAndReallocated(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, addrs := egressHostsWithGateway(t, h, "h1")
	f.mu.Lock()
	f.features["h1"] = []string{HostFeatureEgressProxy}
	f.mu.Unlock()
	f.heartbeat(t, "h1", 0, 0, nil)
	h.svc.egressIdleRelease = 30 * 24 * time.Hour
	tenant, _ := seedTenant(t, h.pool, "tenant-egress-idle", PlanPro, 4211)
	lastUsed := func(alloc string) time.Time {
		t.Helper()
		var at time.Time
		if err := h.pool.QueryRow(`SELECT last_used_at FROM egress_ips WHERE allocation_id = $1`, alloc).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	old := func(alloc, age string) {
		h.sql(`UPDATE egress_ips SET last_used_at = now() - $2::interval WHERE allocation_id = $1`, alloc, age)
	}

	b, err := h.svc.Start(ctx, tenant, StartRequest{Egress: "dedicated"})
	if err != nil {
		t.Fatal(err)
	}
	e, err := h.store.ActiveEgressIP(ctx, tenant.TenantID)
	if err != nil || e.GatewayID == "" {
		t.Fatalf("on the gateway: %+v %v", e, err)
	}
	if time.Since(lastUsed(e.AllocationID)) > time.Minute {
		t.Fatal("connecting a box records last_used_at")
	}
	// A dedicated box is running: never released, however old last_used_at is
	old(e.AllocationID, "40 days")
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 0 {
		t.Fatalf("an IP a running box uses is never released: %v", addrs.calls)
	}

	if err := h.svc.Stop(ctx, b, "test"); err != nil {
		t.Fatal(err)
	}
	if time.Since(lastUsed(e.AllocationID)) > time.Minute {
		t.Fatal("the end of a dedicated box records last_used_at")
	}
	// Unused for 29 days: not yet
	old(e.AllocationID, "29 days")
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 0 {
		t.Fatalf("an IP unused for less than the limit is kept: %v", addrs.calls)
	}
	// 0 keeps it forever
	old(e.AllocationID, "31 days")
	h.svc.egressIdleRelease = 0
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 0 {
		t.Fatalf("EGRESS_IP_IDLE_RELEASE_DAYS 0 keeps every IP: %v", addrs.calls)
	}
	h.svc.egressIdleRelease = 30 * 24 * time.Hour
	// The gateway reports proxy traffic for this account: counts as use
	if _, err := h.svc.GatewaySync(ctx, e.GatewayID, []GatewayUsage{{TenantID: tenant.TenantID, Connections: 1, LastUsedAt: time.Now().UTC().Format(time.RFC3339)}}); err != nil {
		t.Fatal(err)
	}
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 0 {
		t.Fatalf("proxy traffic keeps the IP: %v", addrs.calls)
	}

	// 31 days with no box and no proxy traffic: detached from the gateway, returned to AWS, released_at recorded
	old(e.AllocationID, "31 days")
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 1 || addrs.count("disassociate") != 1 {
		t.Fatalf("an IP unused for 31 days leaves the gateway and goes back to AWS: %v", addrs.calls)
	}
	if _, err := h.store.ActiveEgressIP(ctx, tenant.TenantID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the account has no egress IP after the release: %v", err)
	}
	var released bool
	if err := h.pool.QueryRow(`SELECT released_at IS NOT NULL FROM egress_ips WHERE allocation_id = $1`, e.AllocationID).Scan(&released); err != nil || !released {
		t.Fatalf("the row stays as a billing record with released_at: %v %v", released, err)
	}
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 1 {
		t.Fatalf("a released IP is not released again: %v", addrs.calls)
	}

	// The next egress: dedicated box gets a new address; the slot freed on the gateway can be reused
	b2, err := h.svc.Start(ctx, tenant, StartRequest{Egress: "dedicated"})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := h.store.ActiveEgressIP(ctx, tenant.TenantID)
	if err != nil || e2.AllocationID == e.AllocationID || e2.GatewayID == "" || addrs.count("allocate") != 2 {
		t.Fatalf("the next dedicated box gets a new address: %+v %v %v", e2, err, addrs.calls)
	}
	if v := h.svc.EgressStatus(ctx, b2); v.Mode != EgressDedicated || v.PublicIP != e2.PublicIP || v.Pending {
		t.Fatalf("status of the new address: %+v", v)
	}
}
