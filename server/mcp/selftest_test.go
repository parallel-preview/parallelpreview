package mcp

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// sandbox_shot's description says the recording is how the person sees this version was tested, with psbx-mark
// marking steps; note goes only with record start (what the recording tests), and a misplaced one is rejected
// clearly before the box is touched, saying a step is marked with psbx-mark in the box.
func TestShotRecordsTheTestWithSteps(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	_, out := rpc(t, srv, "psk_good", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	var shot map[string]any
	for _, raw := range out["result"].(map[string]any)["tools"].([]any) {
		if tool := raw.(map[string]any); tool["name"] == "sandbox_shot" {
			shot = tool
		}
	}
	desc, _ := shot["description"].(string)
	props, _ := shot["inputSchema"].(map[string]any)["properties"].(map[string]any)
	note, _ := props["note"].(map[string]any)
	if !strings.Contains(desc, "psbx-mark") || !strings.Contains(desc, "one row per step") || note == nil {
		t.Fatalf("sandbox_shot should cover recording and steps and have note: %s %v", desc, props)
	}
	if record, _ := props["record"].(map[string]any)["description"].(string); !strings.Contains(record, "steps") || !strings.Contains(record, "sandbox_review stops a recording") ||
		!strings.Contains(record, "describe then writes") {
		t.Fatalf("record should say stop returns each step, describe writes the text the person reads, and hand-off closes a recording still open: %s", record)
	}
	enum, _ := props["record"].(map[string]any)["enum"].([]any)
	steps, _ := props["steps"].(map[string]any)
	looks, _ := steps["items"].(map[string]any)["properties"].(map[string]any)["looks"].(map[string]any)
	if len(enum) != 3 || enum[2] != "describe" || props["setup"] == nil || looks == nil || !strings.Contains(desc, "green boxes") {
		t.Fatalf("record describe should take setup and each step's title, description and green box: %v %v", enum, props)
	}

	for _, args := range []string{`{"id":"bx","setup":"dev 測試帳號"}`, `{"id":"bx","record":"stop","steps":[{"step":1,"title":"打開購物車"}]}`} {
		_, out := rpc(t, srv, "psk_good", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sandbox_shot","arguments":`+args+`}}`)
		result, _ := json.Marshal(out["result"])
		if !strings.Contains(string(result), `"isError":true`) || !strings.Contains(string(result), "record: \\\"describe\\\"") {
			t.Fatalf("setup or steps without record describe should be rejected: %s → %s", args, result)
		}
	}
	for _, args := range []string{`{"id":"bx","note":"結帳"}`, `{"id":"bx","record":"stop","note":"結帳"}`} {
		_, out := rpc(t, srv, "psk_good", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sandbox_shot","arguments":`+args+`}}`)
		result, _ := json.Marshal(out["result"])
		if !strings.Contains(string(result), `"isError":true`) || !strings.Contains(string(result), "psbx-mark") {
			t.Fatalf("note without record start should be rejected: %s → %s", args, result)
		}
	}
}

// The review description says the version was tested and recorded before hand-off; without a self-test recording
// the review result says what the person will see in the app and how to record next time.
func TestReviewSaysWhetherTheVersionWasRecorded(t *testing.T) {
	if !strings.Contains(reviewDescriptionBody, "recorded and described (sandbox_shot record)") {
		t.Fatalf("sandbox_review description should say it was recorded before hand-off: %s", reviewDescriptionBody)
	}
	if !strings.HasPrefix(selfTestNone, "none:") || !strings.Contains(selfTestNone, "psbx-mark") || !strings.Contains(selfTestNone, "record start") || !strings.Contains(selfTestNone, "record describe") {
		t.Fatalf("without a self-test recording it should say how to record: %s", selfTestNone)
	}
	if !strings.Contains(serverInstructions, "psbx-mark") {
		t.Fatalf("instructions should say a tested version has a recording and steps: %s", serverInstructions)
	}
}

// Screenshots from stopping a recording follow the result: first a line saying how many are attached, then a label
// line before each; on error or with no screenshots the result is returned unchanged.
func TestStopAttachesTheStepPictures(t *testing.T) {
	res := withStepPictures(jsonResult(map[string]any{"note": "結帳"}), []boxes.StepPicture{
		{Step: 1, Label: "Step 1 at 0:03 (390x844 px): 打開購物車", JPEG: []byte("\xff\xd8\xffa")},
		{Step: 2, Label: "Step 2 at 0:09 (390x844 px): 點「購買」", JPEG: []byte("\xff\xd8\xffb")},
	})
	if len(res.Content) != 6 {
		t.Fatalf("JSON, one note line, and two label/image pairs: %d", len(res.Content))
	}
	if text, ok := res.Content[1].(mcp.TextContent); !ok || !strings.Contains(text.Text, "2 step picture(s)") {
		t.Fatalf("should first say how many are attached: %+v", res.Content[1])
	}
	if label, ok := res.Content[4].(mcp.TextContent); !ok || !strings.HasPrefix(label.Text, "Step 2 at 0:09") {
		t.Fatalf("each image should be preceded by its label: %+v", res.Content[4])
	}
	if img, ok := res.Content[5].(mcp.ImageContent); !ok || img.MIMEType != "image/jpeg" {
		t.Fatalf("the image is a JPEG: %+v", res.Content[5])
	}
	if res := withStepPictures(jsonResult(map[string]any{}), nil); len(res.Content) != 1 {
		t.Fatalf("with no screenshots the result is returned unchanged: %d", len(res.Content))
	}
}
