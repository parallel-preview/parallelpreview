package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/parallel-preview/parallelpreview/drafts"
	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// The draft tool's description and inputSchema must say the right things: the picture comes straight back to
// this conversation, designs aren't tied to a box (id is optional), the person can step through the phones one
// by one, and the last sentence is the order of work; the final tool says hand-off marks drafts final by itself.
func TestDesignToolDescriptionsSayWhatEachToolReturns(t *testing.T) {
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	code, out := rpc(t, srv, "psk_good", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	if code != http.StatusOK {
		t.Fatalf("tools/list: %d %v", code, out)
	}
	tools := map[string]map[string]any{}
	for _, raw := range out["result"].(map[string]any)["tools"].([]any) {
		m := raw.(map[string]any)
		tools[m["name"].(string)] = m
	}
	desc := func(name string) string { return tools[name]["description"].(string) }

	draft := desc("sandbox_draft")
	for _, want := range []string{"The picture comes back in this result", "not to a box", "id is optional", "design's page", "step through the phones one at a time",
		"sandbox_draft (screens) → build in the box → sandbox_review"} {
		if !strings.Contains(draft, want) {
			t.Errorf("sandbox_draft description must say %q: %s", want, draft)
		}
	}
	// Designs aren't tied to a box, so inputSchema doesn't require id either
	for _, r := range tools["sandbox_draft"]["inputSchema"].(map[string]any)["required"].([]any) {
		if r == "id" {
			t.Error("sandbox_draft: id must not be required")
		}
	}
	if !strings.Contains(desc("sandbox_design_final"), "sandbox_review marks the drafts") {
		t.Errorf("sandbox_design_final: say handing over marks the drafts final: %s", desc("sandbox_design_final"))
	}
	if report := tools["sandbox_report"]["inputSchema"].(map[string]any); len(report["required"].([]any)) != 1 || report["required"].([]any)[0] != "reportId" ||
		!strings.Contains(desc("sandbox_report"), "feedback on a draft with reportId alone") {
		t.Errorf("sandbox_report: id is optional, design feedback is read by reportId alone: %v %s", report["required"], desc("sandbox_report"))
	}
}

func TestDesignResultCarriesThePictures(t *testing.T) {
	d := &boxes.Design{ID: "dsn_2", DesignID: "dsg_2", Kind: boxes.DesignDraft, Topic: "箱子頁", Version: 2}
	r := &drafts.Rendered{Images: []drafts.Image{{Data: testPNG(t, 1096, 1752), Width: 1096, Height: 1752}, {Data: testPNG(t, 1672, 2954), Width: 1672, Height: 2954}},
		Warnings: []string{"boards[0].phones[1]: the screen is taller than the phone, so it was cut"}}
	p := designPayload(&boxes.Box{ID: "bx"}, d, r, "https://app/design/dsg_2")
	if p["reviewId"] != "dsn_2" || p["designId"] != "dsg_2" || p["boxId"] != "bx" || p["appUrl"] != "https://app/design/dsg_2" || p["kind"] != "draft" || p["warnings"] == nil {
		t.Fatalf("draft payload: %v", p)
	}
	if next := p["next"].(string); !strings.Contains(next, "picture is below") || !strings.Contains(next, "sandbox_draft again") || !strings.Contains(next, "sandbox_design_final") {
		t.Fatalf("draft next: %q", next)
	}
	// No box given: the result has no boxId (and no id standing for a box)
	p = designPayload(nil, d, &drafts.Rendered{Images: r.Images}, "https://app/design/dsg_2")
	if _, ok := p["boxId"]; ok {
		t.Fatalf("a design drawn without a box has no boxId: %v", p)
	}
	if _, ok := p["id"]; ok {
		t.Fatalf("design results carry designId, not id: %v", p)
	}
	if _, ok := p["warnings"]; ok {
		t.Fatalf("no warnings, no warnings field: %v", p)
	}
	contents := designContents(r)
	if len(contents) != 2 {
		t.Fatalf("draft result: two images, got %d", len(contents))
	}
	// A phones-only image goes 1096 → 640 and one with a desktop window 1672 → 976 (same ratio), scaled by width
	for i, want := range [][2]int{{640, 1023}, {976, 1724}} {
		if w, h := jpegSize(t, contents[i]); w != want[0] || h != want[1] {
			t.Fatalf("draft image %d: %dx%d, want %dx%d", i+1, w, h, want[0], want[1])
		}
	}
	// Shrinking for the model leaves the original untouched
	if !bytes.Equal(r.Images[0].Data, testPNG(t, 1096, 1752)) {
		t.Fatal("designContents must not change the rendered PNG")
	}
}

// The tool result carries no signed image URL; the model's image is a shrunk JPEG scaled by width (a tall
// six-phone image is not scaled by its long edge); if it can't be shrunk (not a PNG) the original is attached.
func TestDesignModelImagesAreSmallJPEGsByWidth(t *testing.T) {
	for _, c := range []struct {
		w, h         int
		wantW, wantH int
	}{
		{1096, 1752, 640, 1023}, // two phones
		{1096, 4990, 640, 2914}, // five or six phones: still 640 wide
		{1672, 2954, 976, 1724}, // with a desktop window
	} {
		out, w, h, ok := modelImage(testPNG(t, c.w, c.h))
		if !ok || w != c.wantW || h != c.wantH {
			t.Fatalf("%dx%d: got %dx%d ok=%v, want %dx%d", c.w, c.h, w, h, ok, c.wantW, c.wantH)
		}
		cfg, format, err := image.DecodeConfig(bytes.NewReader(out))
		if err != nil || format != "jpeg" || cfg.Width != c.wantW || cfg.Height != c.wantH {
			t.Fatalf("%dx%d: decoded %v %q %v", c.w, c.h, cfg, format, err)
		}
	}
	// Colors survive shrinking: red text stays red, the white background stays white
	img, err := jpeg.Decode(bytes.NewReader(mustModelImage(t, testPNG(t, 1096, 1752))))
	if err != nil {
		t.Fatal(err)
	}
	if r, g, b, _ := img.At(320, 400).RGBA(); r>>8 < 200 || g>>8 > 80 || b>>8 > 80 {
		t.Fatalf("red block should stay red: %d %d %d", r>>8, g>>8, b>>8)
	}
	if r, g, b, _ := img.At(20, 20).RGBA(); r>>8 < 245 || g>>8 < 245 || b>>8 < 245 {
		t.Fatalf("white background should stay white: %d %d %d", r>>8, g>>8, b>>8)
	}
	if _, _, _, ok := modelImage([]byte("\x89PNG\r\n\x1a\nfake")); ok {
		t.Fatal("a picture that does not decode is attached as it is")
	}
	contents := designContents(&drafts.Rendered{Images: []drafts.Image{{Data: []byte("not a png")}}})
	if ic, ok := contents[0].(mcp.ImageContent); !ok || ic.MIMEType != "image/png" {
		t.Fatalf("fallback: %#v", contents[0])
	}
}

func mustModelImage(t *testing.T, data []byte) []byte {
	t.Helper()
	out, _, _, ok := modelImage(data)
	if !ok {
		t.Fatal("modelImage failed")
	}
	return out
}

// testPNG is a white PNG with a red block in the middle (like a draft's red text).
func testPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.RGBA{255, 255, 255, 255}
			if x >= w/4 && x < w*3/4 && y >= h/8 && y < h*5/8 {
				c = color.RGBA{220, 40, 40, 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func jpegSize(t *testing.T, c mcp.Content) (int, int) {
	t.Helper()
	ic, ok := c.(mcp.ImageContent)
	if !ok || ic.MIMEType != "image/jpeg" {
		t.Fatalf("want a JPEG image content: %#v", c)
	}
	raw, err := base64.StdEncoding.DecodeString(ic.Data)
	if err != nil {
		t.Fatal(err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || format != "jpeg" {
		t.Fatalf("decode: %q %v", format, err)
	}
	return cfg.Width, cfg.Height
}

// stubDesignRenderer returns a real PNG: the tool result attaches a shrunk JPEG, while the stored copy (served
// to the app by the design API) is this original.
type stubDesignRenderer struct{ png []byte }

func (r stubDesignRenderer) Render(context.Context, []byte) (*drafts.Rendered, error) {
	return &drafts.Rendered{Images: []drafts.Image{{Data: r.png, Width: 1200, Height: 800}}}, nil
}

func (a *reportArtifacts) Put(_ context.Context, key, contentType string, data []byte) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.puts == nil {
		a.puts = map[string]string{}
	}
	a.puts[key] = contentType + "\n" + string(data)
	return nil
}
func (a *reportArtifacts) Delete(context.Context, string) error { return nil }
func (a *reportArtifacts) DeleteUnder(context.Context, string) (int, int64, error) {
	return 0, 0, nil
}

// Designs aren't tied to a box: drawing works without one, the same topic again is the next version, and the
// result carries designId and the design page URL. The person's report on it (with no hook to claim it) is
// returned on the drawing conversation's next call; sandbox_report finds it with just reportId, or with a box
// id; other conversations and other accounts can't get it.
func TestMCPDesignWithoutBoxAndFeedbackByReportIDAgainstPostgres(t *testing.T) {
	s, pool, _, artifacts := reportMCP(t)
	original := testPNG(t, 1096, 1752)
	s.svc.SetDesignRenderer(stubDesignRenderer{png: original})
	srv := httptest.NewServer(s)
	defer srv.Close()
	call := func(key, agent, name, args string) map[string]any {
		t.Helper()
		_, out := rpcWithHeaders(t, srv, key, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`,
			map[string]string{boxes.AgentHeader: agent})
		result, _ := out["result"].(map[string]any)
		if result == nil {
			t.Fatalf("%s: %v", name, out)
		}
		return result
	}
	payload := func(result map[string]any) map[string]any {
		t.Helper()
		var p map[string]any
		if err := json.Unmarshal([]byte(result["content"].([]any)[0].(map[string]any)["text"].(string)), &p); err != nil {
			t.Fatalf("%v: %v", result, err)
		}
		return p
	}
	draw := `{"topic":"設計不綁箱子","boards":[{"title":"x","phones":[{"html":"<p>首頁</p>"}]}]}`
	v1 := call("report-key", "designer", "sandbox_draft", draw)
	p1 := payload(v1)
	designID, _ := p1["designId"].(string)
	if v1["isError"] == true || p1["version"] != float64(1) || !strings.HasPrefix(designID, boxes.DesignSeriesPrefix) ||
		p1["appUrl"] != "https://app.example.test/design/"+designID || p1["boxId"] != nil || p1["id"] != nil {
		t.Fatalf("v1 without a box: %v", v1)
	}
	// The result carries no image URL; the attachment is a 640-wide JPEG, and the design API keeps the original PNG
	if _, ok := p1["imageUrls"]; ok {
		t.Fatalf("design results carry no image URLs: %v", p1)
	}
	if contents := v1["content"].([]any); len(contents) != 2 || contents[1].(map[string]any)["mimeType"] != "image/jpeg" {
		t.Fatalf("v1 picture: %v", v1)
	} else if raw, err := base64.StdEncoding.DecodeString(contents[1].(map[string]any)["data"].(string)); err != nil {
		t.Fatal(err)
	} else if cfg, _, err := image.DecodeConfig(bytes.NewReader(raw)); err != nil || cfg.Width != 640 || cfg.Height != 1023 {
		t.Fatalf("v1 picture size: %v %v", cfg, err)
	}
	stored := 0
	artifacts.mu.Lock()
	for _, v := range artifacts.puts {
		if v == "image/png\n"+string(original) {
			stored++
		}
	}
	artifacts.mu.Unlock()
	if stored != 1 {
		t.Fatalf("the design keeps the original PNG for the design API: %d of %d", stored, len(artifacts.puts))
	}
	report := boxes.HumanReport{ID: "design-report-1", ReviewID: p1["reviewId"].(string), Text: "把設計服務拆兩塊",
		Notes: []json.RawMessage{}, Recordings: []json.RawMessage{}, Files: map[string]boxes.ReportFile{}}
	raw, _ := json.Marshal(report)
	if _, err := pool.Exec(`INSERT INTO box_messages (tenant_id,design_id,sender,text,images,report,report_id) VALUES ('t-report',$1,'human','Feedback on draft "設計不綁箱子" v1','[]',$2,'design-report-1')`, designID, raw); err != nil {
		t.Fatal(err)
	}
	other := call("report-key", "someone-else", "sandbox_draft", `{"topic":"別的","boards":[{"title":"x","phones":[{"items":[]}]}]}`)
	if strings.Contains(string(mustJSON(t, other)), "把設計服務拆兩塊") {
		t.Fatalf("another conversation got the design's feedback: %v", other)
	}
	v2 := call("report-key", "designer", "sandbox_draft", draw)
	p2 := payload(v2)
	if p2["version"] != float64(2) || p2["designId"] != designID || !strings.Contains(string(mustJSON(t, v2)), "fromHuman") || !strings.Contains(string(mustJSON(t, v2)), "把設計服務拆兩塊") {
		t.Fatalf("v2 carries the pending feedback to the drawing conversation: %v", v2)
	}
	if v3 := call("report-key", "designer", "sandbox_draft", draw); strings.Contains(string(mustJSON(t, v3)), "fromHuman") {
		t.Fatalf("feedback is handed over once: %v", v3)
	}
	for _, args := range []string{`{"reportId":"design-report-1"}`, `{"id":"reportbox01","reportId":"design-report-1"}`} {
		res := call("report-key", "anyone", "sandbox_report", args)
		if res["isError"] == true || !strings.Contains(string(mustJSON(t, res)), "把設計服務拆兩塊") {
			t.Fatalf("sandbox_report %s: %v", args, res)
		}
	}
	if res := call("other-key", "designer", "sandbox_report", `{"reportId":"design-report-1"}`); res["isError"] != true {
		t.Fatalf("another account must not read the report: %v", res)
	}

	// The AI can also mark a design final or not final: omitting final means final; other accounts can't change it
	finalArgs := fmt.Sprintf(`{"designId":%q}`, designID)
	if p := payload(call("report-key", "designer", "sandbox_design_final", finalArgs)); p["ok"] != true || p["final"] != true || p["designId"] != designID {
		t.Fatalf("sandbox_design_final: %v", p)
	}
	finalOf := func() bool {
		t.Helper()
		var final bool
		if err := pool.QueryRow(`SELECT final_version >= latest_version FROM designs WHERE id = $1`, designID).Scan(&final); err != nil {
			t.Fatal(err)
		}
		return final
	}
	if !finalOf() {
		t.Fatal("the design should be final")
	}
	if p := payload(call("report-key", "designer", "sandbox_design_final", fmt.Sprintf(`{"designId":%q,"final":false}`, designID))); p["final"] != false || finalOf() {
		t.Fatalf("final:false puts it back: %v", p)
	}
	if res := call("other-key", "designer", "sandbox_design_final", finalArgs); res["isError"] != true || finalOf() {
		t.Fatalf("another account must not change it: %v", res)
	}
	if res := call("report-key", "designer", "sandbox_design_final", `{"designId":"dsg_missing"}`); res["isError"] != true {
		t.Fatalf("a design that is not there is an error: %v", res)
	}

	// The waiting list (the same one as the app's Ready for you) includes this non-final design (the account's
	// other design is there too); deleting it (same function as the app's design page) removes it, and other
	// accounts can't delete it
	waiting := func(key string) (map[string]any, map[string]any) {
		t.Helper()
		w := payload(call(key, "anyone", "sandbox_waiting", `{}`))
		for _, raw := range w["items"].([]any) {
			if it := raw.(map[string]any); it["designId"] == designID {
				return w, it
			}
		}
		return w, nil
	}
	w, it := waiting("report-key")
	if w["count"] != float64(2) || w["designs"] != float64(2) || it == nil || it["type"] != "design" || it["version"] != float64(3) ||
		!strings.HasSuffix(it["url"].(string), "/design/"+designID) {
		t.Fatalf("sandbox_waiting lists the open designs: %v", w)
	}
	if w, _ := waiting("other-key"); w["count"] != float64(0) {
		t.Fatalf("another account sees nothing of this one: %v", w)
	}
	deleteArgs := fmt.Sprintf(`{"designId":%q}`, designID)
	if res := call("other-key", "designer", "sandbox_design_delete", deleteArgs); res["isError"] != true {
		t.Fatalf("another account must not delete it: %v", res)
	}
	if p := payload(call("report-key", "designer", "sandbox_design_delete", deleteArgs)); p["ok"] != true || p["deleted"] != true {
		t.Fatalf("sandbox_design_delete: %v", p)
	}
	var left int
	if err := pool.QueryRow(`SELECT COUNT(*) FROM designs WHERE id = $1`, designID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("the design is gone: %d %v", left, err)
	}
	if w, it := waiting("report-key"); w["count"] != float64(1) || it != nil {
		t.Fatalf("a deleted design leaves the list: %v", w)
	}
}
