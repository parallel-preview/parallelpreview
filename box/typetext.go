package box

import (
	"bufio"
	"bytes"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// typetext.go — how text typed during takeover (kind "text") reaches the box's screen.
//
// xdotool type alone is not enough for characters missing from the keyboard (CJK, emoji...): it temporarily maps a
// spare keycode to the character, presses it, and restores the mapping after delay/2. Apps (Chromium, IBus) often
// query X for the mapping only after the "mapping changed" notification, by which time it has been restored, so the
// character is dropped or a different one appears. In tests only 12-19 of 20 CJK characters arrived, and neither a
// larger --delay nor one combined invocation fixes it.
//
// So: ASCII runs still go through xdotool type as a whole (they are on the keyboard, no keycode needed). Other
// characters go one at a time:
//  1. xmodmap maps the character to a borrowed keycode. xmodmap waits for X to process it before exiting
//     (XCloseDisplay does an XSync first), so the new mapping is live when it returns.
//  2. xdotool key presses that character: xdotool finds it in the keymap and presses that keycode directly,
//     without borrowing and restoring on its own.
//  3. No restore. The same character keeps the same keycode; the oldest mapping is overwritten only when free slots
//     run out. Repeated characters do not touch the keymap again, so an app that looks up the mapping late still
//     gets the right character.
//
// Measured on a box (production image, with and without IBus, through the real POST /_sbx/input into Chromium,
// typetext_e2e_test.go): 240 CJK characters sent one per message all arrived in order, about 17 ms per character;
// a 46-character mixed sentence in one message took 0.54 s. So about 250 or more non-ASCII characters in one message
// exceed the 5 seconds control's relay waits for boxd.

// Use every free keycode: a repeated phrase can keep each rune mapped instead of
// remapping a slot before Chromium has interpreted the previous key event.
const imeSlotCount = 19

// imeSlotsFile records which keycodes this box borrowed. A restarted boxd reuses them: borrowed keycodes are mapped
// and no longer empty, so choosing again each time would keep eating free keycodes (Xvfb's default keymap has only 19).
// /run is cleared at boot, together with X's keymap.
var imeSlotsFile = "/run/sbx/ime-keycodes"

// textTyper sends text into the virtual display. The zero value is ready to use; one text is typed at a time, and
// the next waits until the previous one is done (in the order received).
type textTyper struct {
	mu       sync.Mutex
	slots    []int
	next     int
	ready    bool
	mapped   map[rune]int
	occupant map[int]rune
	// run and output execute the X tools (xdotool, xmodmap); nil runs the real ones. Tests replace them.
	run    func(name string, args ...string) error
	output func(name string, args ...string) ([]byte, error)
}

// textRun is one piece to type: a non-empty ascii is typed whole with xdotool type; otherwise it is a single character r missing from the keyboard.
type textRun struct {
	ascii string
	r     rune
}

// splitText splits text into ASCII runs and individual other characters, keeping the order.
func splitText(s string) []textRun {
	var out []textRun
	var ascii strings.Builder
	flush := func() {
		if ascii.Len() > 0 {
			out = append(out, textRun{ascii: ascii.String()})
			ascii.Reset()
		}
	}
	for _, r := range s {
		if r < 0x80 {
			ascii.WriteRune(r)
			continue
		}
		flush()
		out = append(out, textRun{r: r})
	}
	flush()
	return out
}

// keysymName is the character's keysym name in X (U+4E2D → U4E2D); xmodmap and xdotool both accept it and resolve it to the same keysym.
func keysymName(r rune) string {
	return fmt.Sprintf("U%04X", r)
}

// Type types text.
func (t *textTyper) Type(s string) {
	if s == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, run := range splitText(s) {
		if run.ascii != "" {
			t.xdo("type", "--", run.ascii)
			continue
		}
		t.typeRune(run.r)
	}
}

// typeRune maps a borrowed keycode to the character, then presses it. Without a keycode (keymap full, no xmodmap) it falls back to xdotool type.
func (t *textTyper) typeRune(r rune) {
	if _, ok := t.mapped[r]; ok {
		// The mapping stays installed in X until this slot is evicted.
		t.xdo("key", keysymName(r))
		return
	}
	slot, ok := t.nextSlot()
	if !ok {
		t.xdo("type", "--", string(r))
		return
	}
	sym := keysymName(r)
	if old, occupied := t.occupant[slot]; occupied {
		delete(t.mapped, old)
		delete(t.occupant, slot)
	}
	// Put the character in both columns (unshifted and shifted): with one column X splits a cased letter like É
	// into é/É, and xdotool, seeing its character in the first column, skips Shift and types lowercase.
	if err := t.exec("xmodmap", "-e", fmt.Sprintf("keycode %d = %s %s", slot, sym, sym)); err != nil {
		log.Printf("[boxd] xmodmap keycode %d = %s: %v", slot, sym, err)
		t.xdo("type", "--", string(r))
		return
	}
	if t.mapped == nil {
		t.mapped = make(map[rune]int)
		t.occupant = make(map[int]rune)
	}
	t.mapped[r] = slot
	t.occupant[slot] = r
	t.xdo("key", sym)
}

// nextSlot returns the next borrowed keycode in turn. Which keycodes to borrow is decided on first use.
func (t *textTyper) nextSlot() (int, bool) {
	if !t.ready {
		t.slots = t.loadSlots()
		t.ready = true
	}
	if len(t.slots) == 0 {
		return 0, false
	}
	k := t.slots[t.next%len(t.slots)]
	t.next++
	return k, true
}

// loadSlots reuses the keycodes borrowed before (when the file exists); otherwise it picks the last free keycodes in the keymap and records them.
func (t *textTyper) loadSlots() []int {
	if raw, err := os.ReadFile(imeSlotsFile); err == nil {
		if slots := parseSlots(string(raw)); len(slots) > 0 {
			return slots
		}
	}
	out, err := t.out("xmodmap", "-pke")
	if err != nil {
		log.Printf("[boxd] xmodmap -pke: %v", err)
		return nil
	}
	slots := emptyKeycodes(out, imeSlotCount)
	if len(slots) == 0 {
		log.Printf("[boxd] no free keycode for typing non-ASCII text; falling back to xdotool type")
		return nil
	}
	parts := make([]string, len(slots))
	for i, k := range slots {
		parts[i] = strconv.Itoa(k)
	}
	if err := os.MkdirAll(filepath.Dir(imeSlotsFile), 0o755); err == nil {
		if err := os.WriteFile(imeSlotsFile, []byte(strings.Join(parts, " ")+"\n"), 0o644); err != nil {
			log.Printf("[boxd] save %s: %v", imeSlotsFile, err)
		}
	}
	return slots
}

// emptyKeycodes picks the last n keycodes with no mapping from xmodmap -pke output (nothing after "keycode 248 ="), in ascending order.
func emptyKeycodes(pke []byte, n int) []int {
	var empty []int
	sc := bufio.NewScanner(bytes.NewReader(pke))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 3 || f[0] != "keycode" || f[2] != "=" {
			continue
		}
		if k, err := strconv.Atoi(f[1]); err == nil && k >= 8 && k <= 255 {
			empty = append(empty, k)
		}
	}
	sort.Ints(empty)
	if len(empty) > n {
		empty = empty[len(empty)-n:]
	}
	return empty
}

// parseSlots reads the recorded keycode list; if any entry is invalid, the whole list is treated as absent.
func parseSlots(s string) []int {
	var out []int
	for _, f := range strings.Fields(s) {
		k, err := strconv.Atoi(f)
		if err != nil || k < 8 || k > 255 {
			return nil
		}
		out = append(out, k)
	}
	return out
}

func (t *textTyper) xdo(args ...string) {
	if err := t.exec("xdotool", args...); err != nil {
		log.Printf("[boxd] xdotool %v: %v", args, err)
	}
}

func (t *textTyper) exec(name string, args ...string) error {
	if t.run != nil {
		return t.run(name, args...)
	}
	return xCmd(name, args...).Run()
}

func (t *textTyper) out(name string, args ...string) ([]byte, error) {
	if t.output != nil {
		return t.output(name, args...)
	}
	return xCmd(name, args...).Output()
}

// xCmd builds an X tool command attached to the virtual display (same environment as xdotoolCmd).
func xCmd(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.Env = append(cmd.Environ(), "DISPLAY="+displayNum, "LC_ALL=C.UTF-8")
	return cmd
}
