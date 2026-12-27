package boxes

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Tab recording: boxes on old images are refused (they would silently record the whole screen); new images pass the page to record and the
// viewport to boxd as is, and the video size is returned to the agent. Targets that cannot be recorded are not sent; a whole-screen recording
// still sends only the action, so old boxd accepts it too.
func TestServiceRecordTab(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-record-tab", PlanPro, 97004)
	spare := h.spare()
	h.boxd.mu.Lock()
	h.boxd.boxID, h.boxd.state, h.boxd.claim = spare.ID, "spare", nil
	h.boxd.mu.Unlock()
	h.heartbeat(spare.ID, "spare", "recordtab", append(append([]string{}, newBoxdFeatures...), FeatureShotWait, FeatureShotTab, FeatureRecordTab))
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}

	stale := *b
	stale.BoxdFeatures = nil
	var ue *UserError
	if _, err := h.svc.Record(ctx, &stale, "start", RecordOptions{Target: "tab"}); !errors.As(err, &ue) || ue.Status != 409 || !strings.Contains(ue.Msg, "start a new box") {
		t.Fatalf("an old image must refuse target tab: %v", err)
	}
	if _, err := h.svc.Record(ctx, b, "start", RecordOptions{Target: "window"}); !errors.As(err, &ue) || ue.Status != 400 || !strings.Contains(ue.Msg, "screen") {
		t.Fatalf("only screen and tab can be recorded: %v", err)
	}
	h.boxd.mu.Lock()
	refused := len(h.boxd.recordStarts)
	h.boxd.mu.Unlock()
	if refused != 0 {
		t.Fatalf("refused starts must not reach boxd, got %d", refused)
	}

	rec, err := h.svc.Record(ctx, b, "start", RecordOptions{Target: "tab", Tab: "market", Width: 360, Height: 640, DeviceScaleFactor: 3, Mobile: true})
	if err != nil {
		t.Fatal(err)
	}
	if !rec.Recording || rec.Width != 1080 || rec.Height != 1920 || !strings.Contains(string(rec.Viewport), `"width":360`) || !strings.Contains(string(rec.Tab), `"T1"`) {
		t.Fatalf("start reply: %+v", rec)
	}
	h.boxd.mu.Lock()
	got := h.boxd.recordStarts[0]
	h.boxd.mu.Unlock()
	if got["target"] != "tab" || got["tab"] != "market" || got["width"] != float64(360) || got["height"] != float64(640) ||
		got["deviceScaleFactor"] != float64(3) || got["mobile"] != true {
		t.Fatalf("boxd got %v", got)
	}
	if _, err := h.svc.Record(ctx, b, "stop", RecordOptions{}); err != nil {
		t.Fatal(err)
	}

	if _, err := h.svc.Record(ctx, &stale, "start", RecordOptions{Width: 360}); err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	screen := h.boxd.recordStarts[1]
	h.boxd.mu.Unlock()
	if len(screen) != 1 || screen["action"] != "start" {
		t.Fatalf("a screen recording sends only the action: %v", screen)
	}
}
