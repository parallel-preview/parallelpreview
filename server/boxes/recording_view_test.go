package boxes

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRecordingViewer stands in for the hosted recording viewer: records the recordings it gets and returns two images (contact sheet, the laser-pointer moment) and a description.
type fakeRecordingViewer struct {
	mu      sync.Mutex
	views   []map[string]any
	frames  []string
	owner   string
	status  string
	readyAt time.Time // before this it answers "still rendering" at once
	hang    bool      // never answers, until the caller runs out of time
}

func testJPEG(t *testing.T) string {
	t.Helper()
	var out bytes.Buffer
	if err := jpeg.Encode(&out, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(out.Bytes())
}

func (f *fakeRecordingViewer) RecordingView(ctx context.Context, member, owner string, recording any, lang string, _ time.Duration) (*RecordingView, error) {
	if f.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := json.Marshal(recording)
	var source map[string]any
	_ = json.Unmarshal(raw, &source)
	source["_lang"], source["_member"] = lang, member
	f.views = append(f.views, source)
	f.owner = owner
	if f.status != "" {
		return &RecordingView{Status: f.status, Done: 1, Total: 5}, nil
	}
	if time.Now().Before(f.readyAt) {
		return &RecordingView{Status: "preparing", Done: 1, Total: 5}, nil
	}
	data := base64.StdEncoding.EncodeToString([]byte("not an image"))
	return &RecordingView{Status: "ready", Text: "[Screen recording] rec-1 (0:09)\nTo see the full-size screen at another moment: call sandbox_report …", Images: []RecordingImage{
		{Kind: "sheet", Label: "Recording 0:00–0:09 overview (4 frames)", Data: frameData, ContentType: "image/jpeg", Width: 1292, Height: 692},
		{Kind: "laser", AtMs: 3880, Label: "Recording 0:03 laser pointer circling 「Pay」", Data: frameData, ContentType: "image/jpeg", Width: 780, Height: 1688},
		{Kind: "tap", AtMs: 6000, Label: "skipped: not an image", Data: data, ContentType: "image/jpeg"},
	}}, nil
}

var frameData string

func (f *fakeRecordingViewer) RecordingFrame(_ context.Context, _, _ string, recording any, at, _ string) (*RecordingImage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frames = append(f.frames, at)
	return &RecordingImage{Kind: "frame", AtMs: 20000, Label: "Recording 0:20", Data: frameData, ContentType: "image/jpeg"}, nil
}

// Review recordings: on submit the recording viewer is asked to capture frames (given the video's presigned URL and the raw
// action log); the images are stored as report files and the recording gets an aiView. Reading the report hands over the
// description and labeled images; sandbox_report fetches one more frame; recordings with an aiView are not captured again; audio-only recordings are not captured.
func TestRecordingViewsAgainstPostgres(t *testing.T) {
	frameData = testJPEG(t)
	h := newHarness(t)
	viewer := &fakeRecordingViewer{}
	h.svc.recordingViews = viewer
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "view-owner", PlanPro, 95201)
	b := h.readyBox(tenant, nil, []string{FeatureTargetPort, FeatureScenePorts, FeatureWebMark, FeatureReviewBar})
	report := HumanReport{ID: "view-report", Recordings: []json.RawMessage{
		json.RawMessage(`{"id":"rec-1","video":"screen","startedAt":1791015278000,"durationMs":9000,"transcript":[{"startMs":1000,"endMs":2000,"text":"this button"}],"events":[{"kind":"laser","at":1791015282000,"shape":"circle","targets":[{"selector":"button#pay","text":"Pay"}]}]}`),
		json.RawMessage(`{"id":"rec-2","audio":"voice","startedAt":1791015290000,"durationMs":3000,"transcript":[],"events":[]}`),
	}}
	files := map[string][]byte{"screen": []byte("\x00\x00\x00\x18ftypisom"), "voice": []byte("\x00\x00\x00\x18ftypM4A ")}
	if w := postReport(t, h, key, b.ID, report, files); w.Code != http.StatusOK {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	var stored HumanReport
	var view recordingAIView
	for i := 0; i < 100 && view.Status == ""; i++ {
		time.Sleep(20 * time.Millisecond)
		stored, _, _ = storedReport(t, h, "view-report")
		fields, _ := recordingFields(stored.Recordings[0])
		if v := recordingView(fields); v != nil {
			view = *v
		}
	}
	if view.Status != "ready" || len(view.Images) != 2 || view.Images[1].Kind != "laser" || !strings.Contains(view.Images[1].Label, "circling 「Pay」") {
		t.Fatalf("captured images should be recorded on the recording (the non-image one is not stored): %+v", view)
	}
	if file := stored.Files[view.Images[0].File]; file.ContentType != "image/jpeg" || !strings.Contains(file.Key, "/reports/") {
		t.Fatalf("images stored as report files: %+v %+v", view.Images[0], stored.Files)
	}
	viewer.mu.Lock()
	sent := viewer.views
	viewer.mu.Unlock()
	if len(sent) != 1 || viewer.owner != "ps:"+tenant.TenantID || sent[0]["_lang"] != "English" || !strings.Contains(sent[0]["video"].(map[string]any)["url"].(string), "/get/") ||
		sent[0]["id"] != "rec-1" || !strings.Contains(string(mustJSON(sent[0]["events"])), "button#pay") {
		t.Fatalf("recording sent to the viewer: %+v", sent)
	}

	contents, err := h.svc.RecordingViewContents(ctx, &stored, nil)
	if err != nil || len(contents) != 1 || len(contents[0].Images) != 2 || !strings.HasPrefix(contents[0].Text, "[Screen recording]") || contents[0].Images[0].ContentType != "image/jpeg" {
		t.Fatalf("content handed to the AI: %+v %v", contents, err)
	}
	if pending := h.svc.EnsureRecordingViews(ctx, tenant.TenantID, "view-report", time.Second); len(pending) != 0 {
		t.Fatalf("all captured: %v", pending)
	}
	viewer.mu.Lock()
	again := len(viewer.views)
	viewer.mu.Unlock()
	if again != 1 {
		t.Fatalf("no recapture with an aiView, no capture for audio-only: %d", again)
	}

	frame, err := h.svc.RecordingFrame(ctx, tenant.TenantID, "view-report", "rec-1", "0:20")
	if err != nil || frame.Label != "Recording 0:20" {
		t.Fatalf("extra frame: %+v %v", frame, err)
	}
	if _, err := h.svc.RecordingFrame(ctx, tenant.TenantID, "view-report", "rec-2", "0:01"); err == nil || !strings.Contains(err.Error(), "voice only") {
		t.Fatalf("audio-only recordings cannot fetch a frame: %v", err)
	}
	if _, err := h.svc.RecordingFrame(ctx, "someone-else", "view-report", "rec-1", "0:01"); err == nil {
		t.Fatal("another tenant's report must not be readable")
	}
}

// The viewer is still capturing: no aiView is recorded, the pending recording id is returned, and the AI is told it is still being prepared.
func TestRecordingViewStillPreparingAgainstPostgres(t *testing.T) {
	frameData = testJPEG(t)
	h := newHarness(t)
	viewer := &fakeRecordingViewer{status: "preparing"}
	h.svc.recordingViews = viewer
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "view-pending", PlanPro, 95202)
	b := h.readyBox(tenant, nil, []string{FeatureTargetPort, FeatureScenePorts, FeatureWebMark, FeatureReviewBar})
	report := HumanReport{ID: "pending-report", Recordings: []json.RawMessage{json.RawMessage(`{"id":"rec-1","video":"screen","startedAt":1791015278000,"durationMs":9000}`)}}
	if w := postReport(t, h, key, b.ID, report, map[string][]byte{"screen": []byte("\x00\x00\x00\x18ftypisom")}); w.Code != http.StatusOK {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	pending := h.svc.EnsureRecordingViews(ctx, tenant.TenantID, "pending-report", time.Second)
	if len(pending) != 1 || pending[0] != "rec-1" {
		t.Fatalf("still capturing: %v", pending)
	}
	stored, _, _ := storedReport(t, h, "pending-report")
	contents, err := h.svc.RecordingViewContents(ctx, &stored, pending)
	if err != nil || len(contents) != 1 || !contents[0].Pending {
		t.Fatalf("the AI should be told it is still capturing: %+v %v", contents, err)
	}
}

// A recording still rendering is asked for again until it is ready. When time runs out, those still rendering and those not asked for yet are all
// listed, so the AI knows the images are not there yet.
func TestEnsureRecordingViewsAsksUntilReadyAgainstPostgres(t *testing.T) {
	frameData = testJPEG(t)
	h := newHarness(t)
	h.svc.recordingViewEvery = 20 * time.Millisecond
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "view-wait", PlanPro, 95203)
	b := h.readyBox(tenant, nil, []string{FeatureTargetPort, FeatureScenePorts, FeatureWebMark, FeatureReviewBar})
	report := HumanReport{ID: "wait-report", Recordings: []json.RawMessage{
		json.RawMessage(`{"id":"rec-1","video":"screen","startedAt":1791015278000,"durationMs":9000}`),
		json.RawMessage(`{"id":"rec-2","video":"screen","startedAt":1791015290000,"durationMs":3000}`),
	}}
	// No renderer yet when it is sent: the background round renders nothing, and everything below was asked for by EnsureRecordingViews
	if w := postReport(t, h, key, b.ID, report, map[string][]byte{"screen": []byte("\x00\x00\x00\x18ftypisom")}); w.Code != http.StatusOK {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	h.svc.recordingViews = &fakeRecordingViewer{hang: true}
	if pending := h.svc.EnsureRecordingViews(ctx, tenant.TenantID, report.ID, 200*time.Millisecond); !slices.Equal(pending, []string{"rec-1", "rec-2"}) {
		t.Fatalf("the first used up the time; the second, never asked for, is still rendering too: %v", pending)
	}
	viewer := &fakeRecordingViewer{readyAt: time.Now().Add(300 * time.Millisecond)}
	h.svc.recordingViews = viewer
	if pending := h.svc.EnsureRecordingViews(ctx, tenant.TenantID, report.ID, 10*time.Second); len(pending) != 0 {
		t.Fatalf("should wait until rendered: %v", pending)
	}
	stored, _, _ := storedReport(t, h, report.ID)
	contents, err := h.svc.RecordingViewContents(ctx, &stored, nil)
	if err != nil || len(contents) != 2 || len(contents[0].Images) != 2 || len(contents[1].Images) != 2 {
		t.Fatalf("both recordings should have images: %+v %v", contents, err)
	}
	if asked := len(viewer.views); asked < 4 || asked > 40 {
		t.Fatalf("still rendering is asked again after a pause; asked %d times", asked)
	}
}
