package boxes

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReportReceiptOnlyChangesAfterToolPreparationAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "report-receipt", PlanPro, 4101)
	h.spare()
	holder := WithAgentID(ctx, "report-holder")
	b, err := h.svc.Start(holder, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	post := func() {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		_ = form.WriteField("report", `{"id":"receipt-one","text":"Make the button green","notes":[],"recordings":[]}`)
		_ = form.Close()
		req := httptest.NewRequest(http.MethodPost, "/v1/boxes/"+b.ID+"/reports", &body)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", form.FormDataContentType())
		w := httptest.NewRecorder()
		h.rest.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("upload: %d %s", w.Code, w.Body.String())
		}
	}
	read := func() messageView {
		code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/messages", key, nil, nil)
		var listed struct {
			Messages []messageView `json:"messages"`
		}
		if code != http.StatusOK || json.Unmarshal([]byte(body), &listed) != nil || len(listed.Messages) != 1 {
			t.Fatalf("receipt: %d %s", code, body)
		}
		if listed.Messages[0].Report == nil || listed.Messages[0].Report.ID != "receipt-one" {
			t.Fatal("missing report association")
		}
		return listed.Messages[0]
	}
	post()
	queued := read()
	if queued.DeliveredAt != nil {
		t.Fatal("upload is not AI delivery")
	}
	if len(pendingForAgent(t, h, WithAgentID(ctx, "another-agent"), b)) != 0 {
		t.Fatal("wrong agent received feedback")
	}
	if read().DeliveredAt != nil {
		t.Fatal("viewing a receipt must not consume feedback")
	}
	if messages := pendingForAgent(t, h, holder, b); len(messages) != 1 || messages[0].Report.ID != "receipt-one" {
		t.Fatal("holder did not receive report")
	}
	received := read()
	if received.DeliveredAt == nil || received.DeliveredAt.Before(received.At) {
		t.Fatal("missing tool preparation timestamp")
	}
	post() // The client may retry after losing the first successful HTTP response.
	again := read()
	if !again.At.Equal(received.At) || !again.DeliveredAt.Equal(*received.DeliveredAt) {
		t.Fatal("retry changed the original receipt")
	}
	if len(pendingForAgent(t, h, holder, b)) != 0 {
		t.Fatal("retry delivered duplicate feedback")
	}
}
