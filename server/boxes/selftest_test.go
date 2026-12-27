package boxes

import (
	"context"
	"strings"
	"testing"
	"time"
)

// startSelfTestBox starts a box on a new image (with psbx-mark) whose first service is web on 5173.
func startSelfTestBox(t *testing.T, h *harness, tenantID string, ghID int64) *Box {
	t.Helper()
	tenant, _ := seedTenant(t, h.pool, tenantID, PlanPro, ghID)
	spare := h.spare()
	h.boxd.mu.Lock()
	h.boxd.boxID, h.boxd.state, h.boxd.claim = spare.ID, "spare", nil
	h.boxd.mu.Unlock()
	h.heartbeat(spare.ID, "spare", "selftest", append(append([]string{}, newBoxdFeatures...), FeatureRecordSteps))
	b, err := h.svc.Start(context.Background(), tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// recordingEvents are the recording events visible for this box (oldest first).
func recordingEvents(t *testing.T, h *harness, boxID string) []BoxEvent {
	t.Helper()
	evs, err := h.store.ListBoxEvents(context.Background(), boxID, 200)
	if err != nil {
		t.Fatal(err)
	}
	var out []BoxEvent
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == EventShot && evs[i].Detail == DetailRecord {
			out = append(out, evs[i])
		}
	}
	return out
}

// Self-test recording: the start note goes to boxd and the agent is told how to mark steps next; on stop, each step screenshot boxd returns is
// stored in the same recording event as the video, each with its position in the video and its note, also visible to the app; the agent gets each
// step's time, note and screenshot URL, and a step with no screenshot has only time and note.
func TestRecordStopKeepsTheTestSteps(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	b := startSelfTestBox(t, h, "selftest-steps", 97201)

	rec, err := h.svc.Record(ctx, b, "start", RecordOptions{Note: "結帳：用商品兌換券付款"})
	if err != nil {
		t.Fatal(err)
	}
	if !rec.Recording || !strings.Contains(rec.Next, "psbx-mark") {
		t.Fatalf("starting a recording must tell the agent how to mark steps: %+v", rec)
	}
	h.boxd.mu.Lock()
	if note := h.boxd.recordStarts[0]["note"]; note != "結帳：用商品兌換券付款" {
		h.boxd.mu.Unlock()
		t.Fatalf("note must be sent to boxd: %v", h.boxd.recordStarts[0])
	}
	h.boxd.recordSteps = []RecordedStep{
		{AtMs: 0, Note: "打開購物車，裡面有一件保溫杯", Image: []byte("\xff\xd8\xffcart")},
		{AtMs: 9400, Note: "點「購買」→ 跳出確認框，付款方式是商品兌換券", Image: []byte("\xff\xd8\xffdialog")},
		{AtMs: 21000, Note: "取不到畫面的一步"},
	}
	h.boxd.mu.Unlock()

	rec, err = h.svc.Record(ctx, b, "stop", RecordOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Note != "結帳：用商品兌換券付款" || len(rec.Steps) != 3 {
		t.Fatalf("stop returns the note and every step: %+v", rec)
	}
	if st := rec.Steps[1]; st.At != "0:09" || st.AtMs != 9400 || st.Note != "點「購買」→ 跳出確認框，付款方式是商品兌換券" || st.URL == "" {
		t.Fatalf("second step: %+v", st)
	}
	if st := rec.Steps[2]; st.URL != "" || st.At != "0:21" {
		t.Fatalf("a step without a screenshot has no URL: %+v", st)
	}

	evs := recordingEvents(t, h, b.ID)
	if len(evs) != 1 || evs[0].Note != "結帳：用商品兌換券付款" {
		t.Fatalf("recorded as one recording event titled with the note: %+v", evs)
	}
	stored := evs[0].stored
	if len(stored) != 3 || stored[0].Kind != MediaVideo || stored[1].Kind != MediaImage || stored[1].AtMs == nil || *stored[1].AtMs != 0 ||
		stored[2].AtMs == nil || *stored[2].AtMs != 9400 || stored[2].Note != "點「購買」→ 跳出確認框，付款方式是商品兌換券" {
		t.Fatalf("video first, each step screenshot with position and note: %+v", stored)
	}
	if !strings.Contains(stored[2].Key, "/recordings/") || !strings.HasSuffix(stored[2].Key, "-step02.jpg") {
		t.Fatalf("screenshots sit with the recording: %s", stored[2].Key)
	}
	if body, err := h.svc.artifacts.(*fakeArtifacts).Get(ctx, stored[2].Key); err != nil || string(body) != "\xff\xd8\xffdialog" {
		t.Fatalf("screenshot must be stored: %q %v", body, err)
	}
	h.svc.SignMedia(ctx, evs)
	if v := evs[0].Media[2]; v.AtMs == nil || *v.AtMs != 9400 || v.Note == "" || v.URL == "" {
		t.Fatalf("the app also gets position and note: %+v", v)
	}
}

// The stop result attaches each step's screenshot for the agent (with number and size); after looking, the agent runs record describe: title,
// text paragraphs, green boxes (screenshot pixels converted to fractions) and how it was recorded are written into the same recording, also visible
// to the app; steps not described keep their psbx-mark line. Wrong numbers, titles or boxes are rejected before writing.
func TestDescribeWritesWhatThePersonReads(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	b := startSelfTestBox(t, h, "selftest-describe", 97204)

	if _, err := h.svc.DescribeTest(ctx, b, TestDescription{Setup: "dev 新測試帳號"}); err == nil || !strings.Contains(err.Error(), "record the test first") {
		t.Fatalf("cannot describe before recording: %v", err)
	}
	if _, err := h.svc.Record(ctx, b, "start", RecordOptions{Note: "套用範本"}); err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	h.boxd.recordSteps = []RecordedStep{
		{AtMs: 3600, Note: "打開 App → CEO 開場", Image: []byte("\xff\xd8\xffopen"), Width: 390, Height: 844},
		{AtMs: 9000, Note: "取不到畫面的一步"},
		{AtMs: 37700, Note: "按開始 → 卡片換成已開始", Image: []byte("\xff\xd8\xffstart"), Width: 390, Height: 844},
	}
	h.boxd.mu.Unlock()
	rec, err := h.svc.Record(ctx, b, "stop", RecordOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Steps[0].Step != 1 || rec.Steps[0].Width != 390 || rec.Steps[0].Height != 844 || rec.Steps[1].Step != 0 || rec.Steps[2].Step != 2 {
		t.Fatalf("steps with screenshots are numbered in order and carry their size: %+v", rec.Steps)
	}
	if len(rec.Pictures) != 2 || rec.Pictures[1].Step != 2 || string(rec.Pictures[1].JPEG) != "\xff\xd8\xffstart" || !strings.Contains(rec.Pictures[1].Label, "390x844") ||
		!strings.Contains(rec.Next, "record describe") {
		t.Fatalf("screenshots attached for the agent, then how to describe: %+v %s", rec.Pictures, rec.Next)
	}

	for _, bad := range []TestDescription{
		{},
		{Steps: []StepDescription{{Step: 3, Title: "超出"}}},
		{Steps: []StepDescription{{Step: 1, Title: " "}}},
		{Steps: []StepDescription{{Step: 1, Title: "a"}, {Step: 1, Title: "b"}}},
		{Steps: []StepDescription{{Step: 1, Title: "框在外面", Looks: []LookRect{{X: 400, Y: 10, Width: 20, Height: 20}}}}},
		{Steps: []StepDescription{{Step: 1, Title: "太多段", Text: []string{"1", "2", "3", "4"}}}},
		{Steps: []StepDescription{{Step: 1, Title: "太多框", Looks: []LookRect{{0, 0, 1, 1}, {0, 0, 1, 1}, {0, 0, 1, 1}, {0, 0, 1, 1}, {0, 0, 1, 1}}}}},
	} {
		if _, err := h.svc.DescribeTest(ctx, b, bad); err == nil {
			t.Fatalf("must be rejected: %+v", bad)
		}
	}

	out, err := h.svc.DescribeTest(ctx, b, TestDescription{
		Note:  "套用範本：新帳號從開場走到開始",
		Setup: "dev 新測試帳號，手機 390×844，網頁殼 1.10.4500",
		Steps: []StepDescription{{Step: 2, Title: "按「開始」\n（20 秒後）", Text: []string{"卡片右上變「已開始」，不能再改。", " ", "對話送出「開始建立」，CEO 開始想。"},
			Looks: []LookRect{{X: 39, Y: 84.4, Width: 195, Height: 84.4}, {X: 351, Y: 800, Width: 100, Height: 100}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Note != "套用範本：新帳號從開場走到開始" || out.Setup == "" || len(out.Steps) != 2 || out.Steps[0].Title != "打開 App → CEO 開場" ||
		out.Steps[1].Title != "按「開始」 （20 秒後）" || len(out.Steps[1].Text) != 2 || out.Steps[1].Looks != 2 {
		t.Fatalf("returns what was written: %+v", out)
	}
	evs := recordingEvents(t, h, b.ID)
	if len(evs) != 1 || evs[0].Note != "套用範本：新帳號從開場走到開始" || evs[0].Setup != "dev 新測試帳號，手機 390×844，網頁殼 1.10.4500" {
		t.Fatalf("title becomes the describe note, setup stored on this recording: %+v", evs)
	}
	stored := evs[0].stored
	if stored[0].Kind != MediaVideo || stored[0].Note != "" {
		t.Fatalf("the video file is untouched: %+v", stored[0])
	}
	if stored[1].Note != "打開 App → CEO 開場" || stored[1].Detail != nil || stored[1].Width != 390 {
		t.Fatalf("steps not described are unchanged: %+v", stored[1])
	}
	want := []Look{{X: 0.1, Y: 0.1, W: 0.5, H: 0.1}, {X: 0.9, Y: 0.9479, W: 0.1, H: 0.0521}}
	if st := stored[2]; st.Note != "按「開始」 （20 秒後）" || len(st.Detail) != 2 || len(st.Looks) != 2 || st.Looks[0] != want[0] || st.Looks[1] != want[1] {
		t.Fatalf("second step title, text, green boxes (fractions, clipped to the screenshot): %+v", st)
	}
	h.svc.SignMedia(ctx, evs)
	if v := evs[0].Media[2]; len(v.Detail) != 2 || len(v.Looks) != 2 || v.Width != 390 || v.Height != 844 || v.Note != stored[2].Note {
		t.Fatalf("the app gets it too: %+v", v)
	}
	if out, err := h.svc.DescribeTest(ctx, b, TestDescription{Steps: []StepDescription{{Step: 1, Title: "打開 App，CEO 開場"}}}); err != nil ||
		out.Note != "套用範本：新帳號從開場走到開始" || out.Setup == "" || out.Steps[0].Title != "打開 App，CEO 開場" || out.Steps[1].Looks != 2 {
		t.Fatalf("describing again only replaces what is given, title and setup unchanged: %+v %v", out, err)
	}
}

// A recording still running at handoff is stopped first and kept as this version's self-test (otherwise, if nobody opens it, the reaper only
// stops it without uploading); the handoff result counts how many recordings and steps this version has.
// If nothing is recorded before the next version's handoff the count is 0: the previous version's self-test does not count toward the next.
func TestReviewKeepsTheRecordingStillRunning(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	b := startSelfTestBox(t, h, "selftest-review", 97202)

	if _, err := h.svc.Record(ctx, b, "start", RecordOptions{Note: "結帳流程"}); err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	h.boxd.recordSteps = []RecordedStep{{AtMs: 1200, Note: "打開購物車", Image: []byte("\xff\xd8\xffa")}, {AtMs: 5100, Note: "點「購買」", Image: []byte("\xff\xd8\xffb")}}
	h.boxd.mu.Unlock()
	r, err := h.svc.RequestReview(ctx, b, "打開購物車按「購買」", ReviewEntry{Open: ReviewOpenWeb, Port: 5173})
	if err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	stops, recording := len(h.boxd.recordStops), h.boxd.recordingAt != nil
	h.boxd.mu.Unlock()
	if stops != 1 || recording {
		t.Fatalf("handoff must first stop a running recording: stops=%d recording=%v", stops, recording)
	}
	evs := recordingEvents(t, h, b.ID)
	if len(evs) != 1 || len(evs[0].stored) != 3 {
		t.Fatalf("recording and two steps stored as one: %+v", evs)
	}
	got, err := h.svc.RoundTestRecordings(ctx, b, r)
	if err != nil || got != (TestRecordings{Recordings: 1, Steps: 2, DurationSec: 60}) {
		t.Fatalf("this version's self-test: %+v %v", got, err)
	}

	time.Sleep(10 * time.Millisecond)
	next, err := h.svc.RequestReview(ctx, b, "第二版", ReviewEntry{Open: ReviewOpenWeb, Port: 5173})
	if err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	stops = len(h.boxd.recordStops)
	h.boxd.mu.Unlock()
	if stops != 1 {
		t.Fatalf("nothing to stop when not recording: stops=%d", stops)
	}
	if got, err := h.svc.RoundTestRecordings(ctx, b, next); err != nil || got.Recordings != 0 {
		t.Fatalf("the previous version's self-test does not count toward the next: %+v %v", got, err)
	}
}

// A handoff with clearActivity hides earlier steps and the previous version's self-test, but keeps this version's (that is the timeline whoever opens the box wants to see).
func TestClearActivityKeepsThisVersionsTest(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	b := startSelfTestBox(t, h, "selftest-clear", 97203)

	start := time.Now().Add(-time.Hour)
	video := func(name string) StepMedia {
		return StepMedia{Kind: MediaVideo, Key: "tenants/selftest-clear/boxes/" + b.ID + "/recordings/" + name + ".mp4", DurationSec: 30}
	}
	old := insertMediaStep(t, h.pool, b.TenantID, b.ID, start, EventShot, "screen", "上一版的自測", video("v1"))
	if _, err := h.pool.Exec(`UPDATE box_events SET detail = $2 WHERE id = $1`, old, DetailRecord); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(`INSERT INTO reviews (id, box_id, tenant_id, agent_id, status, what, shot_key, screen, url, created_at, closed_at) VALUES ('rv-old', $1, $2, '', 'superseded', '第一版', '', false, '', $3, $3)`,
		b.ID, b.TenantID, start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "true", Note: "上傳 electron"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Record(ctx, b, "start", RecordOptions{Note: "這一版的自測"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Record(ctx, b, "stop", RecordOptions{}); err != nil {
		t.Fatal(err)
	}

	if _, err := h.svc.RequestReview(ctx, b, "Open the cart and tap Buy", ReviewEntry{Open: ReviewOpenWeb, Port: 5173, ClearActivity: true}); err != nil {
		t.Fatal(err)
	}
	evs, err := h.store.ListBoxEvents(ctx, b.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Kind != EventReview || evs[1].Kind != EventShot || evs[1].Note != "這一版的自測" {
		t.Fatalf("only this handoff and this version's self-test remain: %+v", evs)
	}
}
