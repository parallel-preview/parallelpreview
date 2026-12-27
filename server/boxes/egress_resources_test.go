package boxes

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"
	"time"
)

func TestMemberCanSelectAndShareDifferentFixedIPResources(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := egressHostsWithGateway(t, h, "h1")
	f.mu.Lock()
	f.features["h1"] = []string{HostFeatureEgressProxy}
	f.mu.Unlock()
	f.heartbeat(t, "h1", 0, 0, nil)
	owner, _ := seedTenant(t, h.pool, "multi-ip-owner", PlanPro, 9301)
	first, err := h.svc.EnsureEgressIP(ctx, owner.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := h.svc.EnsureEgressResource(ctx, owner.TenantID, "second", "")
	if err != nil {
		t.Fatal(err)
	}
	again, err := h.svc.EnsureEgressResource(ctx, owner.TenantID, "second", "")
	if err != nil || again.AllocationID != second.AllocationID {
		t.Fatalf("retry must preserve allocation: %+v %v", again, err)
	}
	if first.PublicIP == second.PublicIP {
		t.Fatal("independent resources must have different addresses")
	}
	one, err := h.svc.EgressProxyForResource(ctx, owner.TenantID, "default", false)
	if err != nil {
		t.Fatal(err)
	}
	two, err := h.svc.EgressProxyForResource(ctx, owner.TenantID, "second", false)
	if err != nil {
		t.Fatal(err)
	}
	u1, _ := url.Parse(one.ProxyURL)
	u2, _ := url.Parse(two.ProxyURL)
	if u1.User.Username() == u2.User.Username() {
		t.Fatal("gateway routing must distinguish two resources owned by the same tenant")
	}
	accounts, err := h.svc.GatewaySync(ctx, "gw-1", nil)
	if err != nil || len(accounts) != 2 {
		t.Fatalf("gateway sees both resources: %+v %v", accounts, err)
	}
	if e, err := h.svc.TenantEgressResource(ctx, "other-member", "second"); err != nil || e != nil {
		t.Fatalf("resource access is tenant-scoped: %+v %v", e, err)
	}
	b, err := h.svc.Start(ctx, owner, StartRequest{Egress: "dedicated", EgressID: "second"})
	if err != nil {
		t.Fatal(err)
	}
	saved, err := h.store.Get(ctx, b.ID)
	if err != nil || (saved.EgressID != "second" || saved.EgressAllocationID != second.AllocationID) {
		t.Fatalf("selection must be durable: %+v %v", saved, err)
	}
	if view := h.svc.EgressStatus(ctx, saved); view.PublicIP != second.PublicIP {
		t.Fatalf("box must use the selected IP: %+v", view)
	}
	if err = h.store.HoldEgressIP(ctx, second.AllocationID, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err = h.pool.Exec(`UPDATE egress_ips SET managed=true WHERE allocation_id=$1`, second.AllocationID); err != nil {
		t.Fatal(err)
	}
	if _, err = h.svc.EgressProxyForAllocation(ctx, "another-owner", second.AllocationID, false); err == nil {
		t.Fatal("a pinned allocation must still be owned by its tenant")
	}
	if _, err = h.svc.EgressProxyForResource(ctx, owner.TenantID, "second", false); err == nil {
		t.Fatal("expired managed resources must not fall back to another IP")
	}
	accounts, err = h.svc.GatewaySync(ctx, "gw-1", nil)
	if err != nil || len(accounts) != 1 || accounts[0].PublicIP != first.PublicIP {
		t.Fatalf("expiration removes only the selected route: %+v %v", accounts, err)
	}
}

func TestManagedEgressResourceRESTPersistsRetentionAndRegion(t *testing.T) {
	h := newHarness(t)
	egressHostsWithGateway(t, h, "h1")
	owner, key := seedTenant(t, h.pool, "managed-resource-rest", PlanPro, 9393)
	code, raw := h.call(h.rest, "POST", "/v1/egress-ips", key, []byte(`{"id":"extra","region":"ap-northeast-1","managed":true}`), nil)
	if code != 200 {
		t.Fatalf("managed resource creation: %d %s", code, raw)
	}
	var out struct {
		EgressIP EgressIPView `json:"egressIp"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	if out.EgressIP.Region != "ap-northeast-1" {
		t.Fatalf("actual region missing: %+v", out.EgressIP)
	}
	stored, err := h.svc.TenantEgressResource(context.Background(), owner.TenantID, "extra")
	if err != nil || stored == nil || !stored.Managed {
		t.Fatalf("retention not persisted: %+v %v", stored, err)
	}
}
