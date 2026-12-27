package box

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseBootConfig(t *testing.T) {
	for _, raw := range []string{"", "{}", `{"controlUrl":"x","boxId":"b","bootToken":"t"}`, `{"controlUrl":"https://c","boxId":"","bootToken":"t"}`, "#!/bin/bash"} {
		if _, err := ParseBootConfig(raw); err == nil {
			t.Errorf("%q accepted", raw)
		}
	}
	c, err := ParseBootConfig(`{"controlUrl":"https://control.example.com/","boxId":"b1","bootToken":"t"}`)
	if err != nil || c.ControlURL != "https://control.example.com" || c.BoxID != "b1" {
		t.Errorf("parse: %+v %v", c, err)
	}
}

func TestLoadIdentityAndBootConfig(t *testing.T) {
	m := newFakeIMDS("https://control")
	id, err := LoadIdentity(context.Background(), m)
	if err != nil || id.InstanceID != "i-0123456789abcdef0" || id.PrivateIP != "10.0.1.23" || id.PublicIP != "54.1.2.3" || id.AZ != "ap-northeast-1a" || id.InstanceType != "r8id.large" {
		t.Errorf("identity: %+v %v", id, err)
	}
	delete(m.data, "meta-data/public-ipv4")
	if id, err := LoadIdentity(context.Background(), m); err != nil || id.PublicIP != "" {
		t.Errorf("no public ip: %+v %v", id, err)
	}
	delete(m.data, "meta-data/local-ipv4")
	if _, err := LoadIdentity(context.Background(), m); err == nil {
		t.Error("missing local-ipv4 must error")
	}
	bc, err := LoadBootConfig(context.Background(), m)
	if err != nil || bc.BoxID != testBoxID || bc.BootToken != testBootToken || bc.ControlURL != "https://control" {
		t.Errorf("boot config: %+v %v", bc, err)
	}
	delete(m.data, "user-data")
	if _, err := LoadBootConfig(context.Background(), m); err == nil {
		t.Error("missing user-data must error")
	}
}

// Runs the real IMDSv2 token flow (PUT token, then GET with the token).
func TestEC2IMDSProtocol(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/latest/api/token":
			if r.Header.Get("X-aws-ec2-metadata-token-ttl-seconds") == "" {
				http.Error(w, "ttl", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte("TOKEN123"))
		case r.Header.Get("X-aws-ec2-metadata-token") != "TOKEN123":
			http.Error(w, "no token", http.StatusUnauthorized)
		case r.URL.Path == "/latest/meta-data/instance-id":
			_, _ = w.Write([]byte("i-abc\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	m := NewIMDS(srv.URL)
	body, status, err := m.Get(context.Background(), "meta-data/instance-id")
	if err != nil || status != http.StatusOK || body != "i-abc" {
		t.Errorf("get: %q %d %v", body, status, err)
	}
	_, status, err = m.Get(context.Background(), "meta-data/spot/instance-action")
	if err != nil || status != http.StatusNotFound {
		t.Errorf("404 path: %d %v", status, err)
	}
}

func TestDNSHostsFile(t *testing.T) {
	reloads := 0
	d := NewDNS(t.TempDir()+"/hosts", func() error { reloads++; return nil })
	if err := d.SetServices(map[string]string{"worker": "198.18.0.2", "api": "198.18.0.1"}); err != nil {
		t.Fatal(err)
	}
	if got := readHosts(t, d.hostsPath); got != "198.18.0.1 api\n198.18.0.2 worker\n" {
		t.Errorf("hosts: %q", got)
	}
	if e := d.Entries(); len(e) != 2 || e["api"] != "198.18.0.1" {
		t.Errorf("entries: %v", e)
	}
	if err := d.Clear(); err != nil {
		t.Fatal(err)
	}
	if got := readHosts(t, d.hostsPath); got != "" || reloads != 2 {
		t.Errorf("after clear: %q reloads=%d", got, reloads)
	}
}
