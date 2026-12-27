package box

import (
	"bufio"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// screensize.go: whoever takes over, the box's screen changes to that device's size; when the person hands back
// (or everyone leaves) it returns to the AI's 1280x800.
//
// Taking over a desktop box from a phone squeezes a 1280x800 desktop into an upright phone: it can only be rotated
// ninety degrees or shrunk until text is too small to tap, and web pages stay in desktop layout. With the screen
// changed to the phone's size, full-screen windows (browser, Electron) shrink with it, pages switch to their mobile
// layout on their own, and one CSS pixel maps to one point on the phone.
//
// Xvfb's RandR can only change within the boot size (the maximum in xrandr -q is 1280x800); larger devices are scaled
// down to fit. Windows do not follow the screen size on their own, so xdotool resizes them here.
// Boxes attached to a phone are not changed: the person is looking at the phone, whose size cannot change.

const (
	defaultScreenW = 1280
	defaultScreenH = 800
	// minScreenEdge is the screen's shortest side: any smaller and a browser cannot even fit its address bar.
	minScreenEdge = 240
	// screenRestoreGrace is how long to wait after the last person taking over leaves before returning to 1280x800, so a brief network drop and reconnect does not make the screen jump around.
	screenRestoreGrace = 5 * time.Second
)

type displayState struct {
	mu         sync.Mutex
	w, h       int
	maxW, maxH int
	changed    chan struct{} // closed and replaced whenever the size changes: open streams see it and restart capture at the new size
	resize     sync.Mutex    // only one set of xrandr/xdotool runs at a time
}

var display = &displayState{w: defaultScreenW, h: defaultScreenH, maxW: defaultScreenW, maxH: defaultScreenH, changed: make(chan struct{})}

// screenDims returns the virtual screen's current width and height.
func screenDims() (int, int) {
	display.mu.Lock()
	defer display.mu.Unlock()
	return display.w, display.h
}

// screenSizeArg is "WxH" for x11grab -video_size.
func screenSizeArg() string {
	w, h := screenDims()
	return strconv.Itoa(w) + "x" + strconv.Itoa(h)
}

// displayChanged is closed the next time the screen size changes. Get it before reading the size so a change in between is not missed.
func displayChanged() <-chan struct{} {
	display.mu.Lock()
	defer display.mu.Unlock()
	return display.changed
}

// fitScreen brings a requested size into what Xvfb can do: larger than 1280x800 is scaled down to fit, the shortest
// side is at least minScreenEdge, and width and height are even (required by H.264).
func fitScreen(w, h int) (int, int) {
	if w <= 0 || h <= 0 {
		return defaultScreenW, defaultScreenH
	}
	display.mu.Lock()
	maxW, maxH := display.maxW, display.maxH
	display.mu.Unlock()
	if maxW == 0 || maxH == 0 {
		maxW, maxH = defaultScreenW, defaultScreenH
	}
	fw, fh := float64(w), float64(h)
	if s := min(float64(maxW)/fw, float64(maxH)/fh); s < 1 {
		fw, fh = fw*s, fh*s
	}
	w = max(int(fw), minScreenEdge)
	h = max(int(fh), minScreenEdge)
	w, h = min(w, maxW), min(h, maxH)
	return w - w%2, h - h%2
}

// runXrandr, listWindows and placeWindow operate on X; tests replace them with fakes.
var (
	runXrandr = func(args ...string) ([]byte, error) {
		cmd := exec.Command("xrandr", args...)
		cmd.Env = append(cmd.Environ(), "DISPLAY="+displayNum)
		return cmd.CombinedOutput()
	}
	listWindows = func() []placedWindow {
		ids, _ := visibleWindowIDs()
		var out []placedWindow
		for _, id := range ids {
			raw, err := xdotoolCmd("getwindowgeometry", "--shell", id).Output()
			if err != nil {
				continue
			}
			g, err := parseWindowGeometry(string(raw))
			if err != nil {
				continue
			}
			out = append(out, placedWindow{ID: id, WindowGeometry: g})
		}
		return out
	}
	placeWindow = func(id string, x, y, w, h int) {
		xdotool("windowmove", id, strconv.Itoa(x), strconv.Itoa(y))
		xdotool("windowsize", id, strconv.Itoa(w), strconv.Itoa(h))
	}
	// pointerAt and movePointer read and set the mouse pointer position (used by parkPointer).
	pointerAt = func() (int, int, bool) {
		out, err := xdotoolCmd("getmouselocation", "--shell").Output()
		if err != nil {
			return 0, 0, false
		}
		var x, y int
		var okX, okY bool
		for _, line := range strings.Split(string(out), "\n") {
			if v, found := strings.CutPrefix(line, "X="); found {
				x, err = strconv.Atoi(v)
				okX = err == nil
			} else if v, found := strings.CutPrefix(line, "Y="); found {
				y, err = strconv.Atoi(v)
				okY = err == nil
			}
		}
		return x, y, okX && okY
	}
	movePointer = func(x, y int) {
		xdotool("mousemove", strconv.Itoa(x), strconv.Itoa(y))
	}
	// wmPresent reports whether the virtual screen has a window manager (the image's sbx-openbox.service).
	wmPresent = func() bool {
		out, err := xCmd("xprop", "-root", "_NET_SUPPORTING_WM_CHECK").Output()
		return err == nil && strings.Contains(string(out), "window id")
	}
	// Xvfb removes modes created by xrandr when that short-lived client exits.
	// A persistent X client owns each mode until the box shuts down.
	ensureXrandrMode = func(w, h int) error {
		var conn net.Conn
		var err error
		for attempt := 0; attempt < 40; attempt++ {
			conn, err = net.DialTimeout("unix", "/run/psbx/randr-mode.sock", 250*time.Millisecond)
			if err == nil {
				break
			}
			time.Sleep(125 * time.Millisecond)
		}
		if err != nil {
			return fmt.Errorf("connect to Xvfb mode keeper: %w", err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(conn, "%d %d\n", w, h); err != nil {
			return err
		}
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil {
			return err
		}
		if line != "ok\n" {
			return fmt.Errorf("Xvfb mode keeper: %s", strings.TrimSpace(line))
		}
		return nil
	}
)

// placedWindow is a window on screen and its id (moved when the size changes).
type placedWindow struct {
	ID string
	WindowGeometry
}

var xrandrOutputRe = regexp.MustCompile(`(?m)^(\S+) connected`)

// setScreenSize changes the virtual screen to w×h (after fitScreen) and returns the actual size; does nothing if it is already that size.
func setScreenSize(w, h int) (int, int, error) {
	w, h = fitScreen(w, h)
	display.resize.Lock()
	defer display.resize.Unlock()
	oldW, oldH := screenDims()
	if w == oldW && h == oldH {
		return w, h, nil
	}
	px, py, pointerKnown := pointerAt()
	if err := xrandrSize(w, h); err != nil {
		return oldW, oldH, err
	}
	// The pointer was parked at the old screen's bottom-right corner (by parkPointer); after resizing, park it at the new
	// bottom-right, or X clamps it to the right edge of a narrower screen and the arrow shows up on screen again.
	if pointerKnown && px >= oldW-1 && py >= oldH-1 {
		movePointer(w-1, h-1)
	}
	display.mu.Lock()
	display.w, display.h = w, h
	close(display.changed)
	display.changed = make(chan struct{})
	display.mu.Unlock()
	for _, g := range listWindows() {
		if x, y, nw, nh, ok := refitWindow(g.WindowGeometry, oldW, oldH, w, h); ok {
			placeWindow(g.ID, x, y, nw, nh)
		}
	}
	log.Printf("[boxd] screen %dx%d -> %dx%d", oldW, oldH, w, h)
	return w, h, nil
}

// xrandrSize switches Xvfb to w×h: the boot size already exists; other sizes get a mode added first and then switched to.
func xrandrSize(w, h int) error {
	out, err := runXrandr("-q")
	if err != nil {
		return fmt.Errorf("xrandr -q: %v: %s", err, tailString(string(out), 200))
	}
	output := "screen"
	if m := xrandrOutputRe.FindStringSubmatch(string(out)); m != nil {
		output = m[1]
	}
	mode := strconv.Itoa(w) + "x" + strconv.Itoa(h)
	if !hasXrandrMode(string(out), mode) {
		if err := ensureXrandrMode(w, h); err != nil {
			return fmt.Errorf("create xrandr mode %s: %w", mode, err)
		}
	}
	if out, err := runXrandr("--output", output, "--mode", mode, "--fb", mode); err != nil {
		return fmt.Errorf("xrandr --mode %s: %v: %s", mode, err, tailString(string(out), 200))
	}
	return nil
}

// hasXrandrMode reports whether xrandr -q lists a mode with this name (at the start of a line, e.g. "   390x760   0.00*").
func hasXrandrMode(q, mode string) bool {
	for _, line := range strings.Split(q, "\n") {
		if f := strings.Fields(line); len(f) > 0 && f[0] == mode && strings.HasPrefix(line, " ") {
			return true
		}
	}
	return false
}

// refitWindow decides where a window goes after the screen is resized: one that filled the old screen (the main
// browser or Electron window) fills the new one; other small windows are shrunk and pushed back on screen only if
// they extend past the new screen, and otherwise left alone.
func refitWindow(g WindowGeometry, oldW, oldH, w, h int) (x, y, nw, nh int, ok bool) {
	if g.W <= 1 || g.H <= 1 {
		return 0, 0, 0, 0, false
	}
	if g.W*10 >= oldW*6 && g.H*10 >= oldH*6 {
		if g.X == 0 && g.Y == 0 && g.W == w && g.H == h {
			return 0, 0, 0, 0, false
		}
		return 0, 0, w, h, true
	}
	nw, nh = min(g.W, w), min(g.H, h)
	x = min(max(g.X, 0), w-nw)
	y = min(max(g.Y, 0), h-nh)
	if x == g.X && y == g.Y && nw == g.W && nh == g.H {
		return 0, 0, 0, 0, false
	}
	return x, y, nw, nh, true
}

// errScreenIsDevice: in a box attached to a phone, the person sees the phone's screen, whose size cannot change.
var errScreenIsDevice = errors.New("the box shows an attached device, whose screen size cannot change")

// resizeForViewer applies the screen size sent by the person taking over.
func (b *Box) resizeForViewer(w, h int) (int, int, error) {
	if b.AttachedScreen().ok() {
		return 0, 0, errScreenIsDevice
	}
	if !b.displayReady() {
		return 0, 0, fmt.Errorf("display %s not available", displayNum)
	}
	return setScreenSize(w, h)
}

// restoreScreen returns the screen to the AI's 1280x800.
func (b *Box) restoreScreen(why string) {
	wantW, wantH := b.aiScreenSize()
	if w, h := screenDims(); w == wantW && h == wantH {
		return
	}
	if _, _, err := setScreenSize(wantW, wantH); err != nil {
		log.Printf("[boxd] restore screen (%s): %v", why, err)
	}
}

// restoreScreenWhenAlone restores it once the last person taking over has left and nobody returns within screenRestoreGrace.
func (b *Box) restoreScreenWhenAlone() {
	time.AfterFunc(screenRestoreGrace, func() {
		b.mu.Lock()
		n := b.viewers
		b.mu.Unlock()
		if n == 0 {
			b.restoreScreen("no one is taking over")
		}
	})
}

// handleScreenSize is /input kind "screen": returns the size the box's screen actually changed to. Boxes attached to a phone do not change and return 204.
func (b *Box) handleScreenSize(w http.ResponseWriter, m inputMsg) {
	sw, sh, err := b.resizeForViewer(m.W, m.H)
	switch {
	case errors.Is(err, errScreenIsDevice):
		w.WriteHeader(http.StatusNoContent)
	case err != nil:
		log.Printf("[boxd] screen size %dx%d: %v", m.W, m.H, err)
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		writeJSON(w, http.StatusOK, map[string]int{"width": sw, "height": sh})
	}
}

var xrandrMaximumRe = regexp.MustCompile(`maximum (\d+) x (\d+)`)

var xrandrCurrentRe = regexp.MustCompile(`current (\d+) x (\d+)`)

func refreshDisplayMaximum() {
	out, err := runXrandr("-q")
	if err != nil {
		return
	}
	if maximum := xrandrMaximumRe.FindStringSubmatch(string(out)); maximum != nil {
		mw, _ := strconv.Atoi(maximum[1])
		mh, _ := strconv.Atoi(maximum[2])
		display.mu.Lock()
		display.maxW, display.maxH = mw, mh
		display.mu.Unlock()
	}
}

// parkPointer parks the mouse pointer at the screen's bottom-right corner. Xvfb boots with the pointer in the center,
// and x11grab draws it in every screenshot and recording; even with cursor:none on the page, Chromium only applies it
// after the pointer moves, so the arrow would sit in the middle of every screenshot. Parked in the corner, the arrow is
// almost entirely off screen, and tests of hover still move it there themselves.
// Only parked when there is a window manager: without one, keyboard focus follows the pointer (PointerRoot), and with the
// pointer in an empty corner, text typed by xdotool type lands on the desktop and is lost.
func parkPointer() {
	if !wmPresent() {
		return
	}
	w, h := screenDims()
	movePointer(w-1, h-1)
}

// resetScreenOnStart returns the screen to 1280x800 when boxd starts. If boxd restarted while someone had taken over
// (update, crash), Xvfb stays at that device's size while this records 1280x800, so screenshots and recordings would
// capture outside the screen and fail. A freshly started boxd has nobody taking over, so the screen should be the AI's size.
func resetScreenOnStart() {
	out, err := runXrandr("-q")
	if err != nil {
		return
	}
	defer parkPointer()
	if maximum := xrandrMaximumRe.FindStringSubmatch(string(out)); maximum != nil {
		mw, _ := strconv.Atoi(maximum[1])
		mh, _ := strconv.Atoi(maximum[2])
		display.mu.Lock()
		display.maxW, display.maxH = mw, mh
		display.mu.Unlock()
	}
	m := xrandrCurrentRe.FindStringSubmatch(string(out))
	if m == nil {
		return
	}
	w, _ := strconv.Atoi(m[1])
	h, _ := strconv.Atoi(m[2])
	if w == defaultScreenW && h == defaultScreenH {
		return
	}
	display.mu.Lock()
	display.w, display.h = w, h
	display.mu.Unlock()
	if _, _, err := setScreenSize(defaultScreenW, defaultScreenH); err != nil {
		log.Printf("[boxd] reset screen from %dx%d: %v", w, h, err)
	}
}

func orientationDimensions(orientation string) (int, int) {
	if orientation == "portrait" {
		return 390, 844
	}
	return defaultScreenW, defaultScreenH
}
func (b *Box) aiScreenSize() (int, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.claim != nil {
		return orientationDimensions(b.claim.Orientation)
	}
	return defaultScreenW, defaultScreenH
}
func (b *Box) handleOrientation(w http.ResponseWriter, r *http.Request) {
	if !b.requireReady(w) {
		return
	}
	var body struct {
		Orientation string `json:"orientation"`
	}
	if decodeJSON(r, &body) != nil || (body.Orientation != "portrait" && body.Orientation != "landscape") {
		writeErr(w, http.StatusBadRequest, errors.New("orientation must be portrait or landscape"))
		return
	}
	if b.AttachedScreen().ok() {
		writeErr(w, http.StatusConflict, errScreenIsDevice)
		return
	}
	sw, sh := orientationDimensions(body.Orientation)
	refreshDisplayMaximum()
	if fw, fh := fitScreen(sw, sh); fw != sw || fh != sh {
		writeErr(w, http.StatusConflict, errors.New("this image's display is too small; start a box with the newer image"))
		return
	}
	if _, _, err := setScreenSize(sw, sh); err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	b.mu.Lock()
	if b.claim != nil {
		b.claim.Orientation = body.Orientation
	}
	b.mu.Unlock()
	writeJSON(w, http.StatusOK, body)
}
