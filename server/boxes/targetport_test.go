package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// targetport_test.go: F0: services[].targetPort is passed only to a boxd that reported the targetport feature (older boxd silently ignores it);
// report and heartbeat record boxd's version and features, and services declared later with sandbox_wire {port} are stored in boxes.services.

var newBoxdFeatures = []string{"targetport", "addr-per-name", "scene-ports"}

// heartbeat sends one heartbeat as boxd, with its self-reported version and features.
func (h *harness) heartbeat(id, state, version string, features []string) {
	h.t.Helper()
	body, _ := json.Marshal(Health{OK: true, State: state, BoxID: id, BoxdVersion: version, Features: features})
	if code, resp := h.call(h.internal, "POST", "/v1/internal/boxes/"+id+"/heartbeat", h.signer.BootToken(id), body, nil); code != 200 {
		h.t.Fatalf("heartbeat: %d %s", code, resp)
	}
}

func TestTargetPortGatedOnBoxdFeatures(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-tp", PlanPro, 7001)
	web := []ServiceSpec{{Name: "api.test.internal", Port: 80, TargetPort: 18080, Web: true}}

	// A spare on an older boxd (reported without features): a box that needs targetPort does not claim it and cold-starts instead;
	// the cold-started one is also an older boxd, so it is rejected with a clear message before the claim rather than sending targetPort for it to silently ignore.
	old := h.spare()
	if cur, _ := h.store.Get(ctx, old.ID); cur.BoxdVersion != "test" || len(cur.BoxdFeatures) != 0 {
		t.Fatalf("report must record the boxd version and no features: %q %v", cur.BoxdVersion, cur.BoxdFeatures)
	}
	go h.reportColdBox(ctx, nil)
	_, err := h.svc.Start(ctx, tenant, StartRequest{Services: web})
	var ue *UserError
	if !errors.As(err, &ue) || !strings.Contains(ue.Msg, "does not support targetport") {
		t.Fatalf("an old boxd must not get targetPort: %v", err)
	}
	if cur, _ := h.store.Get(ctx, old.ID); cur.Status != StatusSpare {
		t.Fatalf("the old spare must stay a spare: %s", cur.Status)
	}
	h.boxd.mu.Lock()
	claimed := h.boxd.claim
	h.boxd.mu.Unlock()
	if claimed != nil {
		t.Fatalf("nothing may be claimed on an old boxd: %+v", claimed)
	}

	// The same spare moves to a newer boxd (heartbeat with features after restart): it can be claimed, and targetPort reaches boxd unchanged.
	h.boxd.mu.Lock()
	h.boxd.boxID, h.boxd.state, h.boxd.claim = old.ID, "spare", nil
	h.boxd.mu.Unlock()
	h.heartbeat(old.ID, "spare", "f0test", newBoxdFeatures)
	if cur, _ := h.store.Get(ctx, old.ID); cur.BoxdVersion != "f0test" || strings.Join(cur.BoxdFeatures, ",") != strings.Join(newBoxdFeatures, ",") {
		t.Fatalf("heartbeat must record the boxd version and features: %q %v", cur.BoxdVersion, cur.BoxdFeatures)
	}
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: web})
	if err != nil {
		t.Fatal(err)
	}
	if b.ID != old.ID || b.Status != StatusReady {
		t.Fatalf("the upgraded spare must be claimed: %+v", b)
	}
	h.boxd.mu.Lock()
	claimed = h.boxd.claim
	h.boxd.mu.Unlock()
	if claimed == nil || len(claimed.Services) != 1 || claimed.Services[0].TargetPort != 18080 || !claimed.Services[0].Web {
		t.Fatalf("targetPort and web must reach boxd: %+v", claimed)
	}
	h.wireAndPersist(ctx, b)
}

// reportColdBox waits for a cold-started box to get a machine, then reports as an older or newer boxd (nil features means older).
func (h *harness) reportColdBox(ctx context.Context, features []string) {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		list, _ := h.store.ListByStatus(ctx, StatusClaimed)
		for _, c := range list {
			if c.StartedFrom != StartedFromCold || c.InstanceID == "" {
				continue
			}
			h.boxd.mu.Lock()
			h.boxd.boxID, h.boxd.state, h.boxd.claim = c.ID, "spare", nil
			h.boxd.mu.Unlock()
			rep, _ := json.Marshal(Report{Identity: Identity{InstanceID: c.InstanceID, PrivateIP: "127.0.0.1", AZ: "ap-northeast-1a", InstanceType: "r8id.large"},
				BoxdVersion: "old", APIPort: h.port, ScenePort: h.port, Features: features})
			if code, body := h.call(h.internal, "POST", "/v1/internal/boxes/"+c.ID+"/report", h.signer.BootToken(c.ID), rep, nil); code != 200 {
				h.t.Errorf("report: %d %s", code, body)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.t.Errorf("no cold box showed up to report")
}

// wireAndPersist: services declared later with sandbox_wire {port, targetPort} are stored in boxes.services (same name replaces port and targetPort in place, web kept),
// and carried along when control re-claims after a boxd restart; boxes without the targetport feature do not accept targetPort.
func (h *harness) wireAndPersist(ctx context.Context, b *Box) {
	t := h.t
	if _, err := h.svc.Wire(ctx, b, "admin.test.internal", "", 8081, 18081, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Wire(ctx, b, "api.test.internal", "", 8080, 0, nil); err != nil {
		t.Fatal(err)
	}
	cur, _ := h.store.Get(ctx, b.ID)
	want := []ServiceSpec{{Name: "api.test.internal", Port: 8080, Web: true}, {Name: "admin.test.internal", Port: 8081, TargetPort: 18081}}
	if got, _ := json.Marshal(cur.Services); string(got) != mustJSONString(want) {
		t.Fatalf("services after wire:\n got %s\nwant %s", got, mustJSONString(want))
	}
	var ue *UserError
	if _, err := h.svc.Wire(ctx, b, "api.test.internal", "box", 0, 18080, nil); !errors.As(err, &ue) || ue.Status != 400 {
		t.Fatalf("targetPort without port must be a 400: %v", err)
	}
	if _, err := h.svc.Wire(ctx, b, "alb.test.internal", "", 80, 0, nil); !errors.As(err, &ue) || ue.Status != 400 || !strings.Contains(ue.Msg, "add targetPort") {
		t.Fatalf("port 80 without targetPort must be a 400: %v", err)
	}

	// boxd restarts (heartbeat reports spare): the re-claim carries the services declared later.
	h.boxd.mu.Lock()
	h.boxd.state, h.boxd.claim = "spare", nil
	h.boxd.mu.Unlock()
	h.heartbeat(b.ID, "spare", "f0test", newBoxdFeatures)
	var claim *ClaimRequest
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && claim == nil; time.Sleep(50 * time.Millisecond) {
		h.boxd.mu.Lock()
		claim = h.boxd.claim
		h.boxd.mu.Unlock()
	}
	if claim == nil || mustJSONString(claim.Services) != mustJSONString(want) {
		t.Fatalf("re-claim must carry the declared services: %+v", claim)
	}

	// A box now on an older boxd: declaring with targetPort must give a clear 409.
	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_features = '{}', boxd_version = 'old' WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	stale, _ := h.store.Get(ctx, b.ID)
	if _, err := h.svc.Wire(ctx, stale, "w2.test.internal", "", 8082, 18082, nil); !errors.As(err, &ue) || ue.Status != 409 || !strings.Contains(ue.Msg, "does not support targetport") {
		t.Fatalf("targetPort on an old boxd must be a 409: %v", err)
	}
	if _, err := h.svc.Wire(ctx, stale, "w3.test.internal", "", 8083, 0, nil); err != nil {
		t.Fatalf("a plain port still works on an old boxd: %v", err)
	}
}

func mustJSONString(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}
