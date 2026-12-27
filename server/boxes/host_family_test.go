package boxes

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// A frozen snapshot can be restored on a host of the same family (same CPU) and a different size; not across families.
func TestSameHostFamily(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"microvm/r8id.4xlarge", "r8id.2xlarge", true},
		{"microvm/r8id.2xlarge", "r8id.2xlarge", true},
		{"r8id.4xlarge", "microvm/r8id.8xlarge", true},
		{"microvm/r8id.4xlarge", "m8i.2xlarge", false},
		{"microvm/r7id.4xlarge", "r8id.4xlarge", false},
		{"microvm/i7i.2xlarge", "i7ie.2xlarge", false},
		{"", "r8id.2xlarge", false},
		{"microvm/", "r8id.2xlarge", false},
	}
	for _, c := range cases {
		if got := sameHostFamily(c.a, c.b); got != c.want {
			t.Errorf("sameHostFamily(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// A current-generation host: started from HOST_AMI_ID and its instance family is in HOST_INSTANCE_TYPES; unknown if neither is set.
func TestCurrentHostNeedsTheAMIAndAHostPoolFamily(t *testing.T) {
	if CurrentHost("", nil) != nil {
		t.Fatal("nothing configured: no ordering")
	}
	cur := CurrentHost("ami-cur", []string{"i7i.2xlarge", "i7ie.2xlarge"})
	cases := []struct {
		h    Host
		want bool
	}{
		{Host{AMIID: "ami-cur", InstanceType: "i7i.2xlarge"}, true},
		{Host{AMIID: "ami-cur", InstanceType: "i7ie.2xlarge"}, true},
		{Host{AMIID: "ami-cur", InstanceType: "r8id.2xlarge"}, false},
		{Host{AMIID: "ami-old", InstanceType: "i7i.2xlarge"}, false},
		{Host{AMIID: "", InstanceType: "i7i.2xlarge"}, false},
	}
	for _, c := range cases {
		if got := cur(&c.h); got != c.want {
			t.Errorf("current(%+v) = %v, want %v", c.h, got, c.want)
		}
	}
	typesOnly := CurrentHost("", []string{"i7i.2xlarge"})
	if !typesOnly(&Host{InstanceType: "i7i.4xlarge"}) || typesOnly(&Host{InstanceType: "r8id.2xlarge"}) {
		t.Fatal("without HOST_AMI_ID only the family counts")
	}
}

// After an instance type change, new boxes go first to the type the host pool opens now; hosts of the old type are used only when the
// new ones are full, and are drained and removed first.
func TestNewBoxesPreferTheHostPoolFamilyAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "old", "new")
	f.mu.Lock()
	f.instanceTypes["new"] = "i7i.2xlarge"
	f.mu.Unlock()
	f.heartbeat(t, "old", 2, 0, nil) // fullest first: with no type set, old is used first
	f.heartbeat(t, "new", 0, 0, nil)
	tenant, _ := seedTenant(t, h.pool, "tenant-family-place", PlanPro, 3461)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || !strings.HasPrefix(b.PlacementRef, "old/") {
		t.Fatalf("without HOST_INSTANCE_TYPES the fullest host first: %+v %v", b, err)
	}
	h.svc.microvm.WithHostTypes([]string{"i7i.2xlarge"})
	b2, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || !strings.HasPrefix(b2.PlacementRef, "new/") {
		t.Fatalf("hosts of the family the pool starts first: %+v %v", b2, err)
	}
}

// After a host type change (r8id → i7i): a box frozen on the old type whose original host is full, with no same-family host that can
// take it and a host pool that does not open that type, gets a cold snapshot
// and cold-starts from its data disk on an i7i host without waiting 24 hours for archival. If the frozen type is in the same family
// as what the host pool opens, it still waits for a same-family host (503) and does not cold-start.
func TestFrozenBoxOfAnOldHostFamilyRestartsFromDiskAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, fe := coldHosts(t, h, "old", "new")
	oldPoll := coldMovePollEvery
	coldMovePollEvery = 10 * time.Millisecond
	t.Cleanup(func() { coldMovePollEvery = oldPoll })
	tenant, _ := seedTenant(t, h.pool, "tenant-family-cold", PlanPro, 3462)
	f.mu.Lock()
	f.hosts["new"].full = true
	f.mu.Unlock()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || !strings.HasPrefix(b.PlacementRef, "old/") {
		t.Fatalf("box should start on old: %+v %v", b, err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	// Original host (r8id) is full; only the i7i host has free slots
	f.mu.Lock()
	f.hosts["old"].full = true
	f.hosts["new"].full = false
	f.instanceTypes["new"] = "i7i.2xlarge"
	f.mu.Unlock()
	f.heartbeat(t, "new", 0, 0, nil)

	h.svc.microvm.WithHostTypes([]string{"r8id.2xlarge"})
	frozen, _ := h.store.Get(ctx, b.ID)
	var we *ThawWaitError
	if err := h.svc.Wake(ctx, frozen); !errors.As(err, &we) {
		t.Fatalf("the pool still starts r8id: wait for an r8id host: %v", err)
	}
	if n := f.called("old POST /v1/boxes/" + b.ID + "/coldsnap"); n != 0 {
		t.Fatalf("no cold snapshot while the pool starts the same family: %v", f.calls)
	}

	h.svc.microvm.WithHostTypes([]string{"i7i.2xlarge", "r8id.2xlarge"})
	frozen, _ = h.store.Get(ctx, b.ID)
	if frozen.Status != StatusFrozen || frozen.ParkedURI == "" {
		t.Fatalf("still frozen with its export: %s parked=%q", frozen.Status, frozen.ParkedURI)
	}
	if err := h.svc.Wake(ctx, frozen); err != nil {
		t.Fatalf("restart from its disk on the i7i host: %v (calls %v)", err, f.calls)
	}
	moved, _ := h.store.Get(ctx, b.ID)
	if moved.Status != StatusReady || !strings.HasPrefix(moved.PlacementRef, "new/") || moved.ColdURI != "" || moved.ParkedURI != "" {
		t.Fatalf("after the move: status=%s ref=%s cold=%q parked=%q", moved.Status, moved.PlacementRef, moved.ColdURI, moved.ParkedURI)
	}
	if f.called("new POST /v1/boxes/"+b.ID+"/thaw") != 0 || f.called("old POST /v1/boxes/"+b.ID+"/coldsnap") != 2 {
		t.Fatalf("the old host takes the cold snapshot, the i7i host cold boots it, nobody resumes the memory snapshot: %v", f.calls)
	}
	if len(fe.deletedPrefixes()) == 0 || !strings.HasPrefix(fe.deletedPrefixes()[0], "frozen/"+b.ID+"/") {
		t.Fatalf("the hot export is dropped: %v", fe.deletedPrefixes())
	}
}
