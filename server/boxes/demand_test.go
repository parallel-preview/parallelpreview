package boxes

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// demand_test.go — unplaceable boxes are recorded with what they need from hosts: the host pool counts free slots on hosts that can do it, and needs hosts from the current host AMI can't meet
// trigger no launches (an ALERT is logged); start and wake errors describe the state of the hosts.

// Only a capability that a host launched from an AMI checked in without reporting counts as lacking for that AMI; hosts not checked in, unknown AMIs, and an unset HOST_AMI_ID can't tell.
func TestHostLacks(t *testing.T) {
	now := time.Now()
	hosts := []*Host{
		{HostID: "old", AMIID: "ami-old", LastHeartbeatAt: &now, Features: []string{HostFeatureColdSnapshot, HostFeatureEgressProxy}},
		{HostID: "new", AMIID: "ami-new", LastHeartbeatAt: &now, Features: []string{HostFeatureColdSnapshot}},
		{HostID: "booting", AMIID: "ami-next"},
		{HostID: "unknown", LastHeartbeatAt: &now},
	}
	both := []string{HostFeatureColdSnapshot, HostFeatureEgressProxy}
	for _, c := range []struct {
		ami  string
		want []string
	}{
		{"ami-new", []string{HostFeatureEgressProxy}},
		{"ami-old", nil},
		{"ami-next", nil},
		{"", nil},
	} {
		if got := HostLacks(hosts, c.ami, both); !slices.Equal(got, c.want) {
			t.Errorf("%q: lacks %v, want %v", c.ami, got, c.want)
		}
	}
}

// One row per waiting box: retries of the same box only update times; features sorted alphabetically; deleted once placed; a previous failure older than DemandWindow restarts the wait time.
func TestWaitsAreOnePerBoxAgainstPostgres(t *testing.T) {
	pool, _ := openTestDB(t)
	store := NewStore(pool)
	ctx := context.Background()
	for _, w := range []struct {
		key      string
		size     Size
		features []string
	}{{"box-a", 1, nil}, {"box-a", 1, nil}, {"box-b", 2, []string{HostFeatureEgressProxy, HostFeatureColdSnapshot}}, {"box-c", 1, nil}} {
		if err := store.RecordWait(ctx, w.key, w.size, w.features...); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.RecentWaits(ctx, DemandWindow)
	if err != nil || len(got) != 3 {
		t.Fatalf("one row a box: %+v %v", got, err)
	}
	if b := got[1]; b.Key != "box-b" || b.Size != 2 || !slices.Equal(b.Features, []string{HostFeatureColdSnapshot, HostFeatureEgressProxy}) {
		t.Fatalf("box-b: %+v", b)
	}
	kinds := DemandKinds(got)
	if len(kinds) != 2 || kinds[0].Size != 1 || len(kinds[0].Features) != 0 || kinds[1].Size != 2 {
		t.Fatalf("two kinds of boxes: %+v", kinds)
	}
	if err := store.ClearWait(ctx, "box-c"); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.RecentWaits(ctx, DemandWindow); len(got) != 2 {
		t.Fatalf("a placed box no longer waits: %+v", got)
	}
	if _, err := pool.Exec(`UPDATE capacity_waits SET first_at = now() - interval '1 hour', last_at = now() - interval '20 minutes' WHERE wait_key = 'box-a'`); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.RecentWaits(ctx, DemandWindow); len(got) != 1 || got[0].Key != "box-b" {
		t.Fatalf("box-a has not missed within the window: %+v", got)
	}
	if err := store.RecordWait(ctx, "box-a", 1); err != nil {
		t.Fatal(err)
	}
	var waited time.Duration
	if err := pool.QueryRow(`SELECT EXTRACT(EPOCH FROM now() - first_at)::bigint * 1000000000 FROM capacity_waits WHERE wait_key = 'box-a'`).Scan(&waited); err != nil || waited > time.Minute {
		t.Fatalf("missing again after the window starts a new wait: %s %v", waited, err)
	}
	if _, err := pool.Exec(`UPDATE capacity_waits SET last_at = now() - interval '11 minutes' WHERE wait_key = 'box-b'`); err != nil {
		t.Fatal(err)
	}
	if err := store.PruneWaits(ctx, DemandWindow); err != nil {
		t.Fatal(err)
	}
	var left string
	if err := pool.QueryRow(`SELECT string_agg(wait_key, ',') FROM capacity_waits`).Scan(&left); err != nil || left != "box-a" {
		t.Fatalf("prune drops only what has not missed within the window: %q %v", left, err)
	}
	if k1, k2 := startWaitKey(ClaimParams{TenantID: "t", Size: 2}), startWaitKey(ClaimParams{TenantID: "t", Size: 2, Name: "x"}); k1 == k2 || !strings.HasPrefix(k1, "start:") || k1 != startWaitKey(ClaimParams{TenantID: "t", Size: 2}) {
		t.Fatalf("start keys: %s %s", k1, k2)
	}
}

// A box with a fixed egress doesn't fit: if no host can do it, don't say every host is full, say a capable one is being started (worth waiting); if hosts from the current host AMI can't do it either,
// say plainly none is being started and retrying won't help (not a wait-and-retry error); only when capable hosts are all full say they're full and more are being started.
func TestNoCapacitySaysWhetherAnyHostCanDoItAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	h.svc.microVMOnly = true
	useEgress(h, newFakeAddresses(), "dev")
	tenant, _ := seedTenant(t, h.pool, "tenant-no-egress-host", PlanPro, 3401)
	planIP(t, h, tenant.TenantID)
	start := func(egress string) error {
		t.Helper()
		b, err := h.svc.Start(ctx, tenant, StartRequest{Egress: egress})
		if err == nil {
			t.Fatalf("no room for the box, yet it started: %+v", b)
		}
		return err
	}

	err := start(EgressDedicated)
	var we *StartWaitError
	if !errors.As(err, &we) || we.Kind != WaitFeature || we.Status != 503 ||
		!strings.Contains(we.Msg, "this box needs a host that can give it a dedicated egress IP (egress: dedicated). No running host can yet; one that can is being started. Try sandbox_start again in about 5 minutes") ||
		strings.Contains(we.Msg, "every host is full") {
		t.Fatalf("no host has egressProxy: %v", err)
	}
	var waiting int
	if err := h.pool.QueryRow(`SELECT count(*) FROM capacity_waits WHERE size = 1 AND features = '{egressProxy}'`).Scan(&waiting); err != nil || waiting != 1 {
		t.Fatalf("the waiting box is recorded with what it needs: %d %v", waiting, err)
	}

	h.sql(`UPDATE hosts SET ami_id = 'ami-cur' WHERE host_id = 'h1'`)
	h.svc.microvm.WithHostAMI("ami-cur")
	err = start(EgressDedicated)
	var ue *UserError
	if errors.As(err, &we) || !errors.As(err, &ue) || ue.Status != 503 ||
		!strings.Contains(ue.Msg, "No host can right now, and hosts started from the current host image cannot either, so none is being started; retrying will not help") ||
		!strings.Contains(ue.Msg, "No box was created by this call") {
		t.Fatalf("hosts from the current AMI cannot do it: want a plain 503 that says so, got %v", err)
	}

	f.mu.Lock()
	f.features["h1"] = []string{HostFeatureEgressProxy}
	f.hosts["h1"].full = true
	f.mu.Unlock()
	f.heartbeat(t, "h1", 0, 0, nil)
	err = start(EgressDedicated)
	if !errors.As(err, &we) || we.Kind != WaitCapacity || !strings.Contains(we.Msg, "Every host that can is full and more are being started") {
		t.Fatalf("the hosts that can do it are full: %v", err)
	}
	err = start("")
	if !errors.As(err, &we) || we.Kind != WaitCapacity || !strings.Contains(we.Msg, "every host is full and more is being started") {
		t.Fatalf("a box that needs nothing special: %v", err)
	}
}

// A frozen or archived box doesn't fit: the wake page's reason follows the hosts' state (waiting for a new capable host, demand just recorded, hosts can't do it and none is being started).
func TestWakeNoRoomSaysWhetherAnyHostCanDoItAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	setupParkHosts(t, h, "h1")
	frozen := &Box{ID: "boxegress01", Size: 1, Egress: EgressDedicated}
	wake := func(b *Box, features []string, state, verb string) *ThawWaitError {
		t.Helper()
		var we *ThawWaitError
		if err := h.svc.wakeNoRoom(ctx, b, features, state, verb); !errors.As(err, &we) || we.Status != 503 {
			t.Fatalf("want a 503 ThawWaitError: %v", err)
		}
		return we
	}

	we := wake(frozen, requiredHostFeatures(frozen.Egress), "frozen", "resume")
	if we.Reason != WakeNoRoom || !strings.Contains(we.Msg, "box boxegress01 is frozen and no host has room to resume it right now: this box needs a host that can give it a dedicated egress IP") ||
		!strings.Contains(we.Msg, "one that can is being started. Try again in about 5 minutes.") {
		t.Fatalf("no host has egressProxy: %s %s", we.Reason, we.Msg)
	}
	if err := h.store.InsertHost(ctx, "h2"); err != nil {
		t.Fatal(err)
	}
	if we := wake(frozen, requiredHostFeatures(frozen.Egress), "frozen", "resume"); we.Reason != WakeHostStarting {
		t.Fatalf("a new host has not reported yet: %s", we.Reason)
	}
	h.sql(`UPDATE hosts SET last_heartbeat_at = now() WHERE host_id = 'h2'`)
	if we := wake(frozen, requiredHostFeatures(frozen.Egress), "frozen", "resume"); we.Reason != WakeNoRoom {
		t.Fatalf("the new host reported without egressProxy: %s", we.Reason)
	}

	h.sql(`UPDATE hosts SET ami_id = 'ami-cur'`)
	h.svc.microvm.WithHostAMI("ami-cur")
	we = wake(frozen, requiredHostFeatures(frozen.Egress), "frozen", "resume")
	if we.Reason != WakeNoCapableHost || !strings.Contains(we.Msg, "box boxegress01 is frozen and no host can resume it right now") || !strings.Contains(we.Msg, "retrying will not help") {
		t.Fatalf("hosts from the current AMI cannot do it: %s %s", we.Reason, we.Msg)
	}
	archived := &Box{ID: "boxarchive1", Size: 1}
	we = wake(archived, coldHostFeatures(archived), "archived", "restore")
	if we.Reason != WakeNoCapableHost || !strings.Contains(we.Msg, "needs a host that can restore it from its archived copy") {
		t.Fatalf("hosts from the current AMI cannot restore archived boxes: %s %s", we.Reason, we.Msg)
	}
	// A box that needs nothing special from hosts: h2 is still booting, so it waits for that one
	we = wake(&Box{ID: "boxplain001", Size: 1}, nil, "frozen", "resume")
	if we.Reason != WakeHostStarting || we.Msg != "box boxplain001 is frozen and no host has room to resume it right now; more capacity is being started. Try again in about 5 minutes." {
		t.Fatalf("a box that needs nothing special: %s %s", we.Reason, we.Msg)
	}
}
