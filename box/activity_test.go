package box

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// "What is running now": background jobs and the top CPU processes, filling the gap the activity record cannot see.
func TestActivityListsRunningWork(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)

	res := api.json(http.MethodGet, "/activity", testBoxToken, nil, http.StatusOK)
	if _, ok := res["background"]; !ok {
		t.Fatalf("must have a background field: %v", res)
	}
	if _, ok := res["top"]; !ok {
		t.Fatalf("must have a top field: %v", res)
	}

	// Start a background job; it must appear in background
	started := api.json(http.MethodPost, "/exec", testBoxToken,
		map[string]any{"cmd": "sleep 30", "background": true}, http.StatusOK)
	bgID, _ := started["bgId"].(string)
	if bgID == "" {
		t.Fatalf("background job has no bgId: %v", started)
	}
	res = api.json(http.MethodGet, "/activity", testBoxToken, nil, http.StatusOK)
	list, _ := res["background"].([]any)
	found := false
	for _, item := range list {
		m, _ := item.(map[string]any)
		if m["bgId"] == bgID && m["cmd"] == "sleep 30" {
			found = true
		}
	}
	if !found {
		t.Fatalf("background job must be listed: %v", res["background"])
	}
}

// "What is happening now" comes from the box: running foreground commands carry the agent's note and leave the list when they finish.
func TestForegroundCarriesTheNoteWhileItRuns(t *testing.T) {
	pm, err := NewProcManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := pm.Foreground(); len(got) != 0 {
		t.Fatalf("should be empty before anything runs: %+v", got)
	}
	running := make(chan []ProcStatus, 1)
	go func() {
		for {
			if fg := pm.Foreground(); len(fg) > 0 {
				running <- fg
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	pm.Exec(context.Background(), ExecRequest{Cmd: "sleep 0.5", Note: "build the refund service", TimeoutSec: 5})
	fg := <-running
	if len(fg) != 1 || fg[0].Note != "build the refund service" || fg[0].Cmd != "sleep 0.5" || !fg[0].Running || fg[0].StartedAt == "" {
		t.Fatalf("must carry the note while running: %+v", fg)
	}
	if got := pm.Foreground(); len(got) != 0 {
		t.Fatalf("once finished it is no longer what is happening now: %+v", got)
	}
}

// Background jobs must keep the note too, so the app knows which step started that long-running process.
func TestBackgroundKeepsTheNote(t *testing.T) {
	pm, err := NewProcManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := pm.Start(ExecRequest{Cmd: "sleep 5", Note: "run the web app"})
	if err != nil {
		t.Fatal(err)
	}
	defer pm.Kill(res.BgID)
	st, ok := pm.Status(res.BgID, 0)
	if !ok || st.Note != "run the web app" {
		t.Fatalf("background job must carry the note: %+v", st)
	}
}

// Screen-change sampling is the platform itself watching: its capture commands must not appear in "what is running now", while the agent's own commands are still listed.
func TestPlatformCaptureCoversScreenWatch(t *testing.T) {
	platform := []string{
		"ffmpeg " + strings.Join(screenSampleArgs(WindowGeometry{W: defaultScreenW, H: defaultScreenH}), " "),
		"ffmpeg " + strings.Join(screenSampleArgs(WindowGeometry{X: 60, Y: 83, W: 338, H: 707}), " "),
		strings.Join(deviceScreen{platform: platformAndroid, serial: "emulator-5554"}.deviceSampleCmd(), " "),
		strings.Join(deviceScreen{platform: platformIOS, serial: "UDID"}.deviceSampleCmd(), " "),
		// psbx-ios execs ssh, so this is the line ps sees
		"ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o BatchMode=yes -o ControlMaster=auto -o ControlPath=/run/sbx/devices/d1.sock -o ControlPersist=120 -i /run/sbx/devices/d1.key admin@10.0.3.7 screenshotjpeg",
		"ffmpeg " + strings.Join(screencastArgs(1, 4), " "),
	}
	for _, cmd := range platform {
		if !platformCapture(cmd) {
			t.Errorf("the platform's own capture must be recognized: %s", cmd)
		}
	}
	agent := []string{
		"node server.js",
		"go test ./...",
		"ffmpeg -i demo.mp4 -c:v libx264 out.mp4",
		"psbx-ios screenshot", // a PNG screenshot the agent asked for is still listed
		"chromium --no-sandbox --app=http://localhost:3000",
	}
	for _, cmd := range agent {
		if platformCapture(cmd) {
			t.Errorf("the agent's command must not be hidden: %s", cmd)
		}
	}
}
