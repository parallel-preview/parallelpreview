package boxes

import (
	"context"
	"testing"
)

// lastWire is the last POST /wire the fake boxd received (nil if none), and how many it received in all.
func (h *harness) lastWire() (map[string]any, int) {
	h.boxd.mu.Lock()
	defer h.boxd.mu.Unlock()
	if len(h.boxd.wires) == 0 {
		return nil, 0
	}
	return h.boxd.wires[len(h.boxd.wires)-1], len(h.boxd.wires)
}

func (h *harness) serviceWeb(ctx context.Context, id, name string) (bool, ServiceSpec) {
	h.t.Helper()
	b, err := h.store.Get(ctx, id)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, sv := range b.Services {
		if sv.Name == name {
			return sv.Web, sv
		}
	}
	h.t.Fatalf("service %s missing: %+v", name, b.Services)
	return false, ServiceSpec{}
}

// Newer boxd (web-mark): sandbox_wire {service, web: true} marks without mode; web reaches boxd and no mode is sent (routing unchanged);
// with both services marked, each has its own URL and can be handed over.
func TestWireWebWithoutModeReachesNewBoxd(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-webmark", PlanPro, 8901)
	b := h.readyBox(tenant, []ServiceSpec{{Name: "web", Port: 5173}, {Name: "admin", Port: 8081}, {Name: "docs", Port: 8082}},
		[]string{FeatureTargetPort, FeatureAddrPerName, FeatureScenePorts, FeatureTakeOver, FeatureWebMark})

	yes := true
	for _, name := range []string{"admin", "docs"} {
		res, err := h.svc.Wire(ctx, b, name, "", 0, 0, &yes)
		if err != nil {
			t.Fatalf("web without mode (%s): %v", name, err)
		}
		body, _ := h.lastWire()
		if body["service"] != name || body["web"] != true {
			t.Fatalf("web must reach boxd: %v", body)
		}
		if _, ok := body["mode"]; ok {
			t.Fatalf("web alone must not send a mode (it would change where %s goes): %v", name, body)
		}
		if !res.Wiring.Services[0].Web {
			t.Fatalf("result must show the mark: %+v", res.Wiring.Services)
		}
		if web, sv := h.serviceWeb(ctx, b.ID, name); !web || sv.Port == 0 {
			t.Fatalf("mark must be stored and keep the port: %+v", sv)
		}
	}
	after, _ := h.store.Get(ctx, b.ID)
	views, webURL := h.svc.ServiceViews(after)
	urls := map[string]string{}
	for _, v := range views {
		urls[v.Name] = v.URL
	}
	if urls["admin"] != h.svc.serviceURL(b, 8081) || urls["docs"] != h.svc.serviceURL(b, 8082) || urls["web"] != "" {
		t.Fatalf("both marked services get their own URL: %v", urls)
	}
	if webURL != urls["admin"] {
		t.Fatalf("webUrl is the first marked service: %s", webURL)
	}
	r, reviewErr := h.svc.RequestReview(ctx, after, "文件站改好了", ReviewEntry{Open: ReviewOpenWeb, Port: 8082})
	if reviewErr != nil {
		t.Fatalf("marked, so it can be handed over: %v", reviewErr)
	}
	if r.Screen || h.svc.ReviewURL(after, r) != urls["docs"] {
		t.Fatalf("the review opens the port the agent gave, not the first marked service: %+v %s", r, h.svc.ReviewURL(after, r))
	}

	// Marking while declaring: web goes to boxd along with port.
	if _, err := h.svc.Wire(ctx, after, "extra", "", 8083, 0, &yes); err != nil {
		t.Fatal(err)
	}
	if body, _ := h.lastWire(); body["web"] != true || body["port"] != float64(8083) {
		t.Fatalf("declare + web: %v", body)
	}
	// Re-declaring the port without web keeps the mark.
	after, _ = h.store.Get(ctx, b.ID)
	if _, err := h.svc.Wire(ctx, after, "admin", "", 8081, 18081, nil); err != nil {
		t.Fatal(err)
	}
	if web, sv := h.serviceWeb(ctx, b.ID, "admin"); !web || sv.TargetPort != 18081 {
		t.Fatalf("re-declaring the port must keep the mark: %+v", sv)
	}

	// Unmark.
	no := false
	after, _ = h.store.Get(ctx, b.ID)
	if _, err := h.svc.Wire(ctx, after, "docs", "", 0, 0, &no); err != nil {
		t.Fatal(err)
	}
	if body, _ := h.lastWire(); body["web"] != false {
		t.Fatalf("unmark must reach boxd: %v", body)
	}
	if web, _ := h.serviceWeb(ctx, b.ID, "docs"); web {
		t.Fatal("unmark must be stored")
	}

	// An undeclared service: 404, boxd not called.
	_, before := h.lastWire()
	_, err := h.svc.Wire(ctx, after, "nope", "", 0, 0, &yes)
	wantUserErr(t, err, 404, "pass port (and targetPort) with web to declare it")
	if _, n := h.lastWire(); n != before {
		t.Fatal("an unknown service must not reach boxd")
	}
	// Nothing given: explain what mode is, and that marking only needs web.
	_, err = h.svc.Wire(ctx, after, "admin", "", 0, 0, nil)
	wantUserErr(t, err, 400, "pass web without mode")
	// Switching mode still works.
	if _, err := h.svc.Wire(ctx, after, "admin", "box", 0, 0, nil); err != nil {
		t.Fatal(err)
	}
	if body, _ := h.lastWire(); body["mode"] != "box" {
		t.Fatalf("mode switch: %v", body)
	}
}

// Older boxd (no web-mark): web is not sent (it would silently ignore it), and the record changes only where the service already opens;
// where it would not open, 409 before anything changes, saying what it takes. This is the case when control ships before the image is replaced.
func TestWireWebOnOldBoxdOnlyWhereItOpens(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-webold", PlanPro, 8902)
	b := h.readyBox(tenant, []ServiceSpec{{Name: "web", Port: 5173}, {Name: "admin", Port: 8081}, {Name: "shop", Port: 8084, Web: true}},
		[]string{FeatureTargetPort, FeatureAddrPerName, FeatureScenePorts, FeatureTakeOver})
	yes := true

	// Neither the first service nor marked at claim: 409, boxd and record untouched.
	_, before := h.lastWire()
	_, err := h.svc.Wire(ctx, b, "admin", "", 0, 0, &yes)
	wantUserErr(t, err, 409, "start a new box with sandbox_start and declare admin in services with web: true")
	wantUserErr(t, err, 409, `sandbox_wire {service: "web", web: true}`)
	if _, n := h.lastWire(); n != before {
		t.Fatal("nothing may reach boxd when the mark would not open")
	}
	if web, _ := h.serviceWeb(ctx, b.ID, "admin"); web {
		t.Fatal("nothing may be stored when the mark would not open")
	}
	// Marking together with mode is rejected the same way.
	_, err = h.svc.Wire(ctx, b, "admin", "box", 0, 0, &yes)
	wantUserErr(t, err, 409, "start a new box")
	// Marking while declaring: the new service is not the first one, so also rejected.
	_, err = h.svc.Wire(ctx, b, "extra", "", 8085, 0, &yes)
	wantUserErr(t, err, 409, "declare extra in services with web: true")

	// The first service opens: only the record changes, no POST /wire (older boxd answers 400 to one without mode).
	res, err := h.svc.Wire(ctx, b, "web", "", 0, 0, &yes)
	if err != nil {
		t.Fatalf("first service on an old boxd: %v", err)
	}
	if _, n := h.lastWire(); n != before {
		t.Fatal("web alone must not be posted to an old boxd")
	}
	if web, _ := h.serviceWeb(ctx, b.ID, "web"); !web {
		t.Fatal("mark must be stored")
	}
	marked := false
	for _, sv := range res.Wiring.Services {
		marked = marked || (sv.Name == "web" && sv.Web)
	}
	if !marked {
		t.Fatalf("result must show the mark: %+v", res.Wiring)
	}
	// Marked web at claim (boxd's wiring table says web): unmarking and marking again still opens.
	no := false
	after, _ := h.store.Get(ctx, b.ID)
	if _, err := h.svc.Wire(ctx, after, "shop", "", 0, 0, &no); err != nil {
		t.Fatal(err)
	}
	if web, sv := h.serviceWeb(ctx, b.ID, "shop"); web || sv.Port != 8084 {
		t.Fatalf("unmark must be stored and keep the port: %+v", sv)
	}
	after, _ = h.store.Get(ctx, b.ID)
	if _, err := h.svc.Wire(ctx, after, "shop", "", 0, 0, &yes); err != nil {
		t.Fatalf("a service boxd already opens can be marked again: %v", err)
	}
	// Marking the first service with mode: mode is sent, web is not.
	after, _ = h.store.Get(ctx, b.ID)
	if _, err := h.svc.Wire(ctx, after, "web", "box", 0, 0, &yes); err != nil {
		t.Fatal(err)
	}
	if body, _ := h.lastWire(); body["mode"] != "box" || body["web"] != nil {
		t.Fatalf("old boxd gets mode only: %v", body)
	}
}

// Older boxd (no web-mark): handing over web succeeds only where that port already opens; otherwise Wire's 409 says what it takes.
func TestReviewWebOnOldBoxdOnlyWhereItOpens(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-webhelp", PlanPro, 8903)
	old := h.readyBox(tenant, []ServiceSpec{{Name: "web", Port: 5173}, {Name: "admin", Port: 8081}},
		[]string{FeatureTargetPort, FeatureAddrPerName, FeatureScenePorts, FeatureTakeOver})
	_, err := h.svc.RequestReview(ctx, old, "看一下", ReviewEntry{Open: ReviewOpenWeb, Port: 8081})
	wantUserErr(t, err, 409, "start a new box with sandbox_start and declare admin in services with web: true")
	if list, _ := h.store.ListWaitingReviews(ctx, tenant.TenantID); len(list) != 0 {
		t.Fatalf("a page nobody can open must not reach the list: %+v", list)
	}
	// The first service already opens on older boxd.
	r, err := h.svc.RequestReview(ctx, old, "看一下", reviewWeb5173)
	if err != nil || r.URL != h.svc.SceneURL(old) {
		t.Fatalf("the first service opens on old boxd: %+v %v", r, err)
	}

	// No services yet: declared at handover, and it can be handed over.
	empty := h.readyBox(tenant, nil, []string{FeatureTargetPort, FeatureAddrPerName, FeatureScenePorts, FeatureTakeOver, FeatureWebMark})
	if r, err := h.svc.RequestReview(ctx, empty, "看一下", reviewWeb5173); err != nil || r.URL == "" {
		t.Fatalf("an undeclared port is declared and handed over: %+v %v", r, err)
	}
}
