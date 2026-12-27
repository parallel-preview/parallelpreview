package boxes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// shot_params_test.go — how sandbox_shot parameters reach boxd: a width given alone must not be dropped, new parameters only
// go to a boxd that supports them, and the data boxd attaches (X-Sbx-Shot) comes back as-is.

// A width given alone is sent even without a height; fields not given are never sent, so an older boxd sees the same request as before.
func TestShotBodySendsEachSideOnItsOwn(t *testing.T) {
	b := shotBody(ShotRequest{Target: "url", URL: "http://x", Width: 1280, FullPage: true})
	if b["width"] != 1280 || b["fullPage"] != true {
		t.Fatalf("width-only body: %v", b)
	}
	if _, ok := b["height"]; ok {
		t.Fatalf("an unset height must not be sent: %v", b)
	}
	plain := shotBody(ShotRequest{Target: "screen"})
	if len(plain) != 2 || plain["target"] != "screen" {
		t.Fatalf("a plain screenshot sends only target and url: %v", plain)
	}
	tab := shotBody(ShotRequest{Target: "tab", Tab: "login", Port: 9222, Width: 390, Height: 844, DeviceScaleFactor: 3, Mobile: true, WaitFor: "#app", Reset: true})
	for k, want := range map[string]any{"tab": "login", "port": 9222, "width": 390, "height": 844, "deviceScaleFactor": 3.0, "mobile": true, "waitFor": "#app", "reset": true} {
		if tab[k] != want {
			t.Errorf("tab body %s = %v, want %v", k, tab[k], want)
		}
	}
}

// boxd's X-Sbx-Shot (base64 JSON) is decoded into Info; an older boxd without the header gives nil.
func TestBoxdShotWithReadsShotInfo(t *testing.T) {
	var got map[string]any
	info := `{"capturedAt":"2026-10-05T10:00:00.123Z","viewport":{"width":390,"height":844},"tab":{"title":"登入"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		if got["target"] == "tab" {
			w.Header().Set("X-Sbx-Shot", base64.StdEncoding.EncodeToString([]byte(info)))
		}
		w.Header().Set("X-Sbx-Window", "0,0,390,844")
		_, _ = w.Write([]byte("\x89PNG fake"))
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	c := NewBoxdClient(port, port)
	b := &Box{PrivateIP: "127.0.0.1"}

	r, err := c.ShotWith(context.Background(), b, "tok", ShotRequest{Target: "tab", Width: 390})
	if err != nil || string(r.PNG) != "\x89PNG fake" || r.Window != "0,0,390,844" {
		t.Fatalf("reply: %+v %v", r, err)
	}
	if r.Info["capturedAt"] != "2026-10-05T10:00:00.123Z" || r.Info["tab"].(map[string]any)["title"] != "登入" {
		t.Fatalf("info: %v", r.Info)
	}
	if r, _ := c.ShotWith(context.Background(), b, "tok", ShotRequest{Target: "screen"}); r.Info != nil {
		t.Fatalf("no header, no info: %v", r.Info)
	}
}

// waitFor, stableMs and target tab only go to a boxd that reported the matching feature: an older one silently ignores them and the agent would think it waited when it did not.
func TestShotParamsGatedOnBoxdFeatures(t *testing.T) {
	old := &Box{}
	for _, req := range []ShotRequest{
		{Target: "url", URL: "http://x", WaitFor: "#app"},
		{Target: "screen", StableMs: 500},
		{Target: "tab"},
		{Target: "url", URL: "http://x", Mobile: true},
	} {
		var ue *UserError
		if err := checkShotFeatures(old, req); !errors.As(err, &ue) || ue.Status != 409 || !strings.Contains(ue.Msg, "start a new box") {
			t.Errorf("%+v on an old boxd: %v", req, err)
		}
	}
	if err := checkShotFeatures(old, ShotRequest{Target: "url", URL: "http://x", Width: 390, FullPage: true}); err != nil {
		t.Errorf("what old boxd always did must still pass: %v", err)
	}
	cur := &Box{BoxdFeatures: []string{FeatureShotWait, FeatureShotTab}}
	if err := checkShotFeatures(cur, ShotRequest{Target: "tab", WaitFor: "#app", Mobile: true, DeviceScaleFactor: 3}); err != nil {
		t.Errorf("a current boxd takes them: %v", err)
	}
}

// With only one side given, the other gets the box screen's default size; with both or neither nothing changes (neither means boxd uses the screen).
func TestFillURLViewport(t *testing.T) {
	for _, tc := range []struct {
		orientation string
		in          ShotRequest
		w, h        int
	}{
		{"portrait", ShotRequest{Width: 1280}, 1280, 844},
		{"landscape", ShotRequest{Width: 390}, 390, 800},
		{"portrait", ShotRequest{Height: 2000}, 390, 2000},
		{"portrait", ShotRequest{}, 0, 0},
		{"portrait", ShotRequest{Width: 500, Height: 600}, 500, 600},
	} {
		req := tc.in
		fillURLViewport(&Box{Orientation: tc.orientation}, &req)
		if req.Width != tc.w || req.Height != tc.h {
			t.Errorf("%s %+v -> %dx%d, want %dx%d", tc.orientation, tc.in, req.Width, req.Height, tc.w, tc.h)
		}
	}
}

// Through Service: a box on an old image refuses waitFor; a box on a new image passes the parameters to boxd as-is, boxd's
// attached data returns in Shot.Info, and without capturedAt control fills in the time it received the image.
func TestServiceShotWithPassesParamsAndInfo(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-shot", PlanPro, 7101)
	spare := h.spare()
	h.boxd.mu.Lock()
	h.boxd.boxID, h.boxd.state, h.boxd.claim = spare.ID, "spare", nil
	h.boxd.mu.Unlock()
	h.heartbeat(spare.ID, "spare", "shottest", append(append([]string{}, newBoxdFeatures...), FeatureShotWait, FeatureShotTab))
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}

	stale := *b
	stale.BoxdFeatures = nil
	var ue *UserError
	if _, err := h.svc.ShotWith(ctx, &stale, ShotRequest{Target: "url", URL: "http://x", WaitFor: "#app"}); !errors.As(err, &ue) || ue.Status != 409 {
		t.Fatalf("an old image must refuse waitFor: %v", err)
	}

	shot, err := h.svc.ShotWith(ctx, b, ShotRequest{Target: "url", URL: "http://x", Width: 1280, FullPage: true, WaitFor: "js:window.ready"})
	if err != nil {
		t.Fatal(err)
	}
	if ts, _ := shot.Info["capturedAt"].(string); ts == "" {
		t.Fatalf("capturedAt must be filled in when boxd does not send it: %v", shot.Info)
	}
	h.boxd.mu.Lock()
	body := h.boxd.shotBodies[len(h.boxd.shotBodies)-1]
	h.boxd.shotInfo = `{"capturedAt":"2026-10-05T10:00:00.123Z","tab":{"url":"http://localhost:5173/board","emulated":true}}`
	h.boxd.mu.Unlock()
	_, wantH := orientationSize(b.Orientation)
	if body["width"] != 1280.0 || body["height"] != float64(wantH) || body["waitFor"] != "js:window.ready" {
		t.Fatalf("boxd body: %v", body)
	}

	shot, err = h.svc.ShotWith(ctx, b, ShotRequest{Target: "tab", Width: 390, Height: 844, Mobile: true, DeviceScaleFactor: 3})
	if err != nil {
		t.Fatal(err)
	}
	if shot.Info["capturedAt"] != "2026-10-05T10:00:00.123Z" || shot.Info["tab"].(map[string]any)["emulated"] != true {
		t.Fatalf("boxd's info must come back as it is: %v", shot.Info)
	}
	h.boxd.mu.Lock()
	body = h.boxd.shotBodies[len(h.boxd.shotBodies)-1]
	h.boxd.mu.Unlock()
	if body["target"] != "tab" || body["mobile"] != true || body["deviceScaleFactor"] != 3.0 {
		t.Fatalf("tab body: %v", body)
	}
}
