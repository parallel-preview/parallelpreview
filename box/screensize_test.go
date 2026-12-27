package box

import (
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestFitScreenKeepsPhonesAndShrinksWhatXvfbCannotShow(t *testing.T) {
	cases := []struct{ w, h, wantW, wantH int }{
		{390, 760, 390, 760},    // upright iPhone: unchanged
		{391, 761, 390, 760},    // width and height must be even
		{393, 852, 368, 800},    // taller than 800: scaled to 800 high
		{1920, 1080, 1280, 720}, // wider than 1280: scaled to 1280 wide
		{1280, 800, 1280, 800},
		{100, 100, 240, 240}, // too small: shortest side 240
		{0, 0, 1280, 800},    // not given: the original size
	}
	for _, c := range cases {
		if w, h := fitScreen(c.w, c.h); w != c.wantW || h != c.wantH {
			t.Errorf("fitScreen(%d, %d) = %dx%d, want %dx%d", c.w, c.h, w, h, c.wantW, c.wantH)
		}
	}
}

func TestRefitWindowFillsTheScreenWithTheMainWindowAndKeepsDialogsOnScreen(t *testing.T) {
	type want struct {
		x, y, w, h int
		ok         bool
	}
	cases := []struct {
		name string
		g    WindowGeometry
		want want
	}{
		{"a browser filling the old screen fills the new one", WindowGeometry{X: 0, Y: 0, W: 1280, H: 800}, want{0, 0, 390, 760, true}},
		{"an open Electron main window that is not full screen counts too", WindowGeometry{X: 40, Y: 30, W: 1000, H: 700}, want{0, 0, 390, 760, true}},
		{"a small dialog at the bottom right shrinks and moves back on screen", WindowGeometry{X: 800, Y: 400, W: 400, H: 300}, want{0, 400, 390, 300, true}},
		{"a small window already inside the new screen stays", WindowGeometry{X: 10, Y: 10, W: 200, H: 100}, want{}},
		{"1x1 helper windows are ignored", WindowGeometry{X: 0, Y: 0, W: 1, H: 1}, want{}},
	}
	for _, c := range cases {
		x, y, w, h, ok := refitWindow(c.g, 1280, 800, 390, 760)
		if got := (want{x, y, w, h, ok}); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
	// Back to 1280x800: a phone-sized main window that filled the old screen grows back.
	if x, y, w, h, ok := refitWindow(WindowGeometry{W: 390, H: 760}, 390, 760, 1280, 800); !ok || x != 0 || y != 0 || w != 1280 || h != 800 {
		t.Errorf("back to the original size: got %d,%d %dx%d %v", x, y, w, h, ok)
	}
}

const xvfbQuery = `Screen 0: minimum 1 x 1, current 1280 x 800, maximum 1280 x 800
screen connected primary 1280x800+0+0 0mm x 0mm
   1280x800      0.00*
`

// fakeX replaces operations on X with fakes and restores the screen state after the test.
func fakeX(t *testing.T, query string, fail string) (*[][]string, *[]string) {
	t.Helper()
	var calls [][]string
	var placed []string
	oldX, oldList, oldPlace, oldEnsure, oldAt, oldMove, oldWM := runXrandr, listWindows, placeWindow, ensureXrandrMode, pointerAt, movePointer, wmPresent
	pointerAt = func() (int, int, bool) { return 0, 0, false }
	movePointer = func(int, int) {}
	wmPresent = func() bool { return true }
	runXrandr = func(args ...string) ([]byte, error) {
		calls = append(calls, args)
		if args[0] == "-q" {
			return []byte(query), nil
		}
		if fail != "" && args[0] == fail {
			return []byte("X Error of failed request"), errors.New("exit status 1")
		}
		return nil, nil
	}
	listWindows = func() []placedWindow {
		return []placedWindow{{ID: "11", WindowGeometry: WindowGeometry{W: 1280, H: 800}}, {ID: "12", WindowGeometry: WindowGeometry{W: 1, H: 1}}}
	}
	placeWindow = func(id string, x, y, w, h int) {
		placed = append(placed, strings.Join([]string{id, strconv.Itoa(x), strconv.Itoa(y), strconv.Itoa(w), strconv.Itoa(h)}, " "))
	}
	ensureXrandrMode = func(w, h int) error {
		calls = append(calls, []string{"ensure", strconv.Itoa(w), strconv.Itoa(h)})
		if fail == "ensure" {
			return errors.New("mode keeper unavailable")
		}
		return nil
	}
	t.Cleanup(func() {
		runXrandr, listWindows, placeWindow, ensureXrandrMode, pointerAt, movePointer, wmPresent = oldX, oldList, oldPlace, oldEnsure, oldAt, oldMove, oldWM
		display.mu.Lock()
		display.w, display.h = defaultScreenW, defaultScreenH
		display.mu.Unlock()
	})
	return &calls, &placed
}

func TestSetScreenSizeSwitchesXvfbMovesWindowsAndTellsTheStreams(t *testing.T) {
	calls, placed := fakeX(t, xvfbQuery, "")
	changed := displayChanged()
	w, h, err := setScreenSize(390, 760)
	if err != nil || w != 390 || h != 760 {
		t.Fatalf("setScreenSize = %dx%d, %v", w, h, err)
	}
	want := [][]string{
		{"-q"},
		{"ensure", "390", "760"},
		{"--output", "screen", "--mode", "390x760", "--fb", "390x760"},
	}
	if !reflect.DeepEqual(*calls, want) {
		t.Fatalf("xrandr calls = %q\nwant %q", *calls, want)
	}
	if sw, sh := screenDims(); sw != 390 || sh != 760 || screenSizeArg() != "390x760" {
		t.Fatalf("screen = %dx%d %q", sw, sh, screenSizeArg())
	}
	select {
	case <-changed:
	default:
		t.Fatal("open streams were not told the screen size changed")
	}
	if !reflect.DeepEqual(*placed, []string{"11 0 0 390 760"}) {
		t.Fatalf("placed = %q", *placed)
	}
	// Click coordinates use the new size
	if got := InputCommand(inputMsg{Kind: "click", NX: 0.5, NY: 0.5}); got[1] != "195" || got[2] != "380" {
		t.Fatalf("click = %q", got)
	}

	// The same size sent again does nothing (rotating the phone or opening/closing the keyboard sends it again)
	*calls = nil
	changed = displayChanged()
	if _, _, err := setScreenSize(391, 761); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 0 {
		t.Fatalf("size unchanged but xrandr still ran: %q", *calls)
	}
	select {
	case <-changed:
		t.Fatal("size unchanged but streams were told to restart")
	default:
	}
}

func TestSetScreenSizeReusesAModeXrandrAlreadyHas(t *testing.T) {
	q := xvfbQuery + "   390x760       0.00  \n"
	calls, _ := fakeX(t, q, "")
	if _, _, err := setScreenSize(390, 760); err != nil {
		t.Fatal(err)
	}
	for _, c := range *calls {
		if c[0] == "ensure" {
			t.Fatalf("mode already exists but was added again: %q", *calls)
		}
	}
}

func TestSetScreenSizeLeavesEverythingAloneWhenXrandrFails(t *testing.T) {
	_, placed := fakeX(t, xvfbQuery, "--output")
	changed := displayChanged()
	w, h, err := setScreenSize(390, 760)
	if err == nil {
		t.Fatal("an xrandr failure must return an error")
	}
	if w != defaultScreenW || h != defaultScreenH {
		t.Fatalf("on failure the current size must be returned, got %dx%d", w, h)
	}
	if sw, sh := screenDims(); sw != defaultScreenW || sh != defaultScreenH {
		t.Fatalf("failed but the size changed: %dx%d", sw, sh)
	}
	select {
	case <-changed:
		t.Fatal("failed but streams were told to restart")
	default:
	}
	if len(*placed) != 0 {
		t.Fatalf("failed but windows were moved: %q", *placed)
	}
}

func TestSetScreenSizeFailsWithoutItsPersistentMode(t *testing.T) {
	calls, _ := fakeX(t, xvfbQuery, "ensure")
	if _, _, err := setScreenSize(390, 760); err == nil || !strings.Contains(err.Error(), "mode keeper unavailable") {
		t.Fatalf("setScreenSize error = %v", err)
	}
	if len(*calls) != 2 || (*calls)[1][0] != "ensure" {
		t.Fatalf("xrandr tried to switch without a mode: %q", *calls)
	}
}

func TestResetScreenOnStartCreatesLandscapeModeOnTallXvfb(t *testing.T) {
	q := `Screen 0: minimum 1 x 1, current 1280 x 1280, maximum 1280 x 1280
screen connected 1280x1280+0+0 0mm x 0mm
   1280x1280      0.00*
`
	calls, _ := fakeX(t, q, "")
	resetScreenOnStart()
	want := [][]string{{"-q"}, {"-q"}, {"ensure", "1280", "800"}, {"--output", "screen", "--mode", "1280x800", "--fb", "1280x800"}}
	if !reflect.DeepEqual(*calls, want) {
		t.Fatalf("xrandr calls = %q, want %q", *calls, want)
	}
	if w, h := screenDims(); w != 1280 || h != 800 {
		t.Fatalf("screen = %dx%d", w, h)
	}
}

// boxd restarts while someone has taken over: Xvfb is still at the phone's size, so on start it must return to 1280x800 and the recorded size must match the real one.
func TestResetScreenOnStartPutsXvfbBackToTheAISize(t *testing.T) {
	q := `Screen 0: minimum 1 x 1, current 390 x 760, maximum 1280 x 800
screen connected 390x760+0+0 0mm x 0mm
   1280x800       0.00
   390x760        0.00*
`
	calls, placed := fakeX(t, q, "")
	resetScreenOnStart()
	last := (*calls)[len(*calls)-1]
	if !reflect.DeepEqual(last, []string{"--output", "screen", "--mode", "1280x800", "--fb", "1280x800"}) {
		t.Fatalf("xrandr calls = %q", *calls)
	}
	for _, c := range *calls {
		if c[0] == "ensure" {
			t.Fatalf("1280x800 already exists and need not be added: %q", *calls)
		}
	}
	if w, h := screenDims(); w != defaultScreenW || h != defaultScreenH {
		t.Fatalf("screen = %dx%d", w, h)
	}
	// The fake main window is already 1280x800: nothing to move
	if len(*placed) != 0 {
		t.Fatalf("placed = %q", *placed)
	}

	// Already 1280x800: ask once and change nothing
	calls2, _ := fakeX(t, xvfbQuery, "")
	resetScreenOnStart()
	if !reflect.DeepEqual(*calls2, [][]string{{"-q"}}) {
		t.Fatalf("xrandr calls = %q", *calls2)
	}
}

func TestPortraitNeedsTallDisplayImage(t *testing.T) {
	display.mu.Lock()
	oldW, oldH := display.maxW, display.maxH
	display.maxW, display.maxH = 1280, 800
	display.mu.Unlock()
	defer func() {
		display.mu.Lock()
		display.maxW, display.maxH = oldW, oldH
		display.mu.Unlock()
	}()
	w, h := orientationDimensions("portrait")
	if w != 390 || h != 844 {
		t.Fatalf("portrait = %dx%d", w, h)
	}
	if fw, fh := fitScreen(w, h); fw == w && fh == h {
		t.Fatal("old 1280x800 image silently accepted a portrait screen")
	}
	display.mu.Lock()
	display.maxW, display.maxH = 1280, 1280
	display.mu.Unlock()
	if fw, fh := fitScreen(w, h); fw != w || fh != h {
		t.Fatalf("new image must fit portrait exactly, got %dx%d", fw, fh)
	}
}

// fakePointer puts the pointer at (x, y) and records each move (call after fakeX).
func fakePointer(t *testing.T, x, y int) *[]string {
	t.Helper()
	var moves []string
	pointerAt = func() (int, int, bool) { return x, y, true }
	movePointer = func(nx, ny int) {
		moves = append(moves, strconv.Itoa(nx)+","+strconv.Itoa(ny))
		x, y = nx, ny
	}
	return &moves
}

// Xvfb boots with the pointer in the center and screenshots keep drawing the arrow: boxd parks it at the bottom right on start.
func TestResetScreenOnStartParksThePointerInTheCorner(t *testing.T) {
	fakeX(t, xvfbQuery, "")
	moves := fakePointer(t, 640, 400)
	resetScreenOnStart()
	if !reflect.DeepEqual(*moves, []string{"1279,799"}) {
		t.Fatalf("moves = %q", *moves)
	}
	// An image without a window manager: keyboard focus follows the pointer, so the pointer must not be moved away.
	wmPresent = func() bool { return false }
	moves = fakePointer(t, 640, 400)
	resetScreenOnStart()
	if len(*moves) != 0 {
		t.Fatalf("must not move the pointer without a window manager: %q", *moves)
	}
}

// A pointer parked in the corner moves to the new corner when the screen resizes; one moved elsewhere by a person or test stays.
func TestSetScreenSizeKeepsAParkedPointerInTheCorner(t *testing.T) {
	fakeX(t, xvfbQuery, "")
	moves := fakePointer(t, 1279, 799)
	if _, _, err := setScreenSize(390, 760); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*moves, []string{"389,759"}) {
		t.Fatalf("moves = %q", *moves)
	}
	moves = fakePointer(t, 100, 200)
	if _, _, err := setScreenSize(1280, 800); err != nil {
		t.Fatal(err)
	}
	if len(*moves) != 0 {
		t.Fatalf("a pointer not parked in the corner must not be moved: %q", *moves)
	}
}
