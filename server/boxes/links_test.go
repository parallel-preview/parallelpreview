package boxes

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// links_test.go — F1 creation rules: same tenant, no link to itself, the other box must not be removed, the name must be a hostname, a
// link has no web/targetPort,
// fromPort defaults to the targetPort of the other box's service of the same name; at box start the link becomes boxd's private
// address (also without an environment).

var linkFeatures = []string{"targetport", "addr-per-name", "scene-ports", "link", "endpoints"}

// readyBox opens a ready box for p from a standby box; boxd reports features as its features.
func (h *harness) readyBox(p Principal, services []ServiceSpec, features []string) *Box {
	h.t.Helper()
	spare := h.spare()
	h.heartbeat(spare.ID, "spare", "f1test", features)
	b, err := h.svc.Start(context.Background(), p, StartRequest{Services: services})
	if err != nil {
		h.t.Fatal(err)
	}
	if b.ID != spare.ID || b.Status != StatusReady {
		h.t.Fatalf("box %s not ready from spare %s: %s", b.ID, spare.ID, b.Status)
	}
	return b
}

func wantUserErr(t *testing.T, err error, status int, msg string) {
	t.Helper()
	var ue *UserError
	if !errors.As(err, &ue) || ue.Status != status || !strings.Contains(ue.Msg, msg) {
		t.Fatalf("want %d %q, got %v", status, msg, err)
	}
}

func TestLinkCreationRules(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	t1, _ := seedTenant(t, h.pool, "tenant-link-1", PlanPro, 8101)
	t2, _ := seedTenant(t, h.pool, "tenant-link-2", PlanPro, 8102)
	a := h.readyBox(t1, []ServiceSpec{{Name: "api.test.internal", Port: 80, TargetPort: 18080}}, linkFeatures)

	link := func(name string, port int, from string) []ServiceSpec {
		return []ServiceSpec{{Name: name, Port: port, FromBox: from}}
	}
	// Another tenant's box
	_, err := h.svc.Start(ctx, t2, StartRequest{Services: link("api.test.internal", 80, a.ID)})
	wantUserErr(t, err, 400, "is not a box in this account")
	// The name must be a hostname; a link has no web or targetPort; fromPort cannot be one of boxd's own
	for _, c := range []struct {
		spec ServiceSpec
		want string
	}{
		{ServiceSpec{Name: "10.1.2.3", Port: 80, FromBox: a.ID}, "needs a host name"},
		{ServiceSpec{Name: "172.16.0.0/16", Port: 80, FromBox: a.ID}, "needs a host name"},
		{ServiceSpec{Name: "api.test.internal", Port: 80, FromBox: a.ID, Web: true}, "cannot be web"},
		{ServiceSpec{Name: "api.test.internal", Port: 80, FromBox: a.ID, TargetPort: 8080}, "no targetPort"},
		{ServiceSpec{Name: "api.test.internal", Port: 80, FromBox: a.ID, FromPort: 9095}, "fromPort 9095"},
		{ServiceSpec{Name: "api.test.internal", Port: 80, FromPort: 8080}, "fromPort goes with fromBox"},
		{ServiceSpec{Name: "api.test.internal", Port: 80, FromBox: "Not An Id"}, "is not a box id"},
	} {
		_, err := h.svc.Start(ctx, t1, StartRequest{Services: []ServiceSpec{c.spec}})
		wantUserErr(t, err, 400, c.want)
	}

	// B links to A: fromPort defaults to the targetPort of A's service with the same name (18080), otherwise port; at box start the link
	// becomes the private address (no environment)
	h.spare()
	spare := h.spare()
	h.heartbeat(spare.ID, "spare", "f1test", linkFeatures)
	b, err := h.svc.Start(ctx, t1, StartRequest{Services: []ServiceSpec{
		{Name: "web", Port: 3000},
		{Name: "api.test.internal", Port: 80, FromBox: a.ID},
		{Name: "other.test.internal", Port: 9000, FromBox: a.ID},
	}})
	if err != nil {
		t.Fatal(err)
	}
	stored, _ := h.store.Get(ctx, b.ID)
	if stored.Services[1].FromPort != 18080 || stored.Services[2].FromPort != 9000 {
		t.Fatalf("fromPort defaults: %+v", stored.Services)
	}
	h.boxd.mu.Lock()
	claim := h.boxd.claim
	h.boxd.mu.Unlock()
	if claim == nil || mustJSONString(claim.Services) != `[{"name":"web","port":3000}]` ||
		mustJSONString(claim.Endpoints) != `[{"host":"api.test.internal","port":80},{"host":"other.test.internal","port":9000}]` {
		t.Fatalf("links must reach boxd as endpoints, not services: %+v", claim)
	}

	// No link to itself; an existing service with the same name cannot become a link; no new link after the other box is removed
	_, err = h.svc.WireLink(ctx, b, ServiceSpec{Name: "self.test.internal", Port: 80, FromBox: b.ID})
	wantUserErr(t, err, 400, "cannot link to itself")
	_, err = h.svc.WireLink(ctx, b, ServiceSpec{Name: "web", Port: 3000, FromBox: a.ID})
	wantUserErr(t, err, 409, "already a service")
	if err := h.svc.Stop(ctx, a, "test stop"); err != nil {
		t.Fatal(err)
	}
	_, err = h.svc.WireLink(ctx, b, ServiceSpec{Name: "late.test.internal", Port: 80, FromBox: a.ID})
	wantUserErr(t, err, 410, "is terminated")
	if refs, _ := h.store.LinkedFrom(ctx, t1.TenantID, a.ID); len(refs) != 2 || refs[0].BoxID != b.ID {
		t.Fatalf("linkedFrom must list b's two links to a: %+v", refs)
	}
}

// The other box's boxd has reported but has no link feature (old image): refused at creation, with a clear message.
func TestLinkToOldImageRefused(t *testing.T) {
	h := newHarness(t)
	t1, _ := seedTenant(t, h.pool, "tenant-link-old", PlanPro, 8103)
	a := h.readyBox(t1, nil, []string{"targetport", "addr-per-name"})
	h.spare()
	_, err := h.svc.Start(context.Background(), t1, StartRequest{Services: []ServiceSpec{{Name: "api.test.internal", Port: 80, FromBox: a.ID}}})
	wantUserErr(t, err, 409, "older image")
}

// A link's name: a box on an old image sending port gets 409 (otherwise it would overwrite the link and the name would silently go
// back to the environment's connector); switching mode is always 409.
// A box that reports take-over sending port: the service inside the box takes over (boxd receives takeOver); sending version: the
// published version takes over;
// the record is no longer a link, and A's linkedFrom no longer lists this box.
func TestWireOverALink(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	t1, _ := seedTenant(t, h.pool, "tenant-link-wire", PlanPro, 8103)
	a := h.readyBox(t1, []ServiceSpec{{Name: "api.test.internal", Port: 80, TargetPort: 18080}}, linkFeatures)
	old := h.readyBox(t1, []ServiceSpec{{Name: "api.test.internal", Port: 80, FromBox: a.ID}}, linkFeatures)

	_, err := h.svc.Wire(ctx, old, "api.test.internal", "", 80, 8080, nil)
	wantUserErr(t, err, 409, "cannot turn a link into a service in the box")
	_, err = h.svc.Wire(ctx, old, "api.test.internal", "external", 0, 0, nil)
	wantUserErr(t, err, 409, "has no box or external mode")
	fresh, _ := h.store.Get(ctx, old.ID)
	if len(fresh.Services) != 1 || !fresh.Services[0].IsLink() || fresh.Services[0].FromBox != a.ID {
		t.Fatalf("the link must be left as it was: %+v", fresh.Services)
	}
	// Re-pointing a link still works (same name and port, different fromPort)
	if _, err := h.svc.WireLink(ctx, fresh, ServiceSpec{Name: "api.test.internal", Port: 80, FromBox: a.ID, FromPort: 18081}); err != nil {
		t.Fatalf("re-pointing a link still works: %v", err)
	}
	h.svc.Stop(ctx, fresh, "test")

	takeOver := append(append([]string(nil), linkFeatures...), FeatureTakeOver)
	h.boxd.mu.Lock()
	h.boxd.wires = nil
	h.boxd.mu.Unlock()
	b := h.readyBox(t1, []ServiceSpec{{Name: "api.test.internal", Port: 80, FromBox: a.ID}}, takeOver)
	if _, err := h.svc.Wire(ctx, b, "api.test.internal", "external", 0, 0, nil); err == nil {
		t.Fatal("a mode switch on a link is refused on any image")
	}
	if _, err := h.svc.Wire(ctx, b, "api.test.internal", "", 80, 8080, nil); err != nil {
		t.Fatalf("take-over by the box's own service: %v", err)
	}
	h.boxd.mu.Lock()
	wires := append([]map[string]any(nil), h.boxd.wires...)
	h.boxd.mu.Unlock()
	if len(wires) != 1 || wires[0]["takeOver"] != true || wires[0]["port"] != float64(80) || wires[0]["targetPort"] != float64(8080) {
		t.Fatalf("boxd must be asked to take the name over: %v", wires)
	}
	fresh, _ = h.store.Get(ctx, b.ID)
	if len(fresh.Services) != 1 || fresh.Services[0].IsLink() || fresh.Services[0].TargetPort != 8080 {
		t.Fatalf("the record must now be a service in the box: %+v", fresh.Services)
	}
	if refs, _ := h.store.LinkedFrom(ctx, t1.TenantID, a.ID); len(refs) != 0 {
		t.Fatalf("a's linkedFrom must drop the box: %+v", refs)
	}

	// The published version takes over the link
	v := h.publish(t1.TenantID, "api", "take-1", "repo/tenant:api-take-1")
	c := h.readyBox(t1, []ServiceSpec{{Name: "api.test.internal", Port: 80, FromBox: a.ID}}, takeOver)
	res, err := h.svc.WireVersion(ctx, c, ServiceSpec{Name: "api.test.internal", Port: 80, Version: "take-1"})
	if err != nil {
		t.Fatalf("take-over by a published version: %v", err)
	}
	if res.Service.TargetPort != 20000 || res.Service.Run == nil {
		t.Fatalf("version result: %+v", res.Service)
	}
	fresh, _ = h.store.Get(ctx, c.ID)
	if len(fresh.Services) != 1 || fresh.Services[0].IsLink() || fresh.Services[0].Version != v.ID {
		t.Fatalf("the record must now be the version: %+v", fresh.Services)
	}
	// A box on an old image sending version still gets 409
	d := h.readyBox(t1, []ServiceSpec{{Name: "api.test.internal", Port: 80, FromBox: a.ID}}, linkFeatures)
	_, err = h.svc.WireVersion(ctx, d, ServiceSpec{Name: "api.test.internal", Port: 80, Version: "take-1"})
	wantUserErr(t, err, 409, "cannot turn a link into a published version")
}
