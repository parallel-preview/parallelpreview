package box

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

type apiClient struct {
	t   *testing.T
	url string
}

func (c *apiClient) do(method, path, token string, body any) *http.Response {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		if raw, ok := body.([]byte); ok {
			rd = bytes.NewReader(raw)
		} else {
			buf, _ := json.Marshal(body)
			rd = bytes.NewReader(buf)
		}
	}
	req, _ := http.NewRequest(method, c.url+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

func (c *apiClient) json(method, path, token string, body any, wantStatus int) map[string]any {
	c.t.Helper()
	resp := c.do(method, path, token, body)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		c.t.Fatalf("%s %s: HTTP %d (want %d): %s", method, path, resp.StatusCode, wantStatus, raw)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return m
}

func newAPI(t *testing.T, env *testEnv) *apiClient {
	srv := httptest.NewServer(env.box.APIHandler())
	t.Cleanup(srv.Close)
	return &apiClient{t: t, url: srv.URL}
}

func TestAuthTokens(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodGet, "/health", "", nil, http.StatusUnauthorized)
	api.json(http.MethodGet, "/health", "wrong", nil, http.StatusUnauthorized)
	api.json(http.MethodGet, "/health", testBoxToken, nil, http.StatusUnauthorized)
	h := api.json(http.MethodGet, "/health", testBootToken, nil, http.StatusOK)
	if h["state"] != "booting" || h["boxId"] != testBoxID {
		t.Errorf("health: %v", h)
	}
	api.json(http.MethodPost, "/exec", testBoxToken, ExecRequest{Cmd: "true"}, http.StatusUnauthorized)
	api.json(http.MethodPost, "/exec", testBootToken, ExecRequest{Cmd: "true"}, http.StatusUnauthorized)
	api.json(http.MethodGet, "/wire", testBootToken, nil, http.StatusUnauthorized)
	claim := claimRequest([]ServiceSpec{{Name: "api", Port: freePort(t)}}, "")
	api.json(http.MethodPost, "/claim", testBoxToken, claim, http.StatusUnauthorized)
	api.json(http.MethodPost, "/claim", "", claim, http.StatusUnauthorized)
	h = api.json(http.MethodPost, "/claim", testBootToken, claim, http.StatusOK)
	if h["state"] != "ready" {
		t.Errorf("claim health: %v", h)
	}
	api.json(http.MethodPost, "/exec", testBootToken, ExecRequest{Cmd: "true"}, http.StatusUnauthorized)
	api.json(http.MethodGet, "/health", testBoxToken, nil, http.StatusOK)
	r := api.json(http.MethodPost, "/exec", testBoxToken, ExecRequest{Cmd: "echo out; echo err 1>&2; exit 3"}, http.StatusOK)
	if r["stdout"] != "out\n" || r["stderr"] != "err\n" || r["exitCode"].(float64) != 3 {
		t.Errorf("exec result: %v", r)
	}
	api.json(http.MethodPost, "/claim", testBootToken, claim, http.StatusOK)
	other := claim
	other.BoxToken = "someone-else-token-0123456789"
	api.json(http.MethodPost, "/claim", testBootToken, other, http.StatusConflict)
	api.json(http.MethodPost, "/claim", testBootToken, []byte("{not json"), http.StatusBadRequest)
	api.json(http.MethodPost, "/shutdown", "wrong", nil, http.StatusUnauthorized)
	api.json(http.MethodPost, "/shutdown", testBoxToken, map[string]string{"reason": "unit"}, http.StatusOK)
	deadline := time.Now().Add(5 * time.Second)
	for env.box.State() != StateTerminated && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	api.json(http.MethodPost, "/exec", testBoxToken, ExecRequest{Cmd: "true"}, http.StatusConflict)
	h = api.json(http.MethodGet, "/health", testBootToken, nil, http.StatusOK)
	if h["state"] != "terminated" || h["stopReason"] != "unit" {
		t.Errorf("health after shutdown: %v", h)
	}
}

func TestExecBackgroundAndProcs(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	r := api.json(http.MethodPost, "/exec", testBoxToken, ExecRequest{Cmd: "echo hi; sleep 30", Background: true}, http.StatusOK)
	bgID, _ := r["bgId"].(string)
	if bgID == "" {
		t.Fatalf("no bgId: %v", r)
	}
	// Wait until the log really has output: a fixed 200ms sleep reads an empty log on a busy machine and misjudges.
	st := api.json(http.MethodGet, "/procs/"+bgID+"?tail=100", testBoxToken, nil, http.StatusOK)
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(fmt.Sprint(st["logTail"]), "hi") && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
		st = api.json(http.MethodGet, "/procs/"+bgID+"?tail=100", testBoxToken, nil, http.StatusOK)
	}
	if st["running"] != true || !strings.Contains(st["logTail"].(string), "hi") {
		t.Errorf("proc status: %v", st)
	}
	list := api.json(http.MethodGet, "/procs", testBoxToken, nil, http.StatusOK)
	if len(list["procs"].([]any)) != 1 {
		t.Errorf("procs list: %v", list)
	}
	api.json(http.MethodDelete, "/procs/"+bgID, testBoxToken, nil, http.StatusOK)
	st = api.json(http.MethodGet, "/procs/"+bgID, testBoxToken, nil, http.StatusOK)
	if st["running"] != false {
		t.Errorf("proc should be dead: %v", st)
	}
	api.json(http.MethodGet, "/procs/nope", testBoxToken, nil, http.StatusNotFound)
	api.json(http.MethodPost, "/exec", testBoxToken, ExecRequest{Cmd: "true", Env: map[string]string{"1bad": "x"}}, http.StatusBadRequest)
	api.json(http.MethodPost, "/exec", testBoxToken, ExecRequest{Cmd: "   "}, http.StatusBadRequest)
	r = api.json(http.MethodPost, "/exec", testBoxToken, ExecRequest{Cmd: "echo $FOO $SBX_BOX_ID $DISPLAY", Env: map[string]string{"FOO": "bar"}}, http.StatusOK)
	if r["stdout"] != "bar "+testBoxID+" :99\n" {
		t.Errorf("env: %v", r)
	}
	env.box.Shutdown("end")
}

func TestWireOverHTTPAndScene(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	ext := httptest.NewServer(echoHandler("external"))
	defer ext.Close()
	apiPort := freePort(t)
	scene := httptest.NewServer(env.box.SceneHandler())
	defer scene.Close()

	// not claimed: scene 503
	resp, _ := http.Get(scene.URL + "/anything")
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("scene before claim: HTTP %d", resp.StatusCode)
	}
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest([]ServiceSpec{{Name: "api", Port: apiPort}}, ext.URL), http.StatusOK)

	// external by default: the scene and name:port (rules to the shared forwarder) both reach the external side
	m := getJSON(t, scene.URL+"/shop/api/x", "")
	if m["upstream"] != "external" || m["path"] != "/shop/api/x" {
		t.Errorf("scene external: %v", m)
	}
	m = getJSON(t, "http://"+env.box.wiring.ForwarderAddr()+"/direct", "api")
	if m["upstream"] != "external" {
		t.Errorf("forwarder: %v", m)
	}

	// the tenant's process can start first (boxd does not hold that port), then be wired into the box
	serveOnPort(t, apiPort, echoHandler("box"))
	r := api.json(http.MethodPost, "/wire", testBoxToken, wireRequest{Service: "api", Mode: ModeBox}, http.StatusOK)
	wiring := r["wiring"].(map[string]any)
	svc := wiring["services"].([]any)[0].(map[string]any)
	if svc["mode"] != "box" || svc["targetPort"] != float64(apiPort) || svc["address"] != "127.0.100.1" {
		t.Errorf("wire result: %v", r)
	}
	if dns := r["dns"].(map[string]any); dns["api"] != "127.0.100.1" {
		t.Errorf("dns entries: %v", dns)
	}
	m = getJSON(t, scene.URL+"/shop/api/y?q=1", "")
	if m["upstream"] != "box" || m["path"] != "/shop/api/y" || m["query"] != "q=1" {
		t.Errorf("scene box: %v", m)
	}
	// Host must become the upstream's own address so the dev server's host allowlist (Vite allowedHosts etc.) lets it through
	if m["host"] != "127.0.0.1:"+strconv.Itoa(apiPort) {
		t.Errorf("box mode should send the upstream host, got %v", m["host"])
	}
	// switching back to external works while the process still runs: only the rules change, no port collision
	api.json(http.MethodPost, "/wire", testBoxToken, wireRequest{Service: "api", Mode: ModeExternal}, http.StatusOK)
	if m = getJSON(t, scene.URL+"/back", ""); m["upstream"] != "external" {
		t.Errorf("scene after wire external: %v", m)
	}
	api.json(http.MethodPost, "/wire", testBoxToken, wireRequest{Service: "nope", Mode: ModeBox}, http.StatusNotFound)
	api.json(http.MethodPost, "/wire", testBoxToken, wireRequest{Service: "api", Mode: "dev"}, http.StatusBadRequest)
	api.json(http.MethodPost, "/wire", testBoxToken, wireRequest{Service: "api", TargetPort: 18080}, http.StatusBadRequest)
	// adding a service to a running box: port 80 needs targetPort; with it the service is accepted and shows in the table
	bad := api.json(http.MethodPost, "/wire", testBoxToken, wireRequest{Service: "alb.internal", Port: 80}, http.StatusBadRequest)
	if !strings.Contains(fmt.Sprint(bad["error"]), "add targetPort") {
		t.Errorf("port 80 without targetPort: %v", bad)
	}
	r = api.json(http.MethodPost, "/wire", testBoxToken, wireRequest{Service: "alb.internal", Port: 80, TargetPort: 18080}, http.StatusOK)
	added := r["wiring"].(map[string]any)["services"].([]any)[1].(map[string]any)
	if added["port"] != float64(80) || added["targetPort"] != float64(18080) || added["mode"] != "external" {
		t.Errorf("added service: %v", added)
	}
	if dns := r["dns"].(map[string]any); dns["alb.internal"] != "127.0.100.2" {
		t.Errorf("added name must resolve to its own address: %v", dns)
	}
	list := api.json(http.MethodGet, "/wire", testBoxToken, nil, http.StatusOK)
	if list["wiring"].(map[string]any)["entry"] != "api" {
		t.Errorf("wire list: %v", list)
	}
	// /_sbx/ is never forwarded
	resp, _ = http.Get(scene.URL + "/_sbx/nope")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("/_sbx/nope: HTTP %d", resp.StatusCode)
	}
	env.box.Shutdown("end")
}

// The first service is on port 80 (targetPort 18080): the scene URL reaches 18080 in the box, not boxd's own :80 (which would forward to itself).
func TestSceneEntryOnPort80UsesTargetPort(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	target := freePort(t)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest([]ServiceSpec{{Name: "api.test.internal", Port: 80, TargetPort: target}}, ""), http.StatusOK)
	serveOnPort(t, target, echoHandler("box"))
	scene := httptest.NewServer(env.box.SceneHandler())
	defer scene.Close()
	m := getJSON(t, scene.URL+"/hello", "")
	if m["upstream"] != "box" || m["host"] != "127.0.0.1:"+strconv.Itoa(target) {
		t.Fatalf("scene must reach the targetPort: %v", m)
	}
	env.box.Shutdown("end")
}

func TestSceneWithoutServices(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	scene := httptest.NewServer(env.box.SceneHandler())
	defer scene.Close()
	resp, _ := http.Get(scene.URL + "/")
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("no services: HTTP %d", resp.StatusCode)
	}
	api.json(http.MethodGet, "/wire", testBoxToken, nil, http.StatusOK)
	env.box.Shutdown("end")
}

func TestTakeoverPageOneTimeToken(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	scene := httptest.NewServer(env.box.SceneHandler())
	defer scene.Close()
	key, _ := testTakeoverKey()
	tok := MakeTakeoverToken(key, testBoxID, env.now.Add(10*time.Minute), NewNonce())
	// no session store before claim → 409
	resp, _ := http.Get(scene.URL + "/_sbx/screen?t=" + url.QueryEscape(tok))
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("before claim: HTTP %d", resp.StatusCode)
	}
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	resp, _ = http.Get(scene.URL + "/_sbx/screen?t=" + url.QueryEscape(tok))
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(page), "/_sbx/screencast?s=") {
		t.Fatalf("screen page: HTTP %d %s", resp.StatusCode, page[:min(len(page), 200)])
	}
	// the session id carried in the page
	i := strings.Index(string(page), "var s = \"")
	if i < 0 {
		t.Fatal("session not embedded")
	}
	rest := string(page)[i+len("var s = \""):]
	sid := rest[:strings.Index(rest, "\"")]
	// the same token a second time → 401
	resp, _ = http.Get(scene.URL + "/_sbx/screen?t=" + url.QueryEscape(tok))
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("token reuse: HTTP %d", resp.StatusCode)
	}
	// input: 401 without a session, 204 with one (xdotool is not on the test machine, so only auth is checked)
	resp, _ = http.Post(scene.URL+"/_sbx/input", "application/json", strings.NewReader(`{"kind":"move","nx":0.5,"ny":0.5}`))
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("input without session: HTTP %d", resp.StatusCode)
	}
	resp, _ = http.Post(scene.URL+"/_sbx/input?s="+url.QueryEscape(sid), "application/json", strings.NewReader(`{"kind":"nothing"}`))
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("input with session: HTTP %d", resp.StatusCode)
	}
	// boxToken can call input too (control's relay)
	req, _ := http.NewRequest(http.MethodPost, api.url+"/_sbx/input", strings.NewReader(`{"kind":"nothing"}`))
	req.Header.Set("Authorization", "Bearer "+testBoxToken)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("input with box token: HTTP %d", resp.StatusCode)
	}
	// no Xvfb: screencast 503 (reached only after auth passes)
	resp, _ = http.Get(scene.URL + "/_sbx/screencast?s=" + url.QueryEscape(sid))
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("screencast without display: HTTP %d", resp.StatusCode)
	}
	// hand back → session invalid
	resp, _ = http.Post(scene.URL+"/_sbx/return?s="+url.QueryEscape(sid), "", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("return: HTTP %d", resp.StatusCode)
	}
	resp, _ = http.Post(scene.URL+"/_sbx/input?s="+url.QueryEscape(sid), "application/json", strings.NewReader(`{"kind":"nothing"}`))
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("input after return: HTTP %d", resp.StatusCode)
	}
	// control ends all takeovers
	tok2 := MakeTakeoverToken(key, testBoxID, env.now.Add(10*time.Minute), NewNonce())
	resp, _ = http.Get(scene.URL + "/_sbx/screen?t=" + url.QueryEscape(tok2))
	page, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	i = strings.Index(string(page), "var s = \"")
	rest = string(page)[i+len("var s = \""):]
	sid2 := rest[:strings.Index(rest, "\"")]
	api.json(http.MethodPost, "/takeover/end", testBoxToken, nil, http.StatusOK)
	resp, _ = http.Post(scene.URL+"/_sbx/return?s="+url.QueryEscape(sid2), "", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("session should be gone after takeover/end: HTTP %d", resp.StatusCode)
	}
	env.box.Shutdown("end")
}

// A person on the screen does not block the agent: exec and wire work as usual; readOnly foreground commands see no DISPLAY, background ones are not ended.
func TestExecDuringTakeover(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	env.box.incViewer()
	api.json(http.MethodPost, "/exec", testBoxToken, ExecRequest{Cmd: "true"}, http.StatusOK)
	if resp := api.do(http.MethodPost, "/wire", testBoxToken, wireRequest{Service: "x", Mode: ModeBox}); resp.StatusCode == http.StatusLocked {
		t.Fatal("wire must not be locked while a person is on the screen")
	} else {
		resp.Body.Close()
	}
	got := api.json(http.MethodPost, "/exec", testBoxToken, ExecRequest{Cmd: `echo "d=${DISPLAY:-none}"`, ReadOnly: true}, http.StatusOK)
	if got["stdout"] != "d=none\n" {
		t.Errorf("readOnly during takeover: %v", got)
	}
	api.json(http.MethodPost, "/exec", testBoxToken, ExecRequest{Cmd: "true", ReadOnly: true, Background: true}, http.StatusBadRequest)
	env.box.decViewer()
	env.box.Shutdown("end")
}

// Shots work with a person on the screen: every target returns the shot's own result (no screen, no tab, no URL given), never 423.
func TestShotDuringTakeover(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	env.box.incViewer()
	defer env.box.decViewer()
	for _, target := range []string{"", "screen", "window", "url", "tab"} {
		resp := api.do(http.MethodPost, "/shot", testBoxToken, map[string]any{"target": target})
		resp.Body.Close()
		if resp.StatusCode == http.StatusLocked {
			t.Fatalf("target %q must not be locked during a takeover", target)
		}
	}
}

func TestInputCommand(t *testing.T) {
	cases := []struct {
		in   inputMsg
		want string
	}{
		{inputMsg{Kind: "move", NX: 0.5, NY: 0.5}, "mousemove 640 400"},
		{inputMsg{Kind: "click", NX: 0, NY: 1, Button: 3}, "mousemove 0 800 click --delay 0 3"},
		{inputMsg{Kind: "key", Key: "c", Modifiers: []string{"Control"}}, "key ctrl+c"},
		{inputMsg{Kind: "key", Key: "Enter", Modifiers: []string{"Shift", "Meta"}}, "key shift+super+Return"},
		{inputMsg{Kind: "key", Key: "F5", Modifiers: []string{"Control"}}, ""},
		{inputMsg{Kind: "click", Button: 9}, "mousemove 0 0 click --delay 0 1"},
		{inputMsg{Kind: "down", NX: 0.5, NY: 0.5, Button: 1}, "mousemove 640 400 mousedown 1"},
		{inputMsg{Kind: "up", NX: 1, NY: 1, Button: 1}, "mousemove 1280 800 mouseup 1"},
		{inputMsg{Kind: "down", Button: 3}, "mousemove 0 0 mousedown 3"},
		{inputMsg{Kind: "up"}, "mousemove 0 0 mouseup 1"},
		{inputMsg{Kind: "wheel", DY: 1000}, ""},
		{inputMsg{Kind: "key", Key: "Enter"}, "key Return"},
		{inputMsg{Kind: "key", Key: "a"}, "type -- a"},
		{inputMsg{Kind: "key", Key: "F13"}, ""},
		// typing goes through textTyper (typetext.go), not a single xdotool call
		{inputMsg{Kind: "text", Text: "hi"}, ""},
		{inputMsg{Kind: "other"}, ""},
	}
	for _, c := range cases {
		got := strings.Join(InputCommand(c.in), " ")
		if got != c.want {
			t.Errorf("%+v: got %q want %q", c.in, got, c.want)
		}
	}
}

// One wheel notch is 120 desktop pixels; less than a notch carries over to the next event.
func TestWheelCarry(t *testing.T) {
	var c wheelCarry
	steps := []struct {
		dy   float64
		want int
	}{
		{8, 0}, {8, 0}, {8, 0}, {8, 0}, {8, 0},
		{90, 1},
		{-30, 0},
		{-100, -1},
		{250, 2},
		{1e9, 10},
		{-1e9, -10},
	}
	for i, s := range steps {
		if got := c.add(s.dy); got != s.want {
			t.Fatalf("event %d dy=%v: got %d want %d", i, s.dy, got, s.want)
		}
	}
}

// A new takeover starts from zero: the previous takeover's leftover must not make this one's first scroll a notch short.
// Someone joining the same takeover (a second viewer) does not reset it.
func TestWheelCarryResetsOnANewTakeover(t *testing.T) {
	env := newTestBox(t)
	b := env.box
	b.incViewer()
	if got := b.wheel.add(100); got != 0 {
		t.Fatalf("100px is less than a notch: %d", got)
	}
	b.incViewer()
	if got := b.wheel.add(20); got != 1 {
		t.Fatalf("a second viewer in the same takeover keeps the remainder: %d", got)
	}
	if got := b.wheel.add(-100); got != 0 {
		t.Fatalf("-100px is less than a notch: %d", got)
	}
	b.decViewer()
	b.decViewer()
	b.incViewer()
	defer b.decViewer()
	if got := b.wheel.add(-30); got != 0 {
		t.Fatalf("the next takeover must not inherit -100px: %d", got)
	}
	if got := b.wheel.add(150); got != 1 {
		t.Fatalf("120px into the new takeover is one notch: %d", got)
	}
}

func TestWheelCommand(t *testing.T) {
	m := inputMsg{Kind: "wheel", NX: 0.5, NY: 0.5}
	if got := strings.Join(WheelCommand(m, 3), " "); got != "mousemove 640 400 click --repeat 3 --delay 0 5" {
		t.Errorf("down 3 notches: %q", got)
	}
	if got := strings.Join(WheelCommand(m, -2), " "); got != "mousemove 640 400 click --repeat 2 --delay 0 4" {
		t.Errorf("up 2 notches: %q", got)
	}
	if WheelCommand(m, 0) != nil {
		t.Error("0 notches should give no command")
	}
}

// The scene URL finds the service by Host: the scene hostname, the old URL and any other Host are the entry; <sceneLabel>-<port> is the web service
// (or the entry) whose targetPort is port; a malformed label or a port with no web service is 404, with the same message for both (it does not reveal hidden declared services).
func TestSceneHostRouting(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	req := claimRequest([]ServiceSpec{
		{Name: "web.test.internal", Port: 80, TargetPort: 18080, Web: true},
		{Name: "admin.test.internal", Port: 8081, Web: true},
		{Name: "db.test.internal", Port: 5432},
		{Name: "api.test.internal", Port: 3000},
	}, "https://ext.example.com/base")
	req.SceneHost = testBoxID + "-k3y4b5c6d7.box.example.com"
	api.json(http.MethodPost, "/claim", testBootToken, req, http.StatusOK)
	w := env.box.wiring
	for _, name := range []string{"web.test.internal", "admin.test.internal", "db.test.internal", "api.test.internal"} {
		if _, err := w.Wire(name, ModeBox); err != nil {
			t.Fatal(err)
		}
	}
	const label = testBoxID + "-k3y4b5c6d7"
	cases := []struct {
		host string
		want string // the URL forwarded to; empty means 404
	}{
		{label + ".box.example.com", "http://127.0.0.1:18080"},
		{strings.ToUpper(label) + ".Box.Example.com:443", "http://127.0.0.1:18080"},
		{testBoxID + ".box.example.com", "http://127.0.0.1:18080"},
		{label + "-8081.box.example.com", "http://127.0.0.1:8081"},
		{label + "-18080.box.example.com", "http://127.0.0.1:18080"},
		{label + "-5432.box.example.com", ""},
		{label + "-3000.box.example.com", ""},
		{label + "-9999.box.example.com", ""},
		{label + "-08081.box.example.com", ""},
		{label + "-0.box.example.com", ""},
		{label + "-65536.box.example.com", ""},
		{label + "-80a.box.example.com", ""},
		{label + "-.box.example.com", ""},
		{label + "-8081.other.example.com", ""},
		{label + "-8081", ""},
		{"example.com", "http://127.0.0.1:18080"},
		{"127.0.0.1:80", "http://127.0.0.1:18080"},
		{"", "http://127.0.0.1:18080"},
	}
	for _, c := range cases {
		u, _, err := sceneTarget(w, c.host, req.SceneHost, testBoxID)
		switch {
		case c.want == "" && !errors.Is(err, ErrNoSceneService):
			t.Errorf("%q: want 404, got %v %v", c.host, u, err)
		case c.want != "" && (err != nil || u.String() != c.want):
			t.Errorf("%q: want %s, got %v %v", c.host, c.want, u, err)
		}
	}
	// same message: an undeclared port and a service not marked web look the same
	_, _, e1 := sceneTarget(w, label+"-5432.box.example.com", req.SceneHost, testBoxID)
	_, _, e2 := sceneTarget(w, label+"-9999.box.example.com", req.SceneHost, testBoxID)
	if strings.ReplaceAll(e1.Error(), "5432", "N") != strings.ReplaceAll(e2.Error(), "9999", "N") {
		t.Errorf("404s must not tell a hidden service from a missing one:\n%s\n%s", e1, e2)
	}
	// a web service in external mode: forwarded to the external URL like the entry
	if _, err := w.Wire("admin.test.internal", ModeExternal); err != nil {
		t.Fatal(err)
	}
	if u, mode, err := sceneTarget(w, label+"-8081.box.example.com", req.SceneHost, testBoxID); err != nil || mode != ModeExternal || u.String() != "https://ext.example.com/base" {
		t.Errorf("external web service: %v %s %v", u, mode, err)
	}
	// over HTTP: the 404 is English JSON
	scene := httptest.NewServer(env.box.SceneHandler())
	defer scene.Close()
	hreq, _ := http.NewRequest(http.MethodGet, scene.URL+"/", nil)
	hreq.Host = label + "-5432.box.example.com"
	resp, err := http.DefaultClient.Do(hreq)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]string
	decodeBody(t, resp, &body)
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(body["error"], "no scene URL on this port") {
		t.Fatalf("404 JSON: %d %v", resp.StatusCode, body)
	}
	env.box.Shutdown("end")
}

// A web service's own scene URL gets the scene bridge too: a page a person opens on that URL is reachable by sandbox_scene as well.
func TestSceneServicePageGetsTheBridge(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	entry, admin := freePort(t), freePort(t)
	serveOnPort(t, entry, echoHandler("entry"))
	serveOnPort(t, admin, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><head><title>admin</title></head><body>admin page</body></html>")
	}))
	req := claimRequest([]ServiceSpec{{Name: "web", Port: entry, Web: true}, {Name: "admin", Port: admin, Web: true}}, "")
	req.SceneHost = testBoxID + "-k3y4b5c6d7.box.example.com"
	api.json(http.MethodPost, "/claim", testBootToken, req, http.StatusOK)
	scene := httptest.NewServer(env.box.SceneHandler())
	defer scene.Close()
	hreq, _ := http.NewRequest(http.MethodGet, scene.URL+"/", nil)
	hreq.Host = testBoxID + "-k3y4b5c6d7-" + strconv.Itoa(admin) + ".box.example.com"
	resp, err := http.DefaultClient.Do(hreq)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(page), "admin page") || !strings.Contains(string(page), bridgePath+".js") {
		t.Fatalf("service page must be proxied with the bridge: %d %s", resp.StatusCode, page)
	}
	env.box.Shutdown("end")
}

// The product page's review toolbar loader (review.go): served by the scene URL itself, directly executable JS, and not cached (changes apply at once).
func TestSceneServesTheReviewLoader(t *testing.T) {
	env := newTestBox(t)
	scene := httptest.NewServer(env.box.SceneHandler())
	defer scene.Close()
	resp, err := http.Get(scene.URL + reviewPath)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/javascript") ||
		resp.Header.Get("Cache-Control") != "no-store" || !strings.Contains(string(body), "/review-capture.js") {
		t.Fatalf("review loader: %d %v %s", resp.StatusCode, resp.Header, body)
	}
	env.box.Shutdown("end")
}

// Someone using the box's URL counts as activity (idle resets); screen streaming, the takeover page and the bridge script under /_sbx/ do not (the app's thumbnails must not keep the box awake).
func TestSceneRequestsKeepTheBoxAwake(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	port := freePort(t)
	serveOnPort(t, port, echoHandler("box"))
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest([]ServiceSpec{{Name: "web", Port: port, Web: true}}, ""), http.StatusOK)
	scene := httptest.NewServer(env.box.SceneHandler())
	defer scene.Close()

	env.advance(10 * time.Minute)
	for _, path := range []string{"/_sbx/screen?t=nope", "/_sbx/screencast", "/_sbx/bridge.js", "/_sbx/review.js", "/_sbx/nope"} {
		resp, err := http.Get(scene.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if idle := env.box.Health().IdleSec; idle != 600 {
			t.Fatalf("%s must not count as activity: idleSec=%d", path, idle)
		}
	}
	if m := getJSON(t, scene.URL+"/page", ""); m["upstream"] != "box" {
		t.Fatalf("proxied: %v", m)
	}
	if idle := env.box.Health().IdleSec; idle != 0 {
		t.Fatalf("a proxied scene request must reset idle: idleSec=%d", idle)
	}
	env.box.Shutdown("end")
}

// sandbox_wire {service, web: true} (feature web-mark): marks a service in a running box as web, without mode and without changing routing;
// every marked service gets a reachable scene URL (the real SceneHandler), unmarking goes back to 404. The plain {service, mode} still works and does not clear web.
func TestWireMarksServicesWebWhileRunning(t *testing.T) {
	if !slices.Contains(Features, "web-mark") {
		t.Fatal("boxd must report feature web-mark, or control will not send web")
	}
	env := newTestBox(t)
	api := newAPI(t, env)
	entry, admin, docs, extra := freePort(t), freePort(t), freePort(t), freePort(t)
	serveOnPort(t, entry, echoHandler("entry"))
	serveOnPort(t, admin, echoHandler("admin"))
	serveOnPort(t, docs, echoHandler("docs"))
	serveOnPort(t, extra, echoHandler("extra"))
	req := claimRequest([]ServiceSpec{{Name: "web", Port: entry}, {Name: "admin", Port: admin}, {Name: "docs", Port: docs}}, "")
	req.SceneHost = testBoxID + "-k3y4b5c6d7.box.example.com"
	api.json(http.MethodPost, "/claim", testBootToken, req, http.StatusOK)
	scene := httptest.NewServer(env.box.SceneHandler())
	defer scene.Close()
	host := func(port int) string {
		return testBoxID + "-k3y4b5c6d7-" + strconv.Itoa(port) + ".box.example.com"
	}
	status := func(port int) int {
		hreq, _ := http.NewRequest(http.MethodGet, scene.URL+"/", nil)
		hreq.Host = host(port)
		resp, err := http.DefaultClient.Do(hreq)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	web := func(m map[string]any, name string) (bool, string) {
		for _, s := range m["wiring"].(map[string]any)["services"].([]any) {
			sv := s.(map[string]any)
			if sv["name"] == name {
				w, _ := sv["web"].(bool)
				return w, sv["mode"].(string)
			}
		}
		t.Fatalf("service %s missing from %v", name, m)
		return false, ""
	}
	if status(admin) != http.StatusNotFound || status(docs) != http.StatusNotFound {
		t.Fatal("services not marked web must not have a scene URL yet")
	}
	// only service and web: mark both services
	for _, name := range []string{"admin", "docs"} {
		m := api.json(http.MethodPost, "/wire", testBoxToken, map[string]any{"service": name, "web": true}, http.StatusOK)
		if w, mode := web(m, name); !w || mode != "box" {
			t.Fatalf("%s after web mark: web=%v mode=%s", name, w, mode)
		}
	}
	for port, name := range map[int]string{admin: "admin", docs: "docs", entry: "entry"} {
		if m := getJSON(t, scene.URL+"/", host(port)); m["upstream"] != name {
			t.Fatalf("scene URL for %s went to %v", name, m)
		}
	}
	// switching modes still works and web stays
	m := api.json(http.MethodPost, "/wire", testBoxToken, map[string]any{"service": "admin", "mode": "box"}, http.StatusOK)
	if w, _ := web(m, "admin"); !w {
		t.Fatal("switching mode must not clear web")
	}
	// unmark: 404; the first service is still the entry after unmarking
	api.json(http.MethodPost, "/wire", testBoxToken, map[string]any{"service": "docs", "web": false}, http.StatusOK)
	if status(docs) != http.StatusNotFound {
		t.Fatal("docs unmarked must lose its scene URL")
	}
	api.json(http.MethodPost, "/wire", testBoxToken, map[string]any{"service": "web", "web": false}, http.StatusOK)
	if m := getJSON(t, scene.URL+"/", host(entry)); m["upstream"] != "entry" {
		t.Fatalf("first service is the entry whatever web says: %v", m)
	}
	// together with mode: switch first, then mark
	m = api.json(http.MethodPost, "/wire", testBoxToken, map[string]any{"service": "docs", "mode": "box", "web": true}, http.StatusOK)
	if w, _ := web(m, "docs"); !w || status(docs) != http.StatusOK {
		t.Fatal("mode + web must mark docs")
	}
	// mark while adding a declaration
	m = api.json(http.MethodPost, "/wire", testBoxToken, map[string]any{"service": "extra", "port": extra, "web": true}, http.StatusOK)
	if w, _ := web(m, "extra"); !w {
		t.Fatalf("declare + web: %v", m)
	}
	if m := getJSON(t, scene.URL+"/", host(extra)); m["upstream"] != "extra" {
		t.Fatalf("scene URL for extra went to %v", m)
	}
	// an undeclared service is 404; web of a non-boolean JSON type is 400
	api.json(http.MethodPost, "/wire", testBoxToken, map[string]any{"service": "nope", "web": true}, http.StatusNotFound)
	api.json(http.MethodPost, "/wire", testBoxToken, map[string]any{"service": "admin", "web": "yes"}, http.StatusBadRequest)
	// giving nothing (no mode, no web) is still the original error
	if m := api.json(http.MethodPost, "/wire", testBoxToken, map[string]any{"service": "admin"}, http.StatusBadRequest); !strings.Contains(fmt.Sprint(m["error"]), "mode must be box or external") {
		t.Fatalf("no mode, no web: %v", m)
	}
	env.box.Shutdown("end")
}
