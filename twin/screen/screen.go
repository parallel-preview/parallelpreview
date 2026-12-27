// Package screen is a tester's screen: a headless Chromium of its own (its own profile, phone sized unless asked
// for a desktop), driven one step at a time. Every step does one action, waits for the screen to settle and returns
// a clean screenshot, a screenshot with every visible, tappable thing framed and numbered, and those numbered things.
// Coordinates are screenshot pixels (device scale 1, so CSS pixels).
//
// The review twin and the AI testers use it in two places with the same code: inside a box (boxd serves it at
// /screens) and on your own computer (`parallelpreview twin <url>` opens your local Chrome).
package screen

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	// stableMax, stableGap: after an action, shoot every stableGap until two shots match; a screen that keeps
	// moving gets its last shot.
	stableMax = 4 * time.Second
	stableGap = 300 * time.Millisecond
	// marksMax is the most things one shot numbers: past that a model cannot tell them apart.
	marksMax = 80
	// clickNodesMax is the most elements with their own click listeners asked about per shot (two CDP calls each).
	clickNodesMax = 400
	// ProfileTag starts the name of every tester profile folder; boxd uses it to tell its own headless browsers apart.
	ProfileTag = "psbx-tester-"

	maxWait       = 10.0
	longPressHold = 800 * time.Millisecond
	dragSteps     = 15
	dragGap       = 20 * time.Millisecond
	actionLead    = 150 * time.Millisecond
	wheelNotchPx  = 120
)

// MobileUA is the phone User-Agent: setting only the viewport still gets the desktop site from servers that look at it.
const MobileUA = "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36"

var (
	// ErrBadStep: the step cannot be done on this screen (a mark not on the last shot, a point outside it, an unknown
	// action). The screen did not change; ask again.
	ErrBadStep = errors.New("bad step")
	// ErrBrowser: the browser failed while doing the step (often a page change mid-step). Shoot again and go on.
	ErrBrowser = errors.New("the tester's browser failed")
)

var (
	idPattern      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	langTagPattern = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$`)
)

// OpenRequest opens a tester screen on URL. ID is 1-63 lowercase letters, digits or -.
type OpenRequest struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	// Desktop is a 1280x800 desktop; otherwise a 390x844 phone.
	Desktop bool `json:"desktop,omitempty"`
	// Lang is the language the tester reads (BCP 47); the browser's language and Accept-Language follow it.
	Lang string `json:"lang,omitempty"`
}

// Step is one action. Mark is a numbered thing on the last shot; X, Y are screenshot pixels.
type Step struct {
	Action    string   `json:"action"`
	X         *float64 `json:"x,omitempty"`
	Y         *float64 `json:"y,omitempty"`
	ToX       *float64 `json:"toX,omitempty"`
	ToY       *float64 `json:"toY,omitempty"`
	Mark      int      `json:"mark,omitempty"`
	Text      string   `json:"text,omitempty"`
	Key       string   `json:"key,omitempty"`
	Direction string   `json:"direction,omitempty"`
	Amount    int      `json:"amount,omitempty"`
	URL       string   `json:"url,omitempty"`
	Seconds   float64  `json:"seconds,omitempty"`
}

// Mark is one visible, tappable thing on a shot.
type Mark struct {
	N    int    `json:"n"`
	X    int    `json:"x"`
	Y    int    `json:"y"`
	W    int    `json:"w"`
	H    int    `json:"h"`
	Role string `json:"role"`
	Text string `json:"text,omitempty"`
}

// Shot is the screen after a step. PNG and Marked are base64 in JSON.
type Shot struct {
	PNG        []byte      `json:"png"`
	Marked     []byte      `json:"marked"`
	Width      int         `json:"width"`
	Height     int         `json:"height"`
	URL        string      `json:"url"`
	Title      string      `json:"title"`
	Marks      []Mark      `json:"marks"`
	Settled    bool        `json:"settled"`
	LoadError  string      `json:"loadError,omitempty"`
	PageErrors *PageErrors `json:"pageErrors,omitempty"`
}

// Options say how to start Chromium.
type Options struct {
	// Chromium is the browser to run; empty finds Chrome or Chromium on this computer (PARALLELPREVIEW_CHROME first).
	Chromium string
	// Env is added to the browser's environment (boxd gives it the box's DISPLAY).
	Env []string
	// ProfileDir holds one profile folder per open screen; empty is a folder in the system's temp dir.
	ProfileDir string
	// MicDir, when set, gives the browser a microphone: a product that records hears a voice clip from this folder on
	// a loop, zh.wav for a Chinese screen and en.wav for any other. Without it a box has no sound device, so a product
	// that records only says there is no microphone, and the tester takes that for the product's fault. Asking for the
	// microphone is allowed at once (a tester cannot press the browser's prompt). There is still no camera.
	MicDir string
}

// Screen is one open tester screen. One step at a time.
type Screen struct {
	id      string
	cmd     *exec.Cmd
	c       *cdp
	profile string
	m       viewportMetrics
	mu      sync.Mutex
	marks   []Mark
	used    time.Time
}

// Validate checks an OpenRequest before anything starts.
func (r OpenRequest) Validate() error {
	if !idPattern.MatchString(r.ID) {
		return fmt.Errorf("%w: id must be 1-63 lowercase letters, digits or -", ErrBadStep)
	}
	if !strings.HasPrefix(r.URL, "http://") && !strings.HasPrefix(r.URL, "https://") {
		return fmt.Errorf("%w: url must be http or https", ErrBadStep)
	}
	if r.Lang != "" && !langTagPattern.MatchString(r.Lang) {
		return fmt.Errorf("%w: lang must be a language tag such as zh-TW", ErrBadStep)
	}
	return nil
}

// Open starts a new browser and opens req.URL; the first shot comes back with it.
func Open(o Options, req OpenRequest) (*Screen, *Shot, error) {
	if err := req.Validate(); err != nil {
		return nil, nil, err
	}
	s, err := start(o, req)
	if err != nil {
		return nil, nil, err
	}
	shot, err := s.Act(Step{Action: "open", URL: req.URL})
	if err == nil {
		// Without the empty page the browser started on: going back would show it as if the product went blank.
		_, err = s.c.call("Page.resetNavigationHistory", nil)
	}
	if err != nil {
		s.Close()
		return nil, nil, err
	}
	return s, shot, nil
}

// FindChromium returns the Chrome or Chromium to run: PARALLELPREVIEW_CHROME, then the usual names and places.
func FindChromium() (string, error) {
	if p := os.Getenv("PARALLELPREVIEW_CHROME"); p != "" {
		return p, nil
	}
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "chrome", "chrome-headless-shell"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	var places []string
	switch runtime.GOOS {
	case "darwin":
		for _, root := range []string{"/Applications", filepath.Join(os.Getenv("HOME"), "Applications")} {
			places = append(places,
				root+"/Google Chrome.app/Contents/MacOS/Google Chrome",
				root+"/Chromium.app/Contents/MacOS/Chromium",
				root+"/Google Chrome Canary.app/Contents/MacOS/Google Chrome Canary")
		}
	case "windows":
		for _, root := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LOCALAPPDATA")} {
			if root != "" {
				places = append(places, filepath.Join(root, `Google\Chrome\Application\chrome.exe`))
			}
		}
	}
	for _, p := range places {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", errors.New("no Chrome or Chromium found: install one, or set PARALLELPREVIEW_CHROME to its path")
}

func start(o Options, req OpenRequest) (*Screen, error) {
	m := viewportMetrics{Width: 390, Height: 844, DPR: 1, Mobile: true}
	if req.Desktop {
		m = viewportMetrics{Width: 1280, Height: 800, DPR: 1}
	}
	if req.Width > 0 && req.Height > 0 {
		m.Width, m.Height = min(req.Width, 2560), min(req.Height, 2560)
	}
	bin := o.Chromium
	if bin == "" {
		var err error
		if bin, err = FindChromium(); err != nil {
			return nil, err
		}
	}
	port, err := freeDebugPort()
	if err != nil {
		return nil, err
	}
	root := o.ProfileDir
	if root == "" {
		root = filepath.Join(os.TempDir(), "parallelpreview-testers")
	}
	profile := filepath.Join(root, ProfileTag+req.ID)
	_ = os.RemoveAll(profile)
	if err := os.MkdirAll(profile, 0o755); err != nil {
		return nil, err
	}
	args := []string{"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--hide-scrollbars",
		"--no-first-run", "--no-default-browser-check", "--password-store=basic", "--use-mock-keychain", "--disable-features=Translate",
		"--user-data-dir=" + profile,
		fmt.Sprintf("--window-size=%d,%d", max(m.Width, 500), max(m.Height, 500)),
		fmt.Sprintf("--remote-debugging-port=%d", port)}
	if o.MicDir != "" {
		args = append(args, micArgs(o.MicDir, req.Lang)...)
	}
	if req.Lang != "" {
		args = append(args, "--lang="+req.Lang, "--accept-lang="+req.Lang)
	}
	cmd := exec.Command(bin, append(args, "about:blank")...)
	cmd.Env = append(os.Environ(), o.Env...)
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(profile)
		return nil, fmt.Errorf("start %s: %w", filepath.Base(bin), err)
	}
	s := &Screen{id: req.ID, cmd: cmd, profile: profile, m: m, used: time.Now()}
	ctx, cancel := context.WithTimeout(context.Background(), chromiumStartMax)
	defer cancel()
	wsURL, err := debuggerURL(ctx, port)
	if err == nil {
		s.c, err = dialCDP(ctx, wsURL)
	}
	if err == nil {
		err = s.c.emulate(m)
	}
	if err == nil && m.Mobile {
		// No "mouse as finger" (setEmitTouchEventsForMouse): headless never answers mouse events turned into touches.
		_, err = s.c.call("Emulation.setEmitTouchEventsForMouse", map[string]any{"enabled": false})
	}
	if err == nil && m.Mobile {
		_, err = s.c.call("Emulation.setUserAgentOverride", map[string]any{"userAgent": MobileUA, "acceptLanguage": req.Lang})
	}
	if err == nil {
		_, err = s.c.call("Page.enable", nil)
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	s.c.collectPageErrors()
	return s, nil
}

// ID is the screen's id.
func (s *Screen) ID() string { return s.id }

// LastUsed is when the last step started.
func (s *Screen) LastUsed() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

// Close stops the browser and removes its profile.
func (s *Screen) Close() {
	if s.c != nil {
		s.c.close()
	}
	if s.cmd != nil && s.cmd.Process != nil {
		killProcessGroup(s.cmd)
		_, _ = s.cmd.Process.Wait()
	}
	if s.profile != "" {
		_ = os.RemoveAll(s.profile)
	}
}

// Act does one step, waits for the screen to settle and shoots it. Errors wrap ErrBadStep or ErrBrowser.
func (s *Screen) Act(step Step) (*Shot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.used = time.Now()
	if s.c == nil || !s.c.alive() {
		return nil, fmt.Errorf("%w: this tester screen's browser is gone; open it again", ErrBrowser)
	}
	if l := s.c.log.Load(); l != nil {
		l.reset()
	}
	s.c.drainEvents()
	loadErr, err := s.do(step)
	if err != nil {
		if errors.Is(err, ErrBadStep) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", ErrBrowser, err)
	}
	shot, err := s.shoot()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBrowser, err)
	}
	shot.LoadError = loadErr
	return shot, nil
}

func bad(format string, a ...any) (string, error) {
	return "", fmt.Errorf("%w: %s", ErrBadStep, fmt.Sprintf(format, a...))
}

func (s *Screen) do(req Step) (loadErr string, err error) {
	switch req.Action {
	case "", "screenshot":
		return "", nil
	case "wait":
		time.Sleep(time.Duration(math.Min(math.Max(req.Seconds, 0.5), maxWait)*1000) * time.Millisecond)
		return "", nil
	case "open":
		if !strings.HasPrefix(req.URL, "http://") && !strings.HasPrefix(req.URL, "https://") {
			return bad("open needs an http or https url")
		}
		return s.navigate(req.URL)
	case "back":
		// The browser's own history: history.back() in the page navigates during the call, which then never returns.
		res, err := s.c.call("Page.getNavigationHistory", nil)
		if err != nil {
			return "", err
		}
		var h struct {
			CurrentIndex int `json:"currentIndex"`
			Entries      []struct {
				ID int `json:"id"`
			} `json:"entries"`
		}
		if json.Unmarshal(res, &h) != nil || h.CurrentIndex < 1 || h.CurrentIndex >= len(h.Entries) {
			return bad("there is no page to go back to")
		}
		if _, err := s.c.call("Page.navigateToHistoryEntry", map[string]any{"entryId": h.Entries[h.CurrentIndex-1].ID}); err != nil {
			return "", err
		}
		s.c.waitEvent("Page.loadEventFired", loadMaxWait)
		return "", nil
	case "type":
		if req.Text == "" {
			return bad("type needs text")
		}
		if req.X != nil || req.Mark > 0 {
			x, y, err := s.point(req.Mark, req.X, req.Y)
			if err != nil {
				return bad("%v", err)
			}
			if err := s.tap(x, y, 0); err != nil {
				return "", err
			}
		}
		_, err := s.c.call("Input.insertText", map[string]any{"text": req.Text})
		return "", err
	case "key":
		k, ok := keys[req.Key]
		if !ok {
			return bad("key must be one of Enter, Backspace, Tab, Escape, ArrowUp, ArrowDown, ArrowLeft, ArrowRight, Delete")
		}
		return "", s.key(req.Key, k)
	case "click", "long_press":
		x, y, err := s.point(req.Mark, req.X, req.Y)
		if err != nil {
			return bad("%v", err)
		}
		hold := time.Duration(0)
		if req.Action == "long_press" {
			hold = longPressHold
		}
		return "", s.tap(x, y, hold)
	case "scroll":
		x, y := float64(s.m.Width)/2, float64(s.m.Height)/2
		if req.X != nil && req.Y != nil {
			x, y = *req.X, *req.Y
		}
		n := req.Amount
		if n <= 0 {
			n = 3
		}
		dx, dy := 0.0, 0.0
		switch req.Direction {
		case "", "down":
			dy = float64(n * wheelNotchPx)
		case "up":
			dy = -float64(n * wheelNotchPx)
		case "right":
			dx = float64(n * wheelNotchPx)
		case "left":
			dx = -float64(n * wheelNotchPx)
		default:
			return bad("direction must be up, down, left or right")
		}
		if s.m.Mobile {
			// A finger moving up scrolls the page down: the distance is the wheel's, reversed.
			_, err := s.c.callTimeout("Input.synthesizeScrollGesture", map[string]any{"x": x, "y": y, "xDistance": -dx, "yDistance": -dy, "speed": 2000}, 15*time.Second)
			return "", err
		}
		_, err := s.c.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseWheel", "x": x, "y": y, "deltaX": dx, "deltaY": dy})
		return "", err
	case "drag":
		if req.X == nil || req.Y == nil || req.ToX == nil || req.ToY == nil {
			return bad("drag needs x, y, toX and toY")
		}
		return "", s.drag(*req.X, *req.Y, *req.ToX, *req.ToY)
	default:
		return bad("unknown action %q", req.Action)
	}
}

// point is where to tap: the centre of a numbered thing on the last shot, or x, y.
func (s *Screen) point(mark int, x, y *float64) (float64, float64, error) {
	if mark > 0 {
		for _, m := range s.marks {
			if m.N == mark {
				return float64(m.X) + float64(m.W)/2, float64(m.Y) + float64(m.H)/2, nil
			}
		}
		return 0, 0, fmt.Errorf("mark %d is not on the last screenshot", mark)
	}
	if x == nil || y == nil {
		return 0, 0, errors.New("give a mark or x and y")
	}
	if *x < 0 || *y < 0 || *x >= float64(s.m.Width) || *y >= float64(s.m.Height) {
		return 0, 0, fmt.Errorf("x, y must be inside the %dx%d screenshot", s.m.Width, s.m.Height)
	}
	return *x, *y, nil
}

// tap presses, holds for a long press, and lets go: a finger on a phone, the mouse on a desktop.
func (s *Screen) tap(x, y float64, hold time.Duration) error {
	if s.m.Mobile {
		if err := s.touch("touchStart", x, y); err != nil {
			return err
		}
		if hold > 0 {
			time.Sleep(hold)
		}
		return s.touch("touchEnd", x, y)
	}
	ev := func(t string) error {
		_, err := s.c.call("Input.dispatchMouseEvent", map[string]any{"type": t, "x": x, "y": y, "button": "left", "clickCount": 1})
		return err
	}
	if err := ev("mouseMoved"); err != nil {
		return err
	}
	if err := ev("mousePressed"); err != nil {
		return err
	}
	if hold > 0 {
		time.Sleep(hold)
	}
	return ev("mouseReleased")
}

func (s *Screen) touch(t string, x, y float64) error {
	points := []map[string]any{{"x": x, "y": y}}
	if t == "touchEnd" {
		points = []map[string]any{}
	}
	_, err := s.c.call("Input.dispatchTouchEvent", map[string]any{"type": t, "touchPoints": points})
	return err
}

func (s *Screen) drag(x, y, toX, toY float64) error {
	start, move, end := "mousePressed", "mouseMoved", "mouseReleased"
	call := func(t string, px, py float64) error {
		if s.m.Mobile {
			return s.touch(t, px, py)
		}
		_, err := s.c.call("Input.dispatchMouseEvent", map[string]any{"type": t, "x": px, "y": py, "button": "left", "clickCount": 1})
		return err
	}
	if s.m.Mobile {
		start, move, end = "touchStart", "touchMove", "touchEnd"
	}
	if err := call(start, x, y); err != nil {
		return err
	}
	for i := 1; i <= dragSteps; i++ {
		f := float64(i) / dragSteps
		if err := call(move, x+(toX-x)*f, y+(toY-y)*f); err != nil {
			return err
		}
		time.Sleep(dragGap)
	}
	return call(end, toX, toY)
}

type keyCode struct {
	code int
	text string
}

var keys = map[string]keyCode{
	"Enter": {13, "\r"}, "Backspace": {8, ""}, "Tab": {9, ""}, "Escape": {27, ""}, "Delete": {46, ""},
	"ArrowLeft": {37, ""}, "ArrowUp": {38, ""}, "ArrowRight": {39, ""}, "ArrowDown": {40, ""},
}

func (s *Screen) key(name string, k keyCode) error {
	down := map[string]any{"type": "keyDown", "key": name, "code": name, "windowsVirtualKeyCode": k.code, "nativeVirtualKeyCode": k.code}
	if k.text != "" {
		down["text"] = k.text
	}
	if _, err := s.c.call("Input.dispatchKeyEvent", down); err != nil {
		return err
	}
	_, err := s.c.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": name, "code": name, "windowsVirtualKeyCode": k.code, "nativeVirtualKeyCode": k.code})
	return err
}

func (s *Screen) navigate(u string) (string, error) {
	res, err := s.c.call("Page.navigate", map[string]any{"url": u})
	if err != nil {
		return "", err
	}
	var nav struct {
		ErrorText string `json:"errorText"`
	}
	_ = json.Unmarshal(res, &nav)
	s.c.waitEvent("Page.loadEventFired", loadMaxWait)
	return nav.ErrorText, nil
}

// shoot waits for the screen to settle, takes the clean shot, then the numbered one.
func (s *Screen) shoot() (*Shot, error) {
	time.Sleep(actionLead)
	png, settled, err := s.stable()
	if err != nil {
		return nil, err
	}
	out := &Shot{PNG: png, Width: s.m.Width, Height: s.m.Height, Settled: settled}
	if v, exc, err := s.c.eval("({url: location.href, title: document.title})", 5*time.Second); err == nil && exc == "" {
		var p struct{ URL, Title string }
		if json.Unmarshal(v, &p) == nil {
			out.URL, out.Title = p.URL, p.Title
		}
	}
	out.Marks = s.findMarks()
	s.marks = out.Marks
	out.Marked = png
	if len(out.Marks) > 0 {
		if marked, err := s.markedShot(out.Marks); err == nil {
			out.Marked = marked
		}
	}
	out.PageErrors = s.c.pageErrors()
	return out, nil
}

func (s *Screen) stable() ([]byte, bool, error) {
	deadline := time.Now().Add(stableMax)
	prev, err := s.c.capture()
	if err != nil {
		return nil, false, err
	}
	for time.Now().Before(deadline) {
		time.Sleep(stableGap)
		cur, err := s.c.capture()
		if err != nil {
			return nil, false, err
		}
		if bytes.Equal(prev, cur) {
			return cur, true, nil
		}
		prev = cur
	}
	return prev, false, nil
}

// marksJS finds what is visible and tappable: links, buttons, fields, things with a role or a pointer cursor, and
// elements with click listeners of their own (noteClickListeners puts them in window.__psbxClick). An element known
// only by its listener that wraps other candidates is a delegating container (a React root, a whole list) and does
// not count. The topmost element at its centre has to be itself (not covered). Returns [{x,y,w,h,role,text}].
const marksJS = `(() => {
  const vw = innerWidth, vh = innerHeight, out = [], seen = new Set();
  const sel = 'a[href],button,input:not([type=hidden]),textarea,select,summary,label[for],[role=button],[role=link],[role=tab],[role=checkbox],[role=radio],[role=switch],[role=menuitem],[role=option],[contenteditable=""],[contenteditable=true],[tabindex]:not([tabindex="-1"])';
  const cands = new Set(document.querySelectorAll(sel));
  const listened = window.__psbxClick, byListener = [];
  for (const el of document.querySelectorAll('body *')) {
    if (cands.size > 600) break;
    if (cands.has(el)) continue;
    const cs = getComputedStyle(el);
    if (cs.cursor === 'pointer' && !(el.parentElement && getComputedStyle(el.parentElement).cursor === 'pointer')) cands.add(el);
    else if (listened && listened.has(el)) { cands.add(el); byListener.push(el); }
  }
  for (const el of byListener) if ([...cands].some(o => o !== el && el.contains(o))) cands.delete(el);
  for (const el of cands) {
    const r = el.getBoundingClientRect();
    if (r.width < 4 || r.height < 4 || r.bottom <= 0 || r.right <= 0 || r.top >= vh || r.left >= vw) continue;
    const cs = getComputedStyle(el);
    if (cs.visibility === 'hidden' || cs.display === 'none' || Number(cs.opacity) === 0) continue;
    const cx = Math.min(Math.max(r.left + r.width / 2, 1), vw - 1), cy = Math.min(Math.max(r.top + r.height / 2, 1), vh - 1);
    const top = document.elementFromPoint(cx, cy);
    if (!top || !(el === top || el.contains(top) || top.contains(el))) continue;
    if ([...seen].some(o => o.contains(el) && o !== el && o.getBoundingClientRect().width * o.getBoundingClientRect().height < r.width * r.height * 1.5)) continue;
    seen.add(el);
    const tag = el.tagName.toLowerCase();
    const role = el.getAttribute('role') || (tag === 'a' ? 'link' : tag === 'input' ? (el.type || 'input') : tag);
    const text = (el.getAttribute('aria-label') || el.innerText || el.value || el.placeholder || el.title || el.alt || '').replace(/\s+/g, ' ').trim().slice(0, 40);
    out.push({x: Math.round(Math.max(r.left, 0)), y: Math.round(Math.max(r.top, 0)), w: Math.round(Math.min(r.right, vw) - Math.max(r.left, 0)), h: Math.round(Math.min(r.bottom, vh) - Math.max(r.top, 0)), role, text});
    if (out.length >= MARKS_MAX) break;
  }
  return out;
})()`

func (s *Screen) findMarks() []Mark {
	s.noteClickListeners()
	js := strings.Replace(marksJS, "MARKS_MAX", fmt.Sprint(marksMax), 1)
	v, exc, err := s.c.eval(js, 5*time.Second)
	if err != nil || exc != "" {
		return nil
	}
	var marks []Mark
	if json.Unmarshal(v, &marks) != nil {
		return nil
	}
	for i := range marks {
		marks[i].N = i + 1
	}
	return marks
}

// clickListenerTypes are the events that make a single tap do something.
var clickListenerTypes = map[string]bool{"click": true, "mousedown": true, "mouseup": true, "pointerdown": true, "pointerup": true, "touchstart": true, "touchend": true}

// noteClickListeners asks the browser which elements have click-like listeners of their own (addEventListener,
// el.onclick =, an onclick attribute) and puts them in the page's window.__psbxClick (a WeakSet; the DOM is not
// touched) for marksJS. When the browser cannot say, marks go by the other rules.
func (s *Screen) noteClickListeners() {
	const group = "psbx-marks"
	defer func() { _, _ = s.c.call("Runtime.releaseObjectGroup", map[string]any{"objectGroup": group}) }()
	if _, exc, err := s.c.eval(`window.__psbxClick = new WeakSet(), true`, 5*time.Second); err != nil || exc != "" {
		return
	}
	raw, err := s.c.callTimeout("Runtime.evaluate", map[string]any{"expression": "document", "objectGroup": group}, 5*time.Second)
	if err != nil {
		return
	}
	var doc struct {
		Result struct {
			ObjectID string `json:"objectId"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &doc) != nil || doc.Result.ObjectID == "" {
		return
	}
	raw, err = s.c.callTimeout("DOMDebugger.getEventListeners", map[string]any{"objectId": doc.Result.ObjectID, "depth": -1, "pierce": true}, 5*time.Second)
	if err != nil {
		return
	}
	var got struct {
		Listeners []struct {
			Type          string `json:"type"`
			BackendNodeID int    `json:"backendNodeId"`
		} `json:"listeners"`
	}
	if json.Unmarshal(raw, &got) != nil {
		return
	}
	nodes := map[int]bool{}
	for _, l := range got.Listeners {
		if clickListenerTypes[l.Type] && l.BackendNodeID != 0 && len(nodes) < clickNodesMax {
			nodes[l.BackendNodeID] = true
		}
	}
	for id := range nodes {
		raw, err := s.c.callTimeout("DOM.resolveNode", map[string]any{"backendNodeId": id, "objectGroup": group}, 2*time.Second)
		if err != nil {
			continue
		}
		var node struct {
			Object struct {
				ObjectID string `json:"objectId"`
			} `json:"object"`
		}
		if json.Unmarshal(raw, &node) != nil || node.Object.ObjectID == "" {
			continue
		}
		_, _ = s.c.callTimeout("Runtime.callFunctionOn", map[string]any{"objectId": node.Object.ObjectID, "functionDeclaration": "function() { window.__psbxClick.add(this) }"}, 2*time.Second)
	}
}

// markedShot lays the numbers over the page (not catching taps), shoots, and takes them off.
func (s *Screen) markedShot(marks []Mark) ([]byte, error) {
	raw, _ := json.Marshal(marks)
	draw := `(() => { const marks = ` + string(raw) + `;
  const layer = document.createElement('div'); layer.id = '__psbx_marks';
  layer.style.cssText = 'position:fixed;inset:0;pointer-events:none;z-index:2147483647';
  for (const m of marks) {
    const box = document.createElement('div');
    box.style.cssText = 'position:absolute;border:1.5px solid #e5197e;border-radius:3px;box-sizing:border-box;left:' + m.x + 'px;top:' + m.y + 'px;width:' + m.w + 'px;height:' + m.h + 'px';
    const tag = document.createElement('div'); tag.textContent = m.n;
    tag.style.cssText = 'position:absolute;left:-1px;top:-1px;background:#e5197e;color:#fff;font:bold 10px/12px sans-serif;padding:0 2px;border-radius:2px';
    box.appendChild(tag); layer.appendChild(box);
  }
  document.documentElement.appendChild(layer); })()`
	if _, exc, err := s.c.eval(draw, 5*time.Second); err != nil || exc != "" {
		return nil, fmt.Errorf("draw marks: %v %s", err, exc)
	}
	defer func() { _, _, _ = s.c.eval(`document.getElementById('__psbx_marks')?.remove()`, 5*time.Second) }()
	s.c.settle()
	return s.c.capture()
}

// micArgs give the browser a fake microphone playing the clip for lang from dir. device-count=0 keeps fake cameras out:
// only the microphone is faked, and the box still has no camera.
func micArgs(dir, lang string) []string {
	voice := "en.wav"
	if strings.HasPrefix(strings.ToLower(lang), "zh") {
		voice = "zh.wav"
	}
	return []string{"--use-fake-device-for-media-stream=device-count=0", "--use-fake-ui-for-media-stream",
		"--use-file-for-fake-audio-capture=" + filepath.Join(dir, voice)}
}
