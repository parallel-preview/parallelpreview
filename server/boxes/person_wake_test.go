package boxes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// person_wake_test.go — a frozen box wakes on its own when the person opens it in the App, and its phone comes back with it; verified against real Postgres (skipped without TEST_POSTGRES_URI):
//   - While the App has the box open (checking in on /wake every minute) the reaper neither freezes the box nor its phone first; once check-ins stop it freezes as usual. Check-ins do not count as the AI's use.
//   - Phone frozen first, box after: once the box is frozen its cover is still there and the table records the screen as in use, so the App knows the phone handover works once it wakes.
//   - /wake answers quickly: 202 phase phone while the phone is not back yet, 200 once it is attached again; waking records one use.
//   - The takeover and handover screens wake a frozen box over the connection and send waking progress, opening the screen once the phone is back; the input connection asks the App to reconnect later.

// keyOf returns the API key seedTenant issued for this tenant.
func keyOf(t *testing.T, tenant string) string {
	t.Helper()
	for key, p := range testKeys {
		if p.TenantID == tenant {
			return key
		}
	}
	t.Fatalf("no key for %s", tenant)
	return ""
}

// freezeWithPhone freezes a box with a phone in the reaper's order: while the phone's screen is on display the phone freezes first; once it is detached the screen is empty (heartbeat reports false) and the box freezes on the next round.
// The round that freezes the phone must not take a screenshot through boxd: a real boxd screenshot resets the idle seconds, so the reaper's next round thinks someone is still using the URL and the box runs 20 more minutes before freezing.
func freezeWithPhone(t *testing.T, h *harness, b *Box, dd *fakeDeviced, d *Device) {
	t.Helper()
	ctx := context.Background()
	h.sql(`UPDATE devices SET ready_at = now() - interval '2 hours' WHERE id = $1`, d.ID)
	h.boxd.mu.Lock()
	h.boxd.screenInUse = true
	shots := len(h.boxd.shotTargets)
	h.boxd.mu.Unlock()
	freezeDevice(t, h, b, dd, d)
	h.boxd.mu.Lock()
	shot := len(h.boxd.shotTargets) != shots
	h.boxd.mu.Unlock()
	if shot {
		t.Fatal("freezing the phone must not take a screenshot through boxd: it resets the box's idle time and keeps it awake 20 more minutes")
	}
	h.boxd.mu.Lock()
	h.boxd.screenInUse = false
	h.boxd.mu.Unlock()
	h.sql(`UPDATE boxes SET screen_in_use = false WHERE id = $1`, b.ID)
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("with its phone frozen the box freezes on the next check: %s", st)
	}
}

func TestPersonInTheAppKeepsTheBoxAndItsPhoneAwakeAgainstPostgres(t *testing.T) {
	h, b, _, d := freezeHarness(t, "tenant-person-awake", 3301, 4)
	ctx := context.Background()
	key := keyOf(t, "tenant-person-awake")
	h.sql(`UPDATE devices SET ready_at = now() - interval '2 hours' WHERE id = $1`, d.ID)
	h.idle(b)
	if code, body := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/wake", key, []byte(`{"presence":true}`), nil); code != http.StatusOK || !strings.Contains(body, `"status":"ready"`) {
		t.Fatalf("presence on a ready box: %d %s", code, body)
	}
	got, _ := h.store.Get(ctx, b.ID)
	if got.PersonSeenAt == nil || time.Since(*got.PersonSeenAt) > time.Minute {
		t.Fatalf("presence must record the person: %v", got.PersonSeenAt)
	}
	if got.LastUsedAt == nil || time.Since(*got.LastUsedAt) < time.Hour {
		t.Fatalf("presence is not the AI's use (the app shows the AI as working from last_used_at): %v", got.LastUsedAt)
	}
	NewReaper(h.svc).Once(ctx)
	if dev := h.device(d.ID); dev.Status != DeviceReady {
		t.Fatalf("a box open in the app must not freeze its phone: %s", dev.Status)
	}
	if st, _ := h.boxState(b.ID); st != StatusReady {
		t.Fatalf("a box open in the app must not freeze: %s", st)
	}
	out := h.svc.freezeOutlook(ctx, got, nil)
	found := false
	for _, fb := range out.BlockedBy {
		found = found || (fb.Reason == "person" && fb.Until != "")
	}
	if !found {
		t.Fatalf("sandbox_status freeze must say the person keeps it awake: %+v", out)
	}
	// The person left: check-ins expired, the phone freezes first as usual
	h.sql(`UPDATE boxes SET person_seen_at = now() - interval '11 minutes' WHERE id = $1`, b.ID)
	NewReaper(h.svc).Once(ctx)
	if dev := h.device(d.ID); dev.Status != DeviceFreezing {
		t.Fatalf("after the person left the idle box freezes its phone first: %s", dev.Status)
	}
}

func TestFrozenPhoneBoxWakesWhenThePersonOpensItAgainstPostgres(t *testing.T) {
	h, b, dd, d := freezeHarness(t, "tenant-person-wake", 3302, 4)
	ctx := context.Background()
	key := keyOf(t, "tenant-person-wake")
	freezeWithPhone(t, h, b, dd, d)
	got, _ := h.store.Get(ctx, b.ID)
	if !got.ScreenInUse {
		t.Fatal("a box frozen with its phone counts as having a screen")
	}
	// The App's list: the frozen box has a screen, so the phone handover is not treated as "phone is offline"
	code, body := h.call(h.rest, http.MethodGet, "/v1/boxes", key, nil, nil)
	var list struct {
		Boxes []boxSummary `json:"boxes"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &list) != nil || len(list.Boxes) != 1 || !list.Boxes[0].ScreenInUse {
		t.Fatalf("the list must show the frozen phone box with its screen: %d %s", code, body)
	}

	old := wakeAnswerWait
	wakeAnswerWait = 300 * time.Millisecond
	defer func() { wakeAnswerWait = old }()
	wake := func() (int, WakeProgress) {
		t.Helper()
		code, body := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/wake", key, []byte(`{"presence":true}`), nil)
		var p WakeProgress
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatalf("wake answered %d %s: %v", code, body, err)
		}
		return code, p
	}
	// The phone is not back yet (deviced has not received the thaw): answer 202 quickly, saying the box is still waking and which phone
	code, p := wake()
	if code != http.StatusAccepted || p.Awake() || (p.Phase == WakePhasePhone && p.Phone != PlatformAndroid) {
		t.Fatalf("a wake still waiting for the phone answers 202 with its phase: %d %+v", code, p)
	}
	keys := thawWith(t, dd, d.ID, 6020)
	if k := <-keys; k == "" {
		t.Fatal("deviced never got the thaw")
	}
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if code, p = wake(); code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the box never finished waking: %d %+v", code, p)
		}
	}
	if p.Status != StatusReady || !p.Awake() {
		t.Fatalf("awake: %+v", p)
	}
	// The phone attach claim is still held (boxd is attaching the freshly started phone): report that the phone is still coming back, not that the box is still thawing
	h.sql(`UPDATE devices SET attach_claimed_until = now() + interval '1 minute' WHERE id = $1`, d.ID)
	if p, err := h.svc.WakeProgress(ctx, b.ID); err != nil || p.Phase != WakePhasePhone || p.Phone != PlatformAndroid {
		t.Fatalf("a ready phone still being connected is the phone phase: %+v %v", p, err)
	}
	h.sql(`UPDATE devices SET attach_claimed_until = NULL WHERE id = $1`, d.ID)
	got, _ = h.store.Get(ctx, b.ID)
	if got.Status != StatusReady || !got.ScreenInUse || got.PersonSeenAt == nil {
		t.Fatalf("woken box: status=%s screen=%v person=%v", got.Status, got.ScreenInUse, got.PersonSeenAt)
	}
	if got.LastUsedAt == nil || time.Since(*got.LastUsedAt) > time.Minute {
		t.Fatalf("waking a frozen box counts as a use: %v", got.LastUsedAt)
	}
	if dev := h.device(d.ID); dev.Status != DeviceReady || dev.BoxPort != d.BoxPort {
		t.Fatalf("the phone comes back on the same box port: %s %d", dev.Status, dev.BoxPort)
	}
	h.boxd.mu.Lock()
	attached := h.boxd.attached[d.ID]
	h.boxd.mu.Unlock()
	if !attached {
		t.Fatal("the phone must be attached to the box again")
	}
}

func TestFrozenBoxWakesWhenThePersonOpensItsScreenAgainstPostgres(t *testing.T) {
	h, b, dd, d := freezeHarness(t, "tenant-person-stream", 3303, 4)
	key := keyOf(t, "tenant-person-stream")
	freezeWithPhone(t, h, b, dd, d)
	h.boxd.mu.Lock()
	h.boxd.holdScreencast = true
	h.boxd.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	relayDone := make(chan struct{})
	go func() { h.relay.Run(ctx); close(relayDone) }()
	defer func() { cancel(); <-relayDone }()
	srv := httptest.NewServer(h.rest)
	defer srv.Close()
	ws := "ws" + strings.TrimPrefix(srv.URL, "http")
	auth := http.Header{"Authorization": {"Bearer " + key}}

	// The input connection: the box is still frozen, so ask the App to reconnect later (not a terminal close code)
	input, _, err := websocket.DefaultDialer.Dial(ws+"/v1/boxes/"+b.ID+"/input", auth)
	if err != nil {
		t.Fatal(err)
	}
	if _, code := readUntilClosed(input, 3*time.Second); code != websocket.CloseTryAgainLater {
		t.Fatalf("input to a frozen box must ask the app to reconnect later: close=%d", code)
	}
	// A read-only watch (the list's live thumbnail) does not wake it
	watch, _, err := websocket.DefaultDialer.Dial(ws+"/v1/boxes/"+b.ID+"/screencast?watch=1", auth)
	if err != nil {
		t.Fatal(err)
	}
	if _, code := readUntilClosed(watch, 3*time.Second); code != closeGone {
		t.Fatalf("a watch stream must not wake the box: close=%d", code)
	}
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("watching woke the box: %s", st)
	}

	screen, _, err := websocket.DefaultDialer.Dial(ws+"/v1/boxes/"+b.ID+"/screencast", auth)
	if err != nil {
		t.Fatal(err)
	}
	defer screen.Close()
	keys := thawWith(t, dd, d.ID, 6030)
	var waking, status map[string]any
	for deadline := time.Now().Add(20 * time.Second); ; {
		if time.Now().After(deadline) {
			t.Fatal("the stream never got its hello")
		}
		_ = screen.SetReadDeadline(time.Now().Add(20 * time.Second))
		kind, raw, err := screen.ReadMessage()
		if err != nil {
			t.Fatalf("stream ended before hello: %v", err)
		}
		if kind != websocket.TextMessage {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		switch m["type"] {
		case "waking":
			if waking == nil {
				waking = m
			}
		case "status":
			status = m
		case "hello":
			if waking == nil || (waking["phase"] != WakePhaseBox && waking["phase"] != WakePhasePhone) {
				t.Fatalf("the app must be told the box is waking first: %v", waking)
			}
			if status == nil || status["box"].(map[string]any)["status"] != StatusReady {
				t.Fatalf("the stream opens on the awake box: %v", status)
			}
			if k := <-keys; k == "" {
				t.Fatal("deviced never got the thaw")
			}
			if dev := h.device(d.ID); dev.Status != DeviceReady {
				t.Fatalf("the screen opens after the phone is back: %s", dev.Status)
			}
			got, _ := h.store.Get(context.Background(), b.ID)
			if got.PersonSeenAt == nil {
				t.Fatal("opening the screen counts as the person being there")
			}
			return
		}
	}
}
