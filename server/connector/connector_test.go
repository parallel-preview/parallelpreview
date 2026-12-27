package connector

import "testing"

func TestAllow(t *testing.T) {
	a, err := ParseAllow("db.internal:5432, *.svc.cluster.local:*, 10.0.0.0/8:6379")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		host string
		port int
		want bool
	}{
		{"db.internal", 5432, true},
		{"DB.Internal.", 5432, true},
		{"db.internal", 5433, false},
		{"api.svc.cluster.local", 8080, true},
		{"svc.cluster.local", 80, false},
		{"10.1.2.3", 6379, true},
		{"10.1.2.3", 6380, false},
		{"192.168.0.1", 6379, false},
		{"evil.com", 5432, false},
	} {
		if got := a.Permits(c.host, c.port); got != c.want {
			t.Errorf("%s:%d = %v, want %v", c.host, c.port, got, c.want)
		}
	}
	if empty, _ := ParseAllow(""); !empty.Permits("anything", 1) {
		t.Error("without PSBX_ALLOW, the targets listed on the ParallelPreview side apply")
	}
	for _, bad := range []string{"db.internal", "db.internal:x", "10.0.0.0/33:1", ":5432", "db:0"} {
		if _, err := ParseAllow(bad); err == nil {
			t.Errorf("%q should fail", bad)
		}
	}
}

func TestConnectorURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://api.parallelsandbox.com": "wss://api.parallelsandbox.com/v1/connector",
		"https://api.example.com/":        "wss://api.example.com/v1/connector",
		"http://127.0.0.1:8080":           "ws://127.0.0.1:8080/v1/connector",
	} {
		if got, err := ConnectorURL(in); err != nil || got != want {
			t.Errorf("%s → %s %v, want %s", in, got, err, want)
		}
	}
	if _, err := ConnectorURL("ftp://x"); err == nil {
		t.Error("non-http(s) should fail")
	}
}
