package boxes

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// takeover_return_test.go — against a real Postgres, checks a takeover's return check and the automatic hand-back when the screen closes (skipped when TEST_POSTGRES_URI is unset):
//   - A takeover with a return check: when the person hands back, the check runs inside the box as the person (it can run while someone is
//     watching the screen); a failure returns 422 with the check's last printed line and keeps the takeover; only a pass hands back. If the check
//     itself cannot run (timeout), it hands back as usual.
//   - The person connected and then closed the screen: once the last time anyone had the screen open is older than TakeoverViewerGone and nobody
//     is connected now, the reaper hands back for them and the agent gets viewerGoneNote; takeovers still being viewed, or never opened, are left alone.

func takeoverToken(h *harness, b *Box, tk *Takeover) string {
	link := h.svc.TakeoverURL(b, tk)
	return link[strings.Index(link, "?t=")+3:]
}

func TestTakeoverReturnCheckKeepsTakeoverUntilItPasses(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-return-check", PlanPro, 1101)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.Status != StatusReady {
		t.Fatalf("start: %+v %v", b, err)
	}
	var loggedIn atomic.Bool
	var timeout atomic.Bool
	h.boxd.mu.Lock()
	h.boxd.execResult = func(req ExecRequest) *ExecResult {
		if req.Cmd != "check-login facebook.com" {
			return nil
		}
		switch {
		case timeout.Load():
			return &ExecResult{TimedOut: true, ExitCode: 124}
		case loggedIn.Load():
			return &ExecResult{Stdout: `{"loggedIn":true}` + "\n"}
		}
		return &ExecResult{Stdout: `{"loggedIn":false,"url":"https://www.facebook.com/checkpoint/"}` + "\n還沒登入成功：先完成驗證，看到登入後的畫面再交還。\n", ExitCode: 3}
	}
	h.boxd.viewers = 1 // the person has the screen open: the agent's exec is blocked, but the return check must still run
	h.boxd.mu.Unlock()

	tk, err := h.svc.RequestCheckedTakeover(ctx, b, "請登入 Facebook", true, "check-login facebook.com")
	if err != nil {
		t.Fatal(err)
	}
	if tk.ReturnCheck != "check-login facebook.com" {
		t.Fatalf("takeover must keep its return check: %+v", tk)
	}
	token := takeoverToken(h, b, tk)
	code, body := h.call(h.rest, "POST", "/v1/takeovers/"+tk.ID+"/return", token, []byte(`{}`), nil)
	if code != 422 || !strings.Contains(body, "還沒登入成功：先完成驗證，看到登入後的畫面再交還。") || strings.Contains(body, "loggedIn") {
		t.Fatalf("a failed check must refuse the hand-back with its last line: %d %s", code, body)
	}
	if cur, _ := h.store.GetTakeover(ctx, tk.ID); !cur.Open() {
		t.Fatalf("a refused hand-back must leave the takeover open: %+v", cur)
	}
	if box, _ := h.store.Get(ctx, b.ID); box.Status != StatusTakeover {
		t.Fatalf("box must stay taken over: %s", box.Status)
	}
	h.boxd.mu.Lock()
	ran := append([]string(nil), h.boxd.humanExecs...)
	h.boxd.mu.Unlock()
	if len(ran) != 1 || ran[0] != "check-login facebook.com" {
		t.Fatalf("the check must run as the person: %v", ran)
	}

	// Requesting a takeover again on the same box (reusing the open one): the check is replaced with the new one
	again, err := h.svc.RequestCheckedTakeover(ctx, b, "請登入 Threads", true, "check-login threads.com")
	if err != nil || again.ID != tk.ID || again.ReturnCheck != "check-login threads.com" {
		t.Fatalf("reusing the open takeover must take the new check: %+v %v", again, err)
	}
	if _, err := h.svc.RequestCheckedTakeover(ctx, b, "請登入 Facebook", true, "check-login facebook.com"); err != nil {
		t.Fatal(err)
	}

	loggedIn.Store(true)
	if code, body := h.call(h.rest, "POST", "/v1/takeovers/"+tk.ID+"/return", token, []byte(`{"note":"好了"}`), nil); code != 200 {
		t.Fatalf("a passing check must hand back: %d %s", code, body)
	}
	if cur, _ := h.store.GetTakeover(ctx, tk.ID); cur.Status != TakeoverReturned || cur.ReturnNote != "好了" {
		t.Fatalf("returned takeover: %+v", cur)
	}

	// Handing back when the person gives up (force): the check is not run
	tkGiveUp, err := h.svc.RequestCheckedTakeover(ctx, b, "請登入 Facebook", true, "check-login facebook.com")
	if err != nil {
		t.Fatal(err)
	}
	loggedIn.Store(false)
	h.boxd.mu.Lock()
	beforeForce := len(h.boxd.humanExecs)
	h.boxd.mu.Unlock()
	if code, body := h.call(h.rest, "POST", "/v1/takeovers/"+tkGiveUp.ID+"/return", takeoverToken(h, b, tkGiveUp), []byte(`{"note":"取消","force":true}`), nil); code != 200 {
		t.Fatalf("a forced hand-back must go through without the check: %d %s", code, body)
	}
	h.boxd.mu.Lock()
	afterForce := len(h.boxd.humanExecs)
	h.boxd.mu.Unlock()
	if afterForce != beforeForce {
		t.Fatal("a forced hand-back must not run the check")
	}

	// The check cannot finish (box stuck): the person is not locked in the takeover
	tk2, err := h.svc.RequestCheckedTakeover(ctx, b, "請登入 Facebook", true, "check-login facebook.com")
	if err != nil {
		t.Fatal(err)
	}
	timeout.Store(true)
	if code, body := h.call(h.rest, "POST", "/v1/takeovers/"+tk2.ID+"/return", takeoverToken(h, b, tk2), []byte(`{}`), nil); code != 200 {
		t.Fatalf("a check that cannot finish must not block the hand-back: %d %s", code, body)
	}

	// A takeover without a check still hands back on one tap and runs nothing in the box
	tk3, err := h.svc.RequestTakeover(ctx, b, "please log in", false)
	if err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	before := len(h.boxd.humanExecs)
	h.boxd.mu.Unlock()
	if code, body := h.call(h.rest, "POST", "/v1/takeovers/"+tk3.ID+"/return", takeoverToken(h, b, tk3), []byte(`{}`), nil); code != 200 {
		t.Fatalf("plain hand-back: %d %s", code, body)
	}
	h.boxd.mu.Lock()
	after := len(h.boxd.humanExecs)
	h.boxd.mu.Unlock()
	if after != before {
		t.Fatalf("a takeover without a check must not run anything on hand-back")
	}
}

func TestStartTakeoverTakesReturnCheck(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "tenant-return-check-rest", PlanPro, 1102)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := h.call(h.rest, "POST", "/v1/boxes/"+b.ID+"/takeover", key, []byte(`{"note":"請登入","returnCheck":"`+strings.Repeat("x", maxReturnCheck+1)+`"}`), nil); code != 400 {
		t.Fatalf("an oversized check must be refused: %d %s", code, body)
	}
	if code, body := h.call(h.rest, "POST", "/v1/boxes/"+b.ID+"/takeover", key, []byte(`{"note":"請登入","returnCheck":" check-login facebook.com "}`), nil); code != 200 {
		t.Fatalf("start takeover: %d %s", code, body)
	}
	open, err := h.store.GetOpenTakeoverByBox(ctx, b.ID)
	if err != nil || open.ReturnCheck != "check-login facebook.com" || !open.ByHuman {
		t.Fatalf("REST takeover must store the check: %+v %v", open, err)
	}
}

func TestViewerGoneTakeoverIsHandedBack(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-viewer-gone", PlanPro, 1103)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	tk, err := h.svc.RequestCheckedTakeover(ctx, b, "請登入 Facebook", true, "check-login facebook.com")
	if err != nil {
		t.Fatal(err)
	}
	// Screen never opened (waiting): never handed back for the person no matter how long; the takeover expires as usual
	if _, err := h.pool.Exec(`UPDATE takeovers SET created_at = now() - interval '20 minutes' WHERE id = $1`, tk.ID); err != nil {
		t.Fatal(err)
	}
	h.svc.ReturnViewerGoneTakeovers(ctx)
	if cur, _ := h.store.GetTakeover(ctx, tk.ID); cur.Status != TakeoverWaiting {
		t.Fatalf("a takeover nobody opened must not be handed back: %+v", cur)
	}

	// Opened before, last viewed 6 minutes ago, but a fresh screen connection exists now: left alone
	if err := h.svc.ActivateTakeover(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(`UPDATE takeovers SET viewer_seen_at = now() - interval '6 minutes' WHERE id = $1`, tk.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.store.AddViewer(ctx, "viewer-1", b.ID); err != nil {
		t.Fatal(err)
	}
	h.svc.ReturnViewerGoneTakeovers(ctx)
	if cur, _ := h.store.GetTakeover(ctx, tk.ID); cur.Status != TakeoverActive {
		t.Fatalf("a takeover someone is still viewing must stay: %+v", cur)
	}

	// The relay records that someone is viewing while it pushes screen connections
	if err := h.store.TouchTakeoverViewers(ctx, []string{b.ID}); err != nil {
		t.Fatal(err)
	}
	var seenAgo time.Duration
	var ms float64
	if err := h.pool.QueryRow(`SELECT EXTRACT(EPOCH FROM now() - viewer_seen_at) * 1000 FROM takeovers WHERE id = $1`, tk.ID).Scan(&ms); err != nil {
		t.Fatal(err)
	}
	if seenAgo = time.Duration(ms) * time.Millisecond; seenAgo > time.Minute {
		t.Fatalf("touching must record that someone is viewing: seen %v ago", seenAgo)
	}

	// Screen closed (connection gone) and last viewed longer than TakeoverViewerGone ago: hand back for the person without running the return check
	if err := h.store.RemoveViewer(ctx, "viewer-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(`UPDATE takeovers SET viewer_seen_at = now() - interval '6 minutes' WHERE id = $1`, tk.ID); err != nil {
		t.Fatal(err)
	}
	waited := make(chan *Takeover, 1)
	go func() {
		done, err := h.svc.WaitTakeover(ctx, tk.ID, nil)
		if err != nil {
			t.Errorf("wait: %v", err)
		}
		waited <- done
	}()
	h.svc.ReturnViewerGoneTakeovers(ctx)
	select {
	case done := <-waited:
		if done.Status != TakeoverReturned || done.ReturnNote != viewerGoneNote {
			t.Fatalf("the agent must get the automatic hand-back: %+v", done)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("sandbox_takeover did not wake up after the automatic hand-back")
	}
	if box, _ := h.store.Get(ctx, b.ID); box.Status != StatusReady {
		t.Fatalf("box must be ready after the automatic hand-back: %s", box.Status)
	}
	h.boxd.mu.Lock()
	ran := len(h.boxd.humanExecs)
	h.boxd.mu.Unlock()
	if ran != 0 {
		t.Fatalf("the automatic hand-back must not run the check: %d", ran)
	}
	var detail string
	if err := h.pool.QueryRow(`SELECT detail FROM box_events WHERE box_id = $1 AND kind = 'return' ORDER BY at DESC LIMIT 1`, b.ID).Scan(&detail); err != nil || detail != DetailViewerGone {
		t.Fatalf("the automatic hand-back must be recorded: %q %v", detail, err)
	}
}

// The agent opens an app on the box's screen and asks for a takeover right away: the table still holds the last
// heartbeat's "nothing on screen", and the person must not be told there is nothing to operate.
func TestTakeoverKnowsWhatIsOnTheScreenNow(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-takeover-screen", PlanPro, 1104)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if b.ScreenInUse {
		t.Fatal("a fresh box shows nothing")
	}
	h.boxd.screenInUse = true
	if _, err := h.svc.RequestTakeover(ctx, b, "Type your name", false); err != nil {
		t.Fatal(err)
	}
	if got, err := h.store.Get(ctx, b.ID); err != nil || !got.ScreenInUse {
		t.Fatalf("the app is told nothing is on the screen: %+v %v", got, err)
	}
}
