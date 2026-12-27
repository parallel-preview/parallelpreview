package boxes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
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
	first, err := h.svc.EnsureEgressResource(ctx, owner.TenantID, "default", "")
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
	if _, err = h.store.HoldEgressIP(ctx, second.AllocationID, time.Now().Add(-time.Minute), true); err != nil {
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

// POST /v1/egress-ips gives only the plan's one (default) and ones already bought; naming another is 404 with nothing assigned, writing managed yourself does nothing, whoever's token it is.
func TestAccountAPIOnlyGivesItsOwnFixedIP(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	egressHostsWithGateway(t, h, "h1")
	owner, key := seedTenant(t, h.pool, "own-fixed-ip-rest", PlanPro, 9393)
	fromOperator := "operator-for-the-member"
	testKeys[fromOperator] = Principal{TenantID: owner.TenantID, Plan: PlanPro, Employee: true, FixedIP: true}
	ask := func(key, body string) (int, EgressIPView) {
		t.Helper()
		code, raw := h.call(h.rest, "POST", "/v1/egress-ips", key, []byte(body), nil)
		var out struct {
			EgressIP EgressIPView `json:"egressIp"`
		}
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("%d %s: %v", code, raw, err)
		}
		return code, out.EgressIP
	}
	for who, k := range map[string]string{"the account's own key": key, "the operator for the member": fromOperator} {
		if code, _ := ask(k, `{"id":"extra","region":"ap-northeast-1","managed":true}`); code != 404 {
			t.Fatalf("%s: a fixed IP the account did not buy: %d, want 404", who, code)
		}
	}
	if e, err := h.svc.TenantEgressResource(ctx, owner.TenantID, "extra"); err != nil || e != nil {
		t.Fatalf("nothing may be allocated: %+v %v", e, err)
	}
	code, own := ask(fromOperator, `{"id":"default","region":"ap-northeast-1","managed":true}`)
	if code != 200 || own.Region != "ap-northeast-1" || own.PublicIP == "" {
		t.Fatalf("the account's own IP: %d %+v", code, own)
	}
	if e, err := h.svc.TenantEgressResource(ctx, owner.TenantID, "default"); err != nil || e == nil || e.Managed {
		t.Fatalf("an account cannot mark its own IP as bought: %+v %v", e, err)
	}
	bought, err := h.svc.ProvisionEgressResource(ctx, owner.TenantID, "extra", "", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if code, got := ask(key, `{"id":"extra"}`); code != 200 || got.PublicIP != bought.PublicIP {
		t.Fatalf("a bought IP keeps its address: %d %+v, want %s", code, got, bought.PublicIP)
	}
}

// The plan's fixed IP is assigned only to a request whose plan the operator's backend checked (Principal.FixedIP), through POST /v1/egress-ips. While the account has none, the person's own sign-in,
// their API key and an employee's usual token are refused whichever way they go (the answer says how one comes), and none is assigned; once it has one, the same sign-ins all use it.
func TestOnlyTheOperatorGetsTheAccountItsFixedIP(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, addrs := egressHostsWithGateway(t, h, "h1")
	f.mu.Lock()
	f.features["h1"] = []string{HostFeatureEgressProxy}
	f.mu.Unlock()
	f.heartbeat(t, "h1", 0, 0, nil)
	owner, key := seedTenant(t, h.pool, "who-gets-a-fixed-ip", PlanPro, 9399)
	login, employee, checked := "the-person-signed-in", "cubelv-employee", "cubelv-after-the-plan-check"
	testKeys[login] = Principal{TenantID: owner.TenantID, Plan: PlanPro}
	testKeys[employee] = Principal{TenantID: owner.TenantID, Plan: PlanPro, Employee: true}
	testKeys[checked] = Principal{TenantID: owner.TenantID, Plan: PlanPro, Employee: true, FixedIP: true}
	b, err := h.svc.Start(ctx, owner, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	type way struct{ method, path, body string }
	allocates := way{"POST", "/v1/egress-ips", `{"id":"default","region":"ap-northeast-1"}`}
	ways := []way{
		{"POST", "/v1/egress-ip", ``},
		{"POST", "/v1/egress-ip/proxy", `{}`},
		{"PUT", "/v1/boxes/" + b.ID + "/egress", `{"mode":"dedicated"}`},
		{"POST", "/v1/boxes", `{"goal":"leaves from a fixed IP","egress":"dedicated"}`},
	}
	refused := func(k string, w way) {
		t.Helper()
		if code, body := h.call(h.rest, w.method, w.path, k, []byte(w.body), nil); code != http.StatusForbidden || !strings.Contains(body, FixedIPWording.HowToGet) {
			t.Errorf("%s: %s %s %s: %d %s, want 403 saying where one comes from", k, w.method, w.path, w.body, code, body)
		}
	}
	for _, k := range []string{login, key, employee} {
		for _, w := range append(ways, allocates, way{"POST", "/v1/egress-ips", `{"id":"default","managed":true}`}) {
			refused(k, w)
		}
	}
	for _, w := range ways {
		refused(checked, w)
	}
	for _, k := range []string{login, key, employee, checked} {
		if code, body := h.call(h.rest, "POST", "/v1/egress-ips", k, []byte(`{"id":"second","managed":true}`), nil); code != http.StatusNotFound {
			t.Errorf("%s: one nobody bought: %d %s, want 404", k, code, body)
		}
	}
	if addrs.count("allocate") != 0 {
		t.Fatalf("none of them allocated an address: %v", addrs.calls)
	}
	if code, body := h.call(h.rest, allocates.method, allocates.path, checked, []byte(allocates.body), nil); code != http.StatusOK || addrs.count("allocate") != 1 {
		t.Fatalf("the operator gets it for the account: %d %s %v", code, body, addrs.calls)
	}
	for _, k := range []string{login, key, employee, checked} {
		for _, w := range append(ways, allocates) {
			if code, body := h.call(h.rest, w.method, w.path, k, []byte(w.body), nil); code/100 != 2 {
				t.Errorf("%s: %s %s %s once the account has one: %d %s", k, w.method, w.path, w.body, code, body)
			}
		}
	}
	if e, err := h.store.ActiveEgressIP(ctx, owner.TenantID); err != nil || e.Managed || e.GatewayID == "" || addrs.count("allocate") != 1 {
		t.Fatalf("they all use the one the account has, and nobody marks it as bought: %+v %v %v", e, err, addrs.calls)
	}
}

// Starting a box or PUT egress naming a fixed IP the account does not have is 404: no new one, and default is not assigned on the side either; once bought it can move over.
func TestBoxesOnlyUseFixedIPsTheAccountHas(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, addrs := egressHostsWithGateway(t, h, "h1")
	f.mu.Lock()
	f.features["h1"] = []string{HostFeatureEgressProxy}
	f.mu.Unlock()
	f.heartbeat(t, "h1", 0, 0, nil)
	owner, key := seedTenant(t, h.pool, "own-fixed-ip", PlanPro, 9395)

	var ue *UserError
	if _, err := h.svc.Start(ctx, owner, StartRequest{Egress: "dedicated", EgressID: "mine"}); !errors.As(err, &ue) || ue.Status != http.StatusNotFound {
		t.Fatalf("starting with a fixed IP the account does not have: %v", err)
	}
	b, err := h.svc.Start(ctx, owner, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := h.call(h.rest, "PUT", "/v1/boxes/"+b.ID+"/egress", key, []byte(`{"mode":"dedicated","egressId":"mine"}`), nil); code != http.StatusNotFound {
		t.Fatalf("switching to a fixed IP the account does not have: %d %s", code, body)
	}
	if addrs.count("allocate") != 0 {
		t.Fatalf("nothing is allocated for any of them: %v", addrs.calls)
	}

	// once the account has one (bought) it can move over, and only that one was assigned
	if _, err := h.svc.ProvisionEgressResource(ctx, owner.TenantID, "mine", "", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if code, body := h.call(h.rest, "PUT", "/v1/boxes/"+b.ID+"/egress", key, []byte(`{"mode":"dedicated","egressId":"mine"}`), nil); code != http.StatusOK {
		t.Fatalf("switching to the bought fixed IP: %d %s", code, body)
	}
	bought, err := h.svc.TenantEgressResource(ctx, owner.TenantID, "mine")
	if err != nil || bought == nil {
		t.Fatalf("the bought IP: %+v %v", bought, err)
	}
	// not named, or naming one it does not have: nothing else stands in, the answer lists what the account has, and the log says who wanted which one
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	for body, code := range map[string]int{`{"mode":"dedicated"}`: http.StatusForbidden, `{"mode":"dedicated","egressId":"other"}`: http.StatusNotFound} {
		if got, said := h.call(h.rest, "PUT", "/v1/boxes/"+b.ID+"/egress", key, []byte(body), nil); got != code || !strings.Contains(said, "mine") {
			t.Fatalf("%s with only a bought IP: %d %s, want %d naming the ones it has", body, got, said, code)
		}
	}
	for _, id := range []string{"default", "other"} {
		if line := fmt.Sprintf("tenant %s gets no fixed IP %q", owner.TenantID, id); !strings.Contains(logs.String(), line) {
			t.Fatalf("the log does not say %s: %s", line, logs.String())
		}
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.EgressID != "mine" || cur.EgressAllocationID != bought.AllocationID || addrs.count("allocate") != 1 {
		t.Fatalf("the box leaves from the bought IP and nothing else was allocated: %+v %v", cur, addrs.calls)
	}
}

// POST /internal/egress-ips: the operator assigns a member a fixed IP they bought, recorded as bought and usable until its paid-up date; calling again is the same address and only changes until when.
func TestProvisionBoughtEgressIPInternalAPI(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	addrs := newFakeAddresses()
	useEgress(h, addrs, "dev")
	owner, _ := seedTenant(t, h.pool, "bought-fixed-ip", PlanPro, 9396)
	h.sql(`INSERT INTO member_bindings (member_id, tenant_id) VALUES ('dev:member-buyer', $1)`, owner.TenantID)
	hdr := map[string]string{"X-Internal-Token": "internal-token"}
	at := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339) }
	provision := func(member, id, until string, hdr map[string]string) (int, string) {
		return h.call(h.internal, "POST", "/internal/egress-ips", "", []byte(`{"memberId":"`+member+`","resourceId":"`+id+`","region":"ap-northeast-1","until":"`+until+`"}`), hdr)
	}
	for name, c := range map[string]struct {
		member, id, until string
		hdr               map[string]string
		want              int
	}{
		"no internal token":         {"dev:member-buyer", "extra", at(time.Hour), nil, 401},
		"the account's own one":     {"dev:member-buyer", "default", at(time.Hour), hdr, 400},
		"no id":                     {"dev:member-buyer", "", at(time.Hour), hdr, 400},
		"bad id":                    {"dev:member-buyer", "Not An Id", at(time.Hour), hdr, 400},
		"already over":              {"dev:member-buyer", "extra", at(-time.Hour), hdr, 400},
		"too far ahead":             {"dev:member-buyer", "extra", at(401 * 24 * time.Hour), hdr, 400},
		"member without an account": {"nobody", "extra", at(time.Hour), hdr, 404},
	} {
		if code, body := provision(c.member, c.id, c.until, c.hdr); code != c.want {
			t.Fatalf("%s: %d %s, want %d", name, code, body, c.want)
		}
	}
	if code, body := h.call(h.internal, "POST", "/internal/egress-ips", "", []byte(`{"tenantId":"`+owner.TenantID+`","resourceId":"extra","until":"`+at(time.Hour)+`"}`), hdr); code != 400 {
		t.Fatalf("bought ones go to a linked member: %d %s", code, body)
	}
	if addrs.count("allocate") != 0 {
		t.Fatalf("a refused call allocates nothing: %v", addrs.calls)
	}

	first := at(time.Hour)
	code, body := provision("dev:member-buyer", "extra", first, hdr)
	if code != 200 || !strings.Contains(body, `"holdUntil":"`+first+`"`) || !strings.Contains(body, owner.TenantID) {
		t.Fatalf("provision: %d %s", code, body)
	}
	e, err := h.svc.TenantEgressResource(ctx, owner.TenantID, "extra")
	if err != nil || e == nil || !e.Managed || e.HoldUntil == nil || e.GatewayID != "gw-1" || !strings.Contains(body, e.PublicIP) {
		t.Fatalf("recorded as bought and on the gateway: %+v %v", e, err)
	}
	next := at(48 * time.Hour)
	if code, body := provision("dev:member-buyer", "extra", next, hdr); code != 200 || !strings.Contains(body, `"holdUntil":"`+next+`"`) || !strings.Contains(body, e.PublicIP) || addrs.count("allocate") != 1 {
		t.Fatalf("paying on keeps the address and only moves the end: %d %s %v", code, body, addrs.calls)
	}
	if own, _ := h.store.ActiveEgressIP(ctx, owner.TenantID); own != nil {
		t.Fatalf("buying one does not allocate the account's own: %+v", own)
	}

	// a deleted account: not found, and nothing is assigned or kept for it any more
	for _, col := range []string{"deleted_at"} {
		h.sql(`UPDATE tenants SET `+col+` = now() WHERE id = $1`, owner.TenantID)
		if code, body := provision("dev:member-buyer", "another", at(time.Hour), hdr); code != 404 {
			t.Errorf("%s: allocate for the account: %d %s, want 404", col, code, body)
		}
		if code, body := h.call(h.internal, "POST", "/internal/egress-ips/hold", "", []byte(`{"memberId":"dev:member-buyer","resourceId":"extra","until":"`+at(72*time.Hour)+`"}`), hdr); code != 404 {
			t.Errorf("%s: hold for the account: %d %s, want 404", col, code, body)
		}
		h.sql(`UPDATE tenants SET `+col+` = NULL WHERE id = $1`, owner.TenantID)
	}
	if addrs.count("allocate") != 1 {
		t.Fatalf("nothing is allocated for a deleted account: %v", addrs.calls)
	}
}

// a freshly assigned address cannot be recorded as in use (given back as it was assigned): asks to try again and gives that address back; asking again gets one.
func TestEgressIPGivenBackWhileItIsAllocated(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	addrs := newFakeAddresses()
	useEgress(h, addrs, "dev")
	owner, _ := seedTenant(t, h.pool, "given-back-while-allocated", PlanPro, 9397)
	h.sql(`INSERT INTO egress_ips (allocation_id, tenant_id, public_ip, resource_id, region, released_at) VALUES ('eipalloc-1', $1, '198.51.100.1', 'default', 'ap-northeast-1', now())`, owner.TenantID)
	var ue *UserError
	if e, err := h.svc.EnsureEgressResource(ctx, owner.TenantID, "default", ""); !errors.As(err, &ue) || ue.Status != 503 {
		t.Fatalf("no address to hand out: %+v %v, want 503 try again", e, err)
	}
	if addrs.count("allocate") != 1 || addrs.count("release") != 1 {
		t.Fatalf("the address nobody recorded goes back: %v", addrs.calls)
	}
	e, err := h.svc.EnsureEgressResource(ctx, owner.TenantID, "default", "")
	if err != nil || e.AllocationID != "eipalloc-2" {
		t.Fatalf("trying again: %+v %v %v", e, err, addrs.calls)
	}
}

// A box moves to another fixed IP or back to the shared egress: the one it used counts as idle only from the moment it moved.
func TestIdleTimeOfAFixedIPStartsWhenABoxLeavesIt(t *testing.T) {
	for name, to := range map[string]struct{ mode, id string }{
		"to the bought one": {EgressDedicated, "extra"},
		"to shared":         {"shared", "default"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			f, addrs := egressHostsWithGateway(t, h, "h1")
			h.svc.egressIdleRelease = 24 * time.Hour
			f.mu.Lock()
			f.features["h1"] = []string{HostFeatureEgressProxy}
			f.mu.Unlock()
			f.heartbeat(t, "h1", 0, 0, nil)
			owner, _ := seedTenant(t, h.pool, "leaves-its-fixed-ip", PlanPro, 9398)
			planIP(t, h, owner.TenantID)
			if _, err := h.svc.ProvisionEgressResource(ctx, owner.TenantID, "extra", "", time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			b, err := h.svc.Start(ctx, owner, StartRequest{Egress: "dedicated"})
			if err != nil {
				t.Fatal(err)
			}
			own := b.EgressAllocationID
			h.sql(`UPDATE egress_ips SET last_used_at = now() - interval '25 hours' WHERE allocation_id = $1`, own)
			if _, err := h.svc.SetBoxEgressResource(ctx, b, to.mode, to.id); err != nil {
				t.Fatal(err)
			}
			h.svc.SweepEgress(ctx)
			if e, err := h.store.EgressIPByAllocation(ctx, own); err != nil || e.ReleasedAt != nil {
				t.Fatalf("a day has not passed since the box left it: %+v %v", e, err)
			}
			h.sql(`UPDATE egress_ips SET last_used_at = now() - interval '25 hours' WHERE allocation_id = $1`, own)
			h.svc.SweepEgress(ctx)
			if e, err := h.store.EgressIPByAllocation(ctx, own); err != nil || e.ReleasedAt == nil || addrs.count("release") != 1 {
				t.Fatalf("a day later it goes back, the bought one stays: %+v %v %v", e, err, addrs.calls)
			}
		})
	}
}
