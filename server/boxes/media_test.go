package boxes

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// media_test.go — the screens each step leaves: recorded automatically by exec or taken by sandbox_shot, available to the app; recordings are deleted after 7 days, screenshots are cleaned up with their step after 30 days.

func TestStepMediaFromExecAndShot(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "md-a", "free", 9101)

	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}

	// boxd on an older image does not report capture: no capture is requested or fetched
	h.boxd.mu.Lock()
	h.boxd.captureNext = "0123456789ab"
	h.boxd.mu.Unlock()
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "npm test"}); err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	if last := h.boxd.execs[len(h.boxd.execs)-1]; last.Capture {
		t.Fatal("do not ask boxd to record when it does not report capture")
	}
	h.boxd.mu.Unlock()

	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_features = ARRAY['capture'] WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	b, _ = h.store.Get(ctx, b.ID)

	// A background command is not a step: not recorded
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "npm run dev", Background: true}); err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	if last := h.boxd.execs[len(h.boxd.execs)-1]; last.Capture {
		t.Fatal("background commands are not recorded")
	}
	h.boxd.mu.Unlock()

	res, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "npx playwright test --headed", Note: "跑訂課流程的測試"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Capture != nil {
		t.Fatal("the capture id is for control to fetch the screens, not returned to the agent")
	}
	var steps []BoxEvent
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if steps, err = h.store.ListBoxMedia(ctx, b.ID, 0); err != nil {
			t.Fatal(err)
		}
		if len(steps) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(steps) != 1 || steps[0].Kind != EventExec || steps[0].Note != "跑訂課流程的測試" || len(steps[0].stored) != 2 {
		t.Fatalf("the exec step gets its recording and screenshot: %+v", steps)
	}
	h.boxd.mu.Lock()
	up := h.boxd.captureUploads[0]
	h.boxd.mu.Unlock()
	if up["id"] != "0123456789ab" || !strings.Contains(up["videoUrl"], "/boxes/"+b.ID+"/steps/") || !strings.HasSuffix(up["shotUrl"], "0123456789ab.jpg") {
		t.Fatalf("upload URL: %v", up)
	}

	// Shots and recordings the agent takes itself are steps too
	if _, err := h.svc.ShotWith(ctx, b, ShotRequest{Target: "url", URL: "http://localhost:3000/book"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Record(ctx, b, "start", RecordOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Record(ctx, b, "stop", RecordOptions{}); err != nil {
		t.Fatal(err)
	}

	code, body := h.call(h.rest, "GET", "/v1/boxes/"+b.ID+"/media", key, nil, nil)
	if code != 200 {
		t.Fatalf("media: %d %s", code, body)
	}
	var out struct {
		Steps    []BoxEvent `json:"steps"`
		KeepDays int        `json:"keepDays"`
	}
	_ = json.Unmarshal([]byte(body), &out)
	if len(out.Steps) != 3 || out.KeepDays != 30 {
		t.Fatalf("all three steps present, oldest first: %s", body)
	}
	exec, shot, rec := out.Steps[0], out.Steps[1], out.Steps[2]
	if exec.Kind != EventExec || len(exec.Media) != 2 || exec.Media[0].Kind != MediaVideo || exec.Media[0].DurationSec != 14 || exec.Media[1].Kind != MediaImage ||
		!strings.HasPrefix(exec.Media[0].URL, "https://s3.test/get/tenants/") {
		t.Fatalf("exec step: %+v", exec)
	}
	if shot.Kind != EventShot || shot.Summary != "http://localhost:3000/book" || len(shot.Media) != 1 || shot.Media[0].Kind != MediaImage {
		t.Fatalf("screenshot step: %+v", shot)
	}
	if rec.Kind != EventShot || rec.Detail != DetailRecord || len(rec.Media) != 1 || rec.Media[0].Kind != MediaVideo || rec.Media[0].DurationSec != 60 {
		t.Fatalf("recording step: %+v", rec)
	}
	if strings.Contains(body, `"key"`) {
		t.Fatalf("bucket keys are not exposed, only signed URLs: %s", body)
	}

	// The activity log carries the screens too; the list card has a count
	code, body = h.call(h.rest, "GET", "/v1/boxes/"+b.ID+"/events", key, nil, nil)
	if code != 200 || strings.Count(body, `"media":[`) != 3 {
		t.Fatalf("events carry media: %d %s", code, body)
	}
	code, body = h.call(h.rest, "GET", "/v1/boxes", key, nil, nil)
	if code != 200 || !strings.Contains(body, `"mediaCount":3`) {
		t.Fatalf("the list has mediaCount: %d %s", code, body)
	}
	// steps[] for the agent carries no URLs
	if st := h.svc.Status(ctx, b); len(st.Steps) == 0 {
		t.Fatal("status has steps")
	} else if raw, _ := json.Marshal(st.Steps); strings.Contains(string(raw), "media") {
		t.Fatalf("steps in status carry no screens: %s", raw)
	}

	// Recordings deleted after 7 days: only the step with just a recording goes; the two steps with screenshots stay
	if _, err := h.pool.Exec(`UPDATE box_events SET at = now() - interval '8 days' WHERE box_id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	n, keys, err := h.store.DeleteOldBoxEvents(ctx, time.Now())
	if err != nil || n < 1 || len(keys) != 2 {
		t.Fatalf("events cleaned %d, files to delete %v, %v", n, keys, err)
	}
	for _, k := range keys {
		if !strings.HasPrefix(k, "tenants/md-a/boxes/"+b.ID+"/") || !strings.HasSuffix(k, ".mp4") {
			t.Fatalf("the files to delete are this box's recordings: %s", k)
		}
	}
	if steps, _ := h.store.ListBoxMedia(ctx, b.ID, 0); len(steps) != 2 || steps[0].Kind != EventExec || len(steps[0].stored) != 1 ||
		steps[0].stored[0].Kind != MediaImage || steps[1].Kind != EventShot {
		t.Fatalf("steps with screenshots stay, recordings removed: %+v", steps)
	}

	// After 30 days the screenshots are cleaned up too
	if _, err := h.pool.Exec(`UPDATE box_events SET at = now() - interval '31 days' WHERE box_id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	n, keys, err = h.store.DeleteOldBoxEvents(ctx, time.Now())
	if err != nil || n != 2 || len(keys) != 2 {
		t.Fatalf("events cleaned %d, files to delete %v, %v", n, keys, err)
	}
	if steps, _ := h.store.ListBoxMedia(ctx, b.ID, 0); len(steps) != 0 {
		t.Fatal("nothing left after cleanup")
	}
}
