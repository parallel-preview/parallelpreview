package boxes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// egress_gateway_test.go — fixed egress IPs attached to egress gateways (migration 121), run against a real Postgres, fake
// boxd, fake hostd and a fake EC2 address API (skipped when TEST_POSTGRES_URI is unset; never calls real AWS).
//   - Once allocated, the IP is attached to a private IP on the gateway ENI (no inbound for the account) and does not move
//     with boxes; several dedicated boxes of one account use it at the same time.
//   - hostd gets a proxyUrl (account id + egress credentials) and the gateway's in-VPC address; a cross-host thaw PUTs it
//     again without re-associating the IP.
//   - POST /v1/egress-ip/proxy returns the same credentials, rotate replaces them; gateway sync gets the hashes and reports
//     usage; after DELETE the gateway no longer gets them.
//   - hold: not reclaimed during the hold; IPs bound to hosts by the legacy path are moved to the gateway by the reaper;
//     associations lost on the AWS side are restored.

func egressHostsWithGateway(t *testing.T, h *harness, ids ...string) (*parkHostd, *fakeAddresses) {
	t.Helper()
	f := setupParkHosts(t, h, ids...)
	addrs := newFakeAddresses()
	useEgress(h, addrs, "dev")
	return f, addrs
}

func proxyOf(t *testing.T, h *harness, key string, body string) (int, EgressProxy) {
	t.Helper()
	code, raw := h.call(h.rest, "POST", "/v1/egress-ip/proxy", key, []byte(body), nil)
	var p EgressProxy
	_ = json.Unmarshal([]byte(raw), &p)
	return code, p
}

func gatewaySync(t *testing.T, h *harness, gateway, token, body string) (int, []GatewayAccount) {
	t.Helper()
	code, raw := h.call(h.internal, "POST", "/v1/internal/egress-gateways/"+gateway+"/sync", token, []byte(body), nil)
	var out struct {
		Accounts []GatewayAccount `json:"accounts"`
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return code, out.Accounts
}

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestDedicatedEgressGoesThroughTheGateway(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, addrs := egressHostsWithGateway(t, h, "h0", "h1", "h2")
	f.mu.Lock()
	f.features["h1"] = []string{HostFeatureEgressProxy}
	f.features["h2"] = []string{HostFeatureEgressProxy}
	f.mu.Unlock()
	for _, id := range []string{"h0", "h1", "h2"} {
		f.heartbeat(t, id, 0, 0, nil)
	}
	tenant, key := seedTenant(t, h.pool, "tenant-egress-gw", PlanPro, 4301)

	if _, err := h.svc.Start(ctx, tenant, StartRequest{Egress: "fixed"}); err == nil {
		t.Fatal("unknown egress mode must be refused")
	}
	planIP(t, h, tenant.TenantID)
	b1, err := h.svc.Start(ctx, tenant, StartRequest{Egress: "dedicated"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(b1.PlacementRef, "h1/") {
		t.Fatalf("a dedicated box goes only to a host with egressProxy: %s", b1.PlacementRef)
	}
	e, _ := h.store.ActiveEgressIP(ctx, tenant.TenantID)
	if e.GatewayID != "gw-1" || e.PrivateIP == "" || e.PrivateIP == "10.61.5.10" || e.AssociationID == "" || e.ProxyGeneration != 1 {
		t.Fatalf("the IP is on the gateway (not on its entry address) with a credential: %+v", e)
	}
	if a := addrs.addr(e.AllocationID); a.eni != e.ENIID || a.privateIP != e.PrivateIP || a.tags[TagTenant] != tenant.TenantID {
		t.Fatalf("EIP must point at the gateway address: %+v", a)
	}
	f.mu.Lock()
	proxy1, addr1 := f.egress["h1/"+b1.ID], f.egressAddr["h1/"+b1.ID]
	f.mu.Unlock()
	u, err := url.Parse(proxy1)
	if err != nil || u.User.Username() != tenant.TenantID || u.Host != "egress.test.example:443" || addr1 != "10.61.5.10:443" {
		t.Fatalf("hostd gets the gateway proxy url and the gateway's VPC address: %q %q", proxy1, addr1)
	}
	if v := h.svc.EgressStatus(ctx, b1); v.Mode != "dedicated" || v.PublicIP != e.PublicIP || v.Pending {
		t.Fatalf("status: %+v", v)
	}

	// A second dedicated box at the same time: same IP, same credentials, no reallocation, no re-association
	b2, err := h.svc.Start(ctx, tenant, StartRequest{Egress: "dedicated"})
	if err != nil {
		t.Fatalf("a second dedicated box at the same time: %v", err)
	}
	host2, _, _ := strings.Cut(b2.PlacementRef, "/")
	f.mu.Lock()
	proxy2 := f.egress[host2+"/"+b2.ID]
	f.mu.Unlock()
	if proxy2 != proxy1 || addrs.count("allocate") != 1 || addrs.count("associate") != 1 {
		t.Fatalf("both boxes exit from the same IP: %q vs %q, calls %v", proxy2, proxy1, addrs.calls)
	}

	// Freeze while h1 is full: thawed on h2, hostd attaches it as before, the IP stays put
	if err := h.svc.Freeze(ctx, b1); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.hosts["h1"].full = true
	f.mu.Unlock()
	frozen, _ := h.store.Get(ctx, b1.ID)
	if err := h.svc.Wake(ctx, frozen); err != nil {
		t.Fatalf("wake: %v", err)
	}
	moved, _ := h.store.Get(ctx, b1.ID)
	if !strings.HasPrefix(moved.PlacementRef, "h2/") {
		t.Fatalf("moved to %s", moved.PlacementRef)
	}
	f.mu.Lock()
	onH2 := f.egress["h2/"+b1.ID]
	f.mu.Unlock()
	if onH2 != proxy1 || addrs.count("associate") != 1 || addrs.count("disassociate") != 0 {
		t.Fatalf("on h2 the box gets the same proxy and the IP stays on the gateway: %q %v", onH2, addrs.calls)
	}
	if v := h.svc.EgressStatus(ctx, moved); v.Pending {
		t.Fatalf("connected after the move: %+v", v)
	}

	// A dedicated box has not ended: the IP must not be released
	if code, _ := h.call(h.rest, "DELETE", "/v1/egress-ip", key, nil, nil); code != 409 {
		t.Fatalf("release while dedicated boxes are alive: %d", code)
	}
	// b2 switches back to shared egress: hostd removes it
	code, body := h.call(h.rest, "PUT", "/v1/boxes/"+b2.ID+"/egress", key, []byte(`{"mode":"shared"}`), nil)
	if code != 200 || !strings.Contains(body, `"mode":"shared"`) {
		t.Fatalf("switch to shared: %d %s", code, body)
	}
	f.mu.Lock()
	_, still := f.egress[host2+"/"+b2.ID]
	f.mu.Unlock()
	if still {
		t.Fatal("hostd must drop the dedicated egress of a box switched to shared")
	}
	for _, b := range []*Box{moved, b2} {
		cur, _ := h.store.Get(ctx, b.ID)
		if err := h.svc.Stop(ctx, cur, "test"); err != nil {
			t.Fatal(err)
		}
	}
	if code, body := h.call(h.rest, "DELETE", "/v1/egress-ip", key, nil, nil); code != 200 {
		t.Fatalf("release: %d %s", code, body)
	}
	if addrs.count("release") != 1 || addrs.count("disassociate") != 1 {
		t.Fatalf("released: the address leaves the gateway and goes back to AWS: %v", addrs.calls)
	}
	if code, body := h.call(h.rest, "GET", "/v1/egress-ip", key, nil, nil); code != 200 || !strings.Contains(body, `"egressIp":null`) {
		t.Fatalf("after release: %d %s", code, body)
	}
}

// Rotating egress credentials: awake dedicated boxes get the new set immediately (the old set stops working at the gateway's
// next sync; without the swap these boxes would lose all outbound traffic).
func TestRotateGivesRunningDedicatedBoxesTheNewCredential(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, _ := egressHostsWithGateway(t, h, "h1", "h2")
	f.mu.Lock()
	f.features["h1"] = []string{HostFeatureEgressProxy}
	f.features["h2"] = []string{HostFeatureEgressProxy}
	f.mu.Unlock()
	for _, id := range []string{"h1", "h2"} {
		f.heartbeat(t, id, 0, 0, nil)
	}
	tenant, key := seedTenant(t, h.pool, "tenant-egress-rotate", PlanPro, 4302)
	planIP(t, h, tenant.TenantID)
	var boxes []*Box
	for range 2 {
		b, err := h.svc.Start(ctx, tenant, StartRequest{Egress: "dedicated"})
		if err != nil {
			t.Fatal(err)
		}
		boxes = append(boxes, b)
	}
	hostdURL := func(b *Box) string {
		host, _, _ := strings.Cut(b.PlacementRef, "/")
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.egress[host+"/"+b.ID]
	}
	before := hostdURL(boxes[0])
	code, rotated := proxyOf(t, h, key, `{"rotate":true}`)
	if code != 200 || rotated.ProxyURL == before {
		t.Fatalf("rotate: %d %q (was %q)", code, rotated.ProxyURL, before)
	}
	for _, b := range boxes {
		if got := hostdURL(b); got != rotated.ProxyURL {
			t.Fatalf("box %s keeps the old credential after rotate: hostd has %q, want %q", b.ID, got, rotated.ProxyURL)
		}
	}
	for _, b := range boxes {
		cur, _ := h.store.Get(ctx, b.ID)
		if err := h.svc.Stop(ctx, cur, "test"); err != nil {
			t.Fatal(err)
		}
	}
}

// EC2 boxes cannot use the gateway: dedicated neither claims EC2 standby boxes nor cold-starts EC2.
func TestDedicatedEgressNeverUsesAnEC2Box(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	addrs := newFakeAddresses()
	useEgress(h, addrs, "dev")
	tenant, _ := seedTenant(t, h.pool, "tenant-egress-ec2", PlanPro, 4302)
	planIP(t, h, tenant.TenantID)
	spare := h.spare()
	if _, err := h.svc.Start(ctx, tenant, StartRequest{Egress: "dedicated"}); err == nil {
		t.Fatal("a dedicated box with no microVM host must not start")
	}
	if b, _ := h.store.Get(ctx, spare.ID); b.Status != StatusSpare {
		t.Fatalf("the EC2 spare is not claimed for a dedicated box: %s", b.Status)
	}
}

func TestEgressProxyCredentialAndGatewaySync(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	addrs := newFakeAddresses()
	useEgress(h, addrs, "dev")
	tenant, key := seedTenant(t, h.pool, "tenant-egress-proxy", PlanPro, 4303)

	planIP(t, h, tenant.TenantID)
	code, p := proxyOf(t, h, key, "")
	if code != 200 || p.PublicIP == "" {
		t.Fatalf("proxy: %d %+v", code, p)
	}
	u, err := url.Parse(p.ProxyURL)
	pass, _ := u.User.Password()
	if err != nil || u.Scheme != "https" || u.User.Username() != tenant.TenantID || len(pass) < 40 || u.Host != "egress.test.example:443" {
		t.Fatalf("proxyUrl: %q", p.ProxyURL)
	}
	if code, again := proxyOf(t, h, key, `{}`); code != 200 || again.ProxyURL != p.ProxyURL {
		t.Fatalf("calling again returns the same credential: %d %q", code, again.ProxyURL)
	}
	if code, _ := proxyOf(t, h, key, `{"rotate":"yes"}`); code != 400 {
		t.Fatalf("bad body: %d", code)
	}
	e, _ := h.store.ActiveEgressIP(ctx, tenant.TenantID)

	// Gateway sync: wrong token is 401; this gateway gets the account's private IP and credential hash; other gateways do not
	if code, _ := gatewaySync(t, h, "gw-1", "wrong", `{"usage":[]}`); code != 401 {
		t.Fatalf("bad gateway token: %d", code)
	}
	code, accs := gatewaySync(t, h, "gw-1", "gw-token", `{"usage":[]}`)
	if code != 200 || len(accs) != 1 || accs[0].TenantID != tenant.TenantID || accs[0].PrivateIP != e.PrivateIP ||
		accs[0].PublicIP != p.PublicIP || accs[0].CredentialSHA256 != sha(pass) {
		t.Fatalf("gateway accounts: %d %+v", code, accs)
	}
	if _, other := gatewaySync(t, h, "gw-2", "gw-token", `{}`); len(other) != 0 {
		t.Fatalf("another gateway gets no account: %+v", other)
	}

	// rotate: a new set, and the hash the gateway gets changes with it
	code, rotated := proxyOf(t, h, key, `{"rotate":true}`)
	ru, _ := url.Parse(rotated.ProxyURL)
	newPass, _ := ru.User.Password()
	if code != 200 || newPass == pass || rotated.PublicIP != p.PublicIP {
		t.Fatalf("rotate: %d %q", code, rotated.ProxyURL)
	}
	if _, accs := gatewaySync(t, h, "gw-1", "gw-token", `{}`); len(accs) != 1 || accs[0].CredentialSHA256 != sha(newPass) {
		t.Fatalf("after rotate the gateway gets the new hash: %+v", accs)
	}

	// The gateway reports usage: last_used_at advances
	h.sql(`UPDATE egress_ips SET last_used_at = now() - interval '40 days' WHERE allocation_id = $1`, e.AllocationID)
	usage := `{"usage":[{"tenantId":"` + tenant.TenantID + `","connections":3,"bytesUp":10,"bytesDown":20,"lastUsedAt":"` + time.Now().UTC().Format(time.RFC3339) + `"}],"localIps":["10.61.5.10"]}`
	if code, _ := gatewaySync(t, h, "gw-1", "gw-token", usage); code != 200 {
		t.Fatalf("sync with usage: %d", code)
	}
	var last time.Time
	if err := h.pool.QueryRow(`SELECT last_used_at FROM egress_ips WHERE allocation_id = $1`, e.AllocationID).Scan(&last); err != nil || time.Since(last) > time.Minute {
		t.Fatalf("proxy traffic records last_used_at: %v %v", last, err)
	}

	// Releasing the IP invalidates the credentials (the gateway no longer gets this account)
	if code, _ := h.call(h.rest, "DELETE", "/v1/egress-ip", key, nil, nil); code != 200 {
		t.Fatalf("release: %d", code)
	}
	if _, accs := gatewaySync(t, h, "gw-1", "gw-token", `{}`); len(accs) != 0 {
		t.Fatalf("a released IP is gone from the gateway: %+v", accs)
	}
	// The account has no fixed IP any more: none is allocated by itself. Assign one again: a new address and new credentials
	if code, _ := proxyOf(t, h, key, ""); code != 403 {
		t.Fatalf("the account gave its IP back: %d", code)
	}
	planIP(t, h, tenant.TenantID)
	if code, p2 := proxyOf(t, h, key, ""); code != 200 || p2.PublicIP == p.PublicIP || p2.ProxyURL == rotated.ProxyURL {
		t.Fatalf("after release a new IP and credential: %d %+v", code, p2)
	}

	// A control without the key cannot issue credentials
	h.svc.egress.secret = nil
	if code, _ := proxyOf(t, h, key, ""); code != 503 {
		t.Fatalf("no secret: %d", code)
	}
}

// The gateway's addresses are used up: 503, never two accounts on the same address
func TestEgressGatewayFull(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	addrs := newFakeAddresses()
	useEgress(h, addrs, "dev") // 5 account addresses
	seen := map[string]bool{}
	for i := 0; i < 5; i++ {
		tenant, _ := seedTenant(t, h.pool, "tenant-egress-full-"+string(rune('a'+i)), PlanPro, int64(4400+i))
		e := planIP(t, h, tenant.TenantID)
		if seen[e.PrivateIP] || e.PrivateIP == "10.61.5.10" {
			t.Fatalf("address %s given twice or the entry address given away", e.PrivateIP)
		}
		seen[e.PrivateIP] = true
	}
	tenant, _ := seedTenant(t, h.pool, "tenant-egress-full-z", PlanPro, 4499)
	_, err := h.svc.EnsureEgressResource(ctx, tenant.TenantID, "default", "")
	var ue *UserError
	if !errors.As(err, &ue) || ue.Status != 503 {
		t.Fatalf("a full gateway: %v", err)
	}
}

// hold: not reclaimed during the hold; afterwards reclaimed by the idle rule. Member ids with the dev: prefix (the member
// service's staging environment) are accepted too.
func TestHoldKeepsTheEgressIP(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	addrs := newFakeAddresses()
	useEgress(h, addrs, "dev")
	h.svc.egressIdleRelease = 24 * time.Hour
	tenant, _ := seedTenant(t, h.pool, "tenant-egress-hold", PlanPro, 4304)
	h.sql(`INSERT INTO member_bindings (member_id, tenant_id) VALUES ('dev:member-hold', $1)`, tenant.TenantID)
	hdr := map[string]string{"X-Internal-Token": "internal-token"}
	until := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)

	if code, _ := h.call(h.internal, "POST", "/internal/egress-ips/hold", "", []byte(`{"memberId":"dev:member-hold","until":"`+until+`"}`), nil); code != 401 {
		t.Fatalf("needs the internal token: %d", code)
	}
	if code, _ := h.call(h.internal, "POST", "/internal/egress-ips/hold", "", []byte(`{"memberId":"dev:member-hold","until":"`+until+`"}`), hdr); code != 404 {
		t.Fatalf("no IP yet: %d", code)
	}
	if code, _ := h.call(h.internal, "POST", "/internal/egress-ips/hold", "", []byte(`{"memberId":"nobody","until":"`+until+`"}`), hdr); code != 404 {
		t.Fatalf("unknown member: %d", code)
	}
	planIP(t, h, tenant.TenantID)
	code, body := h.call(h.internal, "POST", "/internal/egress-ips/hold", "", []byte(`{"memberId":"dev:member-hold","until":"`+until+`"}`), hdr)
	if code != 200 || !strings.Contains(body, `"holdUntil":"`+until+`"`) {
		t.Fatalf("hold: %d %s", code, body)
	}
	e, _ := h.store.ActiveEgressIP(ctx, tenant.TenantID)
	h.sql(`UPDATE egress_ips SET last_used_at = now() - interval '40 days' WHERE allocation_id = $1`, e.AllocationID)
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 0 {
		t.Fatalf("a held IP is not released: %v", addrs.calls)
	}
	h.sql(`UPDATE egress_ips SET hold_until = now() - interval '1 minute' WHERE allocation_id = $1`, e.AllocationID)
	h.svc.SweepEgress(ctx)
	if addrs.count("release") != 1 {
		t.Fatalf("after the hold an idle IP is released: %v", addrs.calls)
	}
}

// Rows left by the legacy path (a secondary private IP on the host ENI with the Elastic IP associated there): those not bound
// to a live box are moved to the gateway by the reaper and the host's private IP is returned; those bound to a live box wait
// for it to end; associations dropped from the gateway on the AWS side are restored.
func TestLegacyEgressIPsMoveToTheGateway(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	addrs := newFakeAddresses()
	useEgress(h, addrs, "dev")
	idle, _ := seedTenant(t, h.pool, "tenant-legacy-idle", PlanPro, 4305)
	busy, _ := seedTenant(t, h.pool, "tenant-legacy-busy", PlanPro, 4306)
	h.spare()
	live, err := h.svc.Start(ctx, busy, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	legacy := func(alloc, ip, tenant, privateIP, box string) {
		addrs.mu.Lock()
		addrs.assigned["eni-h9"] = append(addrs.assigned["eni-h9"], privateIP)
		addrs.addrs[alloc] = &fakeAddr{alloc: alloc, ip: ip, assoc: "eipassoc-" + alloc, eni: "eni-h9", privateIP: privateIP, tags: map[string]string{TagTenant: tenant, TagStage: "dev"}}
		addrs.mu.Unlock()
		var boxID any
		if box != "" {
			boxID = box
		}
		h.sql(`INSERT INTO egress_ips (allocation_id, tenant_id, public_ip, box_id, placement, eni_id, private_ip, association_id)
			VALUES ($1, $2, $3, $4, 'h9', 'eni-h9', $5, $6)`, alloc, tenant, ip, boxID, privateIP, "eipassoc-"+alloc)
	}
	legacy("eipalloc-idle", "198.51.100.201", idle.TenantID, "10.61.0.91", "")
	legacy("eipalloc-busy", "198.51.100.202", busy.TenantID, "10.61.0.92", live.ID)

	h.svc.SweepEgress(ctx)
	e, _ := h.store.ActiveEgressIP(ctx, idle.TenantID)
	if a := addrs.addr("eipalloc-idle"); e.GatewayID != "gw-1" || a.eni != e.ENIID || a.privateIP != e.PrivateIP || e.BoxID != "" {
		t.Fatalf("the idle legacy IP moves to the gateway: %+v %+v", e, a)
	}
	addrs.mu.Lock()
	left := strings.Join(addrs.assigned["eni-h9"], ",")
	addrs.mu.Unlock()
	if left != "10.61.0.92" {
		t.Fatalf("the host's private IP of the moved one goes back, the busy one stays: %q", left)
	}
	if b, _ := h.store.ActiveEgressIP(ctx, busy.TenantID); b.GatewayID != "" || addrs.addr("eipalloc-busy").eni != "eni-h9" {
		t.Fatalf("an IP bound to a live box stays until the box ends: %+v", b)
	}
	if err := h.svc.Stop(ctx, live, "test"); err != nil {
		t.Fatal(err)
	}
	h.svc.SweepEgress(ctx)
	if b, _ := h.store.ActiveEgressIP(ctx, busy.TenantID); b.GatewayID != "gw-1" || addrs.addr("eipalloc-busy").eni != b.ENIID {
		t.Fatalf("after its box ended the legacy IP moves: %+v", b)
	}

	// Dropped from the gateway on the AWS side (manually disassociated, machine replaced): the reaper re-associates it
	addrs.mu.Lock()
	addrs.addrs["eipalloc-idle"].assoc, addrs.addrs["eipalloc-idle"].eni, addrs.addrs["eipalloc-idle"].privateIP = "", "", ""
	addrs.mu.Unlock()
	h.svc.SweepEgress(ctx)
	e2, _ := h.store.ActiveEgressIP(ctx, idle.TenantID)
	if a := addrs.addr("eipalloc-idle"); a.eni != e.ENIID || a.privateIP != e.PrivateIP || e2.AssociationID == "" {
		t.Fatalf("the sweep attaches it again at the same address: %+v %+v", a, e2)
	}
}

// An Elastic IP transferred from another AWS account: adopted by linked member id as that account's fixed IP, attached to the
// gateway, and used by boxes started afterwards.
func TestAdoptEgressIP(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f, addrs := egressHostsWithGateway(t, h, "h1")
	f.mu.Lock()
	f.features["h1"] = []string{HostFeatureEgressProxy}
	f.mu.Unlock()
	f.heartbeat(t, "h1", 0, 0, nil)
	h.svc.egress.stage = "prod"
	addrs.addGateway("gw-p", "prod", 1, 3)
	tenant, _ := seedTenant(t, h.pool, "tenant-adopt", PlanPro, 4204)
	h.sql(`INSERT INTO member_bindings (member_id, tenant_id) VALUES ('member-1', $1)`, tenant.TenantID)
	// The address is already in this AWS account (transfer complete), not associated, and has no tenant tag yet
	addrs.addrs["eipalloc-moved"] = &fakeAddr{alloc: "eipalloc-moved", ip: "203.0.113.221", tags: map[string]string{}}
	if code, _ := h.call(h.internal, "POST", "/internal/egress-ips/adopt", "", []byte(`{"memberId":"member-1","allocationId":"eipalloc-moved"}`), nil); code != 401 {
		t.Fatalf("needs the internal token: %d", code)
	}
	// memberId accepts production member ids only: tenants of staging members (dev:<id>) are not adopted by memberId.
	if code, _ := h.call(h.internal, "POST", "/internal/egress-ips/adopt", "", []byte(`{"memberId":"dev:member-1","allocationId":"eipalloc-moved"}`), map[string]string{"X-Internal-Token": "internal-token"}); code != 400 {
		t.Fatalf("a dev member id is not a production member: %d", code)
	}
	code, body := h.call(h.internal, "POST", "/internal/egress-ips/adopt", "", []byte(`{"memberId":"member-1","allocationId":"eipalloc-moved"}`), map[string]string{"X-Internal-Token": "internal-token"})
	if code != 200 || !strings.Contains(body, "203.0.113.221") || !strings.Contains(body, tenant.TenantID) {
		t.Fatalf("adopt: %d %s", code, body)
	}
	a := addrs.addr("eipalloc-moved")
	if a.tags[TagTenant] != tenant.TenantID || a.tags[TagStage] != "prod" || !strings.HasPrefix(a.eni, "eni-gw-p-") {
		t.Fatalf("tagged and attached to the prod gateway: %+v", a)
	}
	b, err := h.svc.Start(ctx, tenant, StartRequest{Egress: "dedicated"})
	if err != nil {
		t.Fatal(err)
	}
	if v := h.svc.EgressStatus(ctx, b); v.PublicIP != "203.0.113.221" || v.Pending || addrs.count("allocate") != 0 {
		t.Fatalf("the adopted address is the one the box uses: %+v %v", v, addrs.calls)
	}
}

// fillGitHubID: test accounts get distinct GitHub ids.
var fillGitHubID atomic.Int64

// fillEgress creates n accounts, allocates a fixed IP for each, and returns their account ids.
func fillEgress(t *testing.T, h *harness, prefix string, from, n int) []string {
	t.Helper()
	var ids []string
	for i := from; i < from+n; i++ {
		tenant, _ := seedTenant(t, h.pool, fmt.Sprintf("%s-%d", prefix, i), PlanPro, 77000+fillGitHubID.Add(1))
		planIP(t, h, tenant.TenantID)
		ids = append(ids, tenant.TenantID)
	}
	return ids
}

func gatewayOf(t *testing.T, h *harness, tenant string) string {
	t.Helper()
	e, err := h.store.ActiveEgressIP(context.Background(), tenant)
	if err != nil {
		t.Fatal(err)
	}
	return e.GatewayID
}

// IPs fill gateways in numeric order (gw-2 before gw-10), so the gateway pool can retire later ones once they empty.
func TestGatewayOrderFillsLowerNumbersFirst(t *testing.T) {
	h := newHarness(t)
	addrs := newFakeAddresses()
	useEgress(h, addrs, "test")
	addrs.addGateway("gw-10", "test", 1, 3)
	addrs.addGateway("gw-2", "test", 1, 3)
	tenants := fillEgress(t, h, "gwp-order", 0, 8) // 5 on gw-1, then 2 on gw-2, and only then gw-10
	got := []string{}
	for _, tn := range tenants {
		got = append(got, gatewayOf(t, h, tn))
	}
	want := []string{"gw-1", "gw-1", "gw-1", "gw-1", "gw-1", "gw-2", "gw-2", "gw-10"}
	if !slices.Equal(got, want) {
		t.Fatalf("fill order %v, want %v", got, want)
	}
	if GatewayCompare("gw-2", "gw-10") >= 0 || GatewayCompare("gw-9", "gw-10") >= 0 {
		t.Fatal("gw-2 and gw-9 sort before gw-10")
	}
}
