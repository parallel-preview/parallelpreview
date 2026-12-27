package boxes

import (
	"fmt"
	"strings"
	"testing"
)

func TestValidateServices(t *testing.T) {
	ok := []ServiceSpec{{Name: "api", Port: 3000}, {Name: "worker.internal", Port: 8080}}
	if err := ValidateServices(ok); err != nil {
		t.Fatal(err)
	}
	if err := ValidateServices(nil); err != nil {
		t.Fatal("empty list must be valid")
	}
	bad := [][]ServiceSpec{
		{{Name: "API", Port: 3000}},
		{{Name: "-api", Port: 3000}},
		{{Name: "api", Port: 0}},
		{{Name: "api", Port: 70000}},
		{{Name: "api", Port: 3000}, {Name: "api", Port: 3001}},
	}
	for i, specs := range bad {
		if err := ValidateServices(specs); err == nil {
			t.Errorf("case %d must fail: %+v", i, specs)
		}
	}
}

func TestValidateExternalBaseURL(t *testing.T) {
	got, err := ValidateExternalBaseURL(" https://staging.example.com/base/ ")
	if err != nil || got != "https://staging.example.com/base" {
		t.Fatalf("%q %v", got, err)
	}
	if got, err := ValidateExternalBaseURL(""); err != nil || got != "" {
		t.Fatal("empty is allowed")
	}
	for _, raw := range []string{"ftp://x", "example.com", "https://user:pw@example.com", "https://example.com/?q=1", "https://example.com/#f"} {
		if _, err := ValidateExternalBaseURL(raw); err == nil {
			t.Errorf("%q must fail", raw)
		}
	}
}

func TestValidateSecretNames(t *testing.T) {
	if err := ValidateSecretNames([]string{"API_KEY", "DB_URL_2"}); err != nil {
		t.Fatal(err)
	}
	for _, names := range [][]string{{"api_key"}, {"1KEY"}, {"A", "A"}, {""}} {
		if err := ValidateSecretNames(names); err == nil {
			t.Errorf("%v must fail", names)
		}
	}
}

// Service names can also be private address ranges (for callers that dial IPs straight from the registry); public addresses and overly wide ranges are refused.
// Several names on one port are allowed: the port is the service on the box.
func TestValidateServicesShareAPort(t *testing.T) {
	if err := ValidateServices([]ServiceSpec{{Name: "worker-dev.internal", Port: 9090}, {Name: "172.16.0.0/16", Port: 9090}}); err != nil {
		t.Fatalf("same port, different names must be allowed: %v", err)
	}
	if err := ValidateServices([]ServiceSpec{{Name: "api", Port: 3000}, {Name: "api", Port: 3001}}); err == nil {
		t.Fatal("duplicate name must fail")
	}
}

func TestValidateServicesAddrRange(t *testing.T) {
	for _, name := range []string{"172.16.0.0/16", "10.0.0.0/8", "192.168.1.0/24", "100.64.0.0/10", "10.1.2.3"} {
		if err := ValidateServices([]ServiceSpec{{Name: name, Port: 9090}}); err != nil {
			t.Errorf("%q must be accepted: %v", name, err)
		}
	}
	for _, name := range []string{"8.8.8.0/24", "1.2.3.4", "172.16.0.0/11", "10.0.0.0/33", "fd00::/8", "172.16.0.0/"} {
		if err := ValidateServices([]ServiceSpec{{Name: name, Port: 9090}}); err == nil {
			t.Errorf("%q must be rejected", name)
		}
	}
}

// Ports 80 and 9095 are what boxd itself listens on in the box: without targetPort they are refused with an error saying how to fix it; targetPort cannot be either of them.
func TestValidateServicesTargetPort(t *testing.T) {
	err := ValidateServices([]ServiceSpec{{Name: "api.test.internal", Port: 80}})
	want := "port 80 in the box is boxd's scene entry; add targetPort, the port your process listens on — callers keep dialing api.test.internal:80"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("port 80 without targetPort: %v", err)
	}
	for _, specs := range [][]ServiceSpec{
		{{Name: "api", Port: 9095}},
		{{Name: "api", Port: 3000, TargetPort: 80}},
		{{Name: "api", Port: 3000, TargetPort: 9095}},
		{{Name: "api", Port: 3000, TargetPort: 70000}},
		{{Name: "172.16.0.0/16", Port: 80}},
	} {
		if err := ValidateServices(specs); err == nil {
			t.Errorf("%+v must fail", specs)
		}
	}
	ok := []ServiceSpec{{Name: "api.test.internal", Port: 80, TargetPort: 18080}, {Name: "w1", Port: 8080, TargetPort: 18081}, {Name: "w2", Port: 8080, TargetPort: 18082}}
	if err := ValidateServices(ok); err != nil {
		t.Fatal(err)
	}
}

func TestRequiredFeatures(t *testing.T) {
	if got := RequiredFeatures([]ServiceSpec{{Name: "api", Port: 3000}, {Name: "b", Port: 4000, TargetPort: 4000}}); len(got) != 0 {
		t.Fatalf("no targetPort needs nothing: %v", got)
	}
	if got := RequiredFeatures([]ServiceSpec{{Name: "api", Port: 80, TargetPort: 18080}}); len(got) != 1 || got[0] != FeatureTargetPort {
		t.Fatalf("targetPort needs %q: %v", FeatureTargetPort, got)
	}
	if got := MissingFeatures([]string{"targetport"}, []string{"addr-per-name", "targetport"}); len(got) != 0 {
		t.Fatalf("missing: %v", got)
	}
	if got := MissingFeatures([]string{"targetport"}, nil); len(got) != 1 {
		t.Fatalf("old boxd reports nothing: %v", got)
	}
}

// Version container env: only with version; names follow shell variable rules; SBX_BOX_ID is set by the box; count and length are limited.
func TestValidateVersionEnv(t *testing.T) {
	v := func(env map[string]string) ServiceSpec {
		return ServiceSpec{Name: "billing.acme.internal", Port: 8080, Version: "v-billing-2", Env: env}
	}
	if err := validateService("services[0]", v(map[string]string{"WORKERS_ENABLED": "false", "SENTRY_ENVIRONMENT": "psbx", "MSG": "it's a\nmulti-line value"})); err != nil {
		t.Fatalf("valid env: %v", err)
	}
	long := strings.Repeat("x", maxVersionEnvValue+1)
	many := map[string]string{}
	for i := 0; i <= maxVersionEnv; i++ {
		many[fmt.Sprintf("K%d", i)] = "1"
	}
	for name, spec := range map[string]ServiceSpec{
		"without version":  {Name: "billing.acme.internal", Port: 8080, TargetPort: 8081, Env: map[string]string{"A": "1"}},
		"on a link":        {Name: "billing.acme.internal", Port: 8080, FromBox: "abcdefabcdef", Env: map[string]string{"A": "1"}},
		"bad name":         v(map[string]string{"1ABC": "x"}),
		"name with dash":   v(map[string]string{"MY-VAR": "x"}),
		"sets SBX_BOX_ID":  v(map[string]string{"SBX_BOX_ID": "x"}),
		"value too long":   v(map[string]string{"A": long}),
		"NUL in the value": v(map[string]string{"A": "a\x00b"}),
		"too many":         v(many),
	} {
		if err := validateService("services[0]", spec); err == nil {
			t.Errorf("%s must fail", name)
		}
	}
}
