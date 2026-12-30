package mcp

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// The person writes "look at the feedback I just sent" and the AI picks a tool that names neither the design nor the box
// (sandbox_waiting, sandbox_list): the feedback comes with that result, once, and only to the conversation that handed the work over.
func TestPendingFeedbackComesWithAnyToolAgainstPostgres(t *testing.T) {
	s, pool, b, _ := reportMCP(t)
	srv := httptest.NewServer(s)
	defer srv.Close()
	call := func(conversation, tool, args string) string {
		t.Helper()
		_, out := rpc(t, srv, "report-key", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":`+args+`,"_meta":{"openai/session":"`+conversation+`"}}}`)
		return string(mustJSON(t, out))
	}
	conversationID := func(host string) string {
		return boxes.ConversationIDFrom(boxes.WithRemoteConversation(t.Context(), host))
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	const words = "標題改成早安咖啡"
	exec(`INSERT INTO designs (id, tenant_id, kind, topic, latest_version) VALUES ('dsg_a', 't-report', 'draft', '咖啡店首頁', 1)`)
	exec(`INSERT INTO design_versions (id, design_id, tenant_id, agent_id, version, note, spec, images) VALUES ('dsn_a', 'dsg_a', 't-report', $1, 1, '', '{}', '[]')`, conversationID("phone-chat"))
	exec(`UPDATE boxes SET agent_id = '' WHERE id = $1`, b.ID)
	exec(`INSERT INTO reviews (id, box_id, tenant_id, agent_id, status, what, closed_at) VALUES ('rev-a', $1, 't-report', $2, 'done', '試試看', now())`, b.ID, conversationID("phone-chat"))
	onDesign := func(id string) {
		exec(`INSERT INTO box_messages (tenant_id, design_id, sender, text, images, report, report_id) VALUES ('t-report', 'dsg_a', 'human', 'Feedback on draft', '[]', $1, $2)`,
			`{"id":"`+id+`","reviewId":"dsn_a","text":"`+words+`","notes":[],"recordings":[]}`, id)
	}
	onBox := func(id string) {
		exec(`INSERT INTO box_messages (tenant_id, box_id, sender, text, images, report, report_id) VALUES ('t-report', $3, 'human', 'Review feedback', '[]', $1, $2)`,
			`{"id":"`+id+`","reviewId":"rev-a","text":"`+words+`","notes":[],"recordings":[]}`, id, b.ID)
	}
	for _, c := range []struct {
		name, tool, args string
		leave            func(string)
	}{
		{"design-waiting", "sandbox_waiting", `{}`, onDesign},
		{"design-list", "sandbox_list", `{}`, onDesign},
		{"design-final", "sandbox_design_final", `{"designId":"dsg_a"}`, onDesign},
		{"box-waiting", "sandbox_waiting", `{}`, onBox},
		{"box-list", "sandbox_list", `{}`, onBox},
	} {
		c.leave(c.name)
		if got := call("someone-elses-chat", c.tool, c.args); strings.Contains(got, words) {
			t.Fatalf("%s: another conversation got the feedback: %s", c.name, got)
		}
		if got := call("phone-chat", c.tool, c.args); !strings.Contains(got, words) || !strings.Contains(got, "fromHuman") || !strings.Contains(got, "feedbackHandling") {
			t.Fatalf("%s: the feedback should come with this call: %s", c.name, got)
		}
		if got := call("phone-chat", c.tool, c.args); strings.Contains(got, words) {
			t.Fatalf("%s: feedback is handed over once: %s", c.name, got)
		}
	}

	// Another conversation took the box over since: what the person says about that box is for the one working on it now
	exec(`UPDATE boxes SET agent_id = 'holder' WHERE id = $1`, b.ID)
	onBox("box-taken")
	if got := call("phone-chat", "sandbox_waiting", `{}`); strings.Contains(got, words) {
		t.Fatalf("the box is held by another conversation now: %s", got)
	}

	// A failed call carries nothing and leaves the feedback for the next one
	onDesign("design-after-error")
	if got := call("phone-chat", "sandbox_design_final", `{"designId":"dsg_missing"}`); strings.Contains(got, words) {
		t.Fatalf("an error result should not take the feedback: %s", got)
	}
	if got := call("phone-chat", "sandbox_waiting", `{}`); !strings.Contains(got, words) {
		t.Fatalf("the feedback should still be waiting after a failed call: %s", got)
	}
}
