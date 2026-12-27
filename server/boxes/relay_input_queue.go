package boxes

import (
	"context"
	"encoding/json"
	"math"
	"sync"
	"time"
)

// A phone wheel event becomes a complete native swipe. A touch gesture used to
// send one every 30ms while each iPhone command took about 800ms: subsequent taps
// waited behind seconds of obsolete swipes. Collect each burst before dispatch,
// and keep reading while the current native command runs.
const deviceWheelQuiet = 60 * time.Millisecond
const inputQueueLimit = 128

// FeatureInputPress: boxd understands down/up (press, release) and move while pressed. The takeover screen's hello carries press,
// and only then does the app send mouse holds, long presses and drags as press and release; old boxd silently drops these, so the app keeps sending only taps.
const FeatureInputPress = "input-press"

type queuedInput struct {
	raw        json.RawMessage
	kind       string
	nx, ny, dy float64
	readyAt    time.Time
}

type relayInputQueue struct {
	mu      sync.Mutex
	items   []queuedInput
	changed chan struct{}
	device  bool
	// pressed: a finger is down on the phone (down received, no up yet). A move now is a drag and must be sent; without a press it is mouse hover and is dropped.
	pressed bool
}

func newRelayInputQueue(device bool) *relayInputQueue {
	return &relayInputQueue{changed: make(chan struct{}, 1), device: device}
}

func (q *relayInputQueue) push(raw json.RawMessage) bool {
	item := queuedInput{raw: raw}
	if q.device {
		var m struct {
			Kind string  `json:"kind"`
			NX   float64 `json:"nx"`
			NY   float64 `json:"ny"`
			DY   float64 `json:"dy"`
		}
		if json.Unmarshal(raw, &m) == nil {
			item.kind, item.nx, item.ny, item.dy = m.Kind, m.NX, m.NY, m.DY
			if m.Kind == "wheel" {
				item.readyAt = time.Now().Add(deviceWheelQuiet)
			}
		}
	}
	q.mu.Lock()
	switch item.kind {
	case "down":
		q.pressed = true
	case "up":
		q.pressed = false
	case "move":
		// Phones have no hover: queue movement only while a finger is down (a drag).
		if !q.pressed {
			q.mu.Unlock()
			return true
		}
		// Each phone event is one native command: unsent moves keep only the last position so drags keep up with the finger.
		if n := len(q.items); n > 0 && q.items[n-1].kind == "move" {
			q.items[n-1] = item
			q.mu.Unlock()
			q.notify()
			return true
		}
	}
	if n := len(q.items); n > 0 && item.kind == "wheel" {
		last := &q.items[n-1]
		if last.kind == "wheel" && last.nx == item.nx && last.ny == item.ny && last.dy*item.dy >= 0 {
			last.dy = math.Max(-1, math.Min(1, last.dy+item.dy))
			last.raw, _ = json.Marshal(struct {
				Kind string  `json:"kind"`
				NX   float64 `json:"nx"`
				NY   float64 `json:"ny"`
				DY   float64 `json:"dy"`
			}{"wheel", last.nx, last.ny, last.dy})
			last.readyAt = item.readyAt
			q.mu.Unlock()
			q.notify()
			return true
		}
	}
	if len(q.items) >= inputQueueLimit {
		q.mu.Unlock()
		return false
	}
	q.items = append(q.items, item)
	q.mu.Unlock()
	q.notify()
	return true
}

func (q *relayInputQueue) notify() {
	select {
	case q.changed <- struct{}{}:
	default:
	}
}

func (q *relayInputQueue) pop(ctx context.Context) (json.RawMessage, bool) {
	for {
		if ctx.Err() != nil {
			return nil, false
		}
		q.mu.Lock()
		var wait time.Duration
		if len(q.items) > 0 {
			item := q.items[0]
			if len(q.items) == 1 {
				wait = time.Until(item.readyAt)
			}
			if wait <= 0 {
				q.items[0] = queuedInput{}
				q.items = q.items[1:]
				q.mu.Unlock()
				return item.raw, true
			}
		}
		q.mu.Unlock()
		var timer *time.Timer
		var deadline <-chan time.Time
		if wait > 0 {
			timer = time.NewTimer(wait)
			deadline = timer.C
		}
		select {
		case <-ctx.Done():
		case <-q.changed:
		case <-deadline:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}
