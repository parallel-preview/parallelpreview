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

// A box about to be stopped for good by the idle rule: sandbox_list and sandbox_status return stopsAt, and within
// 30 minutes every tool result carries a warning, covering only the box this conversation used last and the box
// named in this call. A box stopped by the idle rule whose export is still kept carries restorableUntil.
func TestExpiryWarningAndStopsAtAgainstPostgres(t *testing.T) {
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	ctx := context.Background()
	schema := "control_test_mcp_expiry"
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
	exec(`INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t-exp', 21, 'exp')`)
	exec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, claimed_at, scene_host, box_token, scene_key, name, placement_kind, size, boxd_features, services,
		agent_id, idle_timeout_min, last_used_at, created_at, frozen_at, terminated_at, parked_uri) VALUES
		('soonbox001', 't-exp', 'frozen', 'snapshot', 'spot', now(), 'h1', 'tok1', 'k3y9x2m8q1', 'about to go', 'microvm', 1, '{}', '[]',
		 'agent-mine', 60, now() - interval '45 minutes', now() - interval '2 hours', now() - interval '35 minutes', NULL, ''),
		('farbox0001', 't-exp', 'frozen', 'snapshot', 'spot', now(), 'h2', 'tok2', 'k3y9x2m8q2', 'plenty of time', 'microvm', 1, '{}', '[]',
		 'agent-mine', 240, now() - interval '20 minutes', now() - interval '2 hours', now() - interval '10 minutes', NULL, ''),
		('matebox001', 't-exp', 'frozen', 'snapshot', 'spot', now(), 'h3', 'tok3', 'k3y9x2m8q3', 'teammate', 'microvm', 1, '{}', '[]',
		 'agent-mate', 60, now() - interval '50 minutes', now() - interval '2 hours', now() - interval '40 minutes', NULL, ''),
		('gonebox001', 't-exp', 'terminated', 'snapshot', 'spot', now(), 'h4', 'tok4', 'k3y9x2m8q4', 'reclaimed', 'microvm', 1, '{}', '[]',
		 'agent-mine', 30, now() - interval '3 hours', now() - interval '4 hours', NULL, now() - interval '1 hour', 's3://parallelsandbox-artifacts-dev/frozen/gonebox001/20261005T080000Z/')`)

	svc := boxes.NewService(boxes.Deps{Store: boxes.NewStore(pool), Domain: "box.test", FreezeAfter: 10 * time.Minute, FrozenRetention: 24 * time.Hour})
	s := New(svc, fakeAuth{keys: map[string]boxes.Principal{"psk_exp": {TenantID: "t-exp"}}}, NewLogsForwarder("", "", "test"), "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	call := func(agent, name, args string) (string, []string) {
		t.Helper()
		_, out := rpcWithHeaders(t, srv, "psk_exp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`, map[string]string{boxes.AgentHeader: agent})
		result, _ := out["result"].(map[string]any)
		content, _ := result["content"].([]any)
		if len(content) == 0 {
			t.Fatalf("%s %s: %v", name, args, out)
		}
		var extra []string
		for _, c := range content[1:] {
			extra = append(extra, c.(map[string]any)["text"].(string))
		}
		return content[0].(map[string]any)["text"].(string), extra
	}

	text, warnings := call("agent-mine", "sandbox_list", `{"all":true}`)
	var list boxes.BoxList
	if err := json.Unmarshal([]byte(text), &list); err != nil {
		t.Fatal(err)
	}
	byID := map[string]boxes.BoxListItem{}
	for _, b := range list.Boxes {
		byID[b.ID] = b
	}
	soon, err := time.Parse(time.RFC3339, byID["soonbox001"].StopsAt)
	if err != nil || soon.Sub(time.Now()) > 16*time.Minute || soon.Sub(time.Now()) < 13*time.Minute {
		t.Fatalf("stopsAt of a box 45 minutes unused with idleTimeoutMin 60: %q", byID["soonbox001"].StopsAt)
	}
	if byID["farbox0001"].StopsAt == "" || byID["gonebox001"].StopsAt != "" || byID["gonebox001"].RestorableUntil == "" || byID["soonbox001"].RestorableUntil != "" {
		t.Fatalf("stopsAt on live boxes, restorableUntil on the reclaimed one: %+v", byID)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "box soonbox001 (about to go)") || !strings.Contains(warnings[0], "archive it at") ||
		!strings.Contains(warnings[0], "the next call restores the same box") {
		t.Fatalf("only this conversation's box that stops within 30 minutes is warned about: %q", warnings)
	}

	// Naming someone else's box: that one is covered too; with no agent and no box named, nothing is attached
	_, warnings = call("agent-mine", "sandbox_status", `{"id":"matebox001"}`)
	joined := strings.Join(warnings, "\n")
	if len(warnings) != 2 || !strings.Contains(joined, "box matebox001 (teammate)") || !strings.Contains(joined, "box soonbox001") {
		t.Fatalf("the box named in the call is warned about too: %q", warnings)
	}
	if _, warnings = call("", "sandbox_list", `{}`); len(warnings) != 0 {
		t.Fatalf("no agent and no box named: %q", warnings)
	}
}

// The fixed IP was given back while the box was stopped: restoring it says its outbound address changed; not when the IP is still there, or the box used its host's address anyway.
func TestRestoredBoxSaysItsFixedIPIsGone(t *testing.T) {
	for _, c := range []struct {
		was, now string
		says     bool
	}{{boxes.EgressDedicated, "", true}, {boxes.EgressDedicated, boxes.EgressDedicated, false}, {"", "", false}} {
		next := restoredNext(&boxes.Box{Egress: c.was}, &boxes.Box{Egress: c.now})
		if !strings.HasPrefix(next, "Restored: this is the same box") || strings.Contains(next, "fixed IP was given back") != c.says {
			t.Errorf("was %q, now %q: %s", c.was, c.now, next)
		}
	}
}

// Starting a box says up front it is x86_64: the description's first sentence says which piece of work the
// environment is for and the second gives the architecture; the result also has arch (arm64 images fail in the
// box with exec format error). restore is a sandbox_start parameter.
func TestStartSaysTheArchitecture(t *testing.T) {
	d := startDescription(boxes.IdlePolicy{FreezeAfter: 10 * time.Minute, FrozenRetention: 24 * time.Hour})
	opening := strings.SplitN(d, ". ", 3)
	if len(opening) < 3 || !strings.Contains(opening[0], "piece of work") || strings.Contains(opening[0], "Linux") ||
		!strings.Contains(opening[1], "x86_64 (amd64)") || !strings.Contains(opening[1], "exec format error") {
		t.Fatalf("the first sentence says what the box is for and the second names the architecture: %q", opening)
	}
	if boxArch != "amd64" {
		t.Fatalf("arch: %s", boxArch)
	}
	raw, _ := json.Marshal(startResult{Arch: boxArch})
	if !strings.Contains(string(raw), `"arch":"amd64"`) {
		t.Fatalf("start result carries arch: %s", raw)
	}
	if !strings.Contains(schemaStart, `"restore":{"type":"string"`) {
		t.Fatal("sandbox_start takes restore")
	}
}

// The warning paragraph: how soon and how to push it back; for microVM boxes it describes archiving (the cold
// snapshot is kept 7 days and the next call brings it back), for EC2 boxes it says the stop is permanent.
func TestExpiryLine(t *testing.T) {
	now := time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC)
	line := expiryLine(boxes.ExpiringBox{ID: "bx1", Name: "web", StopsAt: now.Add(23 * time.Minute), Restorable: true}, now)
	for _, want := range []string{"box bx1 (web)", "archive it at 2026-10-05T10:23:00Z (in 23 minutes)", "sandbox_exec", "kept 7 days", "the next call restores the same box", "background commands start again"} {
		if !strings.Contains(line, want) {
			t.Errorf("line lacks %q: %s", want, line)
		}
	}
	if strings.Contains(line, "/work goes with it") {
		t.Errorf("an archived box keeps /work: %s", line)
	}
	due := expiryLine(boxes.ExpiringBox{ID: "bx2", StopsAt: now.Add(-time.Minute)}, now)
	if !strings.Contains(due, "box bx2:") || !strings.Contains(due, "(now)") || !strings.Contains(due, "/work goes with it") || strings.Contains(due, "restore") {
		t.Errorf("an overdue dedicated box: %s", due)
	}
}
