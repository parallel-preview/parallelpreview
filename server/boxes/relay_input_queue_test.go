package boxes

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestPhoneInputDoesNotQueueEveryScrollFragment(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "tenant-input-burst", PlanPro, 4901)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertDeviceHost(ctx, "dh-input", DeviceHostReportInput{Kind: DeviceHostMac, Address: "10.0.0.9", SSHUser: "psbxdev", Platforms: []string{"ios"}, SlotsTotal: 4}); err != nil {
		t.Fatal(err)
	}
	d := &Device{ID: "devinput0001", TenantID: tenant.TenantID, BoxID: b.ID, Platform: "ios"}
	if err := h.store.ClaimDeviceSlot(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := h.store.MarkDeviceReady(ctx, d.ID, "S", "26.5", "iPhone", "", 0); err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	h.boxd.mu.Lock()
	h.boxd.inputGate = gate
	h.boxd.mu.Unlock()
	srv := httptest.NewServer(h.rest)
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/boxes/"+b.ID+"/input", http.Header{"Authorization": {"Bearer " + key}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	send := func(raw string) {
		t.Helper()
		if err := conn.WriteMessage(websocket.TextMessage, []byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	inputs := func() []string {
		h.boxd.mu.Lock()
		defer h.boxd.mu.Unlock()
		return append([]string(nil), h.boxd.inputs...)
	}
	send(`{"kind":"click","nx":0.1,"ny":0.9}`)
	for deadline := time.Now().Add(2 * time.Second); len(inputs()) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("first native input was not dispatched")
		}
	}
	for i := 0; i < 8; i++ {
		send(`{"kind":"wheel","nx":0.5,"ny":0.5,"dy":0.025}`)
	}
	send(`{"kind":"click","nx":0.3,"ny":0.9}`)
	send(`{"type":"ping"}`)
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	_, pong, err := conn.ReadMessage()
	if err != nil || !strings.Contains(string(pong), "pong") {
		t.Fatalf("input socket must keep reading while native input is blocked: %s %v", pong, err)
	}
	close(gate)
	for deadline := time.Now().Add(2 * time.Second); len(inputs()) < 3; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("queued gesture and tap were not dispatched: %v", inputs())
		}
	}
	got := inputs()
	if len(got) != 3 {
		t.Fatalf("one swipe should follow the first tap, then the final tap: %v", got)
	}
	var wheel struct {
		Kind string  `json:"kind"`
		DY   float64 `json:"dy"`
	}
	if err := json.Unmarshal([]byte(got[1]), &wheel); err != nil || wheel.Kind != "wheel" || math.Abs(wheel.DY-0.2) > 1e-9 {
		t.Fatalf("scroll distance must be preserved in one native swipe: %s %v", got[1], err)
	}
	if !strings.Contains(got[2], `"nx":0.3`) {
		t.Fatalf("the following tap must keep its order and coordinates: %s", got[2])
	}
}

func TestInputQueueKeepsDirectionChangesAndCancelsPendingInput(t *testing.T) {
	q := newRelayInputQueue(true)
	for _, raw := range []string{`{"kind":"wheel","nx":0.5,"ny":0.5,"dy":0.1}`, `{"kind":"wheel","nx":0.5,"ny":0.5,"dy":-0.1}`, `{"kind":"click"}`} {
		q.push([]byte(raw))
	}
	first, _ := q.pop(context.Background())
	second, _ := q.pop(context.Background())
	if !strings.Contains(string(first), `"dy":0.1`) || !strings.Contains(string(second), `"dy":-0.1`) {
		t.Fatalf("opposite gestures must keep their order: %s %s", first, second)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if raw, ok := q.pop(ctx); ok {
		t.Fatalf("a closed connection must not replay pending taps: %s", raw)
	}
}

// Phones have no cursor: moves without a press are dropped; moves after the takeover screen sends down are a drag and go out
// in order, keeping only the last position among those not yet sent. After up it is hovering again. Desktop still sends every event.
func TestPhoneQueueForwardsMovesOnlyWhileFingerIsDown(t *testing.T) {
	q := newRelayInputQueue(true)
	for _, raw := range []string{
		`{"kind":"move","nx":0.1,"ny":0.1}`,
		`{"kind":"down","nx":0.2,"ny":0.2,"button":1}`,
		`{"kind":"move","nx":0.3,"ny":0.3}`,
		`{"kind":"move","nx":0.4,"ny":0.4}`,
		`{"kind":"move","nx":0.5,"ny":0.5}`,
		`{"kind":"up","nx":0.5,"ny":0.5,"button":1}`,
		`{"kind":"move","nx":0.6,"ny":0.6}`,
	} {
		if !q.push([]byte(raw)) {
			t.Fatalf("push %s", raw)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var got []string
	for {
		raw, ok := q.pop(ctx)
		if !ok {
			break
		}
		got = append(got, string(raw))
	}
	if len(got) != 3 || !strings.Contains(got[0], `"down"`) || !strings.Contains(got[1], `"nx":0.5`) || !strings.Contains(got[2], `"up"`) {
		t.Fatalf("want down, the last move, up: %v", got)
	}

	desk := newRelayInputQueue(false)
	desk.push([]byte(`{"kind":"move","nx":0.1,"ny":0.1}`))
	desk.push([]byte(`{"kind":"move","nx":0.2,"ny":0.2}`))
	ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()
	n := 0
	for {
		if _, ok := desk.pop(ctx2); !ok {
			break
		}
		n++
	}
	if n != 2 {
		t.Fatalf("desktop hover moves keep flowing as before: %d", n)
	}
}

// The takeover screen's hello says whether the box understands press and release: an older boxd does not report input-press, so the app keeps sending only taps.
func TestScreencastHelloSaysWhetherBoxTakesPress(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "tenant-press-hello", PlanPro, 4902)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	h.boxd.mu.Lock()
	h.boxd.holdScreencast = true
	h.boxd.mu.Unlock()
	srv := httptest.NewServer(h.rest)
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/boxes/" + b.ID + "/screencast"
	bearer := http.Header{"Authorization": {"Bearer " + key}}
	for _, features := range [][]string{nil, {FeatureInputPress}} {
		if err := h.store.HeartbeatBoxd(ctx, b.ID, "test", features, false, nil); err != nil {
			t.Fatal(err)
		}
		conn, hello := dialHello(t, url, bearer)
		conn.Close()
		if hello["press"] != (features != nil) {
			t.Fatalf("features %v: hello press = %v", features, hello["press"])
		}
	}
}
