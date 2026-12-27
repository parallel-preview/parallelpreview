package boxes

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// review_test.go — the contract of an agent handing over for review (sandbox_review), kept well apart from takeover:
// a takeover changes the box's state; a review's foreground wait only waits for this round of feedback and does
// not change the box's state.

// The agent picks the review entry: web carries the port the product page is on, box is this box's screen.
var (
	reviewWeb5173 = ReviewEntry{Open: ReviewOpenWeb, Port: 5173}
	reviewBox     = ReviewEntry{Open: ReviewOpenBox}
)

func TestReviewNeedsSomethingToOpen(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "rv-nw", "free", 8801)

	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "api", Port: 3000}}})
	if err != nil {
		t.Fatal(err)
	}
	// Handing over the box's screen with nothing on it and no phone attached: the person would see nothing, so refuse.
	if _, err := h.svc.RequestReview(ctx, b, "有東西可以看了", reviewBox); !errors.Is(err, ErrNothingToReview) {
		t.Fatalf("handing over an empty box screen must be refused, got %v", err)
	}
	for _, entry := range []ReviewEntry{{}, {Open: "screen"}, {Open: ReviewOpenWeb}, {Open: ReviewOpenBox, Port: 5173}} {
		if _, err := h.svc.RequestReview(ctx, b, "有東西可以看了", entry); err == nil {
			t.Fatalf("an incomplete entry must be refused: %+v", entry)
		}
	}
	if list, err := h.store.ListWaitingReviews(ctx, tenant.TenantID); err != nil || len(list) != 0 {
		t.Fatalf("nothing to show must not be queued for review: %+v %v", list, err)
	}
	h.boxd.mu.Lock()
	targets := append([]string(nil), h.boxd.shotTargets...)
	h.boxd.mu.Unlock()
	if len(targets) != 0 {
		t.Fatalf("nothing to show must not take a review picture: %v", targets)
	}
}

// Desktop app: the window is on the box's screen, the agent hands over box, and the person tries it on the box's screen.
func TestReviewOfADesktopAppOpensTheBoxScreen(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "rv-screen", "free", 8805)

	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	h.boxd.screenInUse = true
	h.boxd.mu.Unlock()

	r, err := h.svc.RequestReview(ctx, b, "記帳 App 可以新增一筆了，按右上角的＋試試", reviewBox)
	if err != nil || !r.Screen || r.URL != "" {
		t.Fatalf("handing over box opens the screen: %+v %v", r, err)
	}
	h.boxd.mu.Lock()
	targets := append([]string(nil), h.boxd.shotTargets...)
	h.boxd.mu.Unlock()
	if len(targets) == 0 || targets[len(targets)-1] != "screen" {
		t.Fatalf("the card picture is of the screen, not a web page: %v", targets)
	}
	// Creating the card does not switch the box to takeover; MCP's default wait only blocks that review call.
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "true"}); err != nil {
		t.Fatalf("the agent can still run things after handing over: %v", err)
	}
	code, body := h.call(h.rest, "GET", "/v1/boxes", key, nil, nil)
	if code != 200 || !strings.Contains(body, `"screen":true`) {
		t.Fatalf("the list tells the app to try this one on the box's screen: %d %s", code, body)
	}
	if !strings.Contains(body, `"url":"`+h.svc.ReviewAccessURL(b, r)+`"`) {
		t.Fatalf("the review link opens the share screen directly without signing in: %s", body)
	}
}

func attachReviewTestPhone(t *testing.T, h *harness, tenant Principal, b *Box) {
	t.Helper()
	ctx := context.Background()
	hostID := "dh-rv-" + b.ID
	if err := h.store.InsertDeviceHost(ctx, hostID, DeviceHostMetal); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.ExecContext(ctx, `INSERT INTO devices (id, tenant_id, box_id, host_id, platform, os_version, model, ssh_public_key, status, ready_at)
		VALUES ($1, $2, $3, $4, 'android', '15', 'pixel', '', 'ready', now())`, "dev-rv-"+b.ID, tenant.TenantID, b.ID, hostID); err != nil {
		t.Fatal(err)
	}
}

// Phone app: with a phone attached, box can be handed over even with no window on screen; the backend's web mark is unaffected.
func TestReviewWithAPhoneAttachedOpensThePhone(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "rv-phone", PlanPro, 8806)

	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "api", Port: 3000, Web: false}}})
	if err != nil {
		t.Fatal(err)
	}
	attachReviewTestPhone(t, h, tenant, b)
	r, err := h.svc.RequestReview(ctx, b, "番茄鐘可以倒數了，按開始試試", reviewBox)
	if err != nil || !r.Screen {
		t.Fatalf("handing over box with a phone attached opens the phone: %+v %v", r, err)
	}
	h.boxd.mu.Lock()
	targets := append([]string(nil), h.boxd.shotTargets...)
	h.boxd.mu.Unlock()
	if len(targets) != 1 || targets[0] != "screen" {
		t.Fatalf("a phone review picture is of the phone screen: %v", targets)
	}
	if web, _ := h.serviceWeb(ctx, b.ID, "api"); web {
		t.Fatal("a native app's backend should stay web:false")
	}
}

// A web review picture waits for the product to render: at load a single-page app is usually still on its splash
// screen, and the card would show a white page with a logo. A box-screen picture captures the screen as it is, with no wait.
func TestReviewShotOfAWebPageWaitsForItToRender(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "rv-shot-wait", PlanPro, 18817)

	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.RequestReview(ctx, b, "訂單頁可以用了，按新增訂單試試", reviewWeb5173); err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	bodies := append([]map[string]any(nil), h.boxd.shotBodies...)
	h.boxd.mu.Unlock()
	var shots []map[string]any
	for _, body := range bodies {
		if body["target"] == "url" {
			shots = append(shots, body)
		}
	}
	if len(shots) != 1 || shots[0]["waitFor"] != reviewShotWaitFor {
		t.Fatalf("a web review picture carries the wait-for-render condition: %+v", shots)
	}
	if !strings.HasPrefix(reviewShotWaitFor, "js:") {
		t.Fatalf("boxd only treats values starting with js: as an expression: %q", reviewShotWaitFor[:20])
	}

	h.boxd.mu.Lock()
	h.boxd.screenInUse = true
	h.boxd.shotBodies = nil
	h.boxd.mu.Unlock()
	attachReviewTestPhone(t, h, tenant, b)
	if _, err := h.svc.RequestReview(ctx, b, "手機版也可以用了", reviewBox); err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	bodies = append([]map[string]any(nil), h.boxd.shotBodies...)
	h.boxd.mu.Unlock()
	if len(bodies) == 0 || bodies[len(bodies)-1]["target"] != "screen" || bodies[len(bodies)-1]["waitFor"] != nil {
		t.Fatalf("the box screen is captured as is, without a condition: %+v", bodies)
	}
}

// Handing over web opens the port the agent gave, regardless of a browser on screen or a phone attached.
func TestReviewOfWebOpensTheGivenPort(t *testing.T) {
	for _, tc := range []struct {
		name   string
		screen bool
		phone  bool
	}{
		{name: "chromium", screen: true},
		{name: "phone", phone: true},
		{name: "chromium-and-phone", screen: true, phone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			tenant, key := seedTenant(t, h.pool, "rv-web-"+tc.name, PlanPro, 8816)
			b := h.readyBox(tenant, []ServiceSpec{{Name: "web", Port: 5173, Web: true}, {Name: "api", Port: 3000}},
				[]string{FeatureTargetPort, FeatureAddrPerName, FeatureScenePorts, FeatureTakeOver, FeatureWebMark})
			h.boxd.mu.Lock()
			h.boxd.screenInUse = tc.screen
			h.boxd.mu.Unlock()
			if tc.phone {
				attachReviewTestPhone(t, h, tenant, b)
			}
			r, err := h.svc.RequestReview(ctx, b, "網頁的結帳流程已可試用", reviewWeb5173)
			if err != nil || r.Screen {
				t.Fatalf("handing over web opens the web page: %+v %v", r, err)
			}
			wantURL := h.svc.SceneURL(b)
			if r.URL != wantURL || h.svc.ReviewURL(b, r) != wantURL {
				t.Fatalf("the review should link to the URL for 5173: %s, want %s", h.svc.ReviewURL(b, r), wantURL)
			}
			h.boxd.mu.Lock()
			targets := append([]string(nil), h.boxd.shotTargets...)
			h.boxd.mu.Unlock()
			if len(targets) != 1 || targets[0] != "url" {
				t.Fatalf("a web review picture is of the service URL: %v", targets)
			}
			code, body := h.call(h.rest, "GET", "/v1/boxes", key, nil, nil)
			if code != 200 || strings.Contains(body, `"screen":true`) || !strings.Contains(body, `"url":"`+wantURL+`"`) {
				t.Fatalf("the list must offer the web page: %d %s", code, body)
			}
		})
	}
}

// A desktop app whose screen comes from a dev server: with the app open on screen, the agent can still hand over
// web with the dev server's port; that port was not marked web, so the review marks it and the person gets its URL.
func TestReviewOfADesktopAppCanHandOverItsDevServer(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "rv-desktop-web", PlanPro, 8817)
	b := h.readyBox(tenant, []ServiceSpec{{Name: "api", Port: 3000}, {Name: "renderer", Port: 5173, Web: false}},
		[]string{FeatureTargetPort, FeatureAddrPerName, FeatureScenePorts, FeatureTakeOver, FeatureWebMark})
	h.boxd.mu.Lock()
	h.boxd.screenInUse = true
	h.boxd.mu.Unlock()
	r, err := h.svc.RequestReview(ctx, b, "桌面記帳 App 的畫面可以在瀏覽器試了", reviewWeb5173)
	if err != nil || r.Screen {
		t.Fatalf("with an app on screen, web is still handed over as the agent asked: %+v %v", r, err)
	}
	if web, _ := h.serviceWeb(ctx, b.ID, "renderer"); !web {
		t.Fatal("the review marks the service on 5173 as web")
	}
	if want := h.svc.serviceURL(b, 5173); r.URL != want || h.svc.ReviewURL(b, r) != want {
		t.Fatalf("the review should link to renderer's URL: %s, want %s", r.URL, want)
	}
	if body, _ := h.lastWire(); body["service"] != "renderer" || body["web"] != true {
		t.Fatalf("the mark is sent to boxd so the URL opens: %v", body)
	}
}

// The web port was never declared: the review declares it as web-<port> and marks it, so there is a URL in one step.
func TestReviewOfAnUndeclaredPortDeclaresIt(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "rv-undeclared", PlanPro, 8818)
	b := h.readyBox(tenant, []ServiceSpec{{Name: "api", Port: 3000}},
		[]string{FeatureTargetPort, FeatureAddrPerName, FeatureScenePorts, FeatureTakeOver, FeatureWebMark})
	r, err := h.svc.RequestReview(ctx, b, "分享面板已修好，按複製連結試試", reviewWeb5173)
	if err != nil || r.Screen {
		t.Fatalf("an undeclared port can still be handed over: %+v %v", r, err)
	}
	web, sv := h.serviceWeb(ctx, b.ID, "web-5173")
	if !web || sv.Target() != 5173 {
		t.Fatalf("it is declared as web-5173 and marked web: %+v", sv)
	}
	if want := h.svc.serviceURL(b, 5173); r.URL != want {
		t.Fatalf("the review should link to the URL for 5173: %s, want %s", r.URL, want)
	}
	if body, _ := h.lastWire(); body["service"] != "web-5173" || body["port"] != float64(5173) || body["web"] != true {
		t.Fatalf("the declaration sends port and web to boxd: %v", body)
	}
}

// Web reviews waiting since before migration 074 have no stored URL: at startup it is filled in the old way;
// screen reviews and boxes without a web service are left alone.
func TestBackfillReviewURLsFillsOldWebReviews(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "rv-backfill", PlanPro, 8820)
	web := h.readyBox(tenant, []ServiceSpec{{Name: "web", Port: 5173, Web: true}},
		[]string{FeatureTargetPort, FeatureAddrPerName, FeatureScenePorts, FeatureTakeOver, FeatureWebMark})
	bare := h.readyBox(tenant, []ServiceSpec{{Name: "api", Port: 3000}},
		[]string{FeatureTargetPort, FeatureAddrPerName, FeatureScenePorts, FeatureTakeOver, FeatureWebMark})
	screen := h.readyBox(tenant, []ServiceSpec{{Name: "web", Port: 5173, Web: true}},
		[]string{FeatureTargetPort, FeatureAddrPerName, FeatureScenePorts, FeatureTakeOver, FeatureWebMark})
	for _, r := range []*Review{
		{ID: "old-web", BoxID: web.ID, TenantID: web.TenantID, What: "舊的網頁交件"},
		{ID: "old-bare", BoxID: bare.ID, TenantID: bare.TenantID, What: "箱子已經沒有網頁"},
		{ID: "old-screen", BoxID: screen.ID, TenantID: screen.TenantID, What: "畫面交件", Screen: true},
	} {
		if _, err := h.store.InsertReview(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	n, err := h.svc.BackfillReviewURLs(ctx)
	if err != nil || n != 1 {
		t.Fatalf("only one can be filled in: %d %v", n, err)
	}
	if r, _ := h.store.GetReview(ctx, web.TenantID, web.ID, "old-web"); r == nil || r.URL != h.svc.SceneURL(web) {
		t.Fatalf("an old web review gets the first web service's URL: %+v", r)
	}
	for _, c := range []struct{ box, id string }{{bare.ID, "old-bare"}, {screen.ID, "old-screen"}} {
		if r, _ := h.store.GetReview(ctx, tenant.TenantID, c.box, c.id); r == nil || r.URL != "" {
			t.Fatalf("%s must not get a URL: %+v", c.id, r)
		}
	}
	if n, err := h.svc.BackfillReviewURLs(ctx); err != nil || n != 0 {
		t.Fatalf("a second run after the backfill does nothing: %d %v", n, err)
	}
}

func TestReviewGoesToTheListAndDoesNotTakeTheBox(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "rv-ok", "free", 8802)

	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
	if err != nil {
		t.Fatal(err)
	}
	before, _ := h.store.Get(ctx, b.ID)

	r, err := h.svc.RequestReview(ctx, b, "結帳流程會記住地址了，加一樣東西到購物車走一次看看", reviewWeb5173)
	if err != nil || r.Status != ReviewWaiting {
		t.Fatalf("review: %+v %v", r, err)
	}

	// A takeover changes the box's state and hands over input; a review waiting for feedback keeps the box's state and input.
	after, _ := h.store.Get(ctx, b.ID)
	if after.Status != before.Status {
		t.Fatalf("a review must not change the box state: %s → %s", before.Status, after.Status)
	}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "true"}); err != nil {
		t.Fatalf("the agent can still run things after handing over: %v", err)
	}

	// The list shows the agent's text and the product URL to open (not the box's takeover page).
	code, body := h.call(h.rest, "GET", "/v1/boxes", key, nil, nil)
	if code != 200 || !strings.Contains(body, "結帳流程會記住地址了") {
		t.Fatalf("the list carries the agent's description: %d %s", code, body)
	}
	if !strings.Contains(body, `"url":"https://`+b.ID+`-`+b.SceneKey) {
		t.Fatalf("the review opens the product's own URL: %s", body)
	}
}

// Queuing a review pushes a notification to the person (OnReviewRequested); another version pushes again, for the latest version.
func TestReviewIsPushedEveryTimeAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "rv-push", "free", 8806)

	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var pushed []*Review
	h.svc.onReviewRequested = func(_ context.Context, pb *Box, r *Review) {
		mu.Lock()
		defer mu.Unlock()
		if pb.ID != b.ID || pb.TenantID != tenant.TenantID {
			t.Errorf("the push carries the reviewed box: %+v", pb)
		}
		pushed = append(pushed, r)
	}
	waitPushed := func(n int) []*Review {
		deadline := time.Now().Add(3 * time.Second)
		for {
			mu.Lock()
			got := append([]*Review(nil), pushed...)
			mu.Unlock()
			if len(got) >= n || time.Now().After(deadline) {
				return got
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	if _, err := h.svc.RequestReview(ctx, b, "", reviewWeb5173); err == nil {
		t.Fatal("a review without a description must be refused")
	}
	first, err := h.svc.RequestReview(ctx, b, "第一版", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	if got := waitPushed(1); len(got) != 1 || got[0].ID != first.ID || got[0].What != "第一版" || got[0].Status != ReviewWaiting {
		t.Fatalf("a review pushes once, and only for reviews actually queued: %+v", got)
	}
	second, err := h.svc.RequestReview(ctx, b, "第二版", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	if got := waitPushed(2); len(got) != 2 || got[1].ID != second.ID || got[1].What != "第二版" {
		t.Fatalf("another version pushes again for the latest one: %+v", got)
	}
}

func TestReviewAgainReplacesTheOldCard(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "rv-again", "free", 8803)

	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
	if err != nil {
		t.Fatal(err)
	}
	first, err := h.svc.RequestReview(ctx, b, "第一版", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	second, err := h.svc.RequestReview(ctx, b, "第二版，修好了上一版的捲動", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	if second.ID == first.ID {
		t.Fatal("handing over again creates a new review")
	}
	list, err := h.store.ListWaitingReviews(ctx, tenant.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != second.ID {
		t.Fatalf("one box has only one card, for the latest version: %+v", list)
	}
}

func TestReviewLeavesTheListWhenDoneOrWhenTheBoxStops(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "rv-close", "free", 8804)

	newBox := func() *Box {
		h.spare()
		b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.svc.RequestReview(ctx, b, "看一下", reviewWeb5173); err != nil {
			t.Fatal(err)
		}
		return b
	}

	done := newBox()
	if _, err := h.svc.FinishReview(ctx, done, "", nil); err != nil {
		t.Fatalf("finish review: %v", err)
	}
	if list, _ := h.store.ListWaitingReviews(ctx, tenant.TenantID); len(list) != 0 {
		t.Fatalf("a finished review leaves the queue: %+v", list)
	}

	// With the machine gone, a "go try it" card in the list would be a lie.
	stopped := newBox()
	if err := h.svc.Stop(ctx, stopped, "test"); err != nil {
		t.Fatal(err)
	}
	if list, _ := h.store.ListWaitingReviews(ctx, tenant.TenantID); len(list) != 0 {
		t.Fatalf("the review is cleared once the box stops: %+v", list)
	}
}

// Deciding to show the person only after the box is running: sandbox_wire adds the web mark, and a later web review uses that service.
func TestWireCanMarkAServiceWebAfterTheBoxIsRunning(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "rv-wire", "free", 8805)

	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173}}})
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	res, err := h.svc.Wire(ctx, b, "web", "box", 0, 0, &yes)
	if err != nil {
		t.Fatalf("add mark: %v", err)
	}
	marked := false
	for _, sv := range res.Wiring.Services {
		if sv.Name == "web" && sv.Web {
			marked = true
		}
	}
	if !marked {
		t.Fatalf("the wiring returned to the caller shows the mark: %+v", res.Wiring.Services)
	}

	after, err := h.store.Get(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, sv := range after.Services {
		if sv.Name != "web" {
			continue
		}
		if !sv.Web {
			t.Fatal("the mark is stored")
		}
		if sv.Port != 5173 {
			t.Fatalf("the original port must not be wiped: %+v", sv)
		}
	}
	if _, err := h.svc.RequestReview(ctx, after, "結帳流程改好了，走一次看看", reviewWeb5173); err != nil {
		t.Fatalf("once marked it can be handed over: %v", err)
	}
}

// A review with ClearActivity hides earlier steps (including the agent's notes) so the timeline starts at this
// review; later steps are recorded as usual. A review that is refused (wrong entry) must not hide anything first.
// Steps are hidden, not deleted: screenshots are still returned by sandbox_media, and they are only deleted when
// the person presses delete in the app.
func TestReviewClearActivityStartsTheTimelineAtTheReview(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "rv-clear", "free", 8831)

	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "true", Note: "用手機尺寸把設定頁點一遍"}); err != nil {
		t.Fatal(err)
	}
	shotKey := "tenants/rv-clear/boxes/" + b.ID + "/shots/settings.png"
	insertMediaStep(t, h.pool, tenant.TenantID, b.ID, time.Now(), EventShot, "screen", "設定頁截圖", StepMedia{Kind: MediaImage, Key: shotKey, Bytes: 42})
	before, err := h.store.ListBoxEvents(ctx, b.ID, 50)
	if err != nil || len(before) == 0 {
		t.Fatalf("there is an exec record before the review: %+v %v", before, err)
	}
	// Nothing on screen, so handing over box is refused: the records stay untouched.
	if _, err := h.svc.RequestReview(ctx, b, "Open settings", ReviewEntry{Open: ReviewOpenBox, ClearActivity: true}); !errors.Is(err, ErrNothingToReview) {
		t.Fatalf("an empty screen must be refused: %v", err)
	}
	if evs, _ := h.store.ListBoxEvents(ctx, b.ID, 50); len(evs) != len(before) {
		t.Fatalf("a refused review must not clear records: %d before, now %+v", len(before), evs)
	}

	r, err := h.svc.RequestReview(ctx, b, "Open settings and change the theme", ReviewEntry{Open: ReviewOpenWeb, Port: 5173, ClearActivity: true})
	if err != nil {
		t.Fatal(err)
	}
	evs, err := h.store.ListBoxEvents(ctx, b.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Kind != EventReview || evs[0].Summary != "Open settings and change the theme" {
		t.Fatalf("after clearing only this review is left: %+v", evs)
	}
	if list, _ := h.store.ListWaitingReviews(ctx, tenant.TenantID); len(list) != 1 || list[0].ID != r.ID {
		t.Fatalf("the card is queued for review as usual: %+v", list)
	}
	code, body := h.call(h.rest, "GET", "/v1/boxes/"+b.ID+"/events", key, nil, nil)
	if code != 200 || strings.Contains(body, "用手機尺寸") || strings.Contains(body, "設定頁截圖") {
		t.Fatalf("the app timeline no longer shows earlier notes: %d %s", code, body)
	}
	if code, body := h.call(h.rest, "GET", "/v1/boxes/"+b.ID+"/media", key, nil, nil); code != 200 || strings.Contains(body, "settings.png") {
		t.Fatalf("the app's screenshots and recordings do not list hidden ones either: %d %s", code, body)
	}
	if st := h.svc.Status(ctx, b); len(st.Steps) != 1 || st.Steps[0].Kind != EventReview {
		t.Fatalf("sandbox_status steps[] has only this review: %+v", st.Steps)
	}
	// Hidden, not deleted: the screenshot is still there and the account's own sandbox_media returns it.
	page, err := h.svc.AccountMedia(ctx, tenant.TenantID, AccountMediaQuery{})
	if err != nil || len(page.Steps) != 1 || page.Steps[0].Note != "設定頁截圖" || len(page.Steps[0].Media) != 1 {
		t.Fatalf("sandbox_media still returns the hidden screenshot: %+v %v", page, err)
	}

	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "true", Note: "check the settings page"}); err != nil {
		t.Fatal(err)
	}
	if evs, _ := h.store.ListBoxEvents(ctx, b.ID, 50); len(evs) != 2 || evs[0].Note != "check the settings page" {
		t.Fatalf("steps after the review are recorded as usual: %+v", evs)
	}
	// A review without ClearActivity clears nothing.
	if _, err := h.svc.RequestReview(ctx, b, "second round", reviewWeb5173); err != nil {
		t.Fatal(err)
	}
	if evs, _ := h.store.ListBoxEvents(ctx, b.ID, 50); len(evs) != 3 {
		t.Fatalf("a normal review does not clear records: %+v", evs)
	}
	// The person deletes the activity in the app: hidden steps are really deleted too, and sandbox_media no longer has them.
	if code, body := h.call(h.rest, "DELETE", "/v1/boxes/"+b.ID+"/events", key, nil, nil); code != 200 {
		t.Fatalf("delete activity: %d %s", code, body)
	}
	var left int
	if err := h.pool.QueryRow(`SELECT count(*) FROM box_events WHERE box_id = $1`, b.ID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("deleting also removes the hidden steps: %d %v", left, err)
	}
	if page, err := h.svc.AccountMedia(ctx, tenant.TenantID, AccountMediaQuery{}); err != nil || len(page.Steps) != 0 {
		t.Fatalf("after deleting, sandbox_media has nothing either: %+v %v", page, err)
	}
}
