package box

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// device_park.go — the iPhone simulator boots only when used (control's device_wake.go).
//
// "In use" is defined on the box side: an agent's psbx-ios is running (it holds a shared lock on <id>.inuse for the whole run) or just ran (<id>.used time),
// or someone has the box's screen open (viewers) or a recording is running. boxd's own calls (screen sampling, shots, live stream, per-step recording, takeover input)
// are all built by psbxIOSInternal with PSBX_INTERNAL=1 and do not count. The heartbeat carries each iPhone's idle seconds (DeviceUses); control freezes ones unused for 10 minutes.
// An agent shooting or recording the box's screen with sandbox_shot is tracked by control (screenPhone).
//
// Before freezing, control has boxd detach the device (DetachDevice): the iPhone's psbx-ios is kept and an <id>.parked marker is left.
// An agent running psbx-ios then writes <id>.want and waits; parkWatchLoop sees it and asks control every few seconds (WakeDevice),
// writing progress to <id>.wake for it to print; once control brings it back it calls AttachDevice as usual, the new psbx-ios replaces the old, the markers go, and the waiting one reruns its command.

const (
	parkWatchEvery = 500 * time.Millisecond
	// wakeAskEvery: how often to ask control while the want marker is still there.
	wakeAskEvery = 3 * time.Second
	// wantStale: psbx-ios waits at most 10 minutes; a marker older than this means nobody is waiting.
	wantStale = 11 * time.Minute
)

// goneLinger: after control says the device will not come back and the waiting psbx-ios has printed the reason and exited, the wrapper is removed this long later (tests shorten it).
var goneLinger = 10 * time.Second

// internalEnv is the environment boxd sets when it runs psbx-ios itself: not counted as use; if the iPhone is frozen it exits at once (exit code 75) instead of waking it.
const internalEnv = "PSBX_INTERNAL=1"

// psbxIOSInternal builds every psbx-ios boxd runs itself (sampling, shots, live stream, recording, takeover input, simulator restart).
// The marker is on the command line (env PSBX_INTERNAL=1 psbx-ios …), so it survives when Args are taken and run elsewhere or spliced into a bash -c string.
func psbxIOSInternal(ctx context.Context, args ...string) *exec.Cmd {
	argv := append([]string{internalEnv, "psbx-ios"}, args...)
	if ctx == nil {
		return exec.Command("env", argv...)
	}
	return exec.CommandContext(ctx, "env", argv...)
}

// deviceNow is the clock for these device paths: a Box in tests that only has devices has no deps.Now, so it uses the current time.
func (b *Box) deviceNow() time.Time {
	if b.deps.Now != nil {
		return b.deps.Now()
	}
	return time.Now()
}

func parkedPath(id string) string { return filepath.Join(deviceDir, id+".parked") }
func wantPath(id string) string   { return filepath.Join(deviceDir, id+".want") }
func wakePath(id string) string   { return filepath.Join(deviceDir, id+".wake") }
func usedPath(id string) string   { return filepath.Join(deviceDir, id+".used") }
func inUsePath(id string) string  { return filepath.Join(deviceDir, id+".inuse") }

// parkedDevice is an iPhone that was detached but whose psbx-ios is kept (frozen, waiting for someone to use it).
type parkedDevice struct {
	since    time.Time
	lastAsk  time.Time
	goneAt   time.Time // when control said it will not come back; removed after goneLinger
	lastWake string
}

// parkIOSLocked leaves the marker when an iPhone is detached (caller holds devices.mu): psbx-ios then waits for it to come back instead of connecting with a revoked key.
func (b *Box) parkIOSLocked(id string) {
	_ = os.WriteFile(parkedPath(id), nil, 0o600)
	_ = os.Remove(wantPath(id))
	_ = os.Remove(wakePath(id))
	if b.devices.parked == nil {
		b.devices.parked = map[string]*parkedDevice{}
	}
	b.devices.parked[id] = &parkedDevice{since: b.deviceNow()}
}

// unparkIOSLocked removes the marker when the iPhone is attached again (the new psbx-ios is in place); use is counted from now.
func (b *Box) unparkIOSLocked(id string) {
	_ = os.Remove(parkedPath(id))
	_ = os.Remove(wantPath(id))
	_ = os.Remove(wakePath(id))
	_ = os.WriteFile(usedPath(id), nil, 0o600)
	delete(b.devices.parked, id)
}

// dropParkedLocked removes the marker and wrapper of an iPhone that will not come back: later psbx-ios calls find nothing, as in a box without an iPhone.
func (b *Box) dropParkedLocked(id string) {
	for _, p := range []string{parkedPath(id), wantPath(id), wakePath(id), usedPath(id), inUsePath(id)} {
		_ = os.Remove(p)
	}
	delete(b.devices.parked, id)
	if len(b.devices.d) == 0 && len(b.devices.parked) == 0 {
		removeIOSShims()
	}
}

// parkWatchLoop looks after frozen iPhones: when psbx-ios leaves a want marker it asks control and writes progress for it to show.
func (b *Box) parkWatchLoop(ctx context.Context) {
	t := time.NewTicker(parkWatchEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			b.parkWatchOnce(ctx)
		}
	}
}

func (b *Box) parkWatchOnce(ctx context.Context) {
	now := b.deviceNow()
	type ask struct{ id string }
	var asks []ask
	b.devices.mu.Lock()
	for id, p := range b.devices.parked {
		if !p.goneAt.IsZero() {
			if now.Sub(p.goneAt) >= goneLinger {
				b.dropParkedLocked(id)
			}
			continue
		}
		st, err := os.Stat(wantPath(id))
		if err != nil {
			continue
		}
		if now.Sub(st.ModTime()) > wantStale {
			_ = os.Remove(wantPath(id))
			continue
		}
		if now.Sub(p.lastAsk) >= wakeAskEvery {
			p.lastAsk = now
			asks = append(asks, ask{id})
		}
	}
	b.devices.mu.Unlock()
	if b.ctrl == nil {
		return
	}
	for _, a := range asks {
		actx, cancel := context.WithTimeout(ctx, 10*time.Second)
		w, err := b.ctrl.WakeDevice(actx, a.id)
		cancel()
		msg := wakeMessage(w, err)
		b.devices.mu.Lock()
		if p, ok := b.devices.parked[a.id]; ok {
			if err == nil && w.State == "gone" {
				p.goneAt = b.deviceNow()
			}
			if msg != p.lastWake {
				p.lastWake = msg
				_ = os.WriteFile(wakePath(a.id), []byte(msg), 0o600)
			}
		}
		b.devices.mu.Unlock()
		if err != nil {
			log.Printf("[device] asking control to wake %s: %v", a.id, err)
		}
	}
}

// wakeMessage is the line written for the waiting psbx-ios to print (one starting with gone makes it exit after printing).
func wakeMessage(w DeviceWake, err error) string {
	if err != nil {
		return "waiting for ParallelPreview to answer; retrying"
	}
	switch w.State {
	case "ready":
		return "the iPhone simulator is up; reconnecting"
	case "queued":
		if w.Ahead > 0 {
			return fmt.Sprintf("every iPhone simulator slot is in use; waiting for one (%d ahead)", w.Ahead)
		}
		return "every iPhone simulator slot is in use; waiting for one"
	case "gone":
		if w.Message == "" {
			return "gone: this iPhone simulator was released; attach a new one with sandbox_device"
		}
		return "gone: " + w.Message
	}
	return "booting the iPhone simulator"
}

// DeviceUses is each attached iPhone's idle seconds (sent to control with the heartbeat). A running psbx-ios, someone viewing the screen, or a recording in progress all mean 0.
func (b *Box) DeviceUses(viewing bool) []DeviceUse {
	now := b.deviceNow()
	b.devices.mu.Lock()
	defer b.devices.mu.Unlock()
	var out []DeviceUse
	for id, att := range b.devices.d {
		if att.req.Platform != "ios" {
			continue
		}
		idle := 0
		if !viewing && !lockBusy(inUsePath(id)) {
			last := att.attachedAt
			if st, err := os.Stat(usedPath(id)); err == nil && st.ModTime().After(last) {
				last = st.ModTime()
			}
			idle = max(int(now.Sub(last).Seconds()), 0)
		}
		out = append(out, DeviceUse{ID: id, IdleSec: idle})
	}
	return out
}

// lockBusy: some psbx-ios holds a shared lock on this file (a command is still running). A missing file means no.
func lockBusy(path string) bool {
	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// DeviceUse is how many seconds one attached phone has been idle, matching control's type of the same name one to one.
type DeviceUse struct {
	ID      string `json:"id"`
	IdleSec int    `json:"idleSec"`
}

// DeviceWake is control's answer to "how is this frozen phone now": ready, waking, queued or gone.
type DeviceWake struct {
	State   string `json:"state"`
	Ahead   int    `json:"ahead,omitempty"`
	Message string `json:"message,omitempty"`
}
