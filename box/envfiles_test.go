package box

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The easiest mistake in end-to-end tests is not knowing which variable connects to the dev database;
// dumping the whole config in as-is writes to real data. Variables that point at the environment itself must be marked.
func TestEnvFilesMarkWhatPointsAtTheEnvironment(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "env")
	hosts := EnvironmentHosts(
		[]PrivateEndpoint{{Host: "db.customer.internal", Port: 5432}},
		"https://dev.example.com",
		[]ServiceSpec{{Name: "api", Port: 8080}},
	)
	if strings.Join(hosts, ",") != "db.customer.internal,dev.example.com" {
		t.Fatalf("environment hosts: %v", hosts)
	}
	err := WriteEnvFiles(dir, map[string]map[string]string{"api": {
		"DATABASE_URL": "postgres://u:p@db.customer.internal:5432/app",
		"UPSTREAM":     "https://dev.example.com/v1",
		"API_BASE":     "http://api:8080",
		"OTHER":        "https://notdev.example.com.evil.test/x",
		"GREETING":     "hello",
	}}, hosts)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"api.env", "api.sh"} {
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		text := string(body)
		for _, want := range []string{"DATABASE_URL points at db.customer.internal", "UPSTREAM points at dev.example.com"} {
			if !strings.Contains(text, want) {
				t.Fatalf("%s is missing warning %q:\n%s", name, want, text)
			}
		}
		// api is a declared service pointing at the box; it must not count as the environment.
		if strings.Contains(text, "API_BASE points at") {
			t.Fatalf("%s marked a declared service:\n%s", name, text)
		}
		if strings.Contains(text, "GREETING points at") {
			t.Fatalf("%s marked an unrelated value:\n%s", name, text)
		}
		// Boundary match: notdev.example.com.evil.test is not dev.example.com.
		if strings.Contains(text, "OTHER points at") {
			t.Fatalf("%s marked a look-alike host:\n%s", name, text)
		}
	}
}

func TestPointsAtEnvironmentMatchesWholeHostsOnly(t *testing.T) {
	hosts := []string{"dev.example.com"}
	for _, v := range []string{"https://dev.example.com/x", "postgres://a@dev.example.com:5432/d", "dev.example.com"} {
		if pointsAtEnvironment(v, hosts) == "" {
			t.Fatalf("%q should count as pointing at the environment", v)
		}
	}
	for _, v := range []string{"https://notdev.example.com/x", "https://dev.example.commerce/x", "nothing"} {
		if got := pointsAtEnvironment(v, hosts); got != "" {
			t.Fatalf("%q should not count as pointing at the environment, but matched %q", v, got)
		}
	}
}
