package boxes

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// egress_idle_test.go — an account's fixed egress IP is given back to AWS after it sits idle too long (EGRESS_IP_IDLE_RELEASE_DAYS),
// checked against a real Postgres and a fake EC2 address API (skipped without TEST_POSTGRES_URI; never calls real AWS):
//   - wanting it and a dedicated box attaching both record last_used_at; it is kept while a box using it has not ended or ended less than a day
//     ago (machine gone too), and within the limit; 0 keeps IPs forever.
//   - proxy traffic reported by the gateway also counts as use.
//   - past the limit it is first taken back from the account (released_at recorded, the row stays), then detached from the gateway and given
//     back to AWS (returned_at; only then does the gateway slot free up); from the moment it is taken back the account no longer has it, and
//     one assigned to it later is new; a failed return to AWS is retried the next round.
//   - one a member bought follows its paid-up date: given back paidEgressGrace after it, the same address if renewed meanwhile; wanting it
//     after that date does not extend it.
//   - a box archived while its IP was given back still comes back: with the account's current one, or the ordinary egress when the
//     account has none; no new one is assigned.

func TestIdleEgressIPIsReleasedAndReallocated(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, addrs := egressHostsWithGateway(t, h, "h1")
	f.mu.Lock()
	f.features["h1"] = []string{HostFeatureEgressProxy}
	f.mu.Unlock()
	f.heartbeat(t, "h1", 0, 0, nil)
	h.svc.egressIdleRelease = 24 * time.Hour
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
		h.sql(`UPDATE boxes SET terminated_at = now() - $2::interval WHERE egress_allocation_id = $1 AND terminated_at IS NOT NULL`, alloc, age)
	}

	planIP(t, h, tenant.TenantID)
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
	old(e.AllocationID, "3 days")
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 0 {
		t.Fatalf("an IP a running box uses is never released: %v", addrs.calls)
	}

	if err := h.svc.Stop(ctx, b, "test"); err != nil {
		t.Fatal(err)
	}
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 0 {
		t.Fatalf("a day has not passed since its box ended: %v", addrs.calls)
	}
	// Unused for 23 hours: not yet
	old(e.AllocationID, "23 hours")
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 0 {
		t.Fatalf("an IP unused for less than the limit is kept: %v", addrs.calls)
	}
	// 0 keeps it forever
	old(e.AllocationID, "25 hours")
	h.svc.egressIdleRelease = 0
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 0 {
		t.Fatalf("EGRESS_IP_IDLE_RELEASE_DAYS 0 keeps every IP: %v", addrs.calls)
	}
	h.svc.egressIdleRelease = 24 * time.Hour
	// The gateway reports proxy traffic for this account: counts as use
	if _, err := h.svc.GatewaySync(ctx, e.GatewayID, []GatewayUsage{{TenantID: tenant.TenantID, Connections: 1, LastUsedAt: time.Now().UTC().Format(time.RFC3339)}}); err != nil {
		t.Fatal(err)
	}
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 0 {
		t.Fatalf("proxy traffic keeps the IP: %v", addrs.calls)
	}
	// the proxy URL was asked for again: idleness counts from this moment
	old(e.AllocationID, "25 hours")
	if _, err := h.svc.EgressProxyFor(ctx, tenant.TenantID, false); err != nil {
		t.Fatal(err)
	}
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 0 {
		t.Fatalf("asking for the proxy URL keeps the IP: %v", addrs.calls)
	}

	// 25 hours with no box and no proxy traffic: detached from the gateway, given back to AWS, released_at recorded
	old(e.AllocationID, "25 hours")
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 1 || addrs.count("disassociate") != 1 {
		t.Fatalf("an IP unused for longer than the limit leaves the gateway and goes back to AWS: %v", addrs.calls)
	}
	if _, err := h.store.ActiveEgressIP(ctx, tenant.TenantID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the account has no egress IP after the release: %v", err)
	}
	var released, returned bool
	if err := h.pool.QueryRow(`SELECT released_at IS NOT NULL, returned_at IS NOT NULL FROM egress_ips WHERE allocation_id = $1`, e.AllocationID).Scan(&released, &returned); err != nil || !released || !returned {
		t.Fatalf("the row stays as a billing record with released_at and returned_at: %v %v %v", released, returned, err)
	}
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 1 {
		t.Fatalf("a released IP is not released again: %v", addrs.calls)
	}

	// The account has no fixed IP any more: a box that wants one does not start, and none is assigned by itself. When one is assigned
	// again it is a new address, and the slot freed on the gateway can be reused
	var ue *UserError
	if _, err := h.svc.Start(ctx, tenant, StartRequest{Egress: "dedicated"}); !errors.As(err, &ue) || ue.Status != 403 || addrs.count("allocate") != 1 {
		t.Fatalf("the account has none to leave from: %v %v", err, addrs.calls)
	}
	e2 := planIP(t, h, tenant.TenantID)
	if e2.AllocationID == e.AllocationID || e2.GatewayID == "" || addrs.count("allocate") != 2 {
		t.Fatalf("the next one is a new address: %+v %v", e2, addrs.calls)
	}
	b2, err := h.svc.Start(ctx, tenant, StartRequest{Egress: "dedicated"})
	if err != nil {
		t.Fatal(err)
	}
	if v := h.svc.EgressStatus(ctx, b2); v.Mode != EgressDedicated || v.PublicIP != e2.PublicIP || v.Pending {
		t.Fatalf("status of the new address: %+v", v)
	}
}

// The box vanished (host broken, nobody stopped it): one day still counts from when it ended, so a last use three days ago does not take the IP away in the same round.
func TestIdleTimeOfAFixedIPStartsWhenItsBoxIsLost(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	_, addrs := egressHosts(t, h, "h1")
	h.svc.egressIdleRelease = 24 * time.Hour
	tenant, _ := seedTenant(t, h.pool, "tenant-egress-lost-box", PlanPro, 4215)
	planIP(t, h, tenant.TenantID)
	b, err := h.svc.Start(ctx, tenant, StartRequest{Egress: "dedicated"})
	if err != nil {
		t.Fatal(err)
	}
	h.sql(`UPDATE egress_ips SET last_used_at = now() - interval '3 days' WHERE allocation_id = $1`, b.EgressAllocationID)
	if err := h.svc.MarkInterrupted(ctx, b, "its host is gone"); err != nil {
		t.Fatal(err)
	}
	h.svc.SweepEgress(ctx)
	if e, err := h.store.EgressIPByAllocation(ctx, b.EgressAllocationID); err != nil || e.ReleasedAt != nil {
		t.Fatalf("the box ended just now: %+v %v", e, err)
	}
	h.sql(`UPDATE boxes SET terminated_at = now() - interval '25 hours' WHERE id = $1`, b.ID)
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 1 {
		t.Fatalf("a day after the box ended it goes back: %v", addrs.calls)
	}
}

// The operator asks for the account just as it is taken back: at every step of the sweep giving it back to AWS, a new one is assigned and the box gets out, never the one about to go.
func TestAnIPBeingReturnedIsNotUsedAgain(t *testing.T) {
	for i, step := range []string{"describe", "disassociate", "release"} {
		t.Run("before "+step, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			_, addrs := egressHosts(t, h, "h1")
			h.svc.egressIdleRelease = 24 * time.Hour
			tenant, _ := seedTenant(t, h.pool, "tenant-egress-race-"+step, PlanPro, int64(4220+i))
			was := planIP(t, h, tenant.TenantID)
			h.sql(`UPDATE egress_ips SET last_used_at = now() - interval '25 hours' WHERE allocation_id = $1`, was.AllocationID)
			var b *Box
			asked := false
			addrs.before = func(at, alloc string) error {
				if asked || at != step || (alloc != "" && alloc != was.AllocationID) {
					return nil
				}
				asked = true
				_, err := h.svc.EnsureEgressResource(ctx, tenant.TenantID, "default", "")
				if err == nil {
					b, err = h.svc.Start(ctx, tenant, StartRequest{Egress: "dedicated"})
				}
				if err != nil {
					t.Errorf("a box asked for while the old IP goes back: %v", err)
				}
				return nil
			}
			h.svc.SweepEgress(ctx)
			if b == nil {
				t.Fatalf("the sweep did not reach %s: %v", step, addrs.calls)
			}
			now, err := h.store.ActiveEgressIP(ctx, tenant.TenantID)
			if err != nil || now.AllocationID == was.AllocationID || addrs.addr(was.AllocationID).alloc != "" {
				t.Fatalf("the old one is back with AWS, the account has a new one: %+v %v %v", now, err, addrs.calls)
			}
			if v := h.svc.EgressStatus(ctx, b); v.Mode != EgressDedicated || v.PublicIP != now.PublicIP || v.Pending {
				t.Fatalf("the box leaves from the new one: %+v", v)
			}
			if code, accounts := gatewaySync(t, h, now.GatewayID, "gw-token", `{}`); code != 200 || len(accounts) != 1 || accounts[0].TenantID != tenant.TenantID || accounts[0].PrivateIP != now.PrivateIP {
				t.Fatalf("its gateway knows the account by the new one: %d %+v, want %s", code, accounts, now.PrivateIP)
			}
		})
	}
}

// The operator asking for the account, or a member renewing, read the original one but had not yet recorded using it (or its paid-up date) when the sweep took it back: a new one is assigned, and the one taken back is still given back to AWS.
func TestAnIPCollectedJustBeforeItIsUsedIsReplaced(t *testing.T) {
	until := time.Now().Add(30 * 24 * time.Hour)
	for i, c := range []struct {
		name, waitsOn string
		ask           func(h *harness, tenantID string) (*EgressIP, error)
	}{
		{"the one in the plan", `UPDATE egress_ips SET last_used_at%`, func(h *harness, tenantID string) (*EgressIP, error) {
			return h.svc.EnsureEgressResource(context.Background(), tenantID, "default", "")
		}},
		{"a bought one", `UPDATE egress_ips SET hold_until%`, func(h *harness, tenantID string) (*EgressIP, error) {
			return h.svc.ProvisionEgressResource(context.Background(), tenantID, "extra", "", until)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			addrs := newFakeAddresses()
			useEgress(h, addrs, "dev")
			tenant, _ := seedTenant(t, h.pool, "tenant-egress-same-moment", PlanPro, int64(4240+i))
			was, err := c.ask(h, tenant.TenantID)
			if err != nil {
				t.Fatal(err)
			}
			collecting, err := h.pool.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer collecting.Rollback()
			if _, err := collecting.Exec(`UPDATE egress_ips SET released_at = now(), box_id = NULL WHERE allocation_id = $1`, was.AllocationID); err != nil {
				t.Fatal(err)
			}
			var now *EgressIP
			asked := make(chan error, 1)
			go func() {
				var err error
				now, err = c.ask(h, tenant.TenantID)
				asked <- err
			}()
			for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				var waiting bool
				if err := h.pool.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE $1)`, c.waitsOn).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("it never got to using the account's IP")
				}
			}
			if err := collecting.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-asked; err != nil {
				t.Fatalf("the account gets another one: %v", err)
			}
			if now.AllocationID == was.AllocationID || now.ReleasedAt != nil || now.GatewayID == "" || now.Managed != was.Managed || now.Managed && !now.HoldUntil.After(time.Now()) {
				t.Fatalf("not the one just collected: %+v, was %+v", now, was)
			}
			h.svc.SweepEgress(ctx)
			if addrs.count("release") != 1 || addrs.addr(was.AllocationID).alloc != "" || addrs.addr(now.AllocationID).alloc == "" {
				t.Fatalf("only the collected one goes back to AWS: %v", addrs.calls)
			}
		})
	}
}

// The account gave it back and AWS cannot take it right away (throttling, control shut down midway): the account no longer has the IP at once; the Elastic IP is still bound to that gateway address, which must not go to anyone else;
// the sweep keeps trying every round, and only once it is back is the slot free.
func TestReturningAnIPIsTriedAgainUntilAWSTakesIt(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	addrs := newFakeAddresses()
	useEgress(h, addrs, "dev")
	tenant, _ := seedTenant(t, h.pool, "tenant-egress-throttled", PlanPro, 4225)
	other, _ := seedTenant(t, h.pool, "tenant-egress-next", PlanPro, 4226)
	e, err := h.svc.EnsureEgressResource(ctx, tenant.TenantID, "default", "")
	if err != nil {
		t.Fatal(err)
	}
	busy := true
	addrs.before = func(step, _ string) error {
		if busy && step == "disassociate" {
			return awsErr("RequestLimitExceeded")
		}
		return nil
	}
	if _, err := h.svc.ReleaseTenantEgressResource(ctx, tenant.TenantID, "default"); err != nil {
		t.Fatalf("the account gives it back whatever AWS says right now: %v", err)
	}
	h.svc.SweepEgress(ctx)
	if cur, err := h.svc.TenantEgressIP(ctx, tenant.TenantID); err != nil || cur != nil {
		t.Fatalf("the account has none: %+v %v", cur, err)
	}
	// one that cannot be given back now is retried next round; still not back after an hour, someone has to look (the address is still paid for, and the account cannot see it)
	if line := sweptLine(t, h, "return "+e.PublicIP); !strings.Contains(line, "[egress] return") {
		t.Fatalf("just released: %q", line)
	}
	h.sql(`UPDATE egress_ips SET released_at = now() - interval '2 hours' WHERE allocation_id = $1`, e.AllocationID)
	if line := sweptLine(t, h, "return "+e.PublicIP); !strings.Contains(line, "[egress-ips] ALERT return") {
		t.Fatalf("two hours later: %q", line)
	}
	next, err := h.svc.EnsureEgressResource(ctx, other.TenantID, "default", "")
	if err != nil || next.PrivateIP == e.PrivateIP {
		t.Fatalf("its place on the gateway is still taken: %+v %v", next, err)
	}
	busy = false
	h.svc.SweepEgress(ctx)
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 1 || addrs.addr(e.AllocationID).alloc != "" {
		t.Fatalf("returned once AWS takes it: %v", addrs.calls)
	}
	if used, err := h.store.UsedGatewaySlots(ctx); err != nil || len(used) != 1 {
		t.Fatalf("its place on the gateway is free again: %v %v", used, err)
	}
}

// What AWS answers when an address is given back that counts as back: not found, and releasing again also says there is no such address (or no permission: permissions follow the address's tags, gone with it).
// One still found, or only failing to be looked up or released for now, must be retried next round, not recorded as back.
func TestWhenAnIPCountsAsReturned(t *testing.T) {
	const notFound = "InvalidAllocationID.NotFound"
	for i, c := range []struct {
		name, describe, release string // the errors AWS returns at these two steps; empty does it
		returned                bool
	}{
		{"AWS takes it", "", "", true},
		{"it is already gone", notFound, notFound, true},
		{"it is gone and its tags with it", notFound, "UnauthorizedOperation", true},
		{"it is not listed and releasing is throttled", notFound, "RequestLimitExceeded", false},
		{"it is there and control may not release it", "", "UnauthorizedOperation", false},
		{"AWS cannot say", "RequestLimitExceeded", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			addrs := newFakeAddresses()
			useEgress(h, addrs, "dev")
			tenant, _ := seedTenant(t, h.pool, "tenant-egress-returned", PlanPro, int64(4250+i))
			planIP(t, h, tenant.TenantID)
			addrs.before = func(step, _ string) error {
				if code := map[string]string{"describe": c.describe, "release": c.release}[step]; code != "" {
					return awsErr(code)
				}
				return nil
			}
			if _, err := h.svc.ReleaseTenantEgressResource(ctx, tenant.TenantID, "default"); err != nil {
				t.Fatal(err)
			}
			left, err := h.store.EgressIPsToReturn(ctx)
			if err != nil || (len(left) == 0) != c.returned {
				t.Fatalf("still to return: %+v %v, want returned = %v", left, err, c.returned)
			}
		})
	}
}

// The address is bound on the AWS side, and the connection dropped before the table recorded it (response lost, control shut down): the gateway does not get this account; the sweep records it without binding again.
func TestReconcileRecordsAnAssociationTheTableMissed(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	addrs := newFakeAddresses()
	useEgress(h, addrs, "dev")
	tenant, _ := seedTenant(t, h.pool, "tenant-egress-unrecorded", PlanPro, 4260)
	e := planIP(t, h, tenant.TenantID)
	if _, err := h.svc.EgressProxyFor(ctx, tenant.TenantID, false); err != nil {
		t.Fatal(err)
	}
	h.sql(`UPDATE egress_ips SET association_id = '' WHERE allocation_id = $1`, e.AllocationID)
	if _, accounts := gatewaySync(t, h, e.GatewayID, "gw-token", `{}`); len(accounts) != 0 {
		t.Fatalf("the gateway takes accounts by the recorded association: %+v", accounts)
	}
	h.svc.SweepEgress(ctx)
	if _, accounts := gatewaySync(t, h, e.GatewayID, "gw-token", `{}`); len(accounts) != 1 || accounts[0].PrivateIP != e.PrivateIP || addrs.count("associate") != 1 {
		t.Fatalf("the gateway has the account again: %+v %v", accounts, addrs.calls)
	}
}

// sweptLine runs one sweep and returns the log line that has what.
func sweptLine(t *testing.T, h *harness, what string) string {
	t.Helper()
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	h.svc.SweepEgress(context.Background())
	for line := range strings.SplitSeq(logs.String(), "\n") {
		if strings.Contains(line, what) {
			return line
		}
	}
	return ""
}

// One address no longer exists at AWS: the others are still checked, and those not on a gateway are still re-attached.
func TestReconcileGoesOnWhenAWSHasLostAnAddress(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	addrs := newFakeAddresses()
	useEgress(h, addrs, "dev")
	var ips []*EgressIP
	for i, id := range []string{"tenant-egress-gone", "tenant-egress-off"} {
		tenant, _ := seedTenant(t, h.pool, id, PlanPro, int64(4227+i))
		e, err := h.svc.EnsureEgressResource(ctx, tenant.TenantID, "default", "")
		if err != nil {
			t.Fatal(err)
		}
		ips = append(ips, e)
	}
	addrs.mu.Lock()
	delete(addrs.addrs, ips[0].AllocationID)
	off := addrs.addrs[ips[1].AllocationID]
	off.assoc, off.eni, off.privateIP = "", "", ""
	addrs.mu.Unlock()
	h.svc.SweepEgress(ctx)
	if on := addrs.addr(ips[1].AllocationID); on.assoc == "" || on.privateIP != ips[1].PrivateIP {
		t.Fatalf("the one AWS still has is back on its gateway: %+v", on)
	}
	if e, err := h.store.EgressIPByAllocation(ctx, ips[0].AllocationID); err != nil || e.ReleasedAt != nil {
		t.Fatalf("what AWS does not list is left alone: %+v %v", e, err)
	}
	if line := sweptLine(t, h, "AWS does not list "+ips[0].PublicIP); !strings.Contains(line, "[egress] AWS") {
		t.Fatalf("just allocated, AWS may list it in a moment: %q", line)
	}
	h.sql(`UPDATE egress_ips SET created_at = now() - interval '2 hours' WHERE allocation_id = $1`, ips[0].AllocationID)
	if line := sweptLine(t, h, "AWS does not list "+ips[0].PublicIP); !strings.Contains(line, "[egress-ips] ALERT AWS") {
		t.Fatalf("an address AWS has not listed for two hours: %q", line)
	}
}

// A fixed IP a member bought: however long it is unused while paid up it is kept; past its date it cannot be used, the address is kept until paidEgressGrace, the same one if renewed meanwhile; after that it is given back.
func TestPaidEgressIPStaysThroughTheGracePeriod(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	addrs := newFakeAddresses()
	useEgress(h, addrs, "dev")
	h.svc.egressIdleRelease = 24 * time.Hour
	tenant, key := seedTenant(t, h.pool, "tenant-egress-paid", PlanPro, 4212)
	paid := func(until time.Time) *EgressIP {
		t.Helper()
		e, err := h.svc.ProvisionEgressResource(ctx, tenant.TenantID, "extra", "", until)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := paid(time.Now().Add(30 * 24 * time.Hour))
	h.sql(`UPDATE egress_ips SET last_used_at = now() - interval '20 days' WHERE allocation_id = $1`, e.AllocationID)
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 0 {
		t.Fatalf("a paid IP is kept however long it is unused: %v", addrs.calls)
	}

	expired := func(age string) {
		h.sql(`UPDATE egress_ips SET hold_until = now() - $2::interval, last_used_at = now() - interval '20 days' WHERE allocation_id = $1`, e.AllocationID, age)
	}
	expired("15 days")
	if _, err := h.svc.EgressProxyForResource(ctx, tenant.TenantID, "extra", false); err == nil {
		t.Fatal("an IP whose paid period ended cannot be used")
	}
	expired("15 days")
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 0 {
		t.Fatalf("the address is kept for a while after the paid period: %v", addrs.calls)
	}
	if again := paid(time.Now().Add(30 * 24 * time.Hour)); again.AllocationID != e.AllocationID {
		t.Fatalf("renewing keeps the address: %+v, was %+v", again, e)
	}
	if _, err := h.svc.EgressProxyForResource(ctx, tenant.TenantID, "extra", false); err != nil {
		t.Fatalf("renewed, it works again: %v", err)
	}

	// not renewed: given back when the time is up, however often a schedule asks for it or the proxy has traffic
	expired("17 days")
	if code, body := h.call(h.rest, "POST", "/v1/egress-ips", key, []byte(`{"id":"extra"}`), nil); code != 409 {
		t.Fatalf("asking for it after the paid period: %d %s", code, body)
	}
	if _, err := h.svc.EgressProxyForResource(ctx, tenant.TenantID, "extra", false); err == nil {
		t.Fatal("an IP whose paid period ended cannot be used")
	}
	if err := h.store.RecordProxyUse(ctx, e.GatewayID, tenant.TenantID+"~extra", time.Now()); err != nil {
		t.Fatal(err)
	}
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 1 {
		t.Fatalf("not renewed, it goes back to AWS: %v", addrs.calls)
	}
	if next := paid(time.Now().Add(time.Hour)); next.AllocationID == e.AllocationID {
		t.Fatalf("bought again later, it is another address: %+v", next)
	}
}

// The fixed IP was given back as idle while the box was archived: opening it still brings it back, with no new IP assigned for the account. If the account got another one meanwhile it uses that, otherwise the ordinary egress.
func TestArchivedDedicatedBoxRestoresAfterItsIPWasReleased(t *testing.T) {
	for name, again := range map[string]bool{"the account has none": false, "the account has a new one": true} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			f, _ := coldHosts(t, h, "h1")
			addrs := newFakeAddresses()
			useEgress(h, addrs, "dev")
			h.svc.egressIdleRelease = 24 * time.Hour
			f.mu.Lock()
			f.features["h1"] = append(f.features["h1"], HostFeatureEgressProxy)
			f.mu.Unlock()
			f.heartbeat(t, "h1", 0, 0, nil)
			tenant, _ := seedTenant(t, h.pool, "tenant-egress-archived", PlanPro, 4213)
			planIP(t, h, tenant.TenantID)
			b := archiveStarted(t, h, f, tenant, StartRequest{IdleTimeoutMin: 30, Name: "archived with a fixed IP", Egress: "dedicated"})
			was, err := h.store.EgressIPByAllocation(ctx, b.EgressAllocationID)
			if err != nil || was.ReleasedAt != nil {
				t.Fatalf("the archived box keeps the IP it used: %+v %v", was, err)
			}
			h.sql(`UPDATE egress_ips SET last_used_at = now() - interval '25 hours' WHERE allocation_id = $1`, was.AllocationID)
			h.sql(`UPDATE boxes SET terminated_at = now() - interval '25 hours' WHERE id = $1`, b.ID)
			h.svc.SweepEgress(ctx)
			if addrs.count("release") != 1 {
				t.Fatalf("an archived box does not hold the IP: %v", addrs.calls)
			}
			addrs.listsReleased = true // opened within seconds of being given back: AWS's list still shows it
			want := &BoxEgressView{Mode: "shared"}
			if again {
				now := planIP(t, h, tenant.TenantID)
				if now.AllocationID == was.AllocationID {
					t.Fatalf("the account has another one: %+v", now)
				}
				want = &BoxEgressView{Mode: EgressDedicated, PublicIP: now.PublicIP}
			}
			allocated := addrs.count("allocate")

			res, err := h.svc.Exec(WithToolCall(ctx), b, ExecRequest{Cmd: "echo back"})
			if err != nil || res.Stdout != "ran: echo back" {
				t.Fatalf("opening the box after its IP went back: %+v %v", res, err)
			}
			restored, err := h.store.Get(ctx, b.ID)
			if err != nil || restored.Status != StatusReady {
				t.Fatalf("the box is back: %+v %v", restored, err)
			}
			if v := h.svc.EgressStatus(ctx, restored); *v != *want {
				t.Fatalf("it leaves from %+v, want %+v", v, want)
			}
			if addrs.count("allocate") != allocated {
				t.Fatalf("restoring allocates nothing: %v", addrs.calls)
			}
			// the box's record says it moved to the ordinary egress; the app builds its sentence from kind, using start
			var kinds string
			if err := h.pool.QueryRow(`SELECT coalesce(string_agg(kind, ','), '') FROM box_events WHERE box_id = $1 AND summary LIKE '%fixed IP was given back%'`, b.ID).Scan(&kinds); err != nil ||
				kinds != map[bool]string{true: "", false: EventStart}[again] {
				t.Fatalf("the box's steps say so when it changed: %q %v", kinds, err)
			}
			if again {
				return
			}
			// moving back to the fixed egress needs the account to have a fixed IP; once one is assigned again it can move back
			if _, err := h.svc.SetBoxEgress(ctx, restored, EgressDedicated); err == nil || addrs.count("allocate") != allocated {
				t.Fatalf("switching back without one: %v %v", err, addrs.calls)
			}
			now := planIP(t, h, tenant.TenantID)
			if _, err := h.svc.SetBoxEgress(ctx, restored, EgressDedicated); err != nil {
				t.Fatal(err)
			}
			if v := h.svc.EgressStatus(ctx, restored); v.Mode != EgressDedicated || v.PublicIP != now.PublicIP || v.PublicIP == was.PublicIP || v.Pending {
				t.Fatalf("back on a fixed IP: %+v, want %s", v, now.PublicIP)
			}
		})
	}
}

// boughtBox is a box using a fixed IP a member bought (extra), with the account also having the one its plan includes (own); bought is past its paid-up date and not yet given back.
type boughtBox struct {
	h           *harness
	addrs       *fakeAddresses
	p           Principal
	key, id     string
	own, bought *EgressIP
}

// newBoughtBox state: running still runs on its original host; moved went past its date while frozen and woke on another host; archived is archived.
func newBoughtBox(t *testing.T, state string, gh int64) *boughtBox {
	t.Helper()
	h := newHarness(t)
	ctx := context.Background()
	hosts := []string{"h1", "h2"}
	f, _ := coldHosts(t, h, hosts...)
	addrs := newFakeAddresses()
	useEgress(h, addrs, "dev")
	f.mu.Lock()
	for _, id := range hosts {
		f.features[id] = append(f.features[id], HostFeatureEgressProxy)
	}
	f.mu.Unlock()
	for _, id := range hosts {
		f.heartbeat(t, id, 0, 0, nil)
	}
	x := &boughtBox{h: h, addrs: addrs}
	x.p, x.key = seedTenant(t, h.pool, "tenant-egress-past-paid", PlanPro, gh)
	x.own = planIP(t, h, x.p.TenantID)
	if _, err := h.svc.EgressProxyFor(ctx, x.p.TenantID, false); err != nil { // the member's own server uses the plan's one too
		t.Fatal(err)
	}
	x.pay(t)
	req := StartRequest{IdleTimeoutMin: 30, Name: "on a bought IP", Egress: "dedicated", EgressID: "extra"}
	var b *Box
	var err error
	if state == "archived" {
		b = archiveStarted(t, h, f, x.p, req)
	} else if b, err = h.svc.Start(ctx, x.p, req); err != nil {
		t.Fatal(err)
	}
	x.id = b.ID
	if state == "moved" {
		if err := h.svc.Freeze(ctx, b); err != nil {
			t.Fatal(err)
		}
		host, _, _ := strings.Cut(b.PlacementRef, "/")
		f.mu.Lock()
		f.hosts[host].full = true
		f.mu.Unlock()
	}
	h.sql(`UPDATE egress_ips SET hold_until = now() - interval '1 hour' WHERE allocation_id = $1`, x.bought.AllocationID)
	return x
}

// pay: the member paid for the next 30 days.
func (x *boughtBox) pay(t *testing.T) {
	t.Helper()
	e, err := x.h.svc.ProvisionEgressResource(context.Background(), x.p.TenantID, "extra", "", time.Now().Add(30*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if x.bought != nil && e.AllocationID != x.bought.AllocationID {
		t.Fatalf("paying on keeps the address: %+v, was %+v", e, x.bought)
	}
	x.bought = e
}

// run runs a command in the box.
func (x *boughtBox) run(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	b, err := x.h.store.Get(ctx, x.id)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := x.h.svc.Exec(WithToolCall(ctx), b, ExecRequest{Cmd: "echo on"}); err != nil || res.Stdout != "ran: echo on" {
		t.Fatalf("using the box: %+v %v", res, err)
	}
}

func (x *boughtBox) leavesFrom(t *testing.T, want BoxEgressView) {
	t.Helper()
	b, err := x.h.store.Get(context.Background(), x.id)
	if err != nil {
		t.Fatal(err)
	}
	if v := x.h.svc.EgressStatus(context.Background(), b); *v != want {
		t.Fatalf("it leaves from %+v, want %+v", *v, want)
	}
}

// onGateway: whether the gateway passes this one now.
func (x *boughtBox) onGateway(t *testing.T, e *EgressIP) bool {
	t.Helper()
	accounts, err := x.h.svc.GatewaySync(context.Background(), "gw-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(accounts, func(a GatewayAccount) bool { return a.PublicIP == e.PublicIP })
}

// While a bought one is past its date and not yet given back: boxes using it start and run as usual, including one that went past its date while frozen and woke on another host, and an archived one; only their outbound connections stop,
// and they never move to another address by themselves. Once renewed they use the same address again.
func TestBoxOnAFixedIPPastItsPaidPeriod(t *testing.T) {
	for i, state := range []string{"running", "moved", "archived"} {
		t.Run(state, func(t *testing.T) {
			x := newBoughtBox(t, state, int64(4280+i))
			x.run(t)
			x.leavesFrom(t, BoxEgressView{Mode: EgressDedicated, PublicIP: x.bought.PublicIP, Pending: true})
			if x.onGateway(t, x.bought) || !x.onGateway(t, x.own) {
				t.Fatal("the gateway drops the expired one and only that one")
			}
			x.pay(t)
			x.run(t)
			x.leavesFrom(t, BoxEgressView{Mode: EgressDedicated, PublicIP: x.bought.PublicIP})
			if !x.onGateway(t, x.bought) {
				t.Fatal("renewed, the gateway lets it through again")
			}
		})
	}
}

// Not renewing has a way out: boxes can move to another fixed IP of the account or the ordinary egress, including one that went past its date while frozen and woke on another host, and an archived one; once moved off, that one can be given back.
func TestBoxLeavesAFixedIPPastItsPaidPeriod(t *testing.T) {
	for i, c := range []struct {
		state, body string
		own         bool // move to the plan's one; otherwise the ordinary egress
	}{
		{"running", `{"mode":"shared"}`, false},
		{"running", `{"mode":"dedicated"}`, true},
		{"moved", `{"mode":"shared"}`, false},
		{"moved", `{"mode":"dedicated"}`, true},
		{"archived", `{"mode":"shared"}`, false},
		{"archived", `{"mode":"dedicated"}`, true},
	} {
		t.Run(c.state+" "+c.body, func(t *testing.T) {
			x := newBoughtBox(t, c.state, int64(4290+i))
			x.run(t)
			if code, body := x.h.call(x.h.rest, "DELETE", "/v1/egress-ips/extra", x.key, nil, nil); code != 409 || !strings.Contains(body, x.id) {
				t.Fatalf("a box is still on it: %d %s, want 409 naming the box", code, body)
			}
			if code, body := x.h.call(x.h.rest, "PUT", "/v1/boxes/"+x.id+"/egress", x.key, []byte(c.body), nil); code != 200 {
				t.Fatalf("switch: %d %s", code, body)
			}
			x.run(t)
			want := BoxEgressView{Mode: "shared"}
			if c.own {
				want = BoxEgressView{Mode: EgressDedicated, PublicIP: x.own.PublicIP}
			}
			x.leavesFrom(t, want)
			if code, body := x.h.call(x.h.rest, "DELETE", "/v1/egress-ips/extra", x.key, nil, nil); code != 200 {
				t.Fatalf("give it back once no box is on it: %d %s", code, body)
			}
		})
	}
}

// The gateway vanished while it was frozen, it woke on another host and the fixed egress cannot attach: work in the box waits, and after moving to the ordinary egress it is used as usual, without first waiting for the one being replaced to attach.
func TestBoxLeavesAFixedIPThatCannotConnect(t *testing.T) {
	x := newBoughtBox(t, "moved", 4298)
	ctx := context.Background()
	x.pay(t)
	x.addrs.mu.Lock()
	for _, e := range x.addrs.enis {
		e.detached = true
	}
	x.addrs.mu.Unlock()
	x.h.svc.ForgetGateways("ap-northeast-1")
	b, err := x.h.store.Get(ctx, x.id)
	if err != nil {
		t.Fatal(err)
	}
	var ue *UserError
	if _, err := x.h.svc.Exec(WithToolCall(ctx), b, ExecRequest{Cmd: "echo on"}); !errors.As(err, &ue) || ue.Status != 503 {
		t.Fatalf("its fixed IP is not connected on this host yet: %v, want 503 try again", err)
	}
	if code, body := x.h.call(x.h.rest, "PUT", "/v1/boxes/"+x.id+"/egress", x.key, []byte(`{"mode":"shared"}`), nil); code != 200 {
		t.Fatalf("switch: %d %s", code, body)
	}
	x.run(t)
	x.leavesFrom(t, BoxEgressView{Mode: "shared"})
}

// After a bought fixed IP is given back (by the member before or after its date, or taken back long past it), archived boxes that used it still open: on the ordinary egress; when the same id is bought again they use the new one.
func TestArchivedBoxOpensAfterItsBoughtIPWentBack(t *testing.T) {
	giveBack := func(t *testing.T, h *harness, key string) {
		t.Helper()
		if code, body := h.call(h.rest, "DELETE", "/v1/egress-ips/extra", key, nil, nil); code != 200 {
			t.Fatalf("give it back: %d %s", code, body)
		}
	}
	for i, c := range []struct {
		name        string
		ago         string // how long past its paid-up date
		given       string // given back by the member: before or after its date; empty means the sweep took it
		boughtAgain bool
	}{
		{"given back before the end of the paid period", "1 day", "before", false},
		{"given back after the end of the paid period", "1 day", "after", false},
		{"taken back at the end of the grace period", "17 days", "", false},
		{"given back, then another one under the same id", "1 day", "before", true},
		{"taken back, then bought again", "17 days", "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			f, _ := coldHosts(t, h, "h1")
			addrs := newFakeAddresses()
			useEgress(h, addrs, "dev")
			h.svc.egressIdleRelease = 24 * time.Hour
			f.mu.Lock()
			f.features["h1"] = append(f.features["h1"], HostFeatureEgressProxy)
			f.mu.Unlock()
			f.heartbeat(t, "h1", 0, 0, nil)
			tenant, key := seedTenant(t, h.pool, "tenant-egress-bought-back", PlanPro, int64(4270+i))
			paid := func() *EgressIP {
				t.Helper()
				e, err := h.svc.ProvisionEgressResource(ctx, tenant.TenantID, "extra", "", time.Now().Add(30*24*time.Hour))
				if err != nil {
					t.Fatal(err)
				}
				return e
			}
			e := paid()
			b := archiveStarted(t, h, f, tenant, StartRequest{IdleTimeoutMin: 30, Name: "on a bought IP", Egress: "dedicated", EgressID: "extra"})
			h.sql(`UPDATE boxes SET terminated_at = now() - interval '25 hours' WHERE id = $1`, b.ID)
			if c.given == "before" {
				giveBack(t, h, key)
			}
			h.sql(`UPDATE egress_ips SET hold_until = now() - $2::interval WHERE allocation_id = $1`, e.AllocationID, c.ago)
			if c.given == "after" {
				giveBack(t, h, key)
			}
			h.svc.SweepEgress(ctx)
			if addrs.count("release") != 1 {
				t.Fatalf("the address went back to AWS: %v", addrs.calls)
			}
			want := BoxEgressView{Mode: "shared"}
			if c.boughtAgain {
				want = BoxEgressView{Mode: EgressDedicated, PublicIP: paid().PublicIP}
			}
			b, err := h.store.Get(ctx, b.ID)
			if err != nil {
				t.Fatal(err)
			}
			if res, err := h.svc.Exec(WithToolCall(ctx), b, ExecRequest{Cmd: "echo back"}); err != nil || res.Stdout != "ran: echo back" {
				t.Fatalf("opening the box: %+v %v", res, err)
			}
			if b, err = h.store.Get(ctx, b.ID); err != nil {
				t.Fatal(err)
			}
			if v := h.svc.EgressStatus(ctx, b); v.Mode != want.Mode || v.PublicIP != want.PublicIP || v.Pending {
				t.Fatalf("it leaves from %+v, want %+v", v, want)
			}
		})
	}
}

// The same for a box kept only as a frozen export after it stopped. The hostd that takes it back holds its outbound connections as the export recorded: whether it gets its fixed IP back or moves to the ordinary egress, it has to be let out,
// and one not let out right then is let out on the next call.
func TestDedicatedBoxRestoredFromItsExportGetsItsNetworkBack(t *testing.T) {
	for name, kept := range map[string]bool{"its IP is still there": true, "its IP went back": false} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			f, addrs := egressHosts(t, h, "h1")
			h.svc.artifacts = &frozenExports{fakeArtifacts: &fakeArtifacts{}, hostd: f}
			h.svc.egressIdleRelease = 24 * time.Hour
			tenant, _ := seedTenant(t, h.pool, "tenant-egress-exported", PlanPro, 4214)
			planIP(t, h, tenant.TenantID)
			b, err := h.svc.Start(ctx, tenant, StartRequest{IdleTimeoutMin: 30, Name: "exported with a fixed IP", Egress: "dedicated"})
			if err != nil {
				t.Fatal(err)
			}
			was, err := h.store.EgressIPByAllocation(ctx, b.EgressAllocationID)
			if err != nil {
				t.Fatal(err)
			}
			if err := h.svc.Freeze(ctx, b); err != nil {
				t.Fatal(err)
			}
			h.sql(`UPDATE boxes SET last_used_at = now() - interval '40 minutes' WHERE id = $1`, b.ID)
			r := NewReaper(h.svc)
			r.Once(ctx)
			r.Once(ctx)
			if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusTerminated || cur.ParkedURI == "" || cur.Archived() {
				t.Fatalf("only its frozen export is left: %+v", cur)
			}
			if !kept { // an export is kept only a day, too short for idle release; given back by the account itself
				if _, err := h.svc.ReleaseTenantEgressResource(ctx, tenant.TenantID, "default"); err != nil || addrs.count("release") != 1 {
					t.Fatalf("a stopped box does not hold the IP: %v %v", err, addrs.calls)
				}
			}
			hostd := func(broken bool) (held bool) {
				f.mu.Lock()
				defer f.mu.Unlock()
				f.egressNotOnHost["h1"] = broken
				return f.egressHeld["h1/"+b.ID]
			}

			hostd(true)
			var ue *UserError
			if _, err := h.svc.Restore(ctx, tenant, b.ID); !errors.As(err, &ue) || ue.Status != 503 {
				t.Fatalf("its host cannot change its egress yet: %v, want 503 try again", err)
			}
			if !hostd(false) {
				t.Fatal("the host holds its outbound connections until control says where they go")
			}
			cur, err := h.store.Get(ctx, b.ID)
			if err != nil {
				t.Fatal(err)
			}
			// its host cannot be found at this moment: the host has not let it out yet, so it must not be recorded as attached
			h.sql(`ALTER TABLE hosts RENAME TO hosts_away`)
			lost := *cur
			if err := h.svc.connectEgress(ctx, &lost); err == nil {
				t.Fatal("its host cannot be looked up: this is not connected")
			}
			h.sql(`ALTER TABLE hosts_away RENAME TO hosts`)
			if still, err := h.store.Get(ctx, b.ID); err != nil || still.Egress != EgressDedicated || !hostd(false) {
				t.Fatalf("still held, still waiting for its egress: %+v %v", still, err)
			}
			if res, err := h.svc.Exec(WithToolCall(ctx), cur, ExecRequest{Cmd: "echo back"}); err != nil || res.Stdout != "ran: echo back" {
				t.Fatalf("the next call: %+v %v", res, err)
			}
			if hostd(false) {
				t.Fatal("the restored box is left without network")
			}
			want := &BoxEgressView{Mode: "shared"}
			if kept {
				want = &BoxEgressView{Mode: EgressDedicated, PublicIP: was.PublicIP}
			}
			restored, err := h.store.Get(ctx, b.ID)
			if err != nil {
				t.Fatal(err)
			}
			if v := h.svc.EgressStatus(ctx, restored); *v != *want || addrs.count("allocate") != 1 {
				t.Fatalf("it leaves from %+v, want %+v (%v)", v, want, addrs.calls)
			}
		})
	}
}
