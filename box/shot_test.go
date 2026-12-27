package box

import (
	"bytes"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Giving only width (height is unused with fullPage anyway) must not replace both sides with the screen size: only the missing side is filled.
func TestURLViewportFillsOnlyTheMissingSide(t *testing.T) {
	sw, sh := screenDims()
	for _, tc := range []struct {
		req  URLShotRequest
		w, h int
	}{
		{URLShotRequest{Width: 1280}, 1280, sh},
		{URLShotRequest{Height: 2000}, sw, 2000},
		{URLShotRequest{}, sw, sh},
		{URLShotRequest{Width: 390, Height: 844}, 390, 844},
	} {
		m := urlViewport(tc.req)
		if m.Width != tc.w || m.Height != tc.h || m.DPR != 1 {
			t.Errorf("urlViewport(%+v) = %+v, want %dx%d at 1x", tc.req, m, tc.w, tc.h)
		}
	}
	if m := urlViewport(URLShotRequest{Width: 390, DeviceScaleFactor: 3, Mobile: true}); m.DPR != 3 || !m.Mobile {
		t.Errorf("phone emulation must pass through: %+v", m)
	}
}

// On a portrait screen a Chromium window is at least 500 wide: target=window captures the part on screen instead of failing.
func TestClipToScreen(t *testing.T) {
	sw, sh := screenDims()
	g, err := clipToScreen(WindowGeometry{X: 0, Y: 0, W: sw + 110, H: sh + 50})
	if err != nil || g != (WindowGeometry{X: 0, Y: 0, W: sw, H: sh}) {
		t.Fatalf("a window larger than the screen clips to the screen: %+v %v", g, err)
	}
	g, err = clipToScreen(WindowGeometry{X: 10, Y: 20, W: 100, H: 100})
	if err != nil || g != (WindowGeometry{X: 10, Y: 20, W: 100, H: 100}) {
		t.Fatalf("a window inside the screen stays as it is: %+v %v", g, err)
	}
	if _, err := clipToScreen(WindowGeometry{X: sw + 5, Y: 0, W: 100, H: 100}); err == nil {
		t.Fatal("a window entirely off the screen has nothing to capture")
	}
}

// A blinking text cursor (a few dozen pixels) does not count as the screen changing; a large block changing does.
func TestChangedPixelsIgnoresTheFourthByteAndStopsAtTheLimit(t *testing.T) {
	a := make([]byte, 4*1000)
	b := bytes.Clone(a)
	for i := 3; i < len(b); i += 4 {
		b[i] = 0xff // the 4th byte of bgr0 carries no meaning
	}
	if n := changedPixels(a, b, 10); n != 0 {
		t.Fatalf("padding bytes are not pixels: %d", n)
	}
	for i := 0; i < 20; i++ {
		b[i*4] = 1
	}
	if n := changedPixels(a, b, stableNoisePx); n != 20 {
		t.Fatalf("changed = %d, want 20", n)
	}
	for i := 0; i < 500; i++ {
		b[i*4+1] = 9
	}
	if n := changedPixels(a, b, stableNoisePx); n != stableNoisePx+1 {
		t.Fatalf("counting stops right past the limit: %d", n)
	}
}

func TestEncodeBGR0(t *testing.T) {
	raw := []byte{10, 20, 30, 0, 40, 50, 60, 0} // 2x1, bgr0
	out, err := encodeBGR0(raw, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	r, g, b, a := img.At(0, 0).RGBA()
	if r>>8 != 30 || g>>8 != 20 || b>>8 != 10 || a>>8 != 255 {
		t.Fatalf("pixel 0 = %d,%d,%d,%d, want 30,20,10,255", r>>8, g>>8, b>>8, a>>8)
	}
	if _, err := encodeBGR0(raw[:4], 2, 1); err == nil {
		t.Fatal("a short frame is an error")
	}
	if got := clampStableMs(5); got.Milliseconds() != stableMinMs {
		t.Fatalf("clamp low: %v", got)
	}
	if got := clampStableMs(60000); got.Milliseconds() != stableMaxMs {
		t.Fatalf("clamp high: %v", got)
	}
}

// waitFor: a value starting with js: is an expression; anything else is a CSS selector whose quotes are escaped, so it cannot inject JS.
func TestWaitConditionJS(t *testing.T) {
	js := waitConditionJS(`js:window.app && window.app.ready`)
	if !strings.Contains(js, "(window.app && window.app.ready\n)") || !strings.Contains(js, "Promise.race") {
		t.Fatalf("js condition: %s", js)
	}
	css := waitConditionJS(`button[aria-label="送出"]`)
	if !strings.Contains(css, `document.querySelector("button[aria-label=\"送出\"]")`) || !strings.Contains(css, "getBoundingClientRect") {
		t.Fatalf("css condition: %s", css)
	}
}

// Debug ports found in /proc: processes with --remote-debugging-port are candidates and the platform's own headless is
// skipped; main browser processes without the flag are counted (to suggest "restart with the flag"), and child
// processes such as renderers are not.
func TestDebugPortsFromProc(t *testing.T) {
	dir := t.TempDir()
	write := func(pid string, args ...string) {
		if err := os.MkdirAll(filepath.Join(dir, pid), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, pid, "cmdline"), []byte(strings.Join(args, "\x00")+"\x00"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("10", "/usr/lib/chromium/chromium", "--no-sandbox", "--remote-debugging-port=9223", "http://x")
	write("11", "/usr/lib/chromium/chromium", "--type=renderer", "--remote-debugging-port=9223")
	write("12", "/usr/lib/chromium/chromium", "--headless=new", "--user-data-dir=/tmp/"+shotProfileTag+"abc", "--remote-debugging-port=41000")
	write("13", "/usr/lib/chromium/chromium", "--user-data-dir=/tmp/"+chromiumWarmTag+"-1", "--remote-debugging-port=41001")
	write("14", "/opt/app/electron", "--remote-debugging-port=9333")
	write("15", "bash", "-c", "sleep 1")
	write("self")
	ports, browsers := debugPorts(dir)
	if len(ports) != 2 || ports[0] != 9223 || ports[1] != 9333 || browsers != 0 {
		t.Fatalf("ports = %v browsers = %d, want [9223 9333] 0", ports, browsers)
	}
	write("20", "/usr/lib/chromium/chromium", "--no-sandbox", "http://x")
	write("21", "/usr/lib/chromium/chromium", "--type=gpu-process")
	if _, browsers := debugPorts(dir); browsers != 1 {
		t.Fatalf("one browser without the flag, got %d", browsers)
	}
}

func TestPickPage(t *testing.T) {
	pages := []pageTarget{
		{ID: "A1", Title: "Board", URL: "http://localhost:5173/board"},
		{ID: "B2", Title: "Login", URL: "http://localhost:5173/login"},
	}
	for want, id := range map[string]string{"": "A1", "B2": "B2", "login": "B2", "board": "A1"} {
		p, err := pickPage(pages, want, "")
		if err != nil || p.ID != id {
			t.Errorf("pickPage(%q) = %s %v, want %s", want, p.ID, err, id)
		}
	}
	if p, _ := pickPage(pages, "", "B2"); p.ID != "B2" {
		t.Errorf("without tab, the held tab wins over the most recent one: %s", p.ID)
	}
	if _, err := pickPage(pages, "nothing", ""); err == nil || !strings.Contains(err.Error(), "A1") {
		t.Errorf("no match lists the open tabs: %v", err)
	}
}

// An unknown target lists all four kinds, so the agent learns that tab works too.
func TestShotRejectsAnUnknownTarget(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest([]ServiceSpec{{Name: "api", Port: freePort(t)}}, ""), http.StatusOK)
	r := api.json(http.MethodPost, "/shot", testBoxToken, map[string]any{"target": "page"}, http.StatusBadRequest)
	if msg, _ := r["error"].(string); !strings.Contains(msg, "screen, window, url or tab") {
		t.Fatalf("error: %v", r)
	}
}
