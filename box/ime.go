package box

import (
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

// ime.go — whether what is focused in the box right now is a text field: if so, the keyboard pops up for the person
// taking over from a phone, and it hides when they tap elsewhere.
//
// GTK/Qt apps on the box desktop (Chromium, Electron, Firefox) take text input through the IBus input method framework:
// when focus enters an editable spot (input, textarea, contenteditable, password field), the app hands its input
// context to IBus; when focus leaves, IBus moves focus to its own fake context.
// boxd acts as the panel on the IBus bus (the part that normally draws the candidate window); IBus notifies the panel
// on every focus change, so this knows whether typing is possible right now.
// It does not use the accessibility interface (at-spi): once Chromium enables its accessibility tree, every page change
// costs extra work, while this path costs almost nothing.
//
// IBus runs on a fixed socket under sbx-ibus.service; execEnv makes every program started by exec use it (imEnv).

const (
	ibusAddress   = "unix:path=/run/sbx-ibus/bus"
	ibusPanelName = "org.freedesktop.IBus.Panel"
	ibusPanelPath = dbus.ObjectPath("/org/freedesktop/IBus/Panel")
	// ibusFakeContext is the first context IBus creates at startup; it holds focus whenever no field has it.
	ibusFakeContext = dbus.ObjectPath("/org/freedesktop/IBus/InputContext_1")
	// imeSettle: when another field is clicked, IBus sends the old FocusOut then the new FocusIn a few milliseconds
	// apart; the state counts only after they settle, so the keyboard does not hide and pop right back up.
	imeSettle = 30 * time.Millisecond
)

// imEnv is the environment for programs started by exec: GTK and Qt apps connect to the box's IBus.
// When IBus is not running, GTK's ibus module falls back to plain input, so typing is unaffected.
func imEnv() []string {
	return []string{
		"GTK_IM_MODULE=ibus",
		"QT_IM_MODULE=ibus",
		"IBUS_ADDRESS=" + ibusAddress,
	}
}

type imeState struct {
	mu       sync.Mutex
	editable bool
	changed  chan struct{} // closed and replaced on every state change: open streams see it and send the new state to the person taking over
}

var ime = &imeState{changed: make(chan struct{})}

// imeSnapshot returns whether typing is possible now and the channel that closes on the next change. Both are read under one lock, so no change in between is missed.
func imeSnapshot() (bool, <-chan struct{}) {
	ime.mu.Lock()
	defer ime.mu.Unlock()
	return ime.editable, ime.changed
}

func setIMEEditable(editable bool) {
	ime.mu.Lock()
	defer ime.mu.Unlock()
	if ime.editable == editable {
		return
	}
	ime.editable = editable
	close(ime.changed)
	ime.changed = make(chan struct{})
}

// focusTracker turns IBus FocusIn/FocusOut into "can type right now", passing it to publish after it has been stable for settle.
type focusTracker struct {
	mu      sync.Mutex
	focused dbus.ObjectPath // context holding focus now; empty means none
	settle  time.Duration
	timer   *time.Timer
	publish func(editable bool)
}

func (t *focusTracker) focus(ic dbus.ObjectPath, in bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case in:
		t.focused = ic
	case t.focused == ic:
		t.focused = ""
	}
	editable := t.focused != "" && t.focused != ibusFakeContext
	if t.timer != nil {
		t.timer.Stop()
	}
	t.timer = time.AfterFunc(t.settle, func() { t.publish(editable) })
}

// reset is used when the IBus connection drops: with focus unknown, treat it as not editable so the person's keyboard does not stay open.
func (t *focusTracker) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.focused = ""
	if t.timer != nil {
		t.timer.Stop()
	}
	t.publish(false)
}

// ibusPanel is the panel exported on the IBus bus. IBus also calls candidate and cursor position methods; they are
// not exported here, and IBus ignores the "no such method" reply (it does not wait for replies to those).
type ibusPanel struct{ t *focusTracker }

func (p *ibusPanel) FocusIn(ic dbus.ObjectPath) *dbus.Error {
	p.t.focus(ic, true)
	return nil
}

func (p *ibusPanel) FocusOut(ic dbus.ObjectPath) *dbus.Error {
	p.t.focus(ic, false)
	return nil
}

// watchIME connects to the box's IBus as the panel and reconnects when dropped, until ctx ends. It does nothing without
// a desktop; while IBus is not running it retries at most every 30 seconds and the stream reports not editable meanwhile.
func (b *Box) watchIME(ctx context.Context) {
	if !b.cfg.Display {
		return
	}
	t := &focusTracker{settle: imeSettle, publish: setIMEEditable}
	wait := time.Second
	logged := ""
	for ctx.Err() == nil {
		start := time.Now()
		err := runIBusPanel(ctx, ibusAddress, t)
		t.reset()
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			wait, logged = time.Second, ""
		}
		// IBus not up yet (at boot) or not installed keeps failing: log the same error only once instead of flooding.
		if msg := err.Error(); msg != logged {
			log.Printf("[boxd] ibus panel: %v (retrying)", err)
			logged = msg
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, 30*time.Second)
	}
}

var errIBusSocketMissing = errors.New("ibus socket not there")

// runIBusPanel connects to IBus once and takes the panel name, running until the connection drops or ctx ends.
func runIBusPanel(ctx context.Context, address string, t *focusTracker) error {
	if path, ok := strings.CutPrefix(address, "unix:path="); ok {
		if _, err := os.Stat(path); err != nil {
			return errIBusSocketMissing
		}
	}
	conn, err := dbus.Connect(address, dbus.WithContext(ctx))
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.Export(&ibusPanel{t: t}, ibusPanelPath, ibusPanelName); err != nil {
		return err
	}
	// Replace any existing panel (IBus's own UI is disabled in the box, so there should be none).
	reply, err := conn.RequestName(ibusPanelName, dbus.NameFlagReplaceExisting|dbus.NameFlagDoNotQueue)
	if err != nil {
		return err
	}
	if reply != dbus.RequestNameReplyPrimaryOwner && reply != dbus.RequestNameReplyAlreadyOwner {
		return errors.New("ibus panel name is taken")
	}
	log.Printf("[boxd] ibus panel up on %s", address)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-conn.Context().Done():
		return errors.New("ibus connection closed")
	}
}
