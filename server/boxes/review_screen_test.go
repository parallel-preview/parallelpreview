package boxes

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
)

// review_screen_test.go — when an agent hands over open: box, first check whether the box has a web version (review_screen.go).
// testdata/review_screen is real reviewScreenProbe output from a box running at the same time a Vite dev server (5173, the
// ledger desktop app's UI), another web page (8000) and a backend without a home page (3000, / returns a 404 HTML):
//   kiosk.txt        a kiosk browser: chromium --kiosk --remote-debugging-port=9222 http://localhost:5173/
//   kiosk_xterm.txt  the same kiosk Chromium plus an xterm window
//   playwright.txt   Playwright launchPersistentContext (headless: false) opening 5173: no CDP port, the command line only has about:blank
//   electron.txt     an Electron desktop app (package.json name ledger-desktop) whose window does loadURL 5173
//   xterm.txt        only an xterm window, with just the 3000 backend left in the box (no web page)

func readProbe(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/review_screen/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func probeBox(services ...ServiceSpec) *Box {
	return &Box{ID: "bx1", SceneKey: "k1", Services: services}
}

const probeDomain = "box.parallelsandbox.com"

func TestScreenProbeFindsTheWebVersion(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		port      int
		found     string
		why       string
	}{
		// The CDP tab URL
		{name: "kiosk", out: readProbe(t, "kiosk.txt"), port: 5173, found: "page", why: "only a web browser is on this box's screen, showing http://localhost:5173/"},
		// Other windows on screen: the browser's page is still the web version
		{name: "kiosk-and-xterm", out: readProbe(t, "kiosk_xterm.txt"), port: 5173, found: "page", why: "the app on this box's screen shows http://localhost:5173/"},
		// No CDP port: the page on the local port the browser is connected to (8000 is another page)
		{name: "playwright", out: readProbe(t, "playwright.txt"), port: 5173, found: "connection"},
		// An Electron-style app's UI comes from a dev server in the box: that is its web version
		{name: "electron", out: readProbe(t, "electron.txt"), port: 5173, found: "connection", why: "loads its page from port 5173"},
		// A native window, with one web page in the box (e.g. a Flutter Web or Capacitor web build)
		{name: "xterm-and-a-page", out: "listen\t4173\t200\ttext/html\n" + readProbe(t, "xterm.txt"), port: 4173, found: "html", why: "this box serves a web page on port 4173"},
		// Nothing on screen, one web page in the box
		{name: "nothing-on-screen", out: "listen\t5173\t200\ttext/html\nlistened\n", port: 5173, found: "html"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := parseScreenProbe(tc.out).verdict(probeBox(), probeDomain)
			if v.Kind != screenWeb || v.Port != tc.port || v.Found != tc.found || !strings.Contains(v.Why, tc.why) {
				t.Fatalf("a web version should switch the handover to web %d (%s): %+v", tc.port, tc.found, v)
			}
			if note := v.openChangedNote(); !strings.Contains(note, "open: web with port") || !strings.Contains(note, "webview") {
				t.Fatalf("the note to the agent should say it switched to web and the port: %s", note)
			}
		})
	}
}

func TestScreenProbeWithoutAWebVersionStaysOnTheBox(t *testing.T) {
	// A native app with no web page in the box (3000's / is a 404, not a page)
	if v := parseScreenProbe(readProbe(t, "xterm.txt")).verdict(probeBox(), probeDomain); v.Kind != screenNative {
		t.Fatalf("a native app without a web version keeps handing over the screen: %+v", v)
	}
	// A packaged Electron app (file://), no web page in the box
	electron := readProbe(t, "electron.txt")
	for _, cut := range []string{"listen\t5173\t200\ttext/html\n", "listen\t8000\t200\ttext/html\n", "est\t127.0.0.1:5173\n"} {
		electron = strings.ReplaceAll(electron, cut, "")
	}
	if v := parseScreenProbe(electron).verdict(probeBox(), probeDomain); v.Kind != screenNative {
		t.Fatalf("a desktop app with no web page in the box keeps handing over the screen: %+v", v)
	}
	// A window without WM_CLASS counts as an app
	if v := parseScreenProbe(readProbe(t, "xterm.txt")+"win\tWM_CLASS:  not found. \t4200\tsome app \n").verdict(probeBox(), probeDomain); v.Kind != screenNative {
		t.Fatalf("a window without WM_CLASS counts as an app: %+v", v)
	}
	// No window and no web page: leave it to boxd's screen check
	if v := parseScreenProbe("listen\t3000\t404\ttext/html\nlistened\n").verdict(probeBox(), probeDomain); v.Kind != screenNothing {
		t.Fatalf("nothing found should give no verdict: %+v", v)
	}
	// The browser's front tab is an outside site: possibly an account signed in only in the box's browser; the box's dev server is unrelated
	remote := strings.ReplaceAll(readProbe(t, "kiosk.txt"), "http://localhost:5173/", "https://www.threads.com/")
	if v := parseScreenProbe(remote).verdict(probeBox(), probeDomain); v.Kind != screenNative || v.Page != "https://www.threads.com/" {
		t.Fatalf("a browser on an outside site keeps handing over the screen: %+v", v)
	}
	// The thing to try is a browser extension: only the box's browser has it
	ext := strings.ReplaceAll(readProbe(t, "kiosk.txt"), "--kiosk", "--kiosk --load-extension=/work/ext")
	if v := parseScreenProbe(ext).verdict(probeBox(), probeDomain); v.Kind != screenNative {
		t.Fatalf("a browser with an extension keeps handing over the screen: %+v", v)
	}
}

func TestScreenProbePageAddresses(t *testing.T) {
	kiosk := readProbe(t, "kiosk.txt")
	b := probeBox(ServiceSpec{Name: "web", Port: 5173, Web: true}, ServiceSpec{Name: "api.internal", Port: 80, TargetPort: 8080}, ServiceSpec{Name: "web-4173", Port: 4173, Web: true})
	listening := "listen\t4173\t200\ttext/html\nlisten\t8080\t200\ttext/html\n"
	for _, tc := range []struct {
		page string
		port int
	}{
		{"http://127.0.0.1:5173/", 5173},
		{"http://172.17.0.1:5173/", 5173},
		{"http://web:5173/orders", 5173},
		{"http://api.internal/", 8080},
		{"https://bx1-k1.box.parallelsandbox.com/", 5173},
		{"https://bx1-k1-4173.box.parallelsandbox.com/", 4173},
	} {
		out := listening + strings.ReplaceAll(kiosk, "http://localhost:5173/", tc.page)
		v := parseScreenProbe(out).verdict(b, probeDomain)
		if v.Kind != screenWeb || v.Port != tc.port || v.Page != tc.page {
			t.Errorf("%s is the box page on %d: %+v", tc.page, tc.port, v)
		}
	}
}

// On a self-hosted server box pages are under localhost too, on the server's port: that is the box's page, not a port in it.
func TestScreenProbeOwnPageUnderLocalhost(t *testing.T) {
	b := probeBox(ServiceSpec{Name: "web", Port: 5173, Web: true})
	for page, want := range map[string]int{"http://bx1-k1.localhost:8080/": 5173, "http://bx1-k1-4173.localhost:8080/": 4173, "http://app.localhost:8080/": 8080} {
		u, _ := url.Parse(page)
		if port, ok := (screenProbe{}).pagePort(b, "localhost", u); !ok || port != want {
			t.Errorf("%s: %d %v, want %d", page, port, ok, want)
		}
	}
}

func TestScreenProbeRefusesWhenItCannotTellWhichPage(t *testing.T) {
	kiosk := readProbe(t, "kiosk.txt")
	// The page's server has stopped
	gone := strings.ReplaceAll(kiosk, "listen\t5173\t200\ttext/html\n", "")
	if v := parseScreenProbe(gone).verdict(probeBox(), probeDomain); v.Kind != screenWebNoPort || !strings.Contains(v.Msg, "nothing in this box listens on port 5173") {
		t.Fatalf("a stopped page server should be refused with a clear message: %+v", v)
	}
	// With the listen lines truncated we cannot tell which ports listen, so still hand over web
	cut := strings.ReplaceAll(gone, "listened\n", "")
	if v := parseScreenProbe(cut).verdict(probeBox(), probeDomain); v.Kind != screenWeb || v.Port != 5173 {
		t.Fatalf("when unsure whether it listens, hand over by the URL: %+v", v)
	}
	// The browser shows a local file
	file := strings.ReplaceAll(kiosk, "http://localhost:5173/", "file:///work/site/index.html")
	if v := parseScreenProbe(file).verdict(probeBox(), probeDomain); v.Kind != screenWebNoPort || !strings.Contains(v.Msg, "http.server") {
		t.Fatalf("a local file should tell the agent to start a server and hand over web: %+v", v)
	}
	// Cannot see which port the screen comes from, and the box has two pages to choose from
	for _, name := range []string{"playwright.txt", "electron.txt"} {
		blind := strings.ReplaceAll(readProbe(t, name), "est\t127.0.0.1:5173\n", "")
		v := parseScreenProbe(blind).verdict(probeBox(), probeDomain)
		if v.Kind != screenWebNoPort || !strings.Contains(v.Msg, "ports 5173, 8000") {
			t.Fatalf("%s: an ambiguous page should be refused with the candidates listed: %+v", name, v)
		}
		// The one declared as a web service is it
		if v := parseScreenProbe(blind).verdict(probeBox(ServiceSpec{Name: "web", Port: 8000, Web: true}), probeDomain); v.Kind != screenWeb || v.Port != 8000 {
			t.Fatalf("%s: with exactly one candidate declared web, hand that one over: %+v", name, v)
		}
	}
	// Only a browser, and no web page at all in the box
	none := readProbe(t, "playwright.txt")
	for _, cut := range []string{"listen\t5173\t200\ttext/html\n", "listen\t8000\t200\ttext/html\n", "est\t127.0.0.1:5173\n"} {
		none = strings.ReplaceAll(none, cut, "")
	}
	if v := parseScreenProbe(none).verdict(probeBox(), probeDomain); v.Kind != screenWebNoPort || !strings.Contains(v.Msg, "Start the page's server") {
		t.Fatalf("a browser with no web page should tell the agent to start a server and hand over web: %+v", v)
	}
}

// reviewProbeBox opens a box on the fake boxd whose pre-review screen probe returns out.
func reviewProbeBox(t *testing.T, h *harness, tenant Principal, services []ServiceSpec, out string) *Box {
	t.Helper()
	b := h.readyBox(tenant, services,
		[]string{FeatureTargetPort, FeatureAddrPerName, FeatureScenePorts, FeatureTakeOver, FeatureWebMark, FeatureExecReadOnly})
	h.boxd.mu.Lock()
	h.boxd.screenInUse = true
	h.boxd.execResult = func(req ExecRequest) *ExecResult {
		if req.Cmd == reviewScreenProbe {
			return &ExecResult{Stdout: out}
		}
		return nil
	}
	h.boxd.mu.Unlock()
	return b
}

// End to end: the agent hands over open: box and the screen only has a kiosk Chromium on 5173.
// The review switches to web: the card opens the 5173 URL, the shot is of the URL, the list does not show a screen, and the Review returned to the agent explains it.
func TestReviewOfBoxWithOnlyABrowserOnABoxPageHandsOverTheWebPage(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "rv-browser-box", PlanPro, 8831)
	b := reviewProbeBox(t, h, tenant, []ServiceSpec{{Name: "web", Port: 5173, Web: true}}, readProbe(t, "kiosk.txt"))
	r, err := h.svc.RequestReview(ctx, b, "打開側欄點 AI 盯梢，按取消盯梢：那一列消失", reviewBox)
	if err != nil || r.Screen {
		t.Fatalf("only a browser showing a box page should switch to handing over the page: %+v %v", r, err)
	}
	wantURL := h.svc.SceneURL(b)
	if r.URL != wantURL || h.svc.ReviewURL(b, r) != wantURL {
		t.Fatalf("the review should open the 5173 URL: %s, want %s", r.URL, wantURL)
	}
	if !strings.Contains(r.OpenNote, "http://localhost:5173/") || !strings.Contains(r.OpenNote, "open: web with port 5173") {
		t.Fatalf("the note to the agent should say what changed: %q", r.OpenNote)
	}
	h.boxd.mu.Lock()
	targets := append([]string(nil), h.boxd.shotTargets...)
	var probe *ExecRequest
	for i := range h.boxd.execs {
		if h.boxd.execs[i].Cmd == reviewScreenProbe {
			probe = &h.boxd.execs[i]
		}
	}
	h.boxd.mu.Unlock()
	if len(targets) != 1 || targets[0] != "url" {
		t.Fatalf("a web review shot should capture the URL: %v", targets)
	}
	if probe == nil || !probe.ReadOnly || probe.Capture || probe.Note != "" {
		t.Fatalf("the screen probe is a read-only control command, not recorded and not an agent step: %+v", probe)
	}
	code, body := h.call(h.rest, "GET", "/v1/boxes", key, nil, nil)
	if code != 200 || strings.Contains(body, `"screen":true`) || !strings.Contains(body, `"url":"`+wantURL+`"`) {
		t.Fatalf("the list should tell the app this review opens a web page: %d %s", code, body)
	}
	events, err := h.store.ListBoxEvents(ctx, b.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Kind == EventExec {
			t.Fatalf("the screen probe should not appear on the box timeline: %+v", e)
		}
	}
}

// An Electron desktop app's UI comes from Vite in the box (5173), with another page on 8000: open: box switches to 5173, and the undeclared port is declared in the same step.
func TestReviewOfBoxWithAnElectronAppHandsOverItsWebVersion(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "rv-electron-box", PlanPro, 8836)
	b := reviewProbeBox(t, h, tenant, []ServiceSpec{{Name: "api", Port: 3000}}, readProbe(t, "electron.txt"))
	r, err := h.svc.RequestReview(ctx, b, "記帳桌面版可以新增一筆了", reviewBox)
	if err != nil || r.Screen {
		t.Fatalf("a desktop app with a web version should switch to handing over the page: %+v %v", r, err)
	}
	if want := h.svc.serviceURL(b, 5173); r.URL != want {
		t.Fatalf("the review should open the 5173 URL: %s, want %s", r.URL, want)
	}
	if web, sv := h.serviceWeb(ctx, b.ID, "web-5173"); !web || sv.Target() != 5173 {
		t.Fatalf("5173 should be declared web: %+v", sv)
	}
	if !strings.Contains(r.OpenNote, "loads its page from port 5173") {
		t.Fatalf("the note to the agent should say where the web version comes from: %q", r.OpenNote)
	}
}

// A native desktop app with no web page in the box: hand over the screen as the agent asked.
func TestReviewOfBoxWithANativeAppStaysOnTheScreen(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "rv-native-box", PlanPro, 8832)
	b := reviewProbeBox(t, h, tenant, []ServiceSpec{{Name: "api", Port: 3000}}, readProbe(t, "xterm.txt"))
	r, err := h.svc.RequestReview(ctx, b, "記帳 App 可以新增一筆了", reviewBox)
	if err != nil || !r.Screen || r.URL != "" || r.OpenNote != "" {
		t.Fatalf("a native app without a web version keeps handing over the screen: %+v %v", r, err)
	}
}

// A phone is attached: the box's screen is the phone, so no probe and no change.
func TestReviewOfBoxWithAPhoneDoesNotProbeTheScreen(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "rv-phone-box", PlanPro, 8833)
	b := reviewProbeBox(t, h, tenant, []ServiceSpec{{Name: "web", Port: 5173, Web: true}}, readProbe(t, "kiosk.txt"))
	attachReviewTestPhone(t, h, tenant, b)
	r, err := h.svc.RequestReview(ctx, b, "番茄鐘可以倒數了", reviewBox)
	if err != nil || !r.Screen {
		t.Fatalf("with a phone attached, open: box opens the phone: %+v %v", r, err)
	}
	h.boxd.mu.Lock()
	defer h.boxd.mu.Unlock()
	for _, req := range h.boxd.execs {
		if req.Cmd == reviewScreenProbe {
			t.Fatal("no screen probe needed with a phone attached")
		}
	}
}

// A web version but no port to hand over: refused, not queued for review, and not handed over as box either.
func TestReviewOfBoxWithAWebVersionButNoPortIsRefused(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "rv-browser-noport", PlanPro, 8834)
	gone := strings.ReplaceAll(readProbe(t, "kiosk.txt"), "listen\t5173\t200\ttext/html\n", "")
	b := reviewProbeBox(t, h, tenant, nil, gone)
	_, err := h.svc.RequestReview(ctx, b, "網頁可以試了", reviewBox)
	var ue *UserError
	if !errors.As(err, &ue) || ue.Status != 409 || !strings.Contains(ue.Msg, "open: web and port 5173") {
		t.Fatalf("should be refused, telling the agent to hand over web: %v", err)
	}
	if list, err := h.store.ListWaitingReviews(ctx, tenant.TenantID); err != nil || len(list) != 0 {
		t.Fatalf("a refused review must not be queued for review: %+v %v", list, err)
	}
}

// If the screen cannot be probed (boxd error), hand over the screen as the agent asked: better slow than unable to hand over.
func TestReviewOfBoxWhenTheProbeFailsKeepsTheScreen(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "rv-probe-fail", PlanPro, 8835)
	b := h.readyBox(tenant, nil,
		[]string{FeatureTargetPort, FeatureAddrPerName, FeatureScenePorts, FeatureTakeOver, FeatureWebMark})
	h.boxd.mu.Lock()
	h.boxd.screenInUse = true
	h.boxd.execResult = func(req ExecRequest) *ExecResult {
		if req.Cmd == reviewScreenProbe {
			return &ExecResult{TimedOut: true, ExitCode: -1}
		}
		return nil
	}
	h.boxd.mu.Unlock()
	r, err := h.svc.RequestReview(ctx, b, "桌面 App 可以試了", reviewBox)
	if err != nil || !r.Screen {
		t.Fatalf("when the screen cannot be probed, hand over the screen as the agent asked: %+v %v", r, err)
	}
}
