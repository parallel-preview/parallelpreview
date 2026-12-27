package mcp

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/db"
	"github.com/parallel-preview/parallelpreview/server/migrations"
)

// sandbox_media: every key on the same account can fetch screenshots left by all its boxes (stopped ones included),
// never another account's; bad times and cursors get clear errors; read-only, the boxes aren't touched.
func TestSandboxMediaAgainstPostgres(t *testing.T) {
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	ctx := context.Background()
	schema := "control_test_mcp_media"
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
	exec(`INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t-md', 31, 'md'), ('t-other', 32, 'other')`)
	exec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, claimed_at, scene_host, box_token, scene_key, placement_kind, name, goal, frozen_at) VALUES
		('mdbox00001', 't-md', 'terminated', 'spare', 'spot', now(), 'h1', 'tok1', 'k3y9x2m8p1', 'microvm', 'booking site', 'Ship the booking page', NULL),
		('mdbox00002', 't-md', 'frozen', 'spare', 'spot', now(), 'h2', 'tok2', 'k3y9x2m8p2', 'microvm', 'report', 'Weekly report', now() - interval '1 hour'),
		('otbox00001', 't-other', 'ready', 'spare', 'spot', now(), 'h3', 'tok3', 'k3y9x2m8p3', 'microvm', 'booking site', 'not yours', NULL)`)
	exec(`INSERT INTO box_events (tenant_id, box_id, kind, summary, note, at, media) VALUES
		('t-md', 'mdbox00001', 'exec', 'npx playwright test', 'check booking', now() - interval '8 days',
		 '[{"kind":"image","key":"tenants/t-md/boxes/mdbox00001/steps/a.jpg","bytes":321}]'),
		('t-md', 'mdbox00002', 'shot', 'screen', '', now() - interval '6 days',
		 '[{"kind":"image","key":"tenants/t-md/boxes/mdbox00002/shots/b.png","bytes":654}]'),
		('t-md', 'mdbox00002', 'exec', 'ls', 'no picture', now() - interval '6 days', NULL),
		('t-other', 'otbox00001', 'shot', 'screen', 'check booking', now() - interval '8 days',
		 '[{"kind":"image","key":"tenants/t-other/boxes/otbox00001/shots/c.png","bytes":987}]')`)
	usage := func() string {
		t.Helper()
		var v string
		if err := pool.QueryRowContext(ctx, `SELECT string_agg(id || status || COALESCE(last_used_at::text, '') || updated_at::text, ',' ORDER BY id) FROM boxes`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := usage()

	svc := boxes.NewService(boxes.Deps{Store: boxes.NewStore(pool), Artifacts: &reportArtifacts{}, Domain: "box.test"})
	s := New(svc, fakeAuth{keys: map[string]boxes.Principal{"psk_md": {TenantID: "t-md"}, "psk_mate": {TenantID: "t-md"}, "psk_other": {TenantID: "t-other"}}}, NewLogsForwarder("", "", "test"), "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	call := func(key, args string) (string, bool) {
		t.Helper()
		_, out := rpc(t, srv, key, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sandbox_media","arguments":`+args+`}}`)
		result, _ := out["result"].(map[string]any)
		content, _ := result["content"].([]any)
		if len(content) == 0 {
			t.Fatalf("sandbox_media %s: %v", args, out)
		}
		return content[0].(map[string]any)["text"].(string), result["isError"] == true
	}
	media := func(key, args string) boxes.AccountMediaPage {
		t.Helper()
		text, isErr := call(key, args)
		if isErr {
			t.Fatalf("sandbox_media %s: %s", args, text)
		}
		var got boxes.AccountMediaPage
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("sandbox_media %s: %v", args, err)
		}
		return got
	}

	// By default the last 30 days: stopped and frozen boxes count; steps without images and other accounts' are excluded
	all := media("psk_mate", `{}`)
	if len(all.Steps) != 2 || all.Steps[0].BoxID != "mdbox00001" || all.Steps[1].BoxID != "mdbox00002" || all.NextCursor != "" {
		t.Fatalf("the account's steps with images, oldest first: %+v", all)
	}
	got := all.Steps[0]
	if got.BoxName != "booking site" || got.Goal != "Ship the booking page" || got.Kind != "exec" || got.Summary != "npx playwright test" || got.Note != "check booking" ||
		len(got.Media) != 1 || got.Media[0].Kind != "image" || got.Media[0].Bytes != 321 ||
		!strings.HasPrefix(got.Media[0].URL, "https://artifacts.example.test/tenants/t-md/boxes/mdbox00001/steps/a.jpg") {
		t.Fatalf("a step's fields and signed URL: %+v", got)
	}

	// since/until, query, limit and cursor
	since := time.Now().Add(-7 * 24 * time.Hour).UTC().Format(time.RFC3339)
	if p := media("psk_md", `{"since":"`+since+`"}`); len(p.Steps) != 1 || p.Steps[0].BoxID != "mdbox00002" {
		t.Fatalf("since: %+v", p)
	}
	until := time.Now().Add(-7 * 24 * time.Hour).Format(time.RFC3339)
	if p := media("psk_md", `{"until":"`+until+`"}`); len(p.Steps) != 1 || p.Steps[0].BoxID != "mdbox00001" {
		t.Fatalf("until: %+v", p)
	}
	if p := media("psk_md", `{"query":"WEEKLY"}`); len(p.Steps) != 1 || p.Steps[0].BoxID != "mdbox00002" {
		t.Fatalf("query matches the box goal: %+v", p)
	}
	first := media("psk_md", `{"limit":1}`)
	if len(first.Steps) != 1 || first.NextCursor == "" {
		t.Fatalf("limit 1 should have a next page: %+v", first)
	}
	if next := media("psk_md", `{"limit":1,"cursor":"`+first.NextCursor+`"}`); len(next.Steps) != 1 || next.Steps[0].BoxID != "mdbox00002" || next.NextCursor != "" {
		t.Fatalf("second page: %+v", next)
	}

	// Another account only gets its own
	if p := media("psk_other", `{"query":"booking"}`); len(p.Steps) != 1 || p.Steps[0].BoxID != "otbox00001" {
		t.Fatalf("other account: %+v", p)
	}

	// Bad arguments get clear errors
	if text, isErr := call("psk_md", `{"since":"last monday"}`); !isErr || !strings.Contains(text, "RFC3339") {
		t.Fatalf("since is not RFC3339: %s", text)
	}
	if text, isErr := call("psk_md", `{"cursor":"nope"}`); !isErr || !strings.Contains(text, "nextCursor") {
		t.Fatalf("bad cursor: %s", text)
	}

	if after := usage(); after != before {
		t.Fatalf("fetching images must not touch the boxes: %q → %q", before, after)
	}
}
