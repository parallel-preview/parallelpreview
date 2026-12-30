package boxes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func testPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{R: 200, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func postMessage(t *testing.T, h *harness, key, boxID, text string, images ...[]byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("text", text)
	for i, img := range images {
		fw, _ := mw.CreateFormFile("image", "image-"+string(rune('1'+i))+".png")
		_, _ = fw.Write(img)
	}
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/boxes/"+boxID+"/messages", &body)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	h.rest.ServeHTTP(w, req)
	return w
}

func pendingForAgent(t *testing.T, h *harness, ctx context.Context, b *Box) []BoxMessage {
	t.Helper()
	var pending []BoxMessage
	err := h.svc.DeliverPendingForAgent(ctx, b, func(msgs []BoxMessage) error {
		pending = msgs
		for _, msg := range msgs {
			for _, img := range msg.Images {
				if _, err := h.svc.MessageImageData(ctx, img); err != nil {
					return err
				}
			}
			if _, err := h.svc.HumanReportView(ctx, msg.Report); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return pending
}

// A message the person leaves in the app can carry images: images are stored under messages/, the list returns short-lived
// URLs, the agent gets the images themselves on its next tool call, and expiry deletes the images too.
func TestHumanMessageWithImagesAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "tenant-msg-img", PlanPro, 3101)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	pic := testPNG(t)

	if w := postMessage(t, h, key, b.ID, "看這張", pic); w.Code != http.StatusOK {
		t.Fatalf("leave a message with an image: %d %s", w.Code, w.Body.String())
	}
	if w := postMessage(t, h, key, b.ID, "", []byte("not an image at all")); w.Code != http.StatusBadRequest {
		t.Fatalf("a non-image should be rejected: %d %s", w.Code, w.Body.String())
	}
	if w := postMessage(t, h, key, b.ID, "   "); w.Code != http.StatusBadRequest {
		t.Fatalf("no text and no image should be rejected: %d %s", w.Code, w.Body.String())
	}
	if w := postMessage(t, h, key, b.ID, "", pic, pic, pic, pic, pic); w.Code != http.StatusBadRequest {
		t.Fatalf("more than 4 images should be rejected: %d %s", w.Code, w.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/boxes/"+b.ID+"/messages", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	h.rest.ServeHTTP(w, req)
	var listed struct {
		Messages []struct {
			Sender string `json:"sender"`
			Text   string `json:"text"`
			Images []struct {
				URL string `json:"url"`
			} `json:"images"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil || len(listed.Messages) != 1 {
		t.Fatalf("list: %v %s", err, w.Body.String())
	}
	got := listed.Messages[0]
	if got.Sender != SenderHuman || got.Text != "看這張" || len(got.Images) != 1 || !strings.Contains(got.Images[0].URL, "/get/messages/tenant-msg-img/"+b.ID+"/") {
		t.Fatalf("unexpected list content: %+v", got)
	}

	pending := pendingForAgent(t, h, ctx, b)
	if len(pending) != 1 || len(pending[0].Images) != 1 || pending[0].Images[0].ContentType != "image/png" {
		t.Fatalf("unexpected messages for the agent: %+v", pending)
	}
	data, err := h.svc.MessageImageData(ctx, pending[0].Images[0])
	if err != nil || !bytes.Equal(data, pic) {
		t.Fatalf("the agent should get the image itself: %v", err)
	}
	if again := pendingForAgent(t, h, ctx, b); len(again) != 0 {
		t.Fatalf("each message is delivered once, but got %d more", len(again))
	}

	n, keys, err := h.store.DeleteOldBoxMessages(ctx, time.Now().Add(time.Hour))
	if err != nil || n != 1 || len(keys) != 1 || keys[0] != pending[0].Images[0].Key {
		t.Fatalf("expiry deletion should return the image keys: n=%d keys=%v err=%v", n, keys, err)
	}
}

// Messages the person leaves in the app go only to the conversation holding the box: the app viewing or waking the box
// (REST) or another conversation peeking does not consume them; after a handoff, the conversation now holding the box gets
// them on its next call.
func TestHumanMessageGoesOnlyToTheHolderAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "tenant-msg-holder", PlanPro, 3102)
	h.spare()
	one := WithAgentID(ctx, "agent-one")
	two := WithAgentID(ctx, "agent-two")
	b, err := h.svc.Start(one, tenant, StartRequest{Goal: "做一個番茄鐘小網頁；瀏覽器裡按開始會倒數就算完成"})
	if err != nil {
		t.Fatal(err)
	}
	if w := postMessage(t, h, key, b.ID, "標題改成專注時間"); w.Code != http.StatusOK {
		t.Fatalf("leave a message: %d %s", w.Code, w.Body.String())
	}

	for _, req := range []struct{ method, path string }{
		{"GET", "/v1/boxes/" + b.ID},
		{"POST", "/v1/boxes/" + b.ID + "/wake"},
	} {
		code, body := h.call(h.rest, req.method, req.path, key, nil, nil)
		if code != http.StatusOK || strings.Contains(body, `"fromHuman"`) {
			t.Fatalf("%s %s is the app viewing the box and should not consume messages: %d %s", req.method, req.path, code, body)
		}
	}
	if got := pendingForAgent(t, h, two, b); len(got) != 0 {
		t.Fatalf("another conversation peeking should not consume messages: %+v", got)
	}
	if got := pendingForAgent(t, h, ctx, b); len(got) != 0 {
		t.Fatalf("a call without an agent id should not consume messages for a box someone else holds: %+v", got)
	}
	if got := pendingForAgent(t, h, one, b); len(got) != 1 || got[0].Text != "標題改成專注時間" {
		t.Fatalf("the conversation holding the box should get the messages: %+v", got)
	}
	if again := pendingForAgent(t, h, one, b); len(again) != 0 {
		t.Fatalf("each message is delivered once, but got %d more", len(again))
	}

	// Handoff: once agent-two acts on the box, the box is its; later messages go to it, not to the original conversation.
	if w := postMessage(t, h, key, b.ID, "再加一個重設按鈕"); w.Code != http.StatusOK {
		t.Fatalf("leave a message: %d %s", w.Code, w.Body.String())
	}
	if _, err := h.svc.Exec(two, b, ExecRequest{Cmd: "true", Note: "接手：先看看狀態"}); err != nil {
		t.Fatal(err)
	}
	if got := pendingForAgent(t, h, one, b); len(got) != 0 {
		t.Fatalf("after the handoff the original conversation should not get messages: %+v", got)
	}
	if got := pendingForAgent(t, h, two, b); len(got) != 1 || got[0].Text != "再加一個重設按鈕" {
		t.Fatalf("the conversation that took over should get the messages: %+v", got)
	}
}

func TestPendingFeedbackPreparationFailureAndConcurrentHandoffAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "tenant-msg-prepare", PlanPro, 3103)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if w := postMessage(t, h, key, b.ID, "登入仍然卡住", testPNG(t)); w.Code != http.StatusOK {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	failed := errors.New("attachment unavailable")
	if err := h.svc.DeliverPendingForAgent(ctx, b, func([]BoxMessage) error { return failed }); !errors.Is(err, failed) {
		t.Fatalf("preparation failure: %v", err)
	}
	listed, err := h.store.ListBoxMessages(ctx, b.ID, 10)
	if err != nil || len(listed) != 1 || listed[0].DeliveredAt != nil {
		t.Fatalf("failed preparation must leave the receipt pending: %+v %v", listed, err)
	}
	var wg sync.WaitGroup
	counts := make(chan int, 8)
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n := 0
			err := h.svc.DeliverPendingForAgent(ctx, b, func(msgs []BoxMessage) error {
				n = len(msgs)
				_, err := h.svc.MessageImageData(ctx, msgs[0].Images[0])
				return err
			})
			counts <- n
			errs <- err
		}()
	}
	wg.Wait()
	close(counts)
	close(errs)
	total := 0
	for n := range counts {
		total += n
	}
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if total != 1 {
		t.Fatalf("concurrent calls must prepare the pending message only once, got %d", total)
	}
	listed, err = h.store.ListBoxMessages(ctx, b.ID, 10)
	if err != nil || listed[0].DeliveredAt == nil {
		t.Fatalf("successful tool preparation records the handoff: %+v %v", listed, err)
	}
}

// The transcription token accepts only tenant credentials; the account language is readable.
func TestTranscriptionTokenAndTenantLanguageAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "tenant-voice", PlanPro, 3102)
	req := httptest.NewRequest(http.MethodPost, "/v1/transcription/token", nil)
	w := httptest.NewRecorder()
	h.rest.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("no credentials should be a 401: %d", w.Code)
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/transcription/token", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	w = httptest.NewRecorder()
	h.rest.ServeHTTP(w, req)
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
		t.Fatalf("exchange token: %d %s", w.Code, w.Body.String())
	}
	if got, owner, err := h.signer.VerifyTranscriptionToken(out.Token, time.Now()); err != nil || got != tenant.TenantID || !owner {
		t.Fatalf("the token should belong to this tenant: %v %v", got, err)
	}
	if lang, err := h.svc.TenantLanguage(ctx, tenant.TenantID); err != nil || lang != "" {
		t.Fatalf("no language chosen yet should be an empty string: %q %v", lang, err)
	}
	if _, err := h.pool.Exec(`UPDATE tenants SET language = 'zh-Hant' WHERE id = $1`, tenant.TenantID); err != nil {
		t.Fatal(err)
	}
	if lang, _ := h.svc.TenantLanguage(ctx, tenant.TenantID); lang != "zh-Hant" {
		t.Fatalf("unexpected language: %q", lang)
	}
	if _, err := h.pool.Exec(`UPDATE tenants SET language = 'ko' WHERE id = $1`, tenant.TenantID); err != nil {
		t.Fatalf("ko should be accepted (migration 123): %v", err)
	}
	if _, err := h.pool.Exec(`UPDATE tenants SET language = 'vi' WHERE id = $1`, tenant.TenantID); err != nil {
		t.Fatalf("vi should be accepted (migration 124): %v", err)
	}
	if _, err := h.pool.Exec(`UPDATE tenants SET language = 'fr' WHERE id = $1`, tenant.TenantID); err == nil {
		t.Fatal("only lang.Supported is accepted")
	}
}
