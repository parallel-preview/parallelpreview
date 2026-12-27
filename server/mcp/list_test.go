package mcp

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/db"
	"github.com/parallel-preview/parallelpreview/server/migrations"
)

// sandbox_list: every key on the same account sees the same list (teammates' boxes included), other accounts'
// boxes are not visible; by default only live boxes are listed, most recently used first, each service with its
// URL and the fromBox for link, and a linked box carries linkedFrom; all also lists stopped ones. Read-only:
// last_used_at is not changed and nothing is thawed.
func TestSandboxListAgainstPostgres(t *testing.T) {
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	ctx := context.Background()
	schema := "control_test_mcp_list"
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
	exec(`INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t-list', 11, 'list'), ('t-other', 12, 'other')`)
	exec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, claimed_at, scene_host, box_token, scene_key, name, placement_kind, size, boxd_features, services, last_used_at, created_at, frozen_at) VALUES
		('webbox0001', 't-list', 'ready', 'spare', 'spot', now(), 'h1', 'tok1', 'k3y9x2m8p1', 'web app', 'microvm', 2, '{scene-ports}',
		 '[{"name":"web","port":3000,"web":true},{"name":"admin","port":4000,"web":true},{"name":"api","port":8080}]', now() - interval '1 hour', now() - interval '3 hours', NULL),
		('linkbox001', 't-list', 'frozen', 'spare', 'spot', now(), 'h2', 'tok2', 'k3y9x2m8p2', 'teammate worker', 'microvm', 1, '{}',
		 '[{"name":"app.link","port":3000,"fromBox":"webbox0001","fromPort":3000}]', now() - interval '10 minutes', now() - interval '2 hours', now() - interval '5 minutes'),
		('oldbox0001', 't-list', 'terminated', 'cold', 'on_demand', now(), 'h3', 'tok3', 'k3y9x2m8p3', 'yesterday', 'ec2', 1, '{}',
		 '[]', now() - interval '2 days', now() - interval '3 days', NULL),
		('otherbox01', 't-other', 'ready', 'spare', 'spot', now(), 'h4', 'tok4', 'k3y9x2m8p4', 'not yours', 'ec2', 1, '{}',
		 '[]', now(), now(), NULL)`)
	type snapshot map[string]string
	usage := func() snapshot {
		t.Helper()
		rows, err := pool.QueryContext(ctx, `SELECT id, status || ' ' || COALESCE(last_used_at::text, '') || ' ' || updated_at::text FROM boxes`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := snapshot{}
		for rows.Next() {
			var id, v string
			if err := rows.Scan(&id, &v); err != nil {
				t.Fatal(err)
			}
			out[id] = v
		}
		return out
	}
	before := usage()

	svc := boxes.NewService(boxes.Deps{Store: boxes.NewStore(pool), Domain: "box.test"})
	s := New(svc, fakeAuth{keys: map[string]boxes.Principal{"psk_me": {TenantID: "t-list"}, "psk_mate": {TenantID: "t-list"}}}, NewLogsForwarder("", "", "test"), "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	list := func(key, args string) boxes.BoxList {
		t.Helper()
		_, out := rpc(t, srv, key, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sandbox_list","arguments":`+args+`}}`)
		result, _ := out["result"].(map[string]any)
		content, _ := result["content"].([]any)
		if len(content) == 0 || result["isError"] == true {
			t.Fatalf("sandbox_list %s: %v", args, out)
		}
		var got boxes.BoxList
		if err := json.Unmarshal([]byte(content[0].(map[string]any)["text"].(string)), &got); err != nil {
			t.Fatalf("sandbox_list %s: %v", args, err)
		}
		return got
	}

	live := list("psk_mate", `{}`)
	if len(live.Boxes) != 2 || live.Boxes[0].ID != "linkbox001" || live.Boxes[1].ID != "webbox0001" || live.Note != "" {
		t.Fatalf("live boxes of the account, most recently used first: %+v", live)
	}
	link, web := live.Boxes[0], live.Boxes[1]
	if link.Status != boxes.StatusFrozen || link.Name != "teammate worker" || len(link.Services) != 1 || link.Services[0].FromBox != "webbox0001" || link.Services[0].URL != "" {
		t.Fatalf("frozen box with a link: %+v", link)
	}
	if web.Placement != "microvm" || web.Size != 2 || web.LastUsedAt == "" || web.CreatedAt == "" ||
		web.SceneURL != "https://webbox0001-k3y9x2m8p1.box.test" || web.WebURL != web.SceneURL {
		t.Fatalf("box fields: %+v", web)
	}
	if len(web.Services) != 3 || web.Services[0].URL != web.SceneURL || web.Services[1].URL != "https://webbox0001-k3y9x2m8p1-4000.box.test" || web.Services[2].URL != "" {
		t.Fatalf("each web service has its url, the others none: %+v", web.Services)
	}
	if len(web.LinkedFrom) != 1 || web.LinkedFrom[0].BoxID != "linkbox001" || web.LinkedFrom[0].Name != "app.link" || web.LinkedFrom[0].FromPort != 3000 || web.LinkedFrom[0].Status != boxes.StatusFrozen {
		t.Fatalf("linkedFrom: %+v", web.LinkedFrom)
	}
	if again := list("psk_me", `{"all":false}`); len(again.Boxes) != 2 {
		t.Fatalf("every key of the account sees the same boxes: %+v", again)
	}

	all := list("psk_me", `{"all":true}`)
	if len(all.Boxes) != 3 || all.Boxes[2].ID != "oldbox0001" || all.Boxes[2].Status != boxes.StatusTerminated || all.Boxes[2].Placement != "ec2" {
		t.Fatalf("all adds stopped boxes, still no other account's: %+v", all)
	}

	after := usage()
	for id, v := range before {
		if after[id] != v {
			t.Fatalf("listing must not touch or wake %s: %q → %q", id, v, after[id])
		}
	}
}
