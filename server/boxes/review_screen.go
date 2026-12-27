package boxes

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// review_screen.go — before the agent hands over with open: box, check whether the box has a web version.
//
// Why: an AI often looks at its own web page with Chromium on the box's screen and then hands over open: box, even
// when the box already marks the port as web; tool descriptions alone did not stop it. The person then gets a
// stream of the box's screen, which is slow and hard to use, instead of the fast webview.
//
// So the server gates open: box: with no phone attached, if the box has a web version the review is handed over as
// that page instead (web, on that port), and the result returned to the agent says what changed. A web version is
// not only a page in a browser: it also covers apps like Electron, Capacitor or Flutter Web whose screens come from
// a dev server or bundle in the box. Which port: the page a window on the screen is showing, then the one the app on
// the screen connects to, the one declared web, or the only page in the box; if it cannot tell which, it refuses and
// asks the agent to hand over web. Only things with truly no web version still hand over the box's screen: a phone
// attached, a native app with no page in the box, a browser loaded with the extension under test, or a browser whose
// front tab is an outside site (possibly an account signed in only in the box's browser). If the screen cannot be
// read (old box, boxd error), the agent's choice stands: slow is better than not handing over at all.

// reviewScreenProbe gathers everything the verdict needs in one go, one record per line, tab-separated. boxd only
// returns the last 16 KB, so the important parts come last:
//
//	listen ports listening, with the final status code and content-type of / (following redirects; which ports are
//	       pages; 22, 53, 80, 9095 belong to the box itself), followed by listened
//	addr   the box's own addresses (connecting to its own 172.x counts as local)
//	est    peer addresses that the processes of windows on screen (including children: Chromium's and Electron's
//	       connections are opened by the network service) are connected to: for windows without a CDP port
//	       (Playwright-launched browsers, Electron) this shows which port the screen comes from
//	cdp    tab list of windows started with --remote-debugging-port (raw /json/list): the URLs being viewed
//	cmd    command line of each window's main process: the URL it was launched with, --load-extension
//	win    visible, named windows on the screen (the same set boxd counts as "something on screen"): raw WM_CLASS, pid, title
const reviewScreenProbe = `export DISPLAY=${DISPLAY:-:99}
for p in $(ss -Htln 2>/dev/null | awk '{n=split($4,a,":"); print a[n]}' | sort -un); do
  case $p in 22|53|80|9095) continue;; esac
  ( printf 'listen\t%s\t%s\n' "$p" "$(curl -s -L --max-redirs 3 -m 3 -H 'Accept: text/html' -o /dev/null -w '%{http_code}\t%{content_type}' http://127.0.0.1:$p/ 2>/dev/null)" ) &
done
wait
echo listened
for a in $(hostname -I 2>/dev/null); do printf 'addr\t%s\n' "$a"; done
ws=$(xdotool search --onlyvisible --name . 2>/dev/null)
pids=$(for w in $ws; do xdotool getwindowpid "$w" 2>/dev/null; echo; done | sort -un | tr '\n' ' ')
if [ -n "${pids// /}" ]; then
  tree=" $(ps -eo pid=,ppid= | awk -v roots="$pids" 'BEGIN{n=split(roots,r," "); for(i=1;i<=n;i++) root[r[i]]=1} {pp[$1]=$2} END{for(p in pp){q=p; for(d=0; d<64 && q!="" && q!=0; d++){if(q in root){print p; break}; q=pp[q]}}}' | tr '\n' ' ') "
  ss -Htnp state established 2>/dev/null | while read -r _ _ _ peer users; do
    for p in $(printf '%s' "$users" | grep -o 'pid=[0-9]*' | cut -d= -f2); do
      case "$tree" in *" $p "*) printf 'est\t%s\n' "$peer"; break;; esac
    done
  done
  for p in $pids; do
    a=$(tr '\0\t\n' '   ' < /proc/$p/cmdline 2>/dev/null)
    for d in $(printf '%s' "$a" | grep -o 'remote-debugging-port=[0-9]*' | cut -d= -f2 | sort -u); do
      printf 'cdp\t%s\t%s\n' "$d" "$(curl -s -m 1 http://127.0.0.1:$d/json/list | tr -s '\t\n ' '   ')"
    done
    printf 'cmd\t%s\t%s\n' "$p" "$a"
  done
fi
for w in $ws; do
  printf 'win\t%s\t%s\t%s\n' "$(xprop -id "$w" WM_CLASS 2>/dev/null | tr '\t\n' '  ')" "$(xdotool getwindowpid "$w" 2>/dev/null)" "$(xdotool getwindowname "$w" 2>/dev/null | tr '\t\n' '  ')"
done
`

// screenKind is how open: box should be handed over.
type screenKind string

const (
	// screenNothing: no window on screen and no page in the box; ask boxd whether the screen shows anything as usual (screenShowsSomething).
	screenNothing screenKind = ""
	// screenNative: something with no web version (a native app, something used in the box's browser); hand over the box's screen as the agent asked.
	screenNative screenKind = "native"
	// screenWeb: there is a web version; hand over web instead.
	screenWeb screenKind = "web"
	// screenWebNoPort: there is a web version but no port to hand over (several and cannot tell which, the page's
	// server has stopped, or it is a local file); refuse.
	screenWebNoPort screenKind = "web-no-port"
)

// screenVerdict is the conclusion after inspecting the box. For screenWeb, Port is the port to hand over, Page is the
// URL of the page on screen (when visible), Found is how the port was found (for logs), and Why tells the agent what
// the web version in the box is; when refusing, Msg is the next step returned to the agent.
type screenVerdict struct {
	Kind  screenKind
	Port  int
	Page  string
	Found string
	Why   string
	Msg   string
}

type screenWindow struct {
	Class []string
	PID   int
	Name  string
}

type cdpPage struct {
	Type  string `json:"type"`
	URL   string `json:"url"`
	Title string `json:"title"`
}

// screenListen is what / finally answered on a listening port (following redirects). Code 0 means no answer (timeout, not HTTP).
type screenListen struct {
	Code int
	Type string
}

// screenProbe is the output of reviewScreenProbe.
type screenProbe struct {
	Windows   []screenWindow
	Cmdlines  map[int]string
	Pages     []cdpPage
	CDPPorts  []int
	Peers     []string
	Addrs     []string
	Listening map[int]screenListen
	// ListenKnown means the listen lines arrived in full (listened was seen). When boxd cuts long output from the
	// front, which ports listen is unknown, so "not listening" is not used to refuse.
	ListenKnown bool
}

var (
	quotedRe        = regexp.MustCompile(`"([^"]*)"`)
	loadExtensionRe = regexp.MustCompile(`--load-extension=\S`)
)

func parseScreenProbe(out string) screenProbe {
	p := screenProbe{Cmdlines: map[int]string{}, Listening: map[int]screenListen{}}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "\t")
		switch {
		case f[0] == "win" && len(f) >= 4:
			w := screenWindow{Name: strings.TrimSpace(f[3])}
			for _, m := range quotedRe.FindAllStringSubmatch(f[1], -1) {
				w.Class = append(w.Class, m[1])
			}
			w.PID, _ = strconv.Atoi(strings.TrimSpace(f[2]))
			p.Windows = append(p.Windows, w)
		case f[0] == "cmd" && len(f) >= 3:
			if pid, err := strconv.Atoi(f[1]); err == nil {
				p.Cmdlines[pid] = f[2]
			}
		case f[0] == "cdp" && len(f) >= 3:
			port, err := strconv.Atoi(f[1])
			if err != nil {
				continue
			}
			p.CDPPorts = append(p.CDPPorts, port)
			var pages []cdpPage
			if json.Unmarshal([]byte(f[2]), &pages) == nil {
				p.Pages = append(p.Pages, pages...)
			}
		case f[0] == "est" && len(f) >= 2:
			p.Peers = append(p.Peers, strings.TrimSpace(f[1]))
		case f[0] == "listened":
			p.ListenKnown = true
		case f[0] == "addr" && len(f) >= 2:
			p.Addrs = append(p.Addrs, strings.TrimSpace(f[1]))
		case f[0] == "listen" && len(f) >= 2:
			port, err := strconv.Atoi(f[1])
			if err != nil {
				continue
			}
			var l screenListen
			if len(f) >= 3 {
				l.Code, _ = strconv.Atoi(strings.TrimSpace(f[2]))
			}
			if len(f) >= 4 {
				l.Type = f[3]
			}
			p.Listening[port] = l
		}
	}
	return p
}

// isBrowserWindow recognizes WM_CLASS: Chromium (including Playwright's), Chrome, Firefox, Edge, Brave.
func isBrowserWindow(w screenWindow) bool {
	for _, c := range w.Class {
		c = strings.ToLower(c)
		for _, b := range []string{"chromium", "chrome", "google-chrome", "firefox", "microsoft-edge", "msedge", "brave"} {
			if strings.HasPrefix(c, b) {
				return true
			}
		}
	}
	return false
}

// verdict decides how open: box should be handed over (with no phone attached). domain is the box URL suffix: a
// window showing this box's own public URL also counts as a page in the box.
func (p screenProbe) verdict(b *Box, domain string) screenVerdict {
	browsersOnly := len(p.Windows) > 0
	for _, w := range p.Windows {
		if !isBrowserWindow(w) {
			browsersOnly = false
			continue
		}
		// A browser launched with its own extension: the extension is what is under test, and only the box's browser has
		// it. Debian's chromium passes an empty --load-extension by itself.
		if loadExtensionRe.MatchString(p.Cmdlines[w.PID]) {
			return screenVerdict{Kind: screenNative}
		}
	}
	shown := "only a web browser is on this box's screen, showing %s"
	if !browsersOnly {
		shown = "the app on this box's screen shows %s, a page served in this box"
	}
	// 1. The URL a window on screen is showing: CDP tabs (the one whose title matches the window title first), then
	// URLs on the command line.
	front, pages := p.shownPages()
	remote, file := "", ""
	for _, raw := range pages {
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		switch u.Scheme {
		case "http", "https":
		case "file":
			if file == "" {
				file = raw
			}
			continue
		default:
			// about:blank, chrome://newtab and the like say nothing
			continue
		}
		port, local := p.pagePort(b, domain, u)
		if !local {
			// The browser's front tab is an outside site: possibly an account signed in only in the box's browser,
			// so only the box's screen can be handed over.
			if browsersOnly && raw == front {
				return screenVerdict{Kind: screenNative, Page: raw}
			}
			if remote == "" {
				remote = raw
			}
			continue
		}
		if !p.listens(port) {
			return screenVerdict{Kind: screenWebNoPort, Page: raw, Msg: fmt.Sprintf("The screen of this box shows %s, but nothing in this box listens on port %d now. Start the page's server again, then call sandbox_review with open: web and port %d: the person opens it in their own browser or the app's webview.", raw, port, port)}
		}
		return screenVerdict{Kind: screenWeb, Port: port, Page: raw, Found: "page", Why: fmt.Sprintf(shown, raw)}
	}
	if browsersOnly && remote != "" {
		return screenVerdict{Kind: screenNative, Page: remote}
	}
	if browsersOnly && file != "" {
		return screenVerdict{Kind: screenWebNoPort, Page: file, Msg: fmt.Sprintf("The browser on this box's screen shows %s, a file in the box. Serve its folder on a port (for example python3 -m http.server 8000 --directory <folder>), then call sandbox_review with open: web and that port: the person opens it in their own browser or the app's webview.", file)}
	}
	// 2. No URL visible (Playwright's browser has no CDP port, Electron-like apps, nothing on screen): pages in the
	// box. The one windows on screen connect to, then the only page, then the service declared web; it counts only
	// if it is clear which one.
	html := p.pagePorts()
	if port, ok := p.pickPort(b, intersect(p.windowPorts(), html)); ok {
		return screenVerdict{Kind: screenWeb, Port: port, Found: "connection", Why: fmt.Sprintf("what is on this box's screen loads its page from port %d in this box", port)}
	}
	if port, ok := p.pickPort(b, html); ok {
		return screenVerdict{Kind: screenWeb, Port: port, Found: "html", Why: fmt.Sprintf("this box serves a web page on port %d", port)}
	}
	if browsersOnly {
		var webTargets []int
		for _, sv := range b.Services {
			if sv.Web && !sv.IsLink() && !slices.Contains(webTargets, sv.Target()) {
				webTargets = append(webTargets, sv.Target())
			}
		}
		if len(webTargets) == 1 && p.listens(webTargets[0]) {
			return screenVerdict{Kind: screenWeb, Port: webTargets[0], Found: "service", Why: fmt.Sprintf("only a web browser is on this box's screen, and this box serves its web page on port %d", webTargets[0])}
		}
	}
	ports := make([]string, 0, len(html))
	for _, port := range html {
		ports = append(ports, strconv.Itoa(port))
	}
	switch {
	case len(html) > 1:
		return screenVerdict{Kind: screenWebNoPort, Msg: "This box serves web pages on ports " + strings.Join(ports, ", ") + ", and open: box would show the person this box's screen through a slow stream instead. Call sandbox_review again with open: web and the port of the one they should try: they open it in their own browser or the app's webview. open: box is only for an app with no web version."}
	case browsersOnly:
		return screenVerdict{Kind: screenWebNoPort, Msg: "Only a web browser is on this box's screen, so this is a web page: handed over as open: box the person would watch this box's screen through a slow stream. Start the page's server in this box, then call sandbox_review again with open: web and its port."}
	case len(p.Windows) == 0:
		return screenVerdict{Kind: screenNothing}
	}
	// The app on screen has no web version (no page in the box)
	return screenVerdict{Kind: screenNative}
}

// shownPages returns the URLs windows on screen are showing, with the front page (the CDP tab whose title matches
// the window title) first and also returned on its own.
func (p screenProbe) shownPages() (front string, pages []string) {
	name := ""
	for _, w := range p.Windows {
		if w.Name != "" {
			name = w.Name
			break
		}
	}
	var rest []string
	for _, pg := range p.Pages {
		if pg.Type != "page" {
			continue
		}
		if front == "" && pg.Title != "" && strings.HasPrefix(name, pg.Title) {
			front = pg.URL
			pages = append(pages, pg.URL)
		} else {
			rest = append(rest, pg.URL)
		}
	}
	pages = append(pages, rest...)
	for _, w := range p.Windows {
		for _, a := range strings.Fields(p.Cmdlines[w.PID]) {
			a = strings.TrimPrefix(a, "--app=")
			if strings.HasPrefix(a, "http://") || strings.HasPrefix(a, "https://") || strings.HasPrefix(a, "file://") {
				pages = append(pages, a)
			}
		}
	}
	if front == "" && len(p.Pages) == 0 && len(pages) > 0 {
		// No CDP: the URL on the command line is the page opened at launch
		front = pages[0]
	}
	return front, pages
}

// listens reports whether something in the box listens on this port; when unsure (listen lines cut off) it assumes yes.
func (p screenProbe) listens(port int) bool {
	if !p.ListenKnown {
		return true
	}
	_, ok := p.Listening[port]
	return ok
}

// pagePort returns the port in the box a URL maps to: localhost, loopback addresses, the box's own addresses,
// declared service names and the box's own public URL are all pages in the box.
func (p screenProbe) pagePort(b *Box, domain string, u *url.URL) (int, bool) {
	host := strings.ToLower(u.Hostname())
	port, _ := strconv.Atoi(u.Port())
	if port == 0 {
		port = 80
		if u.Scheme == "https" {
			port = 443
		}
	}
	if b.SceneKey != "" && domain != "" {
		if host == strings.ToLower(SceneHost(b.ID, b.SceneKey, domain)) && len(b.Services) > 0 && !b.Services[0].IsLink() {
			return b.Services[0].Target(), true
		}
		prefix := strings.ToLower(b.ID + "-" + b.SceneKey + "-")
		if rest, ok := strings.CutSuffix(host, "."+strings.ToLower(domain)); ok && strings.HasPrefix(rest, prefix) {
			if n, err := strconv.Atoi(strings.TrimPrefix(rest, prefix)); err == nil {
				return n, true
			}
		}
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || slices.Contains(p.Addrs, host) {
		return port, true
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) {
		return port, true
	}
	for _, sv := range b.Services {
		if !sv.IsLink() && strings.EqualFold(sv.Name, host) && sv.Port == port {
			return sv.Target(), true
		}
	}
	return 0, false
}

// pagePorts are the pages in the box: / finally answers 2xx HTML (following redirects). A backend's 404 for /
// (Express's Cannot GET /) does not count, nor do CDP's own pages.
func (p screenProbe) pagePorts() []int {
	var out []int
	for port, l := range p.Listening {
		if l.Code >= 200 && l.Code < 300 && strings.Contains(strings.ToLower(l.Type), "text/html") && !slices.Contains(p.CDPPorts, port) {
			out = append(out, port)
		}
	}
	slices.Sort(out)
	return out
}

// windowPorts are the local ports that windows on screen (browsers, Electron-like apps) connect to.
func (p screenProbe) windowPorts() []int {
	var out []int
	for _, peer := range p.Peers {
		host, ps, err := net.SplitHostPort(peer)
		if err != nil {
			continue
		}
		host = strings.TrimPrefix(host, "::ffff:")
		port, err := strconv.Atoi(ps)
		if err != nil || slices.Contains(out, port) {
			continue
		}
		if ip := net.ParseIP(host); (ip != nil && ip.IsLoopback()) || slices.Contains(p.Addrs, host) {
			out = append(out, port)
		}
	}
	slices.Sort(out)
	return out
}

// pickPort picks one candidate: if there is only one, that one; with several, the one service declared web, if
// exactly one is among them.
func (p screenProbe) pickPort(b *Box, ports []int) (int, bool) {
	if len(ports) == 1 {
		return ports[0], true
	}
	var web []int
	for _, sv := range b.Services {
		if sv.Web && !sv.IsLink() && slices.Contains(ports, sv.Target()) && !slices.Contains(web, sv.Target()) {
			web = append(web, sv.Target())
		}
	}
	if len(web) == 1 {
		return web[0], true
	}
	return 0, false
}

func intersect(a, b []int) []int {
	var out []int
	for _, x := range a {
		if slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

// reviewScreen runs reviewScreenProbe in the box (control's own command: not an agent step, not recorded, and it
// runs even while the person is on the screen) and returns the verdict.
func (s *Service) reviewScreen(ctx context.Context, b *Box) (screenVerdict, error) {
	pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req := ExecRequest{Cmd: reviewScreenProbe, TimeoutSec: 15, ReadOnly: slices.Contains(b.BoxdFeatures, FeatureExecReadOnly)}
	res, err := s.boxd.Exec(pctx, b, b.BoxToken, req)
	if err != nil {
		return screenVerdict{}, err
	}
	if res.TimedOut {
		return screenVerdict{}, fmt.Errorf("screen probe timed out")
	}
	return parseScreenProbe(res.Stdout).verdict(b, s.boxDomain(b)), nil
}

// openChangedNote is the message returned to the agent when the review is switched to the web page: what changed
// and why, so it hands over web itself next time.
func (v screenVerdict) openChangedNote() string {
	return fmt.Sprintf("You passed open: box, but %s. So this review hands that page over as open: web with port %d: the person opens it in their own browser or the app's webview, which is fast, instead of watching this box's screen through a stream. open: box is only for an app with no web version (a native desktop app on DISPLAY=:99, or a phone app on a device from sandbox_device); whenever there is a web version, pass open: web with its port.", v.Why, v.Port)
}
