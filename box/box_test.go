package box

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestClaimFromBootingToReady(t *testing.T) {
	env := newTestBox(t)
	b := env.box
	if b.State() != StateBooting {
		t.Fatalf("initial state %s", b.State())
	}
	apiPort, workerPort := freePort(t), freePort(t)
	req := claimRequest([]ServiceSpec{{Name: "api", Port: apiPort}, {Name: "worker", Port: workerPort}}, "https://dev.example.com")
	req.Secrets = map[string]string{"API_KEY": "s3cret"}
	req.IdleTimeoutMin = 30
	req.Registry = &RegistryLogin{Server: "123.dkr.ecr.ap-northeast-1.amazonaws.com", Username: "AWS", Password: "tok"}
	h, err := b.Claim(req)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if h.State != StateReady || b.State() != StateReady {
		t.Fatalf("state after claim: %s", h.State)
	}
	if h.TenantID != "t1" || h.SceneHost != req.SceneHost || h.IdleTimeoutMin != 30 || h.ClaimedAt == nil {
		t.Errorf("health after claim: %+v", h)
	}
	if h.Wiring == nil || h.Wiring.Entry != "api" || len(h.Wiring.Services) != 2 || h.Wiring.Services[0].Mode != ModeExternal {
		t.Errorf("wiring: %+v", h.Wiring)
	}
	if strings.Join(h.Features, ",") != "targetport,addr-per-name,scene-ports,link,endpoints,take-over,capture,web-mark,screen-orientation,review-hello,replay-render,exec-strict,exec-user,device-state,shot-wait,shot-tab,device-restart,exec-id,exec-tail,exec-readonly,proc-ready,proc-owner,input-press,replay-render-api,record-tab,ios-park,record-steps,tester-screens,tester-mic" {
		t.Errorf("health should include features: %v", h.Features)
	}
	// Each name resolves to its own address, not the box's IP
	hosts := readHosts(t, env.hostsPath)
	if !strings.Contains(hosts, "127.0.100.1 api\n") || !strings.Contains(hosts, "127.0.100.2 worker\n") {
		t.Errorf("hosts file: %q", hosts)
	}
	if atomic.LoadInt32(&env.reloads) < 2 {
		t.Errorf("dnsmasq reload count %d", env.reloads)
	}
	if len(env.logins) != 1 || env.logins[0].Server != req.Registry.Server {
		t.Errorf("docker login not called: %+v", env.logins)
	}
	// secrets reach the exec environment but not health or the stored claim copy
	found := false
	for _, e := range b.execEnv() {
		if e == "API_KEY=s3cret" {
			found = true
		}
	}
	if !found {
		t.Error("secret not in exec env")
	}
	b.mu.Lock()
	if b.claim.Secrets != nil || b.claim.TakeoverKey != "" || b.claim.Registry != nil {
		t.Error("claim copy must not keep secrets, takeoverKey or registry")
	}
	b.mu.Unlock()
	// external: a rule sends the name's port to the shared forwarder; boxd does not hold api's port
	fwd := b.wiring.ForwarderAddr()
	conn, err := net.DialTimeout("tcp", fwd, time.Second)
	if err != nil {
		t.Fatalf("forwarder not listening: %v", err)
	}
	conn.Close()
	fip, fport, _ := net.SplitHostPort(fwd)
	fp, _ := strconv.Atoi(fport)
	if rules := env.ops.lastDNAT(); len(rules) == 0 || rules[0] != (DNATRule{Dest: "127.0.100.1/32", Port: apiPort, ToIP: fip, ToPort: fp}) {
		t.Errorf("api:port should route to the forwarder: %+v", rules)
	}
	if ln, err := net.Listen("tcp", ":"+strconv.Itoa(apiPort)); err != nil {
		t.Errorf("boxd must not hold the tenant's port: %v", err)
	} else {
		ln.Close()
	}

	// Same token sent again: idempotent, returns the current state
	if h2, err := b.Claim(req); err != nil || h2.State != StateReady {
		t.Errorf("idempotent re-claim: %v", err)
	}
	// Different token: 409
	other := req
	other.BoxToken = "another-token-0123456789"
	if _, err := b.Claim(other); err == nil || err.(*ClaimError).Status != http.StatusConflict {
		t.Errorf("second tenant claim should be 409, got %v", err)
	}

	// shutdown → terminated; forwarder and DNS are cleared
	b.Shutdown("test")
	if b.State() != StateTerminated {
		t.Fatalf("after shutdown: %s", b.State())
	}
	if h := b.Health(); h.StopReason != "test" {
		t.Errorf("stop reason %q", h.StopReason)
	}
	if hosts := readHosts(t, env.hostsPath); hosts != "" {
		t.Errorf("hosts not cleared: %q", hosts)
	}
	if _, err := net.DialTimeout("tcp", fwd, time.Second); err == nil {
		t.Error("forwarder still listening after shutdown")
	}
	if last := env.ops.lastDNAT(); last != nil || len(env.ops.del) != len(env.ops.added) {
		t.Errorf("shutdown should clear rules and addresses: dnat=%v added=%v del=%v", last, env.ops.added, env.ops.del)
	}
	select {
	case <-b.Done():
	default:
		t.Error("Done not closed")
	}
	if _, err := b.Claim(req); err == nil {
		t.Error("claim after terminated must fail")
	}
}

func TestClaimValidation(t *testing.T) {
	env := newTestBox(t)
	b := env.box
	good := claimRequest([]ServiceSpec{{Name: "api", Port: freePort(t)}}, "")
	bad := []func(r *ClaimRequest){
		func(r *ClaimRequest) { r.BoxID = "other" },
		func(r *ClaimRequest) { r.BoxToken = "short" },
		func(r *ClaimRequest) { r.TenantID = "" },
		func(r *ClaimRequest) { r.SceneHost = "" },
		func(r *ClaimRequest) { r.TakeoverKey = "nope" },
		func(r *ClaimRequest) { r.IdleTimeoutMin = -1 },
		func(r *ClaimRequest) { r.Secrets = map[string]string{"BAD-NAME": "x"} },
		func(r *ClaimRequest) { r.Registry = &RegistryLogin{Server: "x"} },
		func(r *ClaimRequest) { r.Services = []ServiceSpec{{Name: "api", Port: 0}} },
		func(r *ClaimRequest) { r.ExternalBaseURL = "dev.example.com" },
	}
	for i, mutate := range bad {
		r := good
		mutate(&r)
		_, err := b.Claim(r)
		if err == nil {
			t.Errorf("case %d accepted", i)
			continue
		}
		if err.(*ClaimError).Status != http.StatusBadRequest {
			t.Errorf("case %d status %d", i, err.(*ClaimError).Status)
		}
	}
	if b.State() != StateBooting {
		t.Errorf("validation failures must not change state, got %s", b.State())
	}
	if hosts := readHosts(t, env.hostsPath); hosts != "" {
		t.Errorf("hosts touched: %q", hosts)
	}
}

// Routing rules fail to apply during claim (iptables error): the box returns to spare, DNS, addresses and the forwarder
// are torn down, and it can be claimed again.
func TestClaimRollbackOnRoutingFailure(t *testing.T) {
	env := newTestBox(t)
	b := env.box
	port := freePort(t)
	env.ops.failDNAT = errors.New("iptables-restore: exit status 1")
	req := claimRequest([]ServiceSpec{{Name: "api", Port: port}}, "https://dev.example.com")
	_, err := b.Claim(req)
	if err == nil || err.(*ClaimError).Status != http.StatusInternalServerError || !errors.Is(err, ErrApplyRoutes) {
		t.Fatalf("expected 500 ErrApplyRoutes, got %v", err)
	}
	if b.State() != StateSpare {
		t.Errorf("state after failed apply: %s", b.State())
	}
	if hosts := readHosts(t, env.hostsPath); hosts != "" {
		t.Errorf("hosts not rolled back: %q", hosts)
	}
	if len(env.ops.del) != len(env.ops.added) {
		t.Errorf("addresses not released: added=%v del=%v", env.ops.added, env.ops.del)
	}
	env.ops.failDNAT = nil
	if _, err := b.Claim(req); err != nil {
		t.Fatalf("re-claim after the failure cleared: %v", err)
	}
	if b.State() != StateReady {
		t.Errorf("state %s", b.State())
	}
	// Addresses are assigned from scratch: the same config gives a name the same address (as when control re-claims after a boxd restart)
	if h := readHosts(t, env.hostsPath); h != "127.0.100.1 api\n" {
		t.Errorf("hosts after re-claim: %q", h)
	}
	b.Shutdown("done")
}

// A port 80 service without targetPort: claim fails with 400 and an error that says how to fix it; with targetPort it is accepted.
func TestClaimPort80NeedsTargetPort(t *testing.T) {
	env := newTestBox(t)
	_, err := env.box.Claim(claimRequest([]ServiceSpec{{Name: "api.test.internal", Port: 80}}, "https://example.com"))
	var ce *ClaimError
	if !errors.As(err, &ce) || ce.Status != http.StatusBadRequest || !strings.Contains(err.Error(), "add targetPort") {
		t.Fatalf("want 400 asking for targetPort, got %v", err)
	}
	h, err := env.box.Claim(claimRequest([]ServiceSpec{{Name: "api.test.internal", Port: 80, TargetPort: 18080}}, "https://example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if s := h.Wiring.Services[0]; s.Port != 80 || s.TargetPort != 18080 || s.Mode != ModeExternal {
		t.Fatalf("wiring: %+v", h.Wiring.Services)
	}
	env.box.Shutdown("done")
}

func TestClaimRollbackOnRegistryFailure(t *testing.T) {
	env := newTestBox(t)
	env.loginErr = context.DeadlineExceeded
	req := claimRequest([]ServiceSpec{{Name: "api", Port: freePort(t)}}, "")
	req.Registry = &RegistryLogin{Server: "r", Username: "u", Password: "p"}
	_, err := env.box.Claim(req)
	if err == nil || err.(*ClaimError).Status != http.StatusBadGateway {
		t.Fatalf("expected 502, got %v", err)
	}
	if env.box.State() != StateSpare {
		t.Errorf("state %s", env.box.State())
	}
}

func TestInterruptAndTakeoverState(t *testing.T) {
	env := newTestBox(t)
	b := env.box
	if _, err := b.Claim(claimRequest([]ServiceSpec{{Name: "api", Port: freePort(t)}}, "")); err != nil {
		t.Fatal(err)
	}
	b.incViewer()
	if b.State() != StateTakeover || !b.Health().Takeover.Active || b.Health().Takeover.Viewers != 1 {
		t.Errorf("viewer should make state takeover: %s %+v", b.State(), b.Health().Takeover)
	}
	b.decViewer()
	if b.State() != StateReady {
		t.Errorf("state after viewer left: %s", b.State())
	}
	b.Interrupt("spot terminate", "2026-09-16T12:05:00Z")
	h := b.Health()
	if h.State != StateInterrupted || h.Interrupted == nil || h.Interrupted.Reason != "spot terminate" {
		t.Errorf("interrupted health: %+v", h)
	}
	b.Interrupt("again", "")
	if b.Health().Interrupted.Reason != "spot terminate" {
		t.Error("second interrupt overwrote the first")
	}
	b.Shutdown("x")
	if b.State() != StateInterrupted {
		t.Errorf("interrupted is final, got %s", b.State())
	}
}

func TestIdleTimeout(t *testing.T) {
	env := newTestBox(t)
	b := env.box
	req := claimRequest([]ServiceSpec{{Name: "api", Port: freePort(t)}}, "")
	req.IdleTimeoutMin = 10
	if _, err := b.Claim(req); err != nil {
		t.Fatal(err)
	}
	env.advance(9 * time.Minute)
	if b.CheckIdle() {
		t.Error("shut down before timeout")
	}
	b.touch()
	env.advance(9 * time.Minute)
	if b.CheckIdle() {
		t.Error("touch did not reset idle")
	}
	env.advance(2 * time.Minute)
	b.incViewer()
	if b.CheckIdle() {
		t.Error("must not shut down while someone is taking over")
	}
	b.decViewer()
	env.advance(11 * time.Minute)
	if !b.CheckIdle() || b.State() != StateTerminated {
		t.Errorf("idle timeout did not shut down: %s", b.State())
	}
	if !strings.Contains(b.Health().StopReason, "idle") {
		t.Errorf("stop reason %q", b.Health().StopReason)
	}
}

func TestNoIdleTimeoutByDefault(t *testing.T) {
	env := newTestBox(t)
	if _, err := env.box.Claim(claimRequest([]ServiceSpec{{Name: "api", Port: freePort(t)}}, "")); err != nil {
		t.Fatal(err)
	}
	env.advance(100 * time.Hour)
	if env.box.CheckIdle() {
		t.Error("idleTimeoutMin=0 must never shut down")
	}
}

func TestReportLoopRetriesThenSpare(t *testing.T) {
	env := newTestBox(t)
	atomic.StoreInt32(&env.control.failFirst, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	env.box.reportLoop(ctx)
	if env.box.State() != StateSpare {
		t.Fatalf("state after report: %s", env.box.State())
	}
	env.control.mu.Lock()
	defer env.control.mu.Unlock()
	if len(env.control.reports) != 1 || env.control.reports[0].InstanceID != "i-0123456789abcdef0" || env.control.reports[0].BoxdVersion != "test" {
		t.Errorf("report body: %+v", env.control.reports)
	}
	if env.control.auths[0] != "Bearer "+testBootToken {
		t.Errorf("auth header %q", env.control.auths[0])
	}
}

func TestHeartbeatCarriesState(t *testing.T) {
	env := newTestBox(t)
	if _, err := env.box.Claim(claimRequest([]ServiceSpec{{Name: "api", Port: freePort(t)}}, "")); err != nil {
		t.Fatal(err)
	}
	if err := env.box.ctrl.Heartbeat(context.Background(), env.box.Health()); err != nil {
		t.Fatal(err)
	}
	env.control.mu.Lock()
	defer env.control.mu.Unlock()
	if len(env.control.heartbeats) != 1 || env.control.heartbeats[0].State != StateReady || env.control.heartbeats[0].BoxID != testBoxID {
		t.Errorf("heartbeat: %+v", env.control.heartbeats)
	}
	if env.control.heartbeats[0].Wiring == nil || env.control.heartbeats[0].Wiring.Entry != "api" {
		t.Errorf("heartbeat wiring missing: %+v", env.control.heartbeats[0].Wiring)
	}
}

func TestSpotLoopInterrupts(t *testing.T) {
	env := newTestBox(t)
	env.imds.set("meta-data/spot/instance-action", `{"action":"terminate","time":"2026-09-16T12:02:00Z"}`)
	a, err := SpotInstanceAction(context.Background(), env.imds)
	if err != nil || a == nil || a.Action != "terminate" {
		t.Fatalf("spot action: %+v %v", a, err)
	}
	env.box.Interrupt("spot "+a.Action, a.Time)
	h := env.box.Health()
	if h.State != StateInterrupted || h.Interrupted.DeadlineAt != "2026-09-16T12:02:00Z" {
		t.Errorf("health: %+v", h)
	}
	fresh := newFakeIMDS("http://127.0.0.1:1")
	if a, err := SpotInstanceAction(context.Background(), fresh); err != nil || a != nil {
		t.Errorf("no action should be nil: %+v %v", a, err)
	}
}
