package boxes

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestResolveVersion(t *testing.T) {
	versions := []*Version{
		{ID: "v-api-2", Service: "api", Label: "v2"},
		{ID: "v-billing-2", Service: "billing", Label: "v2"},
		{ID: "v-billing-3", Service: "billing", Label: "v3"},
		{ID: "v-web-2", Service: "web", Label: "v2"},
	}
	cases := []struct {
		name, ref, want string
	}{
		{"billing.acme.internal", "v-api-2", "v-api-2"},           // a version id is used directly, whatever the name
		{"billing.acme.internal", "v3", "v-billing-3"},            // only one has the label
		{"billing.acme.internal", "v2", "v-billing-2"},            // several services have v2: the name's first segment is billing
		{"api", "v2", "v-api-2"},                                  // service name equals the declared name
		{"billing.acme.internal", " v-billing-2 ", "v-billing-2"}, // surrounding spaces ignored
	}
	for _, c := range cases {
		v, err := ResolveVersion(versions, c.name, c.ref)
		if err != nil || v.ID != c.want {
			t.Fatalf("%s %q: got %v %v, want %s", c.name, c.ref, v, err, c.want)
		}
	}
	// Ambiguous: list the choices and ask the agent for a versionId
	_, err := ResolveVersion(versions, "gateway.acme.internal", "v2")
	var ue *UserError
	if !errors.As(err, &ue) || ue.Status != 400 || !strings.Contains(err.Error(), "api/v2 → v-api-2, billing/v2 → v-billing-2, web/v2 → v-web-2") {
		t.Fatalf("ambiguous label: %v", err)
	}
	for _, ref := range []string{"v9", ""} {
		if _, err := ResolveVersion(versions, "api", ref); !errors.As(err, &ue) || ue.Status != 400 {
			t.Fatalf("ref %q: %v", ref, err)
		}
	}
}

func TestVersionContainerName(t *testing.T) {
	for in, want := range map[string]string{
		"billing.acme.internal":               "psbx-svc-billing-acme-internal",
		"API.Acme.internal":                   "psbx-svc-api-acme-internal",
		"10.0.0.0/8":                          "psbx-svc-10-0-0-0-8",
		"--":                                  "psbx-svc-service",
		strings.Repeat("a", 60) + ".internal": "psbx-svc-" + strings.Repeat("a", 50),
	} {
		if got := versionContainerName(in); got != want {
			t.Fatalf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestPickTargetPort(t *testing.T) {
	if got := pickTargetPort(8080, map[int]bool{3000: true}); got != 8080 {
		t.Fatalf("free port: %d", got)
	}
	// 80 and 9095 belong to boxd and 8080 is taken by a service: pick upward from 20000
	if got := pickTargetPort(80, nil); got != 20000 {
		t.Fatalf("port 80: %d", got)
	}
	if got := pickTargetPort(9095, map[int]bool{}); got != 20000 {
		t.Fatalf("port 9095: %d", got)
	}
	if got := pickTargetPort(8080, map[int]bool{8080: true, 20000: true, 20001: true}); got != 20002 {
		t.Fatalf("taken: %d", got)
	}
}

func TestVersionRunScript(t *testing.T) {
	r := versionRun{Image: "123456789012.dkr.ecr.ap-northeast-1.amazonaws.com/parallelsandbox/tenant-t1:billing-v2", VersionID: "v-billing-2",
		Label: "v2", EnvService: "billing", Container: "psbx-svc-billing-acme-internal", TargetPort: 20000, Port: 8080}
	s := versionRunScript(r)
	for _, want := range []string{
		"img='123456789012.dkr.ecr.ap-northeast-1.amazonaws.com/parallelsandbox/tenant-t1:billing-v2'",
		"name='psbx-svc-billing-acme-internal'",
		"cport=''",                             // no containerPort given: use the image's EXPOSE
		"then cport=8080",                      // no EXPOSE: use the declared port
		"envfile='/work/.sbx/env/billing.env'", // pass in the environment's billing config if any
		`--label psbx.version='v-billing-2' "$@" -e SBX_BOX_ID -p 20000:"$cport" "$img"`,
		"--restart unless-stopped",
		`/dev/tcp/$cip/$cport`, // wait for the program in the container, not docker-proxy
		"docker logs --tail 50",
		"the container exited before it listened on port $cport (restarts: ${restarts:-unknown})", // exited quickly: say clearly it was not a timeout
		"did not start listening on port $cport within 120 s",                                     // really timed out
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("script lacks %q:\n%s", want, s)
		}
	}
	r.ContainerPort = 3000
	if s := versionRunScript(r); !strings.Contains(s, "cport='3000'") {
		t.Fatalf("explicit containerPort:\n%s", s)
	}
	// env: after --env-file (same names override the file), sorted by name; quotes and $(…) in values are just strings
	r.Env = map[string]string{"WORKERS_ENABLED": "false", "GREETING": "it's here $(touch /tmp/pwned)"}
	withEnv := versionRunScript(r)
	envfileAt, greetingAt, workersAt := strings.Index(withEnv, "set -- --env-file"), strings.Index(withEnv, `set -- "$@" -e 'GREETING=it'\''s here $(touch /tmp/pwned)'`), strings.Index(withEnv, `set -- "$@" -e 'WORKERS_ENABLED=false'`)
	if envfileAt < 0 || greetingAt < envfileAt || workersAt < greetingAt {
		t.Fatalf("env must follow the env file, sorted and quoted:\n%s", withEnv)
	}
	r.Env = nil
	// Tenant strings (image, service name, label) with quotes or $(…) are just strings: the script must be valid bash and never execute them
	r.Image = "repo:tag'; rm -rf / #"
	r.EnvService = "billing$(touch /tmp/pwned)"
	r.Label = "v2`id`"
	if bash, err := exec.LookPath("bash"); err == nil {
		for _, script := range []string{versionRunScript(r), s} {
			cmd := exec.Command(bash, "-n")
			cmd.Stdin = strings.NewReader(script)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("bash -n: %v %s\n%s", err, out, script)
			}
		}
	}
	evil := versionRunScript(r)
	for _, want := range []string{`img='repo:tag'\''; rm -rf / #'`, "what='billing$(touch /tmp/pwned)@v2`id`'", "envfile='/work/.sbx/env/billing$(touch /tmp/pwned).env'"} {
		if !strings.Contains(evil, want) {
			t.Fatalf("not quoted, want %q:\n%s", want, evil)
		}
	}
	for _, line := range strings.Split(evil, "\n") {
		if strings.Contains(line, "pwned") && !strings.HasPrefix(line, "what=") && !strings.HasPrefix(line, "envfile=") {
			t.Fatalf("tenant text outside a quoted assignment: %q", line)
		}
	}
}

// With PSBX_DOCKER_IT=1, really runs it on a machine with docker (a box). The nginx image only EXPOSEs 80: the script must pick
// it, publish on targetPort and wait until the container really listens; alpine exits at once (nothing listens): the script must fail and print the container's log.
func TestVersionRunScriptWithDocker(t *testing.T) {
	if os.Getenv("PSBX_DOCKER_IT") != "1" {
		t.Skip("set PSBX_DOCKER_IT=1 on a machine with docker")
	}
	suffix := fmt.Sprint(time.Now().UnixNano() % 1_000_000)
	ok, bad := "psbx-svc-it-ok-"+suffix, "psbx-svc-it-bad-"+suffix
	defer exec.Command("docker", "rm", "-f", ok, bad).Run()

	out, err := exec.Command("bash", "-c", versionRunScript(versionRun{Image: "nginx:alpine", VersionID: "v-it", Label: "it", EnvService: "it",
		Container: ok, TargetPort: 20080, Port: 8080, Env: map[string]string{"GREETING": "it's here $(id)"}})).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "listens on 80, published on 20080") {
		t.Fatalf("nginx: %v\n%s", err, out)
	}
	// env reaches the container with values as-is (quotes and $(…) are not executed)
	env, err := exec.Command("docker", "exec", ok, "printenv", "GREETING").Output()
	if err != nil || strings.TrimSpace(string(env)) != "it's here $(id)" {
		t.Fatalf("env in the container: %v %q", err, env)
	}
	res, err := http.Get("http://127.0.0.1:20080/")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("published port: %v %v", res, err)
	}
	res.Body.Close()
	if label, _ := exec.Command("docker", "inspect", "-f", `{{index .Config.Labels "psbx.version"}}`, ok).Output(); strings.TrimSpace(string(label)) != "v-it" {
		t.Fatalf("label %q", label)
	}

	out, err = exec.Command("bash", "-c", versionRunScript(versionRun{Image: "alpine:3", VersionID: "v-it", Label: "it", EnvService: "it",
		Container: bad, TargetPort: 20081, Port: 8080})).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "the container exited before it listened on port 8080 (restarts: ") {
		t.Fatalf("alpine exits at once, so it must fail as exited, not as a timeout: %v\n%s", err, out)
	}
}
