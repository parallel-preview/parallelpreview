package box

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// A person using the version opens the scene URL; that page is not on the box's virtual display, so xdotool cannot
// reach it. The bridge lets the agent act on "the page the person is looking at".
func TestInjectBridgePutsTheScriptBeforeTheHeadCloses(t *testing.T) {
	out, changed := injectBridge([]byte("<html><head><title>x</title></head><body>hi</body></html>"), "text/html; charset=utf-8")
	if !changed {
		t.Fatal("HTML must be injected")
	}
	if !strings.Contains(string(out), bridgePath+".js") {
		t.Fatalf("not injected: %s", out)
	}
	if strings.Index(string(out), bridgePath+".js") > strings.Index(string(out), "</head>") {
		t.Fatal("must be injected before </head>, ahead of the page's own scripts")
	}
	if !strings.Contains(string(out), reviewPath) || strings.Index(string(out), reviewPath) > strings.Index(string(out), "</head>") {
		t.Fatalf("the review toolbar loader must be injected before </head> too: %s", out)
	}
}

// The review toolbar loader trusts only the app's own origins, so a greeting from someone else's page loads nothing;
// it never touches the product's URL or storage.
func TestReviewLoaderOnlyTrustsTheApp(t *testing.T) {
	defer SetAppOrigins(nil)
	apps := []string{"https://app.example.com", "https://app.example.org"}
	SetAppOrigins(apps)
	for _, origin := range apps {
		if !strings.Contains(reviewScript, "'"+origin+"'") {
			t.Fatalf("the loader must trust %s", origin)
		}
		if !strings.Contains(reviewFrameAncestors, " "+origin) {
			t.Fatalf("frame-ancestors must allow %s to embed", origin)
		}
	}
	if strings.Contains(reviewScript, "*.") || strings.Count(reviewScript, "https://") != len(apps) || strings.Count(reviewFrameAncestors, "https://") != len(apps) {
		t.Fatal("only these app origins may appear, with no wildcards")
	}
	if !strings.Contains(reviewScript, "event.source !== window.parent") || !strings.Contains(reviewScript, "/review-capture.js") {
		t.Fatal("the loader accepts greetings only from the app page framing it, and loads the toolbar from that origin")
	}
	for _, own := range []string{"location", "history", "sessionStorage", "localStorage"} {
		if strings.Contains(reviewScript, own) {
			t.Fatalf("the loader must not touch the product's URL or storage (%s)", own)
		}
	}
}

func TestInjectBridgeFallsBackToBodyWhenThereIsNoHead(t *testing.T) {
	out, changed := injectBridge([]byte("<html><body>hi</body></html>"), "text/html")
	if !changed || !strings.Contains(string(out), bridgePath+".js") {
		t.Fatalf("without </head>, inject before <body>: %s", out)
	}
}

func TestInjectBridgeLeavesNonHtmlAlone(t *testing.T) {
	for _, ct := range []string{"application/json", "image/png", "text/javascript"} {
		body := []byte(`{"a":1}`)
		out, changed := injectBridge(body, ct)
		if changed || string(out) != `{"a":1}` {
			t.Fatalf("%s must not be touched: %s", ct, out)
		}
	}
}

func TestInjectBridgeOnlyOnce(t *testing.T) {
	once, _ := injectBridge([]byte("<html><head></head><body></body></html>"), "text/html")
	twice, changed := injectBridge(once, "text/html")
	if changed || strings.Count(string(twice), bridgePath+".js") != 1 || strings.Count(string(twice), reviewPath) != 1 {
		t.Fatalf("injected twice: %s", twice)
	}
}

// The whole round trip: the page connects → the agent sends JS → the page runs it → the result returns to the agent.
func TestBridgeEvalRoundTrip(t *testing.T) {
	b := NewBridge()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := bridgeUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		page := &bridgePage{ws: ws}
		b.add(page)
		defer b.remove(page)
		for {
			_, raw, err := ws.ReadMessage()
			if err != nil {
				return
			}
			var msg struct {
				ID     string          `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  string          `json:"error"`
			}
			_ = json.Unmarshal(raw, &msg)
			b.deliver(msg.ID, bridgeReply{Result: msg.Result, Error: msg.Error})
		}
	}))
	defer srv.Close()

	// A fake page: answers each js with a result.
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	go func() {
		for {
			_, raw, err := ws.ReadMessage()
			if err != nil {
				return
			}
			var in struct {
				ID string `json:"id"`
				JS string `json:"js"`
			}
			_ = json.Unmarshal(raw, &in)
			out, _ := json.Marshal(map[string]any{"id": in.ID, "result": "跑了 " + in.JS})
			_ = ws.WriteMessage(websocket.TextMessage, out)
		}
	}()

	deadline := time.Now().Add(3 * time.Second)
	for b.Pages() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got, err := b.Eval("document.title", 3*time.Second)
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	if string(got) != `"跑了 document.title"` {
		t.Fatalf("result = %s", got)
	}
}

func TestBridgeEvalSaysSoWhenNobodyHasThePageOpen(t *testing.T) {
	if _, err := NewBridge().Eval("1", time.Second); err == nil || !strings.Contains(err.Error(), "nobody has one of its pages open") || strings.Contains(err.Error(), "sceneUrl") {
		t.Fatalf("must say plainly that nobody has the box's page open, without telling the AI to hand the box URL to the person; got %v", err)
	}
}

func TestSceneActionNeedsSomeScript(t *testing.T) {
	b := newTestBox(t).box
	req := httptest.NewRequest("POST", "/scene/action", strings.NewReader(`{"js":"  "}`))
	rec := httptest.NewRecorder()
	b.handleSceneAction(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty js must be 400, got %d %s", rec.Code, rec.Body)
	}
}

func TestSceneActionSaysNobodyHasThePageOpen(t *testing.T) {
	b := newTestBox(t).box
	req := httptest.NewRequest("POST", "/scene/action", strings.NewReader(`{"js":"1"}`))
	rec := httptest.NewRecorder()
	b.handleSceneAction(rec, req)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "nobody has one of its pages open") {
		t.Fatalf("with nobody on the page it must be 409 and say so, got %d %s", rec.Code, rec.Body)
	}
}

// The real round trip: the upstream returns HTML → the scene proxy injects the bridge → the browser loads the script →
// it connects back → control calls /scene/action → the page runs it → the result returns to control.
func TestSceneServesHtmlWithTheBridgeAndAnAgentCanActInIt(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/data.json" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"a":1}`)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><head><title>功能</title></head><body>hi</body></html>")
	}))
	defer upstream.Close()
	scene := httptest.NewServer(env.box.SceneHandler())
	defer scene.Close()
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest([]ServiceSpec{{Name: "web", Port: freePort(t)}}, upstream.URL), http.StatusOK)

	// HTML gets the bridge; JSON does not.
	page := getText(t, scene.URL+"/")
	if !strings.Contains(page, bridgePath+".js") {
		t.Fatalf("bridge not injected into HTML: %s", page)
	}
	if body := getText(t, scene.URL+"/data.json"); strings.Contains(body, bridgePath) {
		t.Fatalf("JSON must not be touched: %s", body)
	}
	// The script itself is served.
	if js := getText(t, scene.URL+bridgePath+".js"); !strings.Contains(js, "WebSocket") {
		t.Fatalf("wrong bridge script: %s", js)
	}

	// A fake page: connects back to the box and answers each js with a result.
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(scene.URL, "http")+bridgePath, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	go func() {
		for {
			_, raw, err := ws.ReadMessage()
			if err != nil {
				return
			}
			var in struct{ ID, JS string }
			_ = json.Unmarshal(raw, &in)
			out, _ := json.Marshal(map[string]any{"id": in.ID, "result": "看到 " + in.JS})
			_ = ws.WriteMessage(websocket.TextMessage, out)
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for env.box.bridge.Pages() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	r := api.json(http.MethodPost, "/scene/action", testBoxToken, map[string]any{"js": "document.title"}, http.StatusOK)
	if r["result"] != "看到 document.title" || r["pages"] != float64(1) {
		t.Fatalf("scene action: %v", r)
	}
	env.box.Shutdown("end")
}

func getText(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}
