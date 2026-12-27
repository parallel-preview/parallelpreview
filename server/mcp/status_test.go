package mcp

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/db"
	"github.com/parallel-preview/parallelpreview/server/envs"
	"github.com/parallel-preview/parallelpreview/server/migrations"
)

// sandbox_status's environment has the same shape as sandbox_start's: each connection lists whether it is online
// and the address it goes through (names the box serves itself don't count); a deleted environment isn't listed.
func TestSandboxStatusEnvironmentAgainstPostgres(t *testing.T) {
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	ctx := context.Background()
	schema := "control_test_mcp_status"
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
	exec(`INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t-st', 21, 'st')`)
	exec(`INSERT INTO environments (id, tenant_id, name, external_base_url) VALUES ('env-st', 't-st', 'dev', 'https://staging.example.com')`)
	exec(`INSERT INTO env_connections (id, environment_id, tenant_id, name, token_hash, token_prefix, last_seen_at, connector_version) VALUES
		('conn-aws', 'env-st', 't-st', 'aws', '\x01', 'psc_a', now(), '8d490ea'),
		('conn-office', 'env-st', 't-st', 'office', '\x02', 'psc_o', NULL, '')`)
	exec(`INSERT INTO env_connection_endpoints (connection_id, host, port) VALUES
		('conn-aws', 'api.acme.internal', 8080), ('conn-aws', 'billing.acme.internal', 8080), ('conn-office', '10.20.0.15', 8443)`)
	exec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, claimed_at, scene_host, box_token, scene_key, placement_kind, environment_id, services) VALUES
		('envbox0001', 't-st', 'terminated', 'spare', 'spot', now(), 'h1', 'tok1', 'k3y9x2m8p1', 'microvm', 'env-st', '[{"name":"billing.acme.internal","port":8080}]'),
		('plainbox01', 't-st', 'terminated', 'spare', 'spot', now(), 'h2', 'tok2', 'k3y9x2m8p2', 'microvm', '', '[]')`)
	// Another live box on the same environment, recently backfilling quotes in the background: status's
	// environment.activeBoxes must list it and that background command.
	exec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, claimed_at, scene_host, box_token, scene_key, placement_kind, environment_id, services, name, goal) VALUES
		('envbox0002', 't-st', 'ready', 'spare', 'spot', now(), 'h3', 'tok3', 'k3y9x2m8p3', 'microvm', 'env-st', '[]', 'ana: backfill', 'Backfill listed quotes on dev'),
		('envbox0003', 't-st', 'terminated', 'spare', 'spot', now(), 'h4', 'tok4', 'k3y9x2m8p4', 'microvm', 'env-st', '[]', 'old', '')`)
	exec(`INSERT INTO box_events (tenant_id, box_id, kind, summary, note, detail) VALUES
		('t-st', 'envbox0002', 'exec', 'go run ./cmd/backfill', 'backfill quotes from newest to oldest', 'background'),
		('t-st', 'envbox0002', 'exec', 'ls', 'look around', '')`)

	envSvc := envs.NewService(envs.NewStore(pool), nil, nil, nil, envs.Config{})
	svc := boxes.NewService(boxes.Deps{Store: boxes.NewStore(pool), Domain: "box.test", Environments: envSvc})
	s := New(svc, fakeAuth{keys: map[string]boxes.Principal{"psk_st": {TenantID: "t-st"}}}, NewLogsForwarder("", "", "test"), "test")
	s.SetEnvironments(envSvc)
	srv := httptest.NewServer(s)
	defer srv.Close()
	status := func(id string) map[string]json.RawMessage {
		t.Helper()
		_, out := rpc(t, srv, "psk_st", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sandbox_status","arguments":{"id":"`+id+`"}}}`)
		result, _ := out["result"].(map[string]any)
		content, _ := result["content"].([]any)
		if len(content) == 0 || result["isError"] == true {
			t.Fatalf("sandbox_status %s: %v", id, out)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal([]byte(content[0].(map[string]any)["text"].(string)), &got); err != nil {
			t.Fatalf("sandbox_status %s: %v", id, err)
		}
		return got
	}

	var env environmentSummary
	if err := json.Unmarshal(status("envbox0001")["environment"], &env); err != nil {
		t.Fatalf("environment is the summary sandbox_start returns: %v", err)
	}
	if env.Name != "dev" || env.ExternalBaseURL != "https://staging.example.com" || env.ConnectorOnline || len(env.Connections) != 2 {
		t.Fatalf("environment: %+v", env)
	}
	aws, office := env.Connections[0], env.Connections[1]
	if aws.Name != "aws" || aws.Online || aws.ConnectorVersion != "8d490ea" || aws.LastSeenAt == nil || len(aws.Reachable) != 1 || aws.Reachable[0] != "api.acme.internal:8080" {
		t.Fatalf("aws, without the name the box runs itself: %+v", aws)
	}
	if office.Name != "office" || office.Online || len(office.Reachable) != 1 || office.Reachable[0] != "10.20.0.15:8443" {
		t.Fatalf("office: %+v", office)
	}
	if len(env.ActiveBoxes) != 1 || env.ActiveBoxes[0].ID != "envbox0002" || env.ActiveBoxes[0].Goal != "Backfill listed quotes on dev" ||
		len(env.ActiveBoxes[0].Background) != 1 || env.ActiveBoxes[0].Background[0] != "backfill quotes from newest to oldest" {
		t.Fatalf("activeBoxes lists the other live box on this environment and what it runs in the background: %+v", env.ActiveBoxes)
	}
	// sandbox_environments lists the same activeBoxes (excluding no one); stopped boxes aren't listed.
	_, out := rpc(t, srv, "psk_st", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sandbox_environments","arguments":{}}}`)
	content, _ := out["result"].(map[string]any)["content"].([]any)
	var listed struct {
		Environments []environmentSummary `json:"environments"`
	}
	if len(content) == 0 || json.Unmarshal([]byte(content[0].(map[string]any)["text"].(string)), &listed) != nil || len(listed.Environments) != 1 {
		t.Fatalf("sandbox_environments: %v", out)
	}
	if got := listed.Environments[0].ActiveBoxes; len(got) != 1 || got[0].ID != "envbox0002" || got[0].Name != "ana: backfill" {
		t.Fatalf("sandbox_environments activeBoxes: %+v", got)
	}
	if _, ok := status("plainbox01")["environment"]; ok {
		t.Fatal("a box without an environment has no environment field")
	}
	exec(`DELETE FROM environments WHERE id = 'env-st'`)
	if raw, ok := status("envbox0001")["environment"]; ok {
		t.Fatalf("a deleted environment is not listed: %s", raw)
	}
}
