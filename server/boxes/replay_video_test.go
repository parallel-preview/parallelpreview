package boxes

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func gzipped(t *testing.T, s string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte(s))
	_ = zw.Close()
	return buf.Bytes()
}

type storedReplayRecording struct {
	ID            string `json:"id"`
	Video         string `json:"video"`
	Replay        string `json:"replay"`
	ReplayVideo   string `json:"replayVideo"`
	VideoHasAudio bool   `json:"videoHasAudio"`
}

func storedReport(t *testing.T, h *harness, reportID string) (HumanReport, string, []storedReplayRecording) {
	t.Helper()
	var raw []byte
	var text string
	if err := h.pool.QueryRow(`SELECT report, text FROM box_messages WHERE report_id=$1`, reportID).Scan(&raw, &text); err != nil {
		t.Fatal(err)
	}
	var report HumanReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	var recs []storedReplayRecording
	for _, item := range report.Recordings {
		var rec storedReplayRecording
		_ = json.Unmarshal(item, &rec)
		recs = append(recs, rec)
	}
	return report, text, recs
}

const replayEvents = `[{"type":4,"data":{"href":"https://demo.example/","width":390,"height":844},"timestamp":1791015278000},{"type":3,"data":{},"timestamp":1791015283000}]`

func replayReport(id string) HumanReport {
	return HumanReport{ID: id, Recordings: []json.RawMessage{json.RawMessage(
		`{"id":"rec-1","audio":"voice","replay":"replay","startedAt":1791015278071,"durationMs":5100,"transcript":[],"events":[]}`)}}
}

// Review in the browser: the report carries a replay; if the box can play it, "video in progress" is recorded first, and ReplayRenderer asks the box to render it and fills in the video.
func TestBrowserReviewReplayBecomesScreenVideoAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "replay-owner", PlanPro, 95101)
	b := h.readyBox(tenant, nil, []string{FeatureTargetPort, FeatureScenePorts, FeatureWebMark, FeatureReviewBar, FeatureReplayRender})
	files := map[string][]byte{"voice": []byte("\x00\x00\x00\x18ftypisom"), "replay": gzipped(t, replayEvents)}
	if w := postReport(t, h, key, b.ID, replayReport("replay-report"), files); w.Code != http.StatusOK {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	report, text, recs := storedReport(t, h, "replay-report")
	if recs[0].ReplayVideo != "pending" || report.Files["replay"].ContentType != "application/gzip" || !strings.Contains(text, "still being made") {
		t.Fatalf("submitting must record video in progress: %+v %+v %q", recs, report.Files, text)
	}

	r := NewReplayRenderer(h.svc)
	r.poll = time.Millisecond
	r.tick(ctx)
	report, text, recs = storedReport(t, h, "replay-report")
	video, ok := report.Files[recs[0].Video]
	if recs[0].Video != "replay_rec-1" || !ok || video.ContentType != "video/mp4" || !strings.HasSuffix(video.Key, "-replay-rec-1.mp4") ||
		!recs[0].VideoHasAudio || recs[0].ReplayVideo != "" {
		t.Fatalf("once rendered, video must be filled in and replayVideo removed: %+v %+v", recs, report.Files)
	}
	if strings.Contains(text, "still being made") || !strings.HasPrefix(text, "Review feedback:") {
		t.Fatalf("once rendered, the message must not tell the AI to wait for the video: %q", text)
	}
	h.boxd.mu.Lock()
	renders, uploads := h.boxd.replayRenders, h.boxd.replayUploads
	h.boxd.mu.Unlock()
	if len(renders) != 1 || !strings.Contains(renders[0].ReplayURL, "/get/") || renders[0].AudioURL == "" || renders[0].StartedAt != 1791015278071 ||
		len(uploads) != 1 || uploads[0]["id"] != renders[0].ID || !strings.Contains(uploads[0]["videoUrl"], "/put/") {
		t.Fatalf("the box must get the replay, audio and start time, then the upload URL once rendered: %+v %+v", renders, uploads)
	}
	r.tick(ctx)
	h.boxd.mu.Lock()
	again := len(h.boxd.replayRenders)
	h.boxd.mu.Unlock()
	if again != 1 {
		t.Fatalf("an already rendered replay is not rendered again: %d", again)
	}
}

// The box cannot play it (old image): the replay is still accepted, but no video in progress is recorded; a replay file cannot pass as audio.
func TestReplayWithoutRendererStaysAReplayAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "replay-old-box", PlanPro, 95102)
	b := h.readyBox(tenant, nil, []string{FeatureTargetPort, FeatureScenePorts, FeatureWebMark, FeatureReviewBar})
	files := map[string][]byte{"voice": []byte("\x00\x00\x00\x18ftypisom"), "replay": gzipped(t, replayEvents)}
	if w := postReport(t, h, key, b.ID, replayReport("old-box-report"), files); w.Code != http.StatusOK {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	if _, text, recs := storedReport(t, h, "old-box-report"); recs[0].ReplayVideo != "" || strings.Contains(text, "still being made") {
		t.Fatalf("not queued when the box cannot play it: %+v %q", recs, text)
	}
	bad := replayReport("bad-report")
	bad.Recordings[0] = json.RawMessage(`{"id":"rec-1","audio":"replay","durationMs":5100}`)
	if w := postReport(t, h, key, b.ID, bad, files); w.Code != http.StatusBadRequest {
		t.Fatalf("gzip posing as audio must get 400: %d %s", w.Code, w.Body.String())
	}
	fake := replayReport("fake-replay")
	if w := postReport(t, h, key, b.ID, fake, map[string][]byte{"voice": files["voice"], "replay": files["voice"]}); w.Code != http.StatusBadRequest {
		t.Fatalf("replay must be gzip: %d %s", w.Code, w.Body.String())
	}
}

// The box stopped, or the box failed to render: failed is recorded; audio and other attachments are unchanged.
func TestReplayRendererGivesUpAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "replay-give-up", PlanPro, 95103)
	b := h.readyBox(tenant, nil, []string{FeatureTargetPort, FeatureScenePorts, FeatureWebMark, FeatureReviewBar, FeatureReplayRender})
	files := map[string][]byte{"voice": []byte("\x00\x00\x00\x18ftypisom"), "replay": gzipped(t, replayEvents)}
	if w := postReport(t, h, key, b.ID, replayReport("failing-render"), files); w.Code != http.StatusOK {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	h.boxd.mu.Lock()
	h.boxd.replayState = "failed"
	h.boxd.mu.Unlock()
	r := NewReplayRenderer(h.svc)
	r.poll = time.Millisecond
	r.tick(ctx)
	if _, text, recs := storedReport(t, h, "failing-render"); recs[0].ReplayVideo != "failed" || recs[0].Video != "" || strings.Contains(text, "still being made") {
		t.Fatalf("a failed render must record failed, and the message no longer tells the AI to wait: %+v %q", recs, text)
	}

	b2 := h.readyBox(tenant, nil, []string{FeatureTargetPort, FeatureScenePorts, FeatureWebMark, FeatureReviewBar, FeatureReplayRender})
	if w := postReport(t, h, key, b2.ID, replayReport("stopped-box"), files); w.Code != http.StatusOK {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	if _, err := h.pool.Exec(`UPDATE boxes SET status=$2 WHERE id=$1`, b2.ID, StatusTerminated); err != nil {
		t.Fatal(err)
	}
	r.tick(ctx)
	if _, _, recs := storedReport(t, h, "stopped-box"); recs[0].ReplayVideo != "failed" {
		t.Fatalf("a stopped box does not render: %+v", recs)
	}
}
