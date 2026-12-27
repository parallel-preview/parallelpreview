package boxes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func postReport(t *testing.T, h *harness, key, boxID string, report HumanReport, files map[string][]byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	_ = form.WriteField("report", string(raw))
	for name, data := range files {
		file, err := form.CreateFormFile(name, name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = file.Write(data)
	}
	_ = form.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/boxes/"+boxID+"/reports", &body)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", form.FormDataContentType())
	out := httptest.NewRecorder()
	h.rest.ServeHTTP(out, req)
	return out
}

// Real Postgres + the real multipart REST handler exercise atomic round completion,
// durable report identity and media references; boxd/artifacts are the unit fixtures.
func TestReviewWaitAndDurableReportAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := WithAgentID(context.Background(), "report-holder")
	tenant, key := seedTenant(t, h.pool, "rv-delivery", PlanPro, 8811)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := h.svc.RequestReview(ctx, b, "已走過登入流程，請再試一次", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	if got, id, err := h.svc.WaitReview(ctx, b, r.ID, 30*time.Millisecond, nil); !errors.Is(err, ErrReviewWaitTimeout) || got.ID != r.ID || id != "" {
		t.Fatalf("bounded wait: %+v %q %v", got, id, err)
	}
	if got, err := h.svc.GetReview(ctx, b, r.ID); err != nil || got.Status != ReviewWaiting {
		t.Fatalf("timeout must keep the same waiting review: %+v %v", got, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := h.svc.WaitReview(cancelled, b, r.ID, time.Second, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("caller cancellation: %v", err)
	}
	type waited struct {
		review *Review
		report string
		err    error
	}
	started := make(chan struct{}, 1)
	result := make(chan waited, 1)
	go func() {
		review, report, err := h.svc.WaitReview(ctx, b, r.ID, 10*time.Second, func(*Review, time.Duration) {
			select {
			case started <- struct{}{}:
			default:
			}
		})
		result <- waited{review, report, err}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("the foreground wait did not start")
	}
	report := HumanReport{
		ID: "durable-report", ReviewID: r.ID, Text: "登入一直 loading",
		Notes:      []json.RawMessage{json.RawMessage(`{"id":"note-1","text":"這裡卡住","image":"frame","source":{"seconds":4.331,"recordingId":"recording-1"}}`)},
		Recordings: []json.RawMessage{json.RawMessage(`{"id":"recording-1","video":"video","durationMs":13157,"transcript":[{"startMs":4331,"endMs":7031,"text":"一直卡在 loading"}]}`)},
	}
	files := map[string][]byte{"frame": testPNG(t), "video": []byte("\x00\x00\x00\x18ftypisom")}
	for i := 0; i < 2; i++ {
		if w := postReport(t, h, key, b.ID, report, files); w.Code != http.StatusOK {
			t.Fatalf("report submission/retry: %d %s", w.Code, w.Body.String())
		}
	}
	select {
	case got := <-result:
		if got.err != nil || got.review.Status != ReviewDone || got.report != report.ID {
			t.Fatalf("report must return through the exact active wait: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("submitting the report did not finish the active handoff")
	}
	listed, err := h.store.ListBoxMessages(ctx, b.ID, 10)
	if err != nil || len(listed) != 1 || listed[0].DeliveredAt != nil {
		t.Fatalf("observing the report must not claim that it was handed to a tool: %+v %v", listed, err)
	}
	if w := postMessage(t, h, key, b.ID, "另外保留這則待領取訊息"); w.Code != http.StatusOK {
		t.Fatalf("unrelated message: %d", w.Code)
	}
	// Explicit replay works after an adapter identity changes, without claiming the box.
	reader := WithAgentID(context.Background(), "new-adapter-process")
	for i := 0; i < 2; i++ {
		err := h.svc.DeliverReport(reader, b, report.ID, func(msgs []BoxMessage) error {
			if len(msgs) != 1 || msgs[0].Report == nil || msgs[0].Report.ID != report.ID || len(msgs[0].Images) != 1 {
				t.Errorf("complete durable report: %+v", msgs)
				return errors.New("incomplete report")
			}
			view, err := h.svc.HumanReportView(reader, msgs[0].Report)
			if err != nil {
				return err
			}
			if len(view.Files) != 2 || len(view.Notes) != 1 || len(view.Recordings) != 1 || view.Files["frame"].ContentType != "image/png" || view.Files["video"].ContentType != "video/mp4" || !strings.Contains(view.Files["frame"].URL, "/get/messages/") || !strings.Contains(view.Files["video"].URL, "/get/messages/") {
				t.Errorf("note, recording and usable image/video URLs: %+v", view)
				return errors.New("missing files or transcript")
			}
			var recording struct {
				ID         string `json:"id"`
				Video      string `json:"video"`
				DurationMs int    `json:"durationMs"`
				Transcript []struct {
					StartMs int    `json:"startMs"`
					EndMs   int    `json:"endMs"`
					Text    string `json:"text"`
				} `json:"transcript"`
			}
			if err := json.Unmarshal(view.Recordings[0], &recording); err != nil {
				return err
			}
			if recording.ID != "recording-1" || recording.Video != "video" || recording.DurationMs != 13157 || len(recording.Transcript) != 1 {
				t.Errorf("recording identity, file reference, duration and segment count: %+v", recording)
				return errors.New("incorrect recording metadata")
			}
			segment := recording.Transcript[0]
			if segment.StartMs != 4331 || segment.EndMs != 7031 || segment.Text != "一直卡在 loading" {
				t.Errorf("timed transcript must preserve its semantic fields: %+v", segment)
				return errors.New("incorrect timed transcript")
			}
			_, err = h.svc.MessageImageData(reader, msgs[0].Images[0])
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	listed, err = h.store.ListBoxMessages(ctx, b.ID, 10)
	if err != nil || len(listed) != 2 || listed[0].DeliveredAt != nil || listed[1].DeliveredAt == nil {
		t.Fatalf("replaying a report must leave unrelated pending feedback alone: %+v %v", listed, err)
	}
	current, err := h.store.GetOwned(ctx, b.TenantID, b.ID)
	if err != nil || current.AgentID != "report-holder" {
		t.Fatalf("replay must not claim the box: %+v %v", current, err)
	}
	foreign := *b
	foreign.TenantID = "another-tenant"
	if err := h.svc.DeliverReport(reader, &foreign, report.ID, func([]BoxMessage) error { t.Error("foreign report exposed"); return nil }); !errors.Is(err, ErrNotFound) {
		t.Fatalf("report tenant isolation: %v", err)
	}

	second, err := h.svc.RequestReview(ctx, b, "第二版", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	third, err := h.svc.RequestReview(ctx, b, "第三版", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	if got, id, err := h.svc.WaitReview(ctx, b, second.ID, time.Second, nil); err != nil || got.Status != ReviewSuperseded || id != "" {
		t.Fatalf("an old wait must not switch to the latest review or its report: %+v %q %v", got, id, err)
	}
	if _, err := h.svc.FinishReview(ctx, b, third.ID, nil); err != nil {
		t.Fatal(err)
	}
	if got, id, err := h.svc.WaitReview(ctx, b, third.ID, time.Second, nil); err != nil || got.Status != ReviewDone || id != "passed-"+third.ID {
		t.Fatalf("a pass returns as its report: %+v %q %v", got, id, err)
	}
}
