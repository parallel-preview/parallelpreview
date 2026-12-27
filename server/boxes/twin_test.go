package boxes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/ai"
	"github.com/parallel-preview/parallelpreview/twin"
)

// twinFixture is a box with tester screens (newer boxd) in an account linked to a member.
func twinFixture(t *testing.T) (*harness, *Box, *fakePublishBackend, string) {
	t.Helper()
	h, b, _, backend, owner := publishFixture(t)
	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_features = array_append(boxd_features, $2) WHERE id=$1`, b.ID, FeatureTesterScreens); err != nil {
		t.Fatal(err)
	}
	b, err := h.store.Get(context.Background(), b.ID)
	if err != nil {
		t.Fatal(err)
	}
	return h, b, backend, owner
}

// webReview hands over a web version (replacing one still waiting).
func webReview(t *testing.T, h *harness, b *Box, what string) *Review {
	t.Helper()
	ctx := context.Background()
	rev := &Review{ID: NewID(), BoxID: b.ID, TenantID: b.TenantID, What: what, URL: "https://box.example/page"}
	if _, err := h.store.InsertReview(ctx, rev); err != nil {
		t.Fatal(err)
	}
	rev, err := h.store.GetReview(ctx, b.TenantID, b.ID, rev.ID)
	if err != nil {
		t.Fatal(err)
	}
	return rev
}

type twinView struct {
	Status   string            `json:"status"`
	Error    string            `json:"error"`
	Findings []twinFindingView `json:"findings"`
}

type twinSettings struct {
	On    bool        `json:"on"`
	Rules []twin.Rule `json:"rules"`
}

func getTwinSettingsView(t *testing.T, h *harness, owner string) twinSettings {
	t.Helper()
	code, body := h.call(h.rest, http.MethodGet, "/v1/twin", owner, nil, nil)
	var out twinSettings
	if code != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil {
		t.Fatalf("twin settings: %d %s", code, body)
	}
	return out
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The clone uses every hand-over by the rules it learned and by what the person said in this line of work, and its marks go to that version; it learns first, does not learn a deleted rule again, and does not run when off.
func TestReviewTwinTestsEachHandOverAgainstPostgres(t *testing.T) {
	h, b, backend, owner := twinFixture(t)
	ctx := context.Background()
	turn := 0
	backend.answerFor = func(req ai.Request) string {
		switch {
		case strings.Contains(req.SystemPrompt, "tell your AI what to change"):
			// it looks at every screen it went through once more; there is no screen 9, so that point is dropped
			return `{"findings":[{"step":2,"text":"清單上面的「共 12 筆」拿掉"},{"step":9,"text":"沒有的畫面"}]}`
		case strings.Contains(req.SystemPrompt, "You collect what shows how this person reviews"):
			return `{"notes":[{"item":"M1","part":"catch","did":"","saw":"兩個按鈕","want":"只留一個","quote":"只要一個按鈕"}]}`
		case strings.Contains(req.SystemPrompt, "You keep the list of how one person reviews"):
			return `{"lines":[{"line":"","part":"catch","text":"多出來的東西一律拿掉","remarks":[1,1]}],"drop":[]}`
		}
		switch req.Action {
		case twin.TwinAction:
			turn++
			switch turn {
			case 1:
				return `{"title":"點預約","note":"先點預約","action":{"action":"click","mark":99},"findings":[]}`
			case 2:
				return "```json\n" + `{"title":"點預約","note":"點上面那顆","action":{"action":"click","mark":1},"findings":[{"text":"清單上面多了「共 12 筆」，清單本身就看得到"}]}` + "\n```"
			case 3:
				return `{"title":"點下一頁","note":"換頁","action":{"action":"click","mark":98}}`
			}
			return `{"title":"做完了","note":"預約好了","done":true,"findings":[{"text":"清單上面又看到「共 12 筆」"}]}`
		}
		return "{}"
	}

	// what the person said in this line of work, brought by the adapter with the hand-over (and the AI message it answered)
	corpus := `{"items":[{"kind":"reply","text":"預約頁只要一個按鈕","repliedTo":"要不要加日曆和清單兩種檢視？","boxId":"` + b.ID + `","conversation":"預約頁","client":"claude-code"}]}`
	if code, body := h.call(h.rest, http.MethodPost, "/v1/twin/corpus", owner, []byte(corpus), nil); code != http.StatusOK || !strings.Contains(body, `"added":1`) {
		t.Fatalf("corpus: %d %s", code, body)
	}
	waitFor(t, "the learned rule", func() bool { return len(getTwinSettingsView(t, h, owner).Rules) == 1 })
	settings := getTwinSettingsView(t, h, owner)
	if !settings.On || settings.Rules[0].Text != "多出來的東西一律拿掉" || len(settings.Rules[0].Sources) != 1 || settings.Rules[0].Sources[0].Quote != "只要一個按鈕" {
		t.Fatalf("settings = %+v", settings)
	}

	rev := webReview(t, h, b, "預約頁改好了，按預約就能約")
	h.svc.afterReview(ctx, b, rev)

	code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/twin", owner, nil, nil)
	var view twinView
	if code != http.StatusOK || json.Unmarshal([]byte(body), &view) != nil {
		t.Fatalf("twin: %d %s", code, body)
	}
	if view.Status != "ready" || len(view.Findings) != 1 || view.Findings[0].Step != 2 || view.Findings[0].ImageURL == "" ||
		view.Findings[0].Text != "清單上面的「共 12 筆」拿掉" {
		t.Fatalf("twin view = %+v", view)
	}
	// whoever opened the hand-over link (rv1) sees the same
	if code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/twin", h.svc.ReviewAccessToken(b, rev), nil, nil); code != http.StatusOK || !strings.Contains(body, "共 12 筆") {
		t.Fatalf("twin over the review link: %d %s", code, body)
	}
	// It got the rules, what the person said here with the message it answered, and what the AI says now; after a wrong action the next step knows
	var twinPrompts []ai.Request
	backend.mu.Lock()
	for _, p := range backend.prompts {
		if p.Action == twin.TwinAction {
			twinPrompts = append(twinPrompts, p)
		}
	}
	backend.mu.Unlock()
	if len(twinPrompts) != 5 {
		t.Fatalf("twin turns = %d, want 4 steps and the verdict", len(twinPrompts))
	}
	first := twinPrompts[0]
	for _, want := range []string{"多出來的東西一律拿掉", "What you send back", "a newcomer's doubts"} {
		if !strings.Contains(first.SystemPrompt, want) {
			t.Fatalf("system prompt lacks %q:\n%s", want, first.SystemPrompt)
		}
	}
	for _, want := range []string{"預約頁只要一個按鈕", "要不要加日曆和清單兩種檢視？", "預約頁改好了", "only what their words point to counts"} {
		if !strings.Contains(first.Prompt, want) {
			t.Fatalf("brief lacks %q:\n%s", want, first.Prompt)
		}
	}
	if first.Model != twin.TwinModel || len(first.Images) != 1 {
		t.Fatalf("model=%q images=%v", first.Model, first.Images)
	}
	if !strings.Contains(twinPrompts[1].Prompt, "mark 99 is not on the last screenshot") {
		t.Fatalf("second turn should hear the failed action:\n%s", twinPrompts[1].Prompt)
	}
	// A step the browser failed on: take the picture again and go on; the next step knows
	if !strings.Contains(twinPrompts[3].Prompt, "Inspected target navigated or closed") {
		t.Fatalf("fourth turn should hear the browser error:\n%s", twinPrompts[3].Prompt)
	}
	// the last call, which writes the points: every screen it went through (the clean picture) and what it noted on the way
	verdict := twinPrompts[4]
	if verdict.Model != twin.JudgeModel || len(verdict.Images) != 4 || strings.Contains(verdict.Images[0], "-marks.png") ||
		!strings.Contains(verdict.SystemPrompt, "多出來的東西一律拿掉") || !strings.Contains(verdict.Prompt, "清單上面又看到") || !strings.Contains(verdict.Prompt, "預約頁只要一個按鈕") {
		t.Fatalf("verdict: model=%q images=%v\n%s", verdict.Model, verdict.Images, verdict.Prompt)
	}
	h.boxd.mu.Lock()
	opens, steps, closes := h.boxd.screenOpens, h.boxd.screenSteps, h.boxd.screenCloses
	h.boxd.mu.Unlock()
	if len(opens) != 1 || opens[0].URL != rev.URL || opens[0].Lang != "zh-TW" || len(steps) != 4 || steps[1].Mark != 1 || steps[3].Action != "screenshot" || len(closes) != 1 {
		t.Fatalf("screens: opens=%+v steps=%+v closes=%v", opens, steps, closes)
	}

	// Screenshots with numbers on them are deleted once asked about; the clean ones stay 30 days and are then cleared (the marks' text stays)
	if len(h.boxd.screenOpens) == 0 {
		t.Fatal("no screen opened")
	}
	var marked int
	if err := h.pool.QueryRow(`SELECT count(*) FROM twin_findings WHERE review_id=$1 AND image_key LIKE '%-marks.png'`, rev.ID).Scan(&marked); err != nil || marked != 0 {
		t.Fatalf("findings point at a marked screenshot: %d %v", marked, err)
	}
	h.svc.SweepAITestShots(ctx, time.Now().Add(31*24*time.Hour))
	var stepsLeft, key string
	if err := h.pool.QueryRow(`SELECT r.steps::text, f.image_key FROM twin_runs r JOIN twin_findings f ON f.review_id=r.review_id WHERE r.review_id=$1`, rev.ID).Scan(&stepsLeft, &key); err != nil || stepsLeft != "[]" || key != "" {
		t.Fatalf("after 30 days: steps=%s key=%q err=%v", stepsLeft, key, err)
	}

	// people the version was sent out to do not see the owner's clone
	_, out := putPublish(t, h, b, owner, `{"humans":1,"rewardKind":"none","rewardAmount":0,"ais":0,"aiAuto":false,"reportMode":"pick"}`)
	if code, _ := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/twin", linkToken(t, out.Publish.Link), nil, nil); code != http.StatusForbidden {
		t.Fatalf("a publish tester read the twin: %d", code)
	}

	// a deleted line: the next profile is told outright not to write it back
	ruleID := settings.Rules[0].ID
	if code, body := h.call(h.rest, http.MethodDelete, "/v1/twin/rules/"+ruleID, owner, nil, nil); code != http.StatusOK || strings.Contains(body, ruleID) {
		t.Fatalf("delete rule: %d %s", code, body)
	}
	more := `{"items":[{"kind":"reply","text":"一頁只要一個按鈕就好"}]}`
	if code, _ := h.call(h.rest, http.MethodPost, "/v1/twin/corpus", owner, []byte(more), nil); code != http.StatusOK {
		t.Fatal("second corpus")
	}
	waitFor(t, "the second profile", func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		last := ""
		for _, p := range backend.prompts {
			if p.Model == twin.JudgeModel && p.Action == twin.LearnAction {
				last = p.Prompt
			}
		}
		return strings.Contains(last, "Lines the person deleted:\n- 多出來的東西一律拿掉")
	})

	// off: later hand-overs do not run it
	if code, body := h.call(h.rest, http.MethodPut, "/v1/twin", owner, []byte(`{"on":false}`), nil); code != http.StatusOK || !strings.Contains(body, `"on":false`) {
		t.Fatalf("turn off: %d %s", code, body)
	}
	next := webReview(t, h, b, "再一版")
	h.svc.afterReview(ctx, b, next)
	if code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/twin?review="+next.ID, owner, nil, nil); code != http.StatusOK || !strings.Contains(body, `"status":"none"`) {
		t.Fatalf("twin ran while off: %d %s", code, body)
	}
}

// When the testers' browser has a microphone, every step and the call that writes the points know the product hears a
// recorded voice; a box on an older image without it does not mention it.
func TestReviewTwinKnowsTheMicrophoneAgainstPostgres(t *testing.T) {
	h, b, backend, _ := twinFixture(t)
	ctx := context.Background()
	turn := 0
	backend.answerFor = func(req ai.Request) string {
		if strings.Contains(req.SystemPrompt, "tell your AI what to change") {
			return `{"findings":[]}`
		}
		if req.Action != twin.TwinAction {
			return "{}"
		}
		if turn++; turn%2 == 1 {
			return `{"title":"開始收音","note":"按開始收音","action":{"action":"click","mark":1}}`
		}
		return `{"title":"看得到音量","note":"音量在動","done":true}`
	}
	// prompts hands over a version and returns what the twin was asked this round (two steps and the verdict)
	prompts := func(b *Box, what string) []string {
		t.Helper()
		backend.mu.Lock()
		backend.prompts = nil
		backend.mu.Unlock()
		h.svc.afterReview(ctx, b, webReview(t, h, b, what))
		backend.mu.Lock()
		defer backend.mu.Unlock()
		var out []string
		for _, p := range backend.prompts {
			if p.Action == twin.TwinAction {
				out = append(out, p.Prompt)
			}
		}
		if len(out) != 3 {
			t.Fatalf("twin prompts = %d, want 2 steps and the verdict", len(out))
		}
		return out
	}
	for i, p := range prompts(b, "錄音做好了") {
		if strings.Contains(p, twin.MicNote) {
			t.Fatalf("prompt %d speaks of a microphone this box does not have:\n%s", i, p)
		}
	}
	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_features = array_append(boxd_features, $2) WHERE id=$1`, b.ID, FeatureTesterMic); err != nil {
		t.Fatal(err)
	}
	b, err := h.store.Get(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range prompts(b, "錄音再改一版") {
		if strings.Count(p, twin.MicNote) != 1 {
			t.Fatalf("prompt %d should say once what the microphone hears:\n%s", i, p)
		}
	}
}

// A box on an old image has no tester screens: the clone is recorded as failed with the reason, and the hand-over is not held up.
func TestReviewTwinNeedsTesterScreensAgainstPostgres(t *testing.T) {
	h, b, _, backend, owner := publishFixture(t)
	backend.answerFor = func(req ai.Request) string { return `{"done":true}` }
	rev := webReview(t, h, b, "新的一版")
	h.svc.afterReview(context.Background(), b, rev)
	code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/twin", owner, nil, nil)
	if code != http.StatusOK || !strings.Contains(body, `"status":"failed"`) || !strings.Contains(body, "older box image") {
		t.Fatalf("twin on an old image: %d %s", code, body)
	}
}

// The persona is learned only from what the person said about versions: rules files, reports other people sent, points the twin picked and remarks whose words are nowhere in the report stay out; the same report counts once.
func TestTwinLearnsOnlyFromThePersonsReviewsAgainstPostgres(t *testing.T) {
	h, b, backend, owner := twinFixture(t)
	ctx := context.Background()
	var read []string
	backend.answerFor = func(req ai.Request) string {
		switch {
		case strings.Contains(req.SystemPrompt, "You collect what shows how this person reviews"):
			read = append(read, req.Prompt) // Prompt holds backend.mu
			if strings.Contains(req.Prompt, "這個 gap 太大了") {
				return `{"notes":[{"item":"M1","part":"catch","did":"往下捲","saw":"間距太大","want":"縮小","quote":"這個 gap，太大了"},
					{"item":"M1","part":"catch","did":"","saw":"沒有說明","want":"加說明","quote":"AI 自己編的"},
					{"item":"M1","part":"verdict","did":"","saw":"整版","want":"改好就過","quote":"改好就過"}]}`
			}
			return `{"notes":[]}`
		case strings.Contains(req.SystemPrompt, "You keep the list of how one person reviews"):
			return `{"lines":[{"line":"","part":"pass","text":"點名的地方改好就過","remarks":[2]},{"line":"","part":"work","text":"先寫測試","remarks":[1]},
				{"line":"","part":"catch","text":"間距太大就縮小","remarks":[1,2]},{"line":"","part":"like","text":"沒有出處的一條","remarks":[]}],"drop":[]}`
		}
		return "{}"
	}

	rev := webReview(t, h, b, "列表改好了")
	report := &HumanReport{ID: "rep-1", ReviewID: rev.ID, Text: "這個 gap 太大了，改好就過", From: &ReportSender{Kind: "account", TenantID: b.TenantID},
		Notes: []json.RawMessage{json.RawMessage(`{"id":"n1","text":"","labels":[{"text":"拿掉"}]}`)}}
	target := reportTarget{tenantID: b.TenantID, box: b}
	h.svc.addTwinReport(ctx, target, report)
	h.svc.addTwinReport(ctx, target, &HumanReport{ID: "rep-2", ReviewID: rev.ID, Text: "我是別人", From: &ReportSender{Kind: "guest", Name: "同事"}})
	corpus := `{"items":[
		{"kind":"rule","text":"動 prod 前一定先問","source":"CLAUDE.md"},
		{"kind":"report","reportId":"rep-1","text":"這個 gap 太大了，改好就過（本機紀錄帶上來的同一份）"},
		{"kind":"report","reportId":"rep-3","text":"別人帳號送的","from":{"kind":"account","tenantId":"someone-else"}}]}`
	if code, body := h.call(h.rest, http.MethodPost, "/v1/twin/corpus", owner, []byte(corpus), nil); code != http.StatusOK || !strings.Contains(body, `"added":0`) {
		t.Fatalf("corpus: %d %s", code, body)
	}
	waitFor(t, "the profile", func() bool { return len(getTwinSettingsView(t, h, owner).Rules) > 0 })
	rules := getTwinSettingsView(t, h, owner).Rules
	if len(rules) != 2 || rules[0].Part != "catch" || rules[0].Text != "間距太大就縮小" || rules[1].Part != "pass" || len(rules[0].Sources) != 1 || rules[1].Sources[0].Quote != "改好就過" {
		t.Fatalf("rules = %+v", rules)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(read) != 1 || !strings.Contains(read[0], "拿掉") || !strings.Contains(read[0], "列表改好了") {
		t.Fatalf("read = %q", read)
	}
	var notes, unprofiled int
	if err := h.pool.QueryRow(`SELECT count(*), count(*) FILTER (WHERE profiled_at IS NULL) FROM twin_notes WHERE tenant_id=$1`, b.TenantID).Scan(&notes, &unprofiled); err != nil || notes != 2 || unprofiled != 0 {
		t.Fatalf("notes=%d unprofiled=%d err=%v", notes, unprofiled, err)
	}
}

// A report is read with its pictures: a point says which one it is drawn on, a recording's words carry the time and come
// with the frames of what was pointed at; when the pictures cannot be read, the words still are.
func TestTwinReadsAReportWithItsPicturesAgainstPostgres(t *testing.T) {
	h, b, backend, _ := twinFixture(t)
	ctx := context.Background()
	backend.answerFor = func(req ai.Request) string {
		switch {
		case strings.Contains(req.SystemPrompt, "You collect what shows how this person reviews"):
			if len(req.Images) > 0 && strings.Contains(req.Prompt, "圖壞了") {
				return "看不了"
			}
			if strings.Contains(req.Prompt, "圖壞了") {
				return `{"notes":[{"item":"M1","part":"catch","saw":"某個東西","want":"拿掉","quote":"圖壞了"}]}`
			}
			return `{"notes":[{"item":"M1","part":"catch","saw":"標題旁的暫停鈕","want":"拿掉","quote":"這個拿掉"}]}`
		case strings.Contains(req.SystemPrompt, "You keep the list of how one person reviews"):
			return `{"lines":[{"line":"","part":"catch","text":"用不到的按鈕拿掉","remarks":[1]}]}`
		}
		return "{}"
	}
	send := func(id, text string) {
		t.Helper()
		rev := webReview(t, h, b, "列表改好了")
		report := &HumanReport{ID: id, ReviewID: rev.ID, From: &ReportSender{Kind: "account", TenantID: b.TenantID},
			Notes: []json.RawMessage{json.RawMessage(`{"id":"n1","text":"` + text + `","image":"file_0"}`)},
			Recordings: []json.RawMessage{json.RawMessage(`{"id":"rec-1","transcript":[{"startMs":3000,"endMs":4000,"text":"沒有返回到我點的位置"}],
				"aiView":{"status":"ready","images":[{"file":"view_0","kind":"sheet","label":"overview"},{"file":"view_1","kind":"laser","atMs":3100,"label":"Recording 0:03 laser pointer circling"}]}}`)},
			Files: map[string]ReportFile{"file_0": {Key: "k/circled", ContentType: "image/png"}, "view_0": {Key: "k/sheet", ContentType: "image/jpeg"}, "view_1": {Key: "k/laser", ContentType: "image/jpeg"}}}
		raw, _ := json.Marshal(report)
		if _, err := h.pool.Exec(`INSERT INTO box_messages(tenant_id,box_id,sender,text,images,report,report_id) VALUES($1,$2,'human','x','[]',$3,$4)`, b.TenantID, b.ID, raw, id); err != nil {
			t.Fatal(err)
		}
		h.svc.addTwinReport(ctx, reportTarget{tenantID: b.TenantID, box: b}, report)
	}
	saw := func(want string) func() bool {
		return func() bool {
			var n int
			return h.pool.QueryRow(`SELECT count(*) FROM twin_notes WHERE tenant_id=$1 AND saw=$2 AND profiled_at IS NOT NULL`, b.TenantID, want).Scan(&n) == nil && n == 1
		}
	}
	send("rep-1", "這個拿掉")
	waitFor(t, "the remark read from the picture", saw("標題旁的暫停鈕"))
	backend.mu.Lock()
	first := backend.prompts[0]
	backend.mu.Unlock()
	if len(first.Images) != 2 || !strings.Contains(first.Images[0], "k/circled") || !strings.Contains(first.Images[1], "k/laser") {
		t.Fatalf("images = %q", first.Images)
	}
	for _, want := range []string{"- 這個拿掉 (drawn on IMG 1)", "0:03 沒有返回到我點的位置", "IMG 1: the picture that point was drawn on", "IMG 2: Recording 1: Recording 0:03 laser pointer circling"} {
		if !strings.Contains(first.Prompt, want) {
			t.Fatalf("missing %q in %s", want, first.Prompt)
		}
	}
	if !strings.Contains(first.SystemPrompt, `"want" in Traditional Chinese`) {
		t.Fatalf("no language: %s", first.SystemPrompt)
	}
	send("rep-2", "圖壞了")
	waitFor(t, "the remark read from the words alone", saw("某個東西"))

	// the next version: the twin gets the words on the last one, and the thing read from the picture
	rev := webReview(t, h, b, "再一版")
	about, err := h.svc.twinBrief(ctx, b, rev)
	_, brief := twin.TwinPrompt(about)
	if err != nil || !strings.Contains(brief, "  - 標題旁的暫停鈕 → 拿掉") {
		t.Fatalf("brief = %s %v", brief, err)
	}
}

// Points the twin picked go to the AI only when ticked, as a report of the twin's own that the twin does not learn from.
// One the person left unticked was thrown out, so it is remembered, not raised again on this line of work, and learned
// from. Passing the version throws out the points they saw too. What the person sends themselves settles nothing.
func TestTwinRemembersThePointsThePersonThrewOutAgainstPostgres(t *testing.T) {
	h, b, backend, owner := twinFixture(t)
	ctx := context.Background()
	backend.answerFor = func(req ai.Request) string {
		switch {
		case strings.Contains(req.SystemPrompt, "You collect what shows how this person reviews"):
			return `{"notes":[{"item":"M1","part":"catch","saw":"標題","want":"縮小一半","quote":"標題縮小一半"}]}`
		case strings.Contains(req.SystemPrompt, "You keep the list of how one person reviews"):
			if remark := regexp.MustCompile(`(?m)^(\d+)\. \[[^\]]*thrown out\] 沒有說明文字$`).FindStringSubmatch(req.Prompt); remark != nil {
				return `{"lines":[{"line":"","part":"pass","text":"不在意有沒有說明","remarks":[` + remark[1] + `]}]}`
			}
			return `{"lines":[]}`
		}
		return "{}"
	}
	give := func(points ...string) *Review {
		t.Helper()
		rev := webReview(t, h, b, "新的一版")
		if _, err := h.pool.Exec(`INSERT INTO twin_runs(review_id,tenant_id,box_id,status) VALUES($1,$2,$3,'ready')`, rev.ID, b.TenantID, b.ID); err != nil {
			t.Fatal(err)
		}
		for i, text := range points {
			if _, err := h.pool.Exec(`INSERT INTO twin_findings(id,review_id,position,step,text) VALUES($1,$2,$3,1,$4)`, rev.ID+string(rune('a'+i)), rev.ID, i, text); err != nil {
				t.Fatal(err)
			}
		}
		return rev
	}
	post := func(action, body string, headers map[string]string) (int, string) {
		t.Helper()
		return h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/twin/"+action, owner, []byte(body), headers)
	}
	see := func(rev *Review) {
		t.Helper()
		if code, body := post("seen", `{"reviewId":"`+rev.ID+`"}`, nil); code != http.StatusOK {
			t.Fatalf("seen: %d %s", code, body)
		}
	}
	outcomes := func(rev *Review) string {
		t.Helper()
		code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/twin?review="+rev.ID, owner, nil, nil)
		var view struct{ Findings []twinFindingView }
		if err := json.Unmarshal([]byte(body), &view); err != nil || code != http.StatusOK {
			t.Fatalf("twin: %d %s", code, body)
		}
		var out []string
		for _, f := range view.Findings {
			out = append(out, f.Outcome)
		}
		return strings.Join(out, ",")
	}
	removed := func() string {
		t.Helper()
		var text string
		if err := h.pool.QueryRow(`SELECT COALESCE(string_agg(saw, '|' ORDER BY created_at, position), '') FROM twin_notes WHERE tenant_id=$1 AND part='removed'`, b.TenantID).Scan(&text); err != nil {
			t.Fatal(err)
		}
		return text
	}
	mine := &ReportSender{Kind: "account", TenantID: b.TenantID}
	target := reportTarget{tenantID: b.TenantID, box: b}

	rev := give("間距太大", "標題太大", "沒有說明文字")
	if got := outcomes(rev); got != ",," {
		t.Fatalf("before anything was sent: %q", got)
	}
	// the person's own report holds their own words and leaves the twin's points as they are
	h.svc.addTwinReport(ctx, target, &HumanReport{ID: "rep-1", ReviewID: rev.ID, Text: "標題縮小一半", From: mine})
	if got := outcomes(rev); got != ",," {
		t.Fatalf("after the person's own report: %q", got)
	}
	if code, body := post("send", `{"reviewId":"`+rev.ID+`","points":[]}`, nil); code != http.StatusBadRequest {
		t.Fatalf("nothing ticked: %d %s", code, body)
	}
	for range 2 { // pressing again changes nothing
		if code, body := post("send", `{"reviewId":"`+rev.ID+`","points":["`+rev.ID+`a","`+rev.ID+`b"]}`, nil); code != http.StatusOK || !strings.Contains(body, `"reportId":"twin-`+rev.ID+`"`) {
			t.Fatalf("send: %d %s", code, body)
		}
	}
	if got := outcomes(rev); got != "sent,sent,removed" {
		t.Fatalf("after sending: %q", got)
	}
	if got := removed(); got != "沒有說明文字" {
		t.Fatalf("removed = %q", got)
	}
	var text, kind string
	var count, learned int
	if err := h.pool.QueryRow(`SELECT text, report->'from'->>'kind', jsonb_array_length(report->'notes'::text) FROM box_messages WHERE tenant_id=$1 AND report_id=$2`, b.TenantID, "twin-"+rev.ID).Scan(&text, &kind, &count); err != nil {
		t.Fatal(err)
	}
	if kind != SenderTwin || count != 2 || !strings.Contains(text, "picked by the person's review twin") || strings.Contains(text, "沒有說明文字") {
		t.Fatalf("what the AI gets: from=%s notes=%d %s", kind, count, text)
	}
	if err := h.pool.QueryRow(`SELECT count(*) FROM twin_corpus WHERE tenant_id=$1 AND (text LIKE '%間距太大%' OR report_id=$2)`, b.TenantID, "twin-"+rev.ID).Scan(&learned); err != nil || learned != 0 {
		t.Fatalf("the twin learns from its own points: %d %v", learned, err)
	}
	if rounds, err := h.svc.store.twinRounds(ctx, b.TenantID, b.ID); err != nil || strings.Contains(fmt.Sprint(rounds), "間距太大") {
		t.Fatalf("the twin's points among the person's reports: %v %v", rounds, err)
	}
	waitFor(t, "the line about what they let go", func() bool {
		rules := getTwinSettingsView(t, h, owner).Rules
		return len(rules) == 1 && rules[0].Part == twin.PartPass && len(rules[0].Sources) == 1 &&
			rules[0].Sources[0].Quote == "沒有說明文字" && rules[0].Sources[0].Where == twinRemovedLabels["zh-Hant"]
	})

	// passed without the points on screen, or by someone else: not thrown out; seen and then passed by the owner: thrown out
	if _, err := h.svc.FinishReview(ctx, b, give("人沒看到的").ID, mine); err != nil {
		t.Fatal(err)
	}
	rev = give("日期寫法不一致")
	see(rev)
	if _, err := h.svc.FinishReview(ctx, b, rev.ID, &ReportSender{Kind: "guest", Name: "同事"}); err != nil {
		t.Fatal(err)
	}
	rev = give("按鈕顏色太淡")
	see(rev)
	if _, err := h.svc.FinishReview(ctx, b, rev.ID, mine); err != nil {
		t.Fatal(err)
	}
	if got := removed(); got != "沒有說明文字|按鈕顏色太淡" {
		t.Fatalf("removed = %q", got)
	}
	about, err := h.svc.twinBrief(ctx, b, webReview(t, h, b, "再一版"))
	_, brief := twin.TwinPrompt(about)
	if err != nil || !strings.Contains(brief, "never raise them again:\n- 按鈕顏色太淡\n- 沒有說明文字\n") {
		t.Fatalf("brief = %s %v", brief, err)
	}
}

// The twin's points and the person's words are kept in two reports, also when a page sent them in one: a point the person
// reworded is theirs, a report with nothing else in it is the twin's as a whole. Reports stored with both are taken
// apart when the server starts, once, and are not given to the AI again.
func TestTwinPointsLeaveThePersonsReportAgainstPostgres(t *testing.T) {
	h, b, _, owner := twinFixture(t)
	ctx := context.Background()
	give := func() *Review {
		t.Helper()
		rev := webReview(t, h, b, "新的一版")
		if _, err := h.pool.Exec(`INSERT INTO twin_runs(review_id,tenant_id,box_id,status) VALUES($1,$2,$3,'ready')`, rev.ID, b.TenantID, b.ID); err != nil {
			t.Fatal(err)
		}
		for i, text := range []string{"間距太大", "標題太大", "沒有說明文字"} {
			if _, err := h.pool.Exec(`INSERT INTO twin_findings(id,review_id,position,step,text) VALUES($1,$2,$3,1,$4)`, rev.ID+string(rune('a'+i)), rev.ID, i, text); err != nil {
				t.Fatal(err)
			}
		}
		return rev
	}
	note := func(id, text, image string) json.RawMessage {
		raw, _ := json.Marshal(map[string]string{"id": id, "text": text, "image": image})
		return raw
	}
	mixed := func(rev *Review, id, text string) HumanReport {
		return HumanReport{ID: id, ReviewID: rev.ID, Text: text, Recordings: []json.RawMessage{}, Notes: []json.RawMessage{
			note("twin-"+rev.ID+"a", "間距太大", "file_0"), note("twin-"+rev.ID+"b", "標題太大，縮小一半", ""), note("n1", "這個拿掉", "file_1")}}
	}
	// every report on a version: who it is from, its text, its notes and pictures, and whether the AI has it
	stored := func(rev *Review) string {
		t.Helper()
		rows, err := h.pool.Query(`SELECT report, images, delivered_at IS NOT NULL FROM box_messages WHERE tenant_id=$1 AND report->>'reviewId'=$2 ORDER BY report->'from'->>'kind'`, b.TenantID, rev.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var raw, images []byte
			var delivered bool
			if err := rows.Scan(&raw, &images, &delivered); err != nil {
				t.Fatal(err)
			}
			var r HumanReport
			var pictures []MessageImage
			if json.Unmarshal(raw, &r) != nil || json.Unmarshal(images, &pictures) != nil {
				t.Fatalf("stored report: %s %s", raw, images)
			}
			line := r.From.Kind + " " + r.ID + " " + r.Text + ":"
			for _, n := range r.Notes {
				var v struct{ ID, Text string }
				_ = json.Unmarshal(n, &v)
				line += " " + strings.ReplaceAll(v.ID, rev.ID, "") + "=" + v.Text
			}
			out = append(out, fmt.Sprintf("%s files=%d pictures=%d delivered=%v", line, len(r.Files), len(pictures), delivered))
		}
		return strings.Join(out, "\n")
	}
	outcomes := func(rev *Review) string {
		t.Helper()
		var out string
		if err := h.pool.QueryRow(`SELECT string_agg(outcome, ',' ORDER BY position) FROM twin_findings WHERE review_id=$1`, rev.ID).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	rev := give()
	files := map[string][]byte{"file_0": []byte("\x89PNG\r\n\x1a\n0"), "file_1": []byte("\x89PNG\r\n\x1a\n1")}
	for range 2 { // sent again after a lost answer: the same two reports
		if out := postReport(t, h, owner, b.ID, mixed(rev, "rep-1", "整頁再清爽一點"), files); out.Code != http.StatusOK || !strings.Contains(out.Body.String(), `"reportId":"rep-1"`) {
			t.Fatalf("report: %d %s", out.Code, out.Body.String())
		}
	}
	if got := stored(rev); got != "account rep-1 整頁再清爽一點: b=標題太大，縮小一半 n1=這個拿掉 files=1 pictures=1 delivered=false\n"+
		"twin twin-rep-1 : twin-a=間距太大 files=1 pictures=1 delivered=false" {
		t.Fatalf("stored:\n%s", got)
	}
	if got := outcomes(rev); got != "sent,sent,removed" {
		t.Fatalf("outcomes = %q", got)
	}

	rev = give()
	only := HumanReport{ID: "rep-2", ReviewID: rev.ID, Notes: []json.RawMessage{note("twin-"+rev.ID+"a", "間距太大", "")}, Recordings: []json.RawMessage{}}
	if out := postReport(t, h, owner, b.ID, only, nil); out.Code != http.StatusOK || !strings.Contains(out.Body.String(), `"reportId":"rep-2"`) {
		t.Fatalf("only the twin's: %d %s", out.Code, out.Body.String())
	}
	if got := stored(rev); got != "twin rep-2 : twin-a=間距太大 files=0 pictures=0 delivered=false" {
		t.Fatalf("stored:\n%s", got)
	}

	rev = give()
	old := mixed(rev, "rep-3", "")
	old.From = &ReportSender{Kind: SenderAccount, TenantID: b.TenantID}
	old.Files = map[string]ReportFile{"file_0": {Key: "k/0", ContentType: "image/png"}, "file_1": {Key: "k/1", ContentType: "image/png"}}
	raw, _ := json.Marshal(old)
	if _, err := h.pool.Exec(`INSERT INTO box_messages(tenant_id,box_id,sender,text,images,report,report_id,delivered_at) VALUES($1,$2,'human','x','[]',$3,'rep-3',now())`, b.TenantID, b.ID, raw); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		h.svc.ResumeTwinRuns(ctx)
		if got := stored(rev); got != "account rep-3 : b=標題太大，縮小一半 n1=這個拿掉 files=1 pictures=1 delivered=true\n"+
			"twin twin-rep-3 : twin-a=間距太大 files=1 pictures=1 delivered=true" {
			t.Fatalf("stored:\n%s", got)
		}
	}
}

// The profile changes with every report: a remark goes behind the line about the same thing, and lines are reworded,
// merged and dropped as answered; the remarks behind a line the person deleted are not brought up again.
func TestTwinProfileGrowsWithEachReportAgainstPostgres(t *testing.T) {
	h, _, backend, owner := twinFixture(t)
	answers := []string{
		`{"lines":[{"line":"","part":"catch","text":"按鈕太多就拿掉","remarks":[1]},{"line":"","part":"like","text":"畫面簡單","remarks":[9]}]}`,
		`{"lines":[{"line":"","part":"catch","text":"入口重複就合併","remarks":[1]}]}`,
		`{"lines":[{"line":"L1","part":"catch","text":"按鈕、入口太多就拿掉","remarks":[1]}],"drop":[{"line":"L2","into":"L1"}]}`,
		`{"lines":[]}`,
	}
	turn, seen := 0, []string{}
	backend.answerFor = func(req ai.Request) string {
		switch {
		case strings.Contains(req.SystemPrompt, "You collect what shows how this person reviews"):
			return `{"notes":[{"item":"M1","part":"catch","saw":"第` + string(rune('1'+turn)) + `句","want":"拿掉","quote":"拿掉"}]}`
		case strings.Contains(req.SystemPrompt, "You keep the list of how one person reviews"):
			seen = append(seen, req.Prompt)
			turn++
			return answers[turn-1]
		}
		return "{}"
	}
	report := func(id string, done func([]twin.Rule) bool) []twin.Rule {
		t.Helper()
		before := func() int { backend.mu.Lock(); defer backend.mu.Unlock(); return turn }()
		if code, body := h.call(h.rest, http.MethodPost, "/v1/twin/corpus", owner, []byte(`{"items":[{"kind":"report","reportId":"`+id+`","text":"`+id+` 拿掉"}]}`), nil); code != http.StatusOK {
			t.Fatalf("corpus: %d %s", code, body)
		}
		waitFor(t, "the update after "+id, func() bool {
			backend.mu.Lock()
			now := turn
			backend.mu.Unlock()
			return now == before+1 && done(getTwinSettingsView(t, h, owner).Rules)
		})
		return getTwinSettingsView(t, h, owner).Rules
	}
	report("r1", func(r []twin.Rule) bool { return len(r) == 1 })
	report("r2", func(r []twin.Rule) bool { return len(r) == 2 })
	rules := report("r3", func(r []twin.Rule) bool { return len(r) == 1 })
	if rules[0].Text != "按鈕、入口太多就拿掉" || len(rules[0].Sources) != 3 {
		t.Fatalf("rules = %+v", rules)
	}
	if code, body := h.call(h.rest, http.MethodDelete, "/v1/twin/rules/"+rules[0].ID, owner, nil, nil); code != http.StatusOK {
		t.Fatalf("delete rule: %d %s", code, body)
	}
	report("r4", func(r []twin.Rule) bool { return len(r) == 0 })
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if !strings.Contains(seen[2], "L1 [catch, 1] 按鈕太多就拿掉") || !strings.Contains(seen[3], "Lines the person deleted:\n- 按鈕、入口太多就拿掉") || strings.Contains(seen[3], "第1句") || !strings.Contains(seen[3], "第4句") {
		t.Fatalf("seen = %q", seen)
	}
}

// Two servers place the same remarks at once: the slower one finds them taken before it writes and starts over from the
// profile as it is now, so there is one line and not two.
func TestTwinProfileStartsOverWhenAnotherServerPlacedTheRemarksAgainstPostgres(t *testing.T) {
	h, b, backend, _ := twinFixture(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		if _, err := h.pool.Exec(query, args...); err != nil {
			t.Error(err)
		}
	}
	for _, id := range []string{"n1", "n2"} {
		exec(`INSERT INTO twin_corpus(id,tenant_id,kind,text,hash,read_at) VALUES($1,$2,'report','x',$1,now())`, "c-"+id, b.TenantID)
		exec(`INSERT INTO twin_notes(id,tenant_id,corpus_id,part,saw,want,quote) VALUES($1,$2,$3,'catch',$1,'拿掉','x')`, id, b.TenantID, "c-"+id)
	}
	var seen []string
	backend.answerFor = func(req ai.Request) string {
		seen = append(seen, req.Prompt)
		if len(seen) == 1 {
			exec(`INSERT INTO twin_rules(id,tenant_id,part,text) VALUES('k1',$1,'catch','多的拿掉')`, b.TenantID)
			exec(`UPDATE twin_notes SET profiled_at=now(), rule_id='k1' WHERE id='n1'`)
			return `{"lines":[{"line":"","part":"catch","text":"多出來的拿掉","remarks":[1,2]}]}`
		}
		return `{"lines":[{"line":"L1","remarks":[1]}]}`
	}
	if err := h.svc.updateTwinProfile(ctx, b.TenantID, "m1"); err != nil {
		t.Fatal(err)
	}
	rules, err := h.svc.store.twinRules(ctx, b.TenantID)
	if err != nil || len(rules) != 1 || rules[0].ID != "k1" || rules[0].Remarks != 2 {
		t.Fatalf("rules = %+v %v", rules, err)
	}
	if len(seen) != 2 || !strings.Contains(seen[1], "L1 [catch, 1] 多的拿掉") || strings.Contains(seen[1], "n1 →") {
		t.Fatalf("seen = %q", seen)
	}
}

func TestSpread(t *testing.T) {
	for _, c := range []struct {
		n    int
		want []int
	}{{5, []int{1, 2, 3, 4}}, {2, []int{1, 3}}, {0, []int{}}, {-1, []int{}}} {
		if got := spread([]int{1, 2, 3, 4}, c.n); !slices.Equal(got, c.want) {
			t.Errorf("spread %d = %v", c.n, got)
		}
	}
}
