package boxes

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fakeEnvs struct{}

func (fakeEnvs) Resolve(_ context.Context, _, name string) (string, string, error) {
	if name != "dev" {
		return "", "", userErr(400, "environment %s not found", name)
	}
	return "env-dev", "https://dev.example.com", nil
}

func (fakeEnvs) ForClaim(_ context.Context, _, id string) (map[string]map[string]string, []PrivateEndpoint, error) {
	if id != "env-dev" {
		return nil, nil, errors.New("unexpected environment " + id)
	}
	return map[string]map[string]string{"api": {"DATABASE_URL": "postgres://app@db.internal:5432/app"}},
		[]PrivateEndpoint{{Host: "db.internal", Port: 5432}}, nil
}

func (fakeEnvs) AWSRole(_ context.Context, _, id string) (string, string, error) {
	if id == "env-dev" {
		return "arn:aws:iam::123456789012:role/psbx-box", "ap-northeast-1", nil
	}
	return "", "", nil
}

func (fakeEnvs) Name(_ context.Context, _, id string) string {
	if id == "env-dev" {
		return "dev"
	}
	return ""
}

// Starting with an environment: at claim time boxd gets the full service config and private addresses, the box remembers the
// environment, status shows its name, and the environment's externalBaseUrl is used when none is given.
func TestStartWithEnvironment(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-env", PlanPro, 4101)

	_, err := h.svc.Start(ctx, tenant, StartRequest{Environment: "dev"})
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("a control without environments should reject it: %v", err)
	}
	h.svc.environments = fakeEnvs{}
	var ue *UserError
	if _, err := h.svc.Start(ctx, tenant, StartRequest{Environment: "staging"}); !errors.As(err, &ue) || ue.Status != 400 {
		t.Fatalf("an unknown environment should be a 400: %v", err)
	}

	h.spare()
	box, err := h.svc.Start(ctx, tenant, StartRequest{Environment: "dev"})
	if err != nil || box.Status != StatusReady {
		t.Fatalf("start: %+v %v", box, err)
	}
	if box.EnvironmentID != "env-dev" || box.ExternalBaseURL != "https://dev.example.com" {
		t.Fatalf("the box should remember the environment and its externalBaseUrl: %q %q", box.EnvironmentID, box.ExternalBaseURL)
	}
	h.boxd.mu.Lock()
	claim := h.boxd.claim
	h.boxd.mu.Unlock()
	if claim == nil || claim.Env["api"]["DATABASE_URL"] != "postgres://app@db.internal:5432/app" || len(claim.Endpoints) != 1 || claim.Endpoints[0].Host != "db.internal" {
		t.Fatalf("the claim should carry the service config and private addresses: %+v", claim)
	}
	stored, err := h.store.GetOwned(ctx, tenant.TenantID, box.ID)
	if err != nil || stored.EnvironmentID != "env-dev" {
		t.Fatalf("the table should have environment_id: %+v %v", stored, err)
	}
	if st := h.svc.Status(ctx, stored); st.Environment != "dev" {
		t.Fatalf("status should show the environment name: %q", st.Environment)
	}

	h.spare()
	box2, err := h.svc.Start(ctx, tenant, StartRequest{Environment: "dev", ExternalBaseURL: "https://other.example.com"})
	if err != nil || box2.ExternalBaseURL != "https://other.example.com" {
		t.Fatalf("an explicit externalBaseUrl takes precedence: %+v %v", box2, err)
	}

	// A modified service runs inside the box: when a declared service has the same name as a private address, that address
	// bypasses the connector and the name is left to the box
	h.spare()
	if _, err := h.svc.Start(ctx, tenant, StartRequest{Environment: "dev", Services: []ServiceSpec{{Name: "db.internal", Port: 5432}}}); err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	claim = h.boxd.claim
	h.boxd.mu.Unlock()
	if claim == nil || len(claim.Endpoints) != 0 || claim.Env["api"] == nil {
		t.Fatalf("the same-named private address should be dropped while the config is still given: %+v", claim)
	}
}

// sandbox_status's running.background lists only processes still running: no empty logTail, no exitCode that has no meaning
// yet, and a logPath.
func TestStatusRunningOmitsLogTailAndExitCode(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-activity", PlanPro, 4102)
	h.spare()
	box, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	st := h.svc.Status(ctx, box)
	if st.Running == nil || len(st.Running.Background) != 1 {
		t.Fatalf("running: %+v", st.Running)
	}
	p := st.Running.Background[0]
	if _, ok := p["logTail"]; ok {
		t.Fatalf("should not include logTail: %v", p)
	}
	if _, ok := p["exitCode"]; ok {
		t.Fatalf("a running process should not include exitCode: %v", p)
	}
	if p["logPath"] != "/work/.sbx/logs/bg1.log" || p["running"] != true {
		t.Fatalf("should include logPath: %v", p)
	}
}

// A service declared as an address range: private addresses within the range on the same port no longer go through the
// connector (inside the box that address points at the box itself).
func TestWithoutServiceHostsAddrRange(t *testing.T) {
	eps := []PrivateEndpoint{
		{Host: "db.internal", Port: 5432},
		{Host: "172.16.18.58", Port: 9090},
		{Host: "172.16.18.58", Port: 5432},
		{Host: "10.1.2.3", Port: 9090},
	}
	got := withoutServiceHosts(eps, []ServiceSpec{{Name: "172.16.0.0/16", Port: 9090}})
	want := []PrivateEndpoint{{Host: "db.internal", Port: 5432}, {Host: "172.16.18.58", Port: 5432}, {Host: "10.1.2.3", Port: 9090}}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %+v", got)
		}
	}
}
