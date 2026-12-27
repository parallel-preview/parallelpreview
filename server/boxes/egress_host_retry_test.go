package boxes

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// egress_host_retry_test.go — when a fixed egress cannot attach on a host (egressHostError: hostd rejects PUT egress), the
// start moves to another host, both when starting from a snapshot and when claiming a warm box; if no host works, the reason
// is returned. Without this, repeated starts can keep landing on the same broken host.
// Runs against a real Postgres, fake boxd, fake hostd and a fake EC2 address API; skipped when TEST_POSTGRES_URI is unset.

// egressHosts sets up hosts that support fixed egress (ids[0] is picked first), wired to the fake EC2 address API and one
// gateway.
func egressHosts(t *testing.T, h *harness, ids ...string) (*parkHostd, *fakeAddresses) {
	t.Helper()
	f := setupParkHosts(t, h, ids...)
	addrs := newFakeAddresses()
	useEgress(h, addrs, "dev")
	f.mu.Lock()
	f.egressNotOnHost = map[string]bool{}
	for _, id := range ids {
		f.features[id] = []string{HostFeatureEgressProxy}
	}
	f.mu.Unlock()
	for _, id := range ids {
		f.heartbeat(t, id, 0, 0, nil)
	}
	return f, addrs
}

// failedOn returns the start-failure reasons of boxes removed because the fixed egress could not attach on host.
func failedOn(t *testing.T, h *harness, host string) []string {
	t.Helper()
	rows, err := h.pool.Query(`SELECT status_reason FROM boxes WHERE status = 'terminated' AND split_part(placement_ref, '/', 1) = $1
		AND strpos(status_reason, $2) > 0 ORDER BY claimed_at`, host, egressHostReason+host+": ")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var reason string
		if err := rows.Scan(&reason); err != nil {
			t.Fatal(err)
		}
		out = append(out, reason)
	}
	return out
}

// h1's hostd cannot attach the fixed egress: the box started from a snapshot is removed and started on h2 instead; the fixed
// IP stays on the gateway and does not move with hosts.
func TestDedicatedEgressMovesToAnotherHostWhenHostdRefusesIt(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, addrs := egressHosts(t, h, "h1", "h2")
	f.mu.Lock()
	f.egressNotOnHost["h1"] = true
	f.mu.Unlock()
	tenant, _ := seedTenant(t, h.pool, "tenant-egress-retry1", PlanPro, 4811)
	planIP(t, h, tenant.TenantID)

	b, err := h.svc.Start(ctx, tenant, StartRequest{Egress: "dedicated"})
	if err != nil {
		t.Fatalf("should start after moving to h2: %v", err)
	}
	if b.Status != StatusReady || !strings.HasPrefix(b.PlacementRef, "h2/") {
		t.Fatalf("should be running on h2: %s %s", b.Status, b.PlacementRef)
	}
	if failed := failedOn(t, h, "h1"); len(failed) != 1 || !strings.Contains(failed[0], "simulated failure") {
		t.Fatalf("the box that failed to attach on h1 should be removed with its reason recorded: %v", failed)
	}
	e, _ := h.store.ActiveEgressIP(ctx, tenant.TenantID)
	if e.GatewayID != "gw-1" || addrs.addr(e.AllocationID).eni != e.ENIID || addrs.count("associate") != 1 {
		t.Fatalf("fixed IP should be on the gateway, associated once: %+v %v", e, addrs.calls)
	}
	if host, _ := h.store.BoxEgressApplied(ctx, b.ID); host != "h2" {
		t.Fatalf("the box's fixed egress should be attached on h2: %q", host)
	}
}

// Claiming a warm box: the fixed egress cannot attach to h1's warm box, so it is removed and h2's warm box is claimed instead,
// without starting a new one from a snapshot.
func TestWarmClaimMovesToAnotherHostWhenDedicatedEgressFails(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := egressHosts(t, h, "h1", "h2")
	h.svc.warm = WarmConfig{SizeOne: {Min: 1, Max: 2}}
	first := fillWarm(t, h, NewWarmPool(h.svc, h.svc.warm, &WarmPlan{}), 1)
	// Put the second warm box on another host: treat the first host as full
	bad := first[0].HostID
	f.mu.Lock()
	f.hosts[bad].full = true
	f.mu.Unlock()
	h.svc.warm = WarmConfig{SizeOne: {Min: 2, Max: 2}}
	warm := fillWarm(t, h, NewWarmPool(h.svc, h.svc.warm, &WarmPlan{}), 2)
	f.mu.Lock()
	f.hosts[bad].full = false
	f.egressNotOnHost[bad] = true
	f.mu.Unlock()
	var other WarmBox
	for _, w := range warm {
		if w.HostID != bad {
			other = w
		}
	}
	if other.ID == "" {
		t.Fatalf("one warm box on each of the two hosts: %+v", warm)
	}
	provisions := f.called("h1 POST /v1/boxes") + f.called("h2 POST /v1/boxes")
	tenant, _ := seedTenant(t, h.pool, "tenant-egress-retry3", PlanPro, 4813)
	planIP(t, h, tenant.TenantID)

	b, err := h.svc.Start(ctx, tenant, StartRequest{Egress: "dedicated"})
	if err != nil {
		t.Fatalf("claiming the other host's warm box should start: %v", err)
	}
	if b.ID != other.ID || b.StartedFrom != StartedFromSpare || b.Status != StatusReady {
		t.Fatalf("should claim the warm box on %s (%s): %+v", other.HostID, other.ID, b)
	}
	if failed := failedOn(t, h, bad); len(failed) != 1 {
		t.Fatalf("the warm box that failed to attach should be removed with its reason recorded: %v", failed)
	}
	if n := f.called("h1 POST /v1/boxes") + f.called("h2 POST /v1/boxes"); n != provisions {
		t.Fatalf("no new start from a snapshot while a warm box exists: %d → %d", provisions, n)
	}
}

// No host can attach it: return which hosts were tried and the last reason, rather than reporting that hosts have no room.
func TestDedicatedEgressReportsTheHostsTriedWhenEveryHostFails(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.svc.microVMOnly = true // as in production: never fall back to EC2 when nothing fits
	f, _ := egressHosts(t, h, "h1", "h2")
	f.mu.Lock()
	f.egressNotOnHost["h1"], f.egressNotOnHost["h2"] = true, true
	f.mu.Unlock()
	tenant, _ := seedTenant(t, h.pool, "tenant-egress-retry4", PlanPro, 4814)
	planIP(t, h, tenant.TenantID)

	_, err := h.svc.Start(ctx, tenant, StartRequest{Egress: "dedicated"})
	var ue *UserError
	if !errors.As(err, &ue) || ue.Status != 502 || !strings.Contains(ue.Msg, "could not connect the dedicated egress IP on host(s) h1, h2") ||
		!strings.Contains(ue.Msg, "simulated failure") || strings.Contains(ue.Msg, "no box capacity") {
		t.Fatalf("should report the hosts tried and the reason: %v", err)
	}
}
