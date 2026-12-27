package mcp

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/db"
	"github.com/parallel-preview/parallelpreview/server/migrations"
)

// sandbox_status includes boxUrlAccess only when the account has a box URL IP allowlist (the list plus a
// one-line explanation); with an empty list it is absent.
func TestSandboxStatusBoxURLAccessAgainstPostgres(t *testing.T) {
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	ctx := context.Background()
	schema := "control_test_mcp_boxaccess"
	pool, err := db.Open(ctx, uri, schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	exec := func(q string) {
		t.Helper()
		if _, err := pool.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`)
	if err := db.Migrate(ctx, pool, schema, migrations.FS); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t-ip', 31, 'ip')`)
	exec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, claimed_at, scene_host, box_token, scene_key, placement_kind) VALUES
		('ipbox00001', 't-ip', 'terminated', 'spare', 'spot', now(), 'h1', 'tok1', 'k3y9x2m8p1', 'microvm')`)

	store := boxes.NewStore(pool)
	svc := boxes.NewService(boxes.Deps{Store: store, Domain: "box.test"})
	s := New(svc, fakeAuth{keys: map[string]boxes.Principal{"psk_ip": {TenantID: "t-ip"}}}, NewLogsForwarder("", "", "test"), "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	status := func() map[string]json.RawMessage {
		t.Helper()
		_, out := rpc(t, srv, "psk_ip", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sandbox_status","arguments":{"id":"ipbox00001"}}}`)
		result, _ := out["result"].(map[string]any)
		content, _ := result["content"].([]any)
		if len(content) == 0 || result["isError"] == true {
			t.Fatalf("sandbox_status: %v", out)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal([]byte(content[0].(map[string]any)["text"].(string)), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	if raw, ok := status()["boxUrlAccess"]; ok {
		t.Fatalf("no list, no boxUrlAccess: %s", raw)
	}
	if _, err := store.SetBoxAccess(ctx, "t-ip", []string{"203.0.113.4/32"}); err != nil {
		t.Fatal(err)
	}
	var acc boxes.BoxURLAccessView
	if err := json.Unmarshal(status()["boxUrlAccess"], &acc); err != nil || !slices.Equal(acc.AllowedIPs, []string{"203.0.113.4/32"}) || !strings.Contains(acc.Note, "ip_not_allowed") {
		t.Fatalf("boxUrlAccess: %+v %v", acc, err)
	}
	if _, err := store.SetBoxAccess(ctx, "t-ip", []string{}); err != nil {
		t.Fatal(err)
	}
	if raw, ok := status()["boxUrlAccess"]; ok {
		t.Fatalf("cleared list, no boxUrlAccess: %s", raw)
	}
}
