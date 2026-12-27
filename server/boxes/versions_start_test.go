package boxes

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/placement"
)

// versions_start_test.go — boxes that run a published version from the start: resolution errors, one background start after the box is ready
// (re-claims do not start it again), adding one to a running box with sandbox_wire, and how sandbox_status computes services[].run.

var versionFeatures = []string{"targetport", "addr-per-name", "scene-ports", "link", "endpoints"}

func (h *harness) publish(tenantID, service, label, image string) *Version {
	h.t.Helper()
	v := &Version{ID: NewID(), TenantID: tenantID, Service: service, Label: label, Image: image}
	if err := h.store.InsertVersion(context.Background(), v); err != nil {
		h.t.Fatal(err)
	}
	return v
}

func TestVersionResolutionErrorsAtStart(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	p, _ := seedTenant(t, h.pool, "tenant-ver-1", PlanPro, 9101)
	h.publish(p.TenantID, "api", "v1", "repo/tenant:api-v1")
	h.publish(p.TenantID, "billing", "v1", "repo/tenant:billing-v1")
	for _, c := range []struct {
		spec ServiceSpec
		code int
		want string
	}{
		{ServiceSpec{Name: "api.test.internal", Port: 80, Version: "nope"}, 400, "no published version"},
		{ServiceSpec{Name: "worker.test.internal", Port: 80, Version: "v1"}, 400, "published for several services"},
		{ServiceSpec{Name: "api.test.internal", Port: 80, Version: "v1", FromBox: "abcdef123456"}, 400, "cannot also run a published version"},
		{ServiceSpec{Name: "api.test.internal", Port: 80, ContainerPort: 8080}, 400, "containerPort goes with version"},
	} {
		_, err := h.svc.Start(ctx, p, StartRequest{Services: []ServiceSpec{c.spec}})
		wantUserErr(t, err, c.code, c.want)
	}
}

// Start: resolved to the version id and image, port 80 picks targetPort 20000; after the box is ready (wired to box first when externalBaseUrl is set)
// one background command runs the start script and its bgId is stored; a re-claim after boxd restarts does not start it a second time.
func TestVersionStartsOnceAtClaim(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	p, _ := seedTenant(t, h.pool, "tenant-ver-2", PlanPro, 9102)
	v := h.publish(p.TenantID, "api", "f2-e2e", "123456789012.dkr.ecr.ap-northeast-1.amazonaws.com/parallelsandbox/tenant-x:api-f2")
	spare := h.spare()
	h.heartbeat(spare.ID, "spare", "f2test", versionFeatures)
	b, err := h.svc.Start(ctx, p, StartRequest{
		Services:        []ServiceSpec{{Name: "api.test.internal", Port: 80, Version: "f2-e2e", Image: "evil/image", Run: &ServiceRun{BgID: "forged"}, Env: map[string]string{"WORKERS_ENABLED": "false"}}},
		ExternalBaseURL: "https://staging.example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, _ := h.store.Get(ctx, b.ID)
	s := stored.Services[0]
	if s.Version != v.ID || s.Image != v.Image || s.TargetPort != 20000 || s.Run == nil || s.Run.BgID != "bg-1" || s.Run.Label != "f2-e2e" || s.Run.EnvService != "api" || s.Env["WORKERS_ENABLED"] != "false" {
		t.Fatalf("stored version service: %+v run=%+v", s, s.Run)
	}
	h.boxd.mu.Lock()
	claim, execs, wires := h.boxd.claim, append([]ExecRequest(nil), h.boxd.execs...), append([]map[string]any(nil), h.boxd.wires...)
	h.boxd.mu.Unlock()
	if claim == nil || claim.Services[0].TargetPort != 20000 || claim.Services[0].Image != v.Image {
		t.Fatalf("boxd must be claimed with the resolved version: %+v", claim)
	}
	if len(wires) != 1 || wires[0]["service"] != "api.test.internal" || wires[0]["mode"] != "box" {
		t.Fatalf("an external box must wire the version's name to the box first: %v", wires)
	}
	if len(execs) != 1 || !execs[0].Background || execs[0].Note != "start published api@f2-e2e" ||
		!strings.Contains(execs[0].Cmd, "img='"+v.Image+"'") || !strings.Contains(execs[0].Cmd, "-p 20000:") || !strings.Contains(execs[0].Cmd, "psbx-svc-api-test-internal") ||
		!strings.Contains(execs[0].Cmd, `-e 'WORKERS_ENABLED=false'`) {
		t.Fatalf("one background exec with the run script: %+v", execs)
	}
	// boxd restarts (heartbeat reports spare): it is re-claimed while the container is still running, so it is not started a second time
	h.boxd.mu.Lock()
	h.boxd.state, h.boxd.claim = "spare", nil
	h.boxd.mu.Unlock()
	h.heartbeat(b.ID, "spare", "f2test", versionFeatures)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		h.boxd.mu.Lock()
		reclaimed := h.boxd.claim != nil
		h.boxd.mu.Unlock()
		if reclaimed {
			break
		}
	}
	time.Sleep(200 * time.Millisecond)
	h.boxd.mu.Lock()
	n := len(h.boxd.execs)
	h.boxd.mu.Unlock()
	if n != 1 {
		t.Fatalf("a re-claim must not start the version again: %d execs", n)
	}
}

// Adding a version to a running box: boxd declares the name (port, targetPort), a background command starts it, and the service is stored in services.
func TestWireVersion(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	p, _ := seedTenant(t, h.pool, "tenant-ver-3", PlanPro, 9103)
	v := h.publish(p.TenantID, "worker", "w1", "repo/tenant:worker-w1")
	b := h.readyBox(p, []ServiceSpec{{Name: "api", Port: 8080}}, versionFeatures)
	res, err := h.svc.WireVersion(ctx, b, ServiceSpec{Name: "worker.test.internal", Port: 8080, Version: "w1", ContainerPort: 9000, Env: map[string]string{"SENTRY_ENVIRONMENT": "psbx"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Service.TargetPort != 20000 || res.Service.Run == nil || res.Service.Run.State != "starting" || !strings.Contains(res.Next, "sandbox_status") {
		t.Fatalf("wire result: %+v run=%+v", res, res.Service.Run)
	}
	h.boxd.mu.Lock()
	wires, execs := h.boxd.wires, h.boxd.execs
	h.boxd.mu.Unlock()
	if len(wires) != 1 || wires[0]["port"] != float64(8080) || wires[0]["targetPort"] != float64(20000) {
		t.Fatalf("boxd must declare the name with the picked targetPort: %v", wires)
	}
	if len(execs) != 1 || !strings.Contains(execs[0].Cmd, "cport='9000'") || !strings.Contains(execs[0].Cmd, `-e 'SENTRY_ENVIRONMENT=psbx'`) {
		t.Fatalf("containerPort and env must reach the script: %+v", execs)
	}
	stored, _ := h.store.Get(ctx, b.ID)
	if len(stored.Services) != 2 || stored.Services[1].Version != v.ID || stored.Services[1].Run == nil || stored.Services[1].Run.BgID == "" {
		t.Fatalf("the wired version must be stored with its run: %+v", stored.Services)
	}
	if _, err := h.svc.WireVersion(ctx, b, ServiceSpec{Name: "x.test.internal", Version: "w1"}); err == nil {
		t.Fatal("version without port must fail")
	}
	if _, err := h.svc.WireVersion(ctx, b, ServiceSpec{Name: "y.test.internal", Port: 8080, Version: "w1", Env: map[string]string{"SBX_BOX_ID": "x"}}); err == nil {
		t.Fatal("env cannot set SBX_BOX_ID")
	}
}

// services[].run: starting while the background command runs, failed if it fails (error is the log tail), after success it follows the container
// (Up is running, gone is exited); if the background command is unknown (boxd restarted) only the container counts; not_started if never started.
func TestVersionRunStatus(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	p, _ := seedTenant(t, h.pool, "tenant-ver-4", PlanPro, 9104)
	b := h.readyBox(p, []ServiceSpec{{Name: "web", Port: 3000}}, versionFeatures)
	svc := func(name, bg string) ServiceSpec {
		return ServiceSpec{Name: name, Port: 80, TargetPort: 20000, Version: "ver-" + name, Image: "repo:" + name, Run: &ServiceRun{Label: "l1", EnvService: name, BgID: bg, LogPath: "/work/.sbx/logs/" + bg + ".log"}}
	}
	specs := []ServiceSpec{{Name: "web", Port: 3000}, svc("starting.test", "bg-a"), svc("failed.test", "bg-b"), svc("running.test", "bg-c"), svc("exited.test", "bg-d"), svc("lost.test", "bg-gone"),
		{Name: "pending.test", Port: 80, TargetPort: 20005, Version: "ver-p", Image: "repo:p", Run: &ServiceRun{Label: "l1"}}}
	for _, s := range specs[1:] {
		if err := h.store.UpsertService(ctx, b.ID, s); err != nil {
			t.Fatal(err)
		}
	}
	h.boxd.mu.Lock()
	h.boxd.procs = map[string]ProcStatus{
		"bg-a": {BgID: "bg-a", Running: true},
		"bg-b": {BgID: "bg-b", ExitCode: 1, LogTail: "pulling repo:failed.test\nthe container did not start listening on port 8080 within 120 s\npanic: boom"},
		"bg-c": {BgID: "bg-c"},
		"bg-d": {BgID: "bg-d"},
	}
	h.boxd.containers = []map[string]any{
		{"name": "psbx-svc-running-test", "image": "repo:running.test", "status": "Up 2 minutes"},
		{"name": "psbx-svc-lost-test", "image": "repo:lost.test", "status": "Up 1 hour"},
	}
	h.boxd.mu.Unlock()
	fresh, _ := h.store.Get(ctx, b.ID)
	view := h.svc.Status(ctx, fresh)
	got := map[string]*ServiceRunView{}
	for _, s := range view.Services {
		got[s.Name] = s.Run
	}
	want := map[string]string{"starting.test": "starting", "failed.test": "failed", "running.test": "running", "exited.test": "exited", "lost.test": "running", "pending.test": "not_started"}
	for name, state := range want {
		if got[name] == nil || got[name].State != state {
			t.Errorf("%s: want %s, got %+v", name, state, got[name])
		}
	}
	if got["web"] != nil {
		t.Errorf("a plain service has no run: %+v", got["web"])
	}
	if r := got["failed.test"]; r == nil || !strings.Contains(r.Error, "panic: boom") || r.Image != "repo:failed.test" || r.Container != "psbx-svc-failed-test" || r.Label != "l1" {
		t.Errorf("failed run must carry the log tail and identity: %+v", r)
	}
}

// A box frozen for a long time (ECR tokens expire after 12 hours) refreshes docker login before returning on thaw; one refreshed just now is not refreshed again.
func TestThawRefreshesRegistryLoginAfterLongFreeze(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	p, _ := seedTenant(t, h.pool, "tenant-ver-5", PlanPro, 9105)
	b := h.readyBox(p, []ServiceSpec{{Name: "api", Port: 3000}}, versionFeatures)
	h.svc.registry = &fakeRegistry{server: "123456789012.dkr.ecr.ap-northeast-1.amazonaws.com", password: "fresh-token"}
	fh := &fakeHostd{h: h}
	hostd := httptest.NewServer(fh.handler())
	t.Cleanup(hostd.Close)
	u, _ := url.Parse(hostd.URL)
	hostdPort, _ := strconv.Atoi(u.Port())
	h.svc.microvm = NewMicroVM(h.store, placement.NewHostdClient(), h.signer, "img1", hostdPort, "https://api.example.com")
	if err := h.store.InsertHost(ctx, "h1"); err != nil {
		t.Fatal(err)
	}
	rep := HostReportBody{HostID: "h1", InstanceID: "i-host", InstanceType: "r8id.4xlarge", AZ: "ap-northeast-1a", IP: "127.0.0.1"}
	rep.Slots.Total, rep.Slots.Free = 5, 4
	rep.Images = append(rep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1}})
	raw, _ := json.Marshal(rep)
	if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/h1/report", h.signer.HostToken("h1"), raw, nil); code != 200 {
		t.Fatalf("host report: %d %s", code, body)
	}
	freeze := func(claimedAgo time.Duration) *Box {
		t.Helper()
		if _, err := h.pool.Exec(`UPDATE boxes SET placement_kind = 'microvm', placement_ref = 'h1/0', status = 'frozen', frozen_at = now(),
			claimed_at = now() - $2 * interval '1 second' WHERE id = $1`, b.ID, claimedAgo.Seconds()); err != nil {
			t.Fatal(err)
		}
		fresh, _ := h.store.Get(ctx, b.ID)
		return fresh
	}
	logins := func() int {
		h.boxd.mu.Lock()
		defer h.boxd.mu.Unlock()
		return len(h.boxd.registryLogins)
	}

	setLastLogin := func(ago time.Duration, known bool) {
		h.svc.registryMu.Lock()
		defer h.svc.registryMu.Unlock()
		if known {
			h.svc.registryTime[b.ID] = time.Now().Add(-ago)
		} else {
			delete(h.svc.registryTime, b.ID)
		}
	}

	// Claimed (logged in) 20 hours ago and not refreshed since: refresh on thaw
	setLastLogin(20*time.Hour, true)
	if _, err := h.svc.Exec(ctx, freeze(20*time.Hour), ExecRequest{Cmd: "docker pull x"}); err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	got := h.boxd.registryLogins
	h.boxd.mu.Unlock()
	if len(got) != 1 || got[0].Password != "fresh-token" || got[0].Server != "123456789012.dkr.ecr.ap-northeast-1.amazonaws.com" {
		t.Fatalf("a thaw after a long freeze must refresh docker login first: %+v", got)
	}
	// Just refreshed: freezing and thawing again does not refresh
	if _, err := h.svc.Exec(ctx, freeze(20*time.Hour), ExecRequest{Cmd: "true"}); err != nil {
		t.Fatal(err)
	}
	if n := logins(); n != 1 {
		t.Fatalf("a login refreshed moments ago must not be refreshed again: %d", n)
	}
	// This control has no record (redeployed, another task): count from the claim time, so a box claimed 20 hours ago is still refreshed
	setLastLogin(0, false)
	if _, err := h.svc.Exec(ctx, freeze(20*time.Hour), ExecRequest{Cmd: "true"}); err != nil {
		t.Fatal(err)
	}
	if n := logins(); n != 2 {
		t.Fatalf("without a record on this control task, a box claimed 20 h ago must be refreshed: %d", n)
	}
}
