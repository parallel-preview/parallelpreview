package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// tab.go — sandbox_shot target=tab: screenshots a browser tab already open in the box (Chromium, Chrome,
// Electron), and when asked sets its viewport to a phone size and holds it there.
//
// Why boxd holds it: Emulation.setDeviceMetricsOverride lives only on the CDP connection that sent it, and
// Chromium reverts as soon as that connection closes. If an agent sets it from a one-off script, the page
// snaps back to 500 wide the moment the script exits (the usual workaround is a node process kept running in
// the background). boxd is always running, so keeping the connection here holds the override until reset,
// the tab closes or the browser exits. It also gets around Chromium's 500px minimum window width: the window
// stays 500 wide while the page viewport has the requested width, and it is the page the agent already
// signed in to, not a fresh signed-out headless browser.
//
// Requires the browser to be started with --remote-debugging-port; without it there is no debug port to attach to.

const (
	// tabWaitMax caps the wait for the debug port and a tab: the first chromium launch on a cold box takes
	// 12-30 seconds, and agents call target=tab right after starting it in the background, so wait here
	// instead of making them guess a sleep.
	tabWaitMax = 45 * time.Second
	// tabNoBrowserWait is the shorter wait when no process in the box has a debug port at all (it may have just been launched).
	tabNoBrowserWait = 5 * time.Second
	defaultDebugPort = 9222
)

// TabShotRequest is one target=tab request.
type TabShotRequest struct {
	// Tab selects the tab: a tab id, or text in its URL or title (case-insensitive). Empty means the tab boxd is holding, or else the most recently used one.
	Tab string
	// Port is the browser's debug port; 0 means find it from processes in the box started with --remote-debugging-port.
	Port int
	// If any of Width, Height, DeviceScaleFactor or Mobile is set, the viewport is applied (replacing the previous one, not merged) and held.
	Width, Height     int
	DeviceScaleFactor float64
	Mobile            bool
	// Reset drops the viewport boxd is holding, returning the page to the window's own size.
	Reset    bool
	FullPage bool
	WaitFor  string
}

func (r TabShotRequest) setsViewport() bool {
	return r.Width > 0 || r.Height > 0 || r.DeviceScaleFactor > 0 || r.Mobile
}

// TabInfo identifies the tab that was captured.
type TabInfo struct {
	ID    string `json:"id"`
	URL   string `json:"url"`
	Title string `json:"title"`
	Port  int    `json:"port"`
	// Emulated means boxd is holding this tab's viewport; false means the browser window's own size.
	Emulated bool `json:"emulated"`
	// Reset means this request dropped the held viewport.
	Reset bool `json:"reset,omitempty"`
}

// heldTab is the tab whose viewport boxd holds: the connection must stay open or the override is lost. Only one tab is held at a time.
type heldTab struct {
	port int
	id   string
	c    *cdp
}

// tabKeeper serializes target=tab: one CDP connection can't serve two requests at once.
type tabKeeper struct {
	mu   sync.Mutex
	held *heldTab
	// recording is the tab being recorded (tabrecord.go): while recording, the viewport can't be changed or reset.
	recording *tabRecording
}

type pageTarget struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

func (t pageTarget) wsURL(port int) string {
	if t.WebSocketDebuggerURL != "" {
		return t.WebSocketDebuggerURL
	}
	return fmt.Sprintf("ws://127.0.0.1:%d/devtools/page/%s", port, t.ID)
}

// shot takes one tab screenshot (applying or resetting the viewport first when asked).
func (k *tabKeeper) shot(req TabShotRequest) (URLShot, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.recording != nil && (req.setsViewport() || req.Reset) {
		return URLShot{}, errors.New("a tab is being recorded, so its viewport stays as it is: stop the recording before changing or resetting the viewport")
	}
	t, port, heldID, err := k.page(req)
	if err != nil {
		return URLShot{}, err
	}

	var info ShotInfo
	tab := &TabInfo{ID: t.ID, URL: t.URL, Title: t.Title, Port: port}
	if req.Reset && k.held != nil {
		k.held.c.clearEmulation()
		k.held.c.close()
		k.held, heldID = nil, ""
		tab.Reset = true
	}
	c, keep, err := k.conn(t, port, heldID, req)
	if err != nil {
		return URLShot{}, err
	}
	if !keep {
		defer c.close()
	}
	tab.Emulated = keep
	info.Tab = tab
	// Errors this page has reported (the browser replays earlier ones on attach; a held connection keeps collecting).
	c.collectPageErrors()

	c.bringToFront()
	if req.WaitFor != "" {
		r, err := c.waitCondition(req.WaitFor, time.Now().Add(waitForMax))
		if err != nil {
			return URLShot{}, err
		}
		info.WaitFor = &r
	} else {
		c.settle() // a newly applied viewport needs a relayout before the next frame shows it
	}
	png, at, err := c.capture(req.FullPage)
	if err != nil {
		return URLShot{}, err
	}
	info.stamp(at)
	info.Viewport = c.viewport()
	info.PageErrors = c.pageErrors()
	return URLShot{PNG: png, Info: info}, nil
}

// page finds the requested tab and its debug port; heldID is the tab boxd holds on the same port (empty if none). The caller holds k.mu.
func (k *tabKeeper) page(req TabShotRequest) (pageTarget, int, string, error) {
	// The tab closed or the browser exited: the connection is gone and the override with it.
	if k.held != nil && !k.held.c.alive() {
		k.held = nil
	}
	deadline := time.Now().Add(tabWaitMax)
	port := req.Port
	if port == 0 && req.Tab == "" && k.held != nil {
		port = k.held.port
	}
	if port == 0 {
		p, err := findDebugPort(deadline)
		if err != nil {
			return pageTarget{}, 0, "", err
		}
		port = p
	}
	pages, err := listPages(port, deadline)
	if err != nil {
		return pageTarget{}, 0, "", err
	}
	var heldID string
	if k.held != nil && k.held.port == port {
		heldID = k.held.id
	}
	t, err := pickPage(pages, req.Tab, heldID)
	return t, port, heldID, err
}

// conn returns a CDP connection to the tab, applying and holding the viewport if req sets one. keep means the
// connection stays in k.held; otherwise the caller must close it. The caller holds k.mu.
func (k *tabKeeper) conn(t pageTarget, port int, heldID string, req TabShotRequest) (*cdp, bool, error) {
	var c *cdp
	keep := false
	if heldID == t.ID {
		c, keep = k.held.c, true
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		var err error
		c, err = dialCDP(ctx, t.wsURL(port))
		cancel()
		if err != nil {
			return nil, false, err
		}
	}
	if req.setsViewport() {
		m := viewportMetrics{Width: req.Width, Height: req.Height, DPR: req.DeviceScaleFactor, Mobile: req.Mobile}
		if err := c.emulate(m); err != nil {
			if !keep {
				c.close()
			}
			return nil, false, err
		}
		if !keep {
			// Only one tab is held: holding a new one releases the previous (it returns to the window's own size once its connection closes).
			if k.held != nil {
				k.held.c.clearEmulation()
				k.held.c.close()
			}
			k.held, keep = &heldTab{port: port, id: t.ID, c: c}, true
		}
	}
	return c, keep, nil
}

// bringToFront brings the tab forward: a background tab doesn't paint, so Page.captureScreenshot waits forever and screencast sends no frames.
func (c *cdp) bringToFront() {
	if v, exc, err := c.eval("document.visibilityState", 5*time.Second); err == nil && exc == "" && string(v) != `"visible"` {
		_, _ = c.call("Page.bringToFront", nil)
	}
}

// pickPage picks a tab by want: an exact tab id first, then a URL or title containing the text; with no want,
// the held tab, or else the first in the list (Chromium's /json/list is ordered by recent use, so the first is
// the one just in use).
func pickPage(pages []pageTarget, want, heldID string) (pageTarget, error) {
	if want != "" {
		for _, p := range pages {
			if p.ID == want {
				return p, nil
			}
		}
		w := strings.ToLower(want)
		for _, p := range pages {
			if strings.Contains(strings.ToLower(p.URL), w) || strings.Contains(strings.ToLower(p.Title), w) {
				return p, nil
			}
		}
		return pageTarget{}, fmt.Errorf("no open tab matches %q; open tabs: %s", want, describePages(pages))
	}
	if heldID != "" {
		for _, p := range pages {
			if p.ID == heldID {
				return p, nil
			}
		}
	}
	return pages[0], nil
}

func describePages(pages []pageTarget) string {
	var parts []string
	for i, p := range pages {
		if i == 10 {
			parts = append(parts, fmt.Sprintf("and %d more", len(pages)-i))
			break
		}
		parts = append(parts, fmt.Sprintf("%s %q %s", p.ID, p.Title, p.URL))
	}
	return strings.Join(parts, "; ")
}

// listPages waits for the debug port to list at least one tab (a just-launched browser takes a moment) and returns all normal pages.
func listPages(port int, deadline time.Time) ([]pageTarget, error) {
	client := &http.Client{Timeout: 2 * time.Second}
	var lastErr error
	for {
		pages, err := fetchPages(client, port)
		if err == nil && len(pages) > 0 {
			return pages, nil
		}
		if err == nil {
			err = errors.New("the browser has no open tab")
		}
		lastErr = err
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("debugging port %d: %w", port, lastErr)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func fetchPages(client *http.Client, port int) ([]pageTarget, error) {
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/json/list", port))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var all []pageTarget
	if err := json.NewDecoder(resp.Body).Decode(&all); err != nil {
		return nil, fmt.Errorf("read the tab list: %w", err)
	}
	var pages []pageTarget
	for _, t := range all {
		if t.Type == "page" && !strings.HasPrefix(t.URL, "devtools://") {
			pages = append(pages, t)
		}
	}
	return pages, nil
}

// findDebugPort finds the debug port of a browser in the box: --remote-debugging-port from process command
// lines, falling back to 9222. If the port isn't up yet (cold browser start) it waits until deadline; if
// several browsers have debug ports open, the agent must specify port.
func findDebugPort(deadline time.Time) (int, error) {
	client := &http.Client{Timeout: time.Second}
	start := time.Now()
	for {
		ports, browsers := debugPorts("/proc")
		found := len(ports) > 0
		if !found {
			ports = []int{defaultDebugPort} // browsers in containers or with the flag in a config file don't show it on the command line
		}
		var up []int
		for _, p := range ports {
			if debugPortUp(client, p) {
				up = append(up, p)
			}
		}
		switch {
		case len(up) == 1:
			return up[0], nil
		case len(up) > 1:
			return 0, fmt.Errorf("several browsers have a debugging port open (%s); pass port to pick one", joinInts(up))
		}
		if !found && time.Since(start) >= tabNoBrowserWait {
			if browsers > 0 {
				return 0, errors.New("the browser on the box was started without a debugging port: restart it with --remote-debugging-port=9222 (Electron takes the same flag), then call target tab again")
			}
			return 0, errors.New("no browser with a debugging port is running on the box: start Chromium with --remote-debugging-port=9222 on DISPLAY=:99 (background), then call target tab")
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("the browser's debugging port (%s) did not open within %s", joinInts(ports), tabWaitMax)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func debugPortUp(client *http.Client, port int) bool {
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", port))
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// debugPorts reads the command line of every process under procDir and returns the ports given as
// --remote-debugging-port=N (N>0), plus the number of browser-looking processes without the flag (used to say
// "restart it with the flag"). The platform's own headless browsers (URL shots, boot warm-up) are skipped:
// they are short-lived and not the agent's browser.
func debugPorts(procDir string) ([]int, int) {
	entries, _ := os.ReadDir(procDir)
	seen := map[int]bool{}
	var ports []int
	browsers := 0
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(procDir, e.Name(), "cmdline"))
		if err != nil || len(raw) == 0 {
			continue
		}
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		if strings.Contains(string(raw), shotProfileTag) || strings.Contains(string(raw), testerProfileTag) || strings.Contains(string(raw), chromiumWarmTag) {
			continue
		}
		port := 0
		child := false
		for _, a := range args[1:] {
			if v, ok := strings.CutPrefix(a, "--remote-debugging-port="); ok {
				port, _ = strconv.Atoi(v)
			}
			if strings.HasPrefix(a, "--type=") {
				child = true // child processes such as renderer and gpu
			}
		}
		if port > 0 {
			if !seen[port] {
				seen[port] = true
				ports = append(ports, port)
			}
			continue
		}
		name := strings.ToLower(filepath.Base(args[0]))
		if !child && (strings.Contains(name, "chrom") || strings.Contains(name, "electron")) {
			browsers++
		}
	}
	sort.Ints(ports)
	return ports, browsers
}

func joinInts(ns []int) string {
	s := make([]string, len(ns))
	for i, n := range ns {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, ", ")
}
