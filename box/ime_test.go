package box

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func nextPublished(t *testing.T, got <-chan bool) bool {
	t.Helper()
	select {
	case v := <-got:
		return v
	case <-time.After(2 * time.Second):
		t.Fatal("nothing published")
		return false
	}
}

// waitPublished waits until publish reports want, skipping other values on the way (e.g. as soon as the panel connects, IBus gives focus to the fake context).
func waitPublished(t *testing.T, got <-chan bool, want bool) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case v := <-got:
			if v == want {
				return
			}
		case <-deadline:
			t.Fatalf("never published %v", want)
		}
	}
}

func nothingPublished(t *testing.T, got <-chan bool, within time.Duration) {
	t.Helper()
	select {
	case v := <-got:
		t.Fatalf("published %v, want nothing", v)
	case <-time.After(within):
	}
}

func TestFocusTrackerReportsEditableOnlyWhenARealFieldHasFocus(t *testing.T) {
	got := make(chan bool, 10)
	tr := &focusTracker{settle: 20 * time.Millisecond, publish: func(e bool) { got <- e }}
	field := dbus.ObjectPath("/org/freedesktop/IBus/InputContext_7")
	other := dbus.ObjectPath("/org/freedesktop/IBus/InputContext_8")

	tr.focus(field, true)
	if !nextPublished(t, got) {
		t.Fatal("clicked an input field: should be editable")
	}
	// Clicking from one field to another: the old FocusOut and new FocusIn arrive back to back; report once, with no "not editable" in between.
	tr.focus(field, false)
	tr.focus(other, true)
	if !nextPublished(t, got) {
		t.Fatal("moved to another field: still editable")
	}
	nothingPublished(t, got, 60*time.Millisecond)
	// A late FocusOut from a context that already lost focus does not affect the one holding focus now.
	tr.focus(field, false)
	if !nextPublished(t, got) {
		t.Fatal("another context's FocusOut should not hide the keyboard")
	}
	// Clicking blank page space: focus goes back to IBus's own fake context.
	tr.focus(other, false)
	tr.focus(ibusFakeContext, true)
	if nextPublished(t, got) {
		t.Fatal("focus on the fake context: not editable")
	}
	// The whole window loses focus; not even the fake context has it.
	tr.focus(field, true)
	tr.focus(field, false)
	if nextPublished(t, got) {
		t.Fatal("nothing has focus: not editable")
	}
}

func TestIMEChangedClosesOnlyWhenTheStateChanges(t *testing.T) {
	setIMEEditable(false)
	_, changed := imeSnapshot()
	setIMEEditable(false)
	select {
	case <-changed:
		t.Fatal("should not notify when the state did not change")
	default:
	}
	setIMEEditable(true)
	select {
	case <-changed:
	default:
		t.Fatal("should notify when the state changed")
	}
	if editable, _ := imeSnapshot(); !editable {
		t.Fatal("snapshot should return the new state")
	}
	setIMEEditable(false)
}

func TestWritePartCarriesTypeAndLength(t *testing.T) {
	rec := httptest.NewRecorder()
	if err := writePart(rec, rec, "application/json", []byte(`{"type":"ime","editable":true}`)); err != nil {
		t.Fatal(err)
	}
	want := "--sbxframe\r\nContent-Type: application/json\r\nContent-Length: 30\r\n\r\n{\"type\":\"ime\",\"editable\":true}\r\n"
	if got := rec.Body.String(); got != want {
		t.Fatalf("part = %q, want %q", got, want)
	}
}

func TestIMEEnvPointsAppsAtTheBoxIBus(t *testing.T) {
	env := map[string]bool{}
	for _, kv := range imEnv() {
		env[kv] = true
	}
	for _, want := range []string{"GTK_IM_MODULE=ibus", "QT_IM_MODULE=ibus", "IBUS_ADDRESS=" + ibusAddress} {
		if !env[want] {
			t.Errorf("imEnv missing %s", want)
		}
	}
}

// Real IBus: runs only where ibus-daemon is installed (the box). Creates an input context the way GTK's input module does
// and focuses it; the panel must see "editable", and after focus is removed, "not editable".
func TestIBusPanelFollowsInputContextFocus(t *testing.T) {
	daemon, err := exec.LookPath("ibus-daemon")
	if err != nil {
		t.Skip("ibus-daemon not installed")
	}
	dir := t.TempDir()
	addr := "unix:path=" + filepath.Join(dir, "bus")
	var logs bytes.Buffer
	cmd := exec.Command(daemon, "--panel=disable", "--config=disable", "--emoji-extension=disable", "--address="+addr)
	cmd.Env = append(os.Environ(), "HOME="+dir, "XDG_CACHE_HOME="+dir, "XDG_CONFIG_HOME="+dir, "IBUS_ADDRESS="+addr)
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("ibus-daemon output:\n%s", logs.String())
		}
	}()

	got := make(chan bool, 10)
	tr := &focusTracker{settle: 20 * time.Millisecond, publish: func(e bool) { got <- e }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	panelDone := make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			err := runIBusPanel(ctx, addr, tr)
			if ctx.Err() != nil || i > 50 {
				panelDone <- err
				return
			}
			time.Sleep(100 * time.Millisecond) // daemon has not opened the socket yet
		}
	}()

	var client *dbus.Conn
	for i := 0; ; i++ {
		client, err = dbus.Connect(addr)
		if err == nil {
			var has bool
			if err = client.BusObject().Call("org.freedesktop.DBus.NameHasOwner", 0, ibusPanelName).Store(&has); err == nil && has {
				break
			}
			client.Close()
			if err == nil {
				err = errNoPanel
			}
		}
		if i > 50 {
			t.Fatalf("panel never came up: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer client.Close()

	var icPath dbus.ObjectPath
	if err := client.Object("org.freedesktop.IBus", "/org/freedesktop/IBus").Call("org.freedesktop.IBus.CreateInputContext", 0, "sbx-test").Store(&icPath); err != nil {
		t.Fatal(err)
	}
	ic := client.Object("org.freedesktop.IBus", icPath)
	const capPreeditText, capFocus = 1 << 0, 1 << 3
	if err := ic.Call("org.freedesktop.IBus.InputContext.SetCapabilities", 0, uint32(capPreeditText|capFocus)).Err; err != nil {
		t.Fatal(err)
	}
	// As soon as the panel connects, IBus gives focus to the fake context (not editable); this context comes after.
	waitPublished(t, got, false)
	if err := ic.Call("org.freedesktop.IBus.InputContext.FocusIn", 0).Err; err != nil {
		t.Fatal(err)
	}
	waitPublished(t, got, true) // input context gains focus: editable
	if err := ic.Call("org.freedesktop.IBus.InputContext.FocusOut", 0).Err; err != nil {
		t.Fatal(err)
	}
	waitPublished(t, got, false) // input context loses focus: not editable
	cancel()
	select {
	case <-panelDone:
	case <-time.After(2 * time.Second):
		t.Fatal("panel did not stop with its context")
	}
}

var errNoPanel = errTest("panel name has no owner yet")

type errTest string

func (e errTest) Error() string { return string(e) }
