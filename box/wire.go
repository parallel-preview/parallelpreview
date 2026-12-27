package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// wire.go — the wiring table. On claim the tenant sends services[{name, port, targetPort}] and an optional externalBaseUrl.
// Each name gets its own address in the box (198.18.0.0/15, see routes.go); callers keep dialing name:port, while the
// tenant's own process listens on targetPort (port when not given). Each service is always in one of two modes:
//   box      name:port goes to targetPort in the box, where the tenant's own process or container runs.
//   external name:port goes to boxd's shared HTTP forwarder, which sends the request to externalBaseUrl; programs in the box dialing localhost:port get the same.
// Both modes are only forwarding rules and boxd holds none of the tenant's ports: switching modes never collides with a process the tenant already started, and open connections are not cut.
// A service whose name is an address range has no address of its own: that port on the range goes to the box's IP:targetPort (box) or to the forwarder (external).
// With an externalBaseUrl every service starts as external and the tenant wires the services it changed to box; without one there is only box.
// Names on the same targetPort are the same service (the same process in the box) and switch together.
// Requests arriving on the scene URL (<id>.box.<domain>) go to the first service, forwarded according to its current mode.

type ServiceSpec struct {
	Name string `json:"name"`
	Port int    `json:"port"`
	// TargetPort is the port the tenant's process listens on in the box; 0 means the same as port. Callers keep dialing name:port.
	// Required when port is 80 or 9095: boxd itself listens on those in the box.
	TargetPort int `json:"targetPort,omitempty"`
	// Web means a person can open this in a browser and see the product itself; the box only stores and reports it, control and the app decide.
	Web bool `json:"web,omitempty"`
}

// target is the port this service actually listens on in the box.
func (s ServiceSpec) target() int {
	if s.TargetPort > 0 {
		return s.TargetPort
	}
	return s.Port
}

type ServiceMode string

const (
	ModeBox      ServiceMode = "box"
	ModeExternal ServiceMode = "external"
)

type WiredService struct {
	Name       string `json:"name"`
	Port       int    `json:"port"`
	TargetPort int    `json:"targetPort"`
	// Address is this name's address in the box (what DNS answers); address-range services have none.
	Address string      `json:"address,omitempty"`
	Mode    ServiceMode `json:"mode"`
	// Web is the "a person can open it in a browser" flag set on claim: such services (and the first service) get their own scene URL <id>-<key>-<targetPort>.
	Web bool `json:"web,omitempty"`
}

type WiringTable struct {
	ExternalBaseURL string         `json:"externalBaseUrl"`
	Entry           string         `json:"entry"`
	Services        []WiredService `json:"services"`
	// ScenePaths are the path prefixes on the scene URL that go to externalBaseUrl instead (see Wiring.SetScenePaths).
	ScenePaths []string `json:"scenePaths,omitempty"`
}

// boxdPorts are the ports boxd itself listens on in the box. Tenant processes cannot listen on them, a service declared on
// one of them must give targetPort, and the in-box localhost rules leave them alone.
var boxdPorts = map[int]string{80: "boxd's scene entry", 9095: "boxd's API"}

type wiredService struct {
	name   string
	port   int
	target int
	addr   string     // this name's own address; address-range services have none
	rng    *net.IPNet // the range when the name is an address range; nil for an ordinary hostname
	mode   ServiceMode
	web    bool
}

type Wiring struct {
	external *url.URL

	mu       sync.Mutex
	services []*wiredService
	byName   map[string]*wiredService
	// scenePaths: path prefixes on the scene URL sent to externalBaseUrl; everything else still goes to the first service.
	scenePaths []string
	// Set by Start: router hands out addresses and applies rules; boxIP is where address-range services go in box mode.
	router  *Router
	boxIP   string
	fwd     *http.Server
	fwdLn   net.Listener
	fwdDone chan struct{}
}

var serviceNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

// The second form of service name: a private address range (CIDR or a single IPv4). Some systems do not find services by name
// but dial an IP taken from their own registry (e.g. a gateway reading worker IPs from a Redis roster).
// Once declared as a range, connections in the box to that port on the range all go to the box itself.
// Only private addresses a tenant's own network would use are allowed; declaring a public range would hijack the box's outbound connections.
var serviceAddrRanges = []*net.IPNet{
	mustCIDR("10.0.0.0/8"),
	mustCIDR("172.16.0.0/12"),
	mustCIDR("192.168.0.0/16"),
	mustCIDR("100.64.0.0/10"),
}

const serviceAddrRangeHint = "inside 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16 or 100.64.0.0/10"

func mustCIDR(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return n
}

// ParseServiceAddrRange parses a service name as a private address range. (range, true) means the name is an address;
// a name that does not look like one (an ordinary hostname) returns (nil, false). An address that is invalid (not IPv4, not in a private range) returns (nil, true) and an error.
func ParseServiceAddrRange(name string) (*net.IPNet, bool, error) {
	looksAddr := strings.Contains(name, "/") || net.ParseIP(name) != nil
	if !looksAddr {
		return nil, false, nil
	}
	n := &net.IPNet{}
	if strings.Contains(name, "/") {
		ip, parsed, err := net.ParseCIDR(name)
		if err != nil {
			return nil, true, fmt.Errorf("%q is not a valid IPv4 address range", name)
		}
		if ip.To4() == nil {
			return nil, true, fmt.Errorf("%q is not IPv4; address ranges are IPv4 only", name)
		}
		n = parsed
	} else {
		ip := net.ParseIP(name).To4()
		if ip == nil {
			return nil, true, fmt.Errorf("%q is not IPv4; address ranges are IPv4 only", name)
		}
		n = &net.IPNet{IP: ip, Mask: net.CIDRMask(32, 32)}
	}
	for _, priv := range serviceAddrRanges {
		if priv.Contains(n.IP) {
			ones, _ := n.Mask.Size()
			privOnes, _ := priv.Mask.Size()
			if ones >= privOnes {
				return n, true, nil
			}
		}
	}
	return nil, true, fmt.Errorf("address range %q must be %s", name, serviceAddrRangeHint)
}

func ParseExternalBaseURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("externalBaseUrl is not a valid URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("externalBaseUrl must be http(s)://host[/path], got %q", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, fmt.Errorf("externalBaseUrl must not carry a query, fragment or credentials")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u, nil
}

// ValidateServices checks service declarations; one port may have several names (hostnames and address ranges), but names must be unique.
func ValidateServices(specs []ServiceSpec) error {
	names := map[string]bool{}
	for i, s := range specs {
		if err := validateService(fmt.Sprintf("services[%d]", i), s); err != nil {
			return err
		}
		if names[s.Name] {
			return fmt.Errorf("services has duplicate name %q", s.Name)
		}
		names[s.Name] = true
	}
	return nil
}

func validateService(field string, s ServiceSpec) error {
	rng, isAddr, err := ParseServiceAddrRange(s.Name)
	if err != nil {
		return fmt.Errorf("%s.name: %w", field, err)
	}
	if isAddr && rng == nil {
		return fmt.Errorf("%s.name %q is not a valid address range", field, s.Name)
	}
	if !isAddr && (!serviceNameRe.MatchString(s.Name) || len(s.Name) > 253) {
		return fmt.Errorf("%s.name %q must be a hostname (lowercase letters, digits, - and .) or a private IPv4 address range %s", field, s.Name, serviceAddrRangeHint)
	}
	if s.Port < 1 || s.Port > 65535 {
		return fmt.Errorf("%s.port %d is outside 1 to 65535", field, s.Port)
	}
	if s.TargetPort != 0 && (s.TargetPort < 1 || s.TargetPort > 65535) {
		return fmt.Errorf("%s.targetPort %d is outside 1 to 65535", field, s.TargetPort)
	}
	if what, ok := boxdPorts[s.target()]; ok {
		if s.TargetPort == 0 {
			return fmt.Errorf("%s (%s): port %d in the box is %s; add targetPort, the port your process listens on — callers keep dialing %s:%d", field, s.Name, s.Port, what, s.Name, s.Port)
		}
		return fmt.Errorf("%s (%s): targetPort %d in the box is %s; your process has to listen on another port", field, s.Name, s.TargetPort, what)
	}
	return nil
}

// NewWiring builds the wiring table without allocating addresses, starting the forwarder, or applying rules; Start does those.
func NewWiring(specs []ServiceSpec, externalBaseURL string) (*Wiring, error) {
	if err := ValidateServices(specs); err != nil {
		return nil, err
	}
	ext, err := ParseExternalBaseURL(externalBaseURL)
	if err != nil {
		return nil, err
	}
	w := &Wiring{external: ext, byName: map[string]*wiredService{}}
	for _, s := range specs {
		mode := ModeBox
		if ext != nil {
			mode = ModeExternal
		}
		rng, _, _ := ParseServiceAddrRange(s.Name)
		ws := &wiredService{name: s.Name, port: s.Port, target: s.target(), mode: mode, rng: rng, web: s.Web}
		w.services = append(w.services, ws)
		w.byName[s.Name] = ws
	}
	return w, nil
}

// Start allocates an address per name, starts the shared forwarder (only with an externalBaseUrl), and applies the forwarding rules; if any step fails it shuts the forwarder and returns the error.
// The allocated addresses and rules belong to the router; on failure or box teardown router.Reset removes them in one go.
func (w *Wiring) Start(r *Router, boxIP string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.router, w.boxIP = r, boxIP
	for _, s := range w.services {
		if s.rng != nil || s.addr != "" {
			continue
		}
		addr, err := r.Alloc()
		if err != nil {
			w.stopLocked()
			return fmt.Errorf("address for service %s: %w", s.name, err)
		}
		s.addr = addr
	}
	if w.external != nil {
		if err := w.startForwarderLocked(); err != nil {
			w.stopLocked()
			return err
		}
	}
	if err := w.applyLocked(); err != nil {
		w.stopLocked()
		return err
	}
	return nil
}

// startForwarderLocked starts the shared forwarder on the address the router gives and a system-chosen port: invisible from outside and never colliding with a tenant port.
func (w *Wiring) startForwarderLocked() error {
	if w.fwd != nil {
		return nil
	}
	ip := w.router.ForwarderIP()
	if err := w.router.Bind(ip); err != nil {
		return fmt.Errorf("external forwarder: %w", err)
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		return fmt.Errorf("external forwarder: listen on %s: %w", ip, err)
	}
	srv := &http.Server{Handler: NewProxy(w.external), ReadHeaderTimeout: 30 * time.Second}
	done := make(chan struct{})
	w.fwd, w.fwdLn, w.fwdDone = srv, ln, done
	go func() {
		_ = srv.Serve(ln)
		close(done)
	}()
	return nil
}

// Stop shuts the shared forwarder (forwards in flight are cut). Addresses and rules live in the router; the caller Resets it.
func (w *Wiring) Stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopLocked()
}

func (w *Wiring) stopLocked() {
	if w.fwd == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = w.fwd.Shutdown(ctx)
	_ = w.fwdLn.Close()
	_ = w.fwd.Close()
	select {
	case <-w.fwdDone:
	case <-time.After(2 * time.Second):
	}
	w.fwd, w.fwdLn, w.fwdDone = nil, nil, nil
}

// ForwarderAddr is the ip:port the shared forwarder listens on; empty when it is not running.
func (w *Wiring) ForwarderAddr() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fwdLn == nil {
		return ""
	}
	return w.fwdLn.Addr().String()
}

func (w *Wiring) applyLocked() error {
	if w.router == nil {
		return nil
	}
	return w.router.Set("services", w.rulesLocked())
}

// rulesLocked is the full rule set for the current modes:
//
//	external: name:port (range:port for address ranges) → shared forwarder; localhost:port in the box also goes to the forwarder,
//	          except when a box-mode process listens on that port or it is one of boxd's own ports, so those are not hijacked.
//	box: range:port → the box's IP:targetPort; name:port → name:targetPort (no rule when they are equal, since the name's address is the box itself).
func (w *Wiring) rulesLocked() []DNATRule {
	var fwdIP string
	var fwdPort int
	if w.fwdLn != nil {
		a := w.fwdLn.Addr().(*net.TCPAddr)
		fwdIP, fwdPort = a.IP.String(), a.Port
	}
	boxTargets := map[int]bool{}
	for _, s := range w.services {
		if s.mode == ModeBox {
			boxTargets[s.target] = true
		}
	}
	var rules []DNATRule
	localhost := map[int]bool{}
	for _, s := range w.services {
		dest := s.addr + "/32"
		if s.rng != nil {
			dest = s.rng.String()
		}
		switch {
		case s.mode == ModeExternal:
			if fwdPort == 0 {
				continue
			}
			rules = append(rules, DNATRule{Dest: dest, Port: s.port, ToIP: fwdIP, ToPort: fwdPort})
			if _, own := boxdPorts[s.port]; !own && !boxTargets[s.port] && !localhost[s.port] {
				localhost[s.port] = true
				rules = append(rules, DNATRule{Dest: "127.0.0.1/32", Port: s.port, ToIP: fwdIP, ToPort: fwdPort})
			}
		case s.rng != nil:
			rules = append(rules, DNATRule{Dest: dest, Port: s.port, ToIP: w.boxIP, ToPort: s.target})
		case s.port != s.target:
			rules = append(rules, DNATRule{Dest: dest, Port: s.port, ToIP: s.addr, ToPort: s.target})
		}
	}
	return rules
}

var ErrUnknownService = errors.New("unknown service")

// Wire switches one service's mode. Calling it again with the same mode does nothing.
// Several names on the same targetPort (e.g. a hostname and an address range) are the same process in the box and switch together.
// Only the rules change: open connections keep going where they went, new connections take the new side.
func (w *Wiring) Wire(name string, mode ServiceMode) (WiringTable, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s, ok := w.byName[name]
	if !ok {
		return w.tableLocked(), fmt.Errorf("%w %q (declared: %s)", ErrUnknownService, name, strings.Join(w.namesLocked(), ", "))
	}
	switch mode {
	case ModeBox:
	case ModeExternal:
		if w.external == nil {
			return w.tableLocked(), fmt.Errorf("this box has no externalBaseUrl, so service %s can only be in box mode: every declared service already reaches your process in the box, so there is nothing to wire. To send it to your dev instead, start a box with environment (it brings that environment's externalBaseUrl) or with externalBaseUrl", name)
		}
	default:
		return w.tableLocked(), fmt.Errorf("mode must be box or external, got %q", mode)
	}
	group := w.groupLocked(s.target)
	prev := make([]ServiceMode, len(group))
	for i, g := range group {
		prev[i], g.mode = g.mode, mode
	}
	if err := w.applyLocked(); err != nil {
		for i, g := range group {
			g.mode = prev[i]
		}
		return w.tableLocked(), err
	}
	return w.tableLocked(), nil
}

// groupLocked is every service on the same targetPort (in declaration order).
func (w *Wiring) groupLocked(target int) []*wiredService {
	var out []*wiredService
	for _, s := range w.services {
		if s.target == target {
			out = append(out, s)
		}
	}
	return out
}

// modeForLocked is the mode a service joining the target group should use: the mode of the other names in the group, or def when the group is empty.
func (w *Wiring) modeForLocked(target int, self *wiredService, def ServiceMode) ServiceMode {
	for _, s := range w.services {
		if s != self && s.target == target {
			return s.mode
		}
	}
	return def
}

func (w *Wiring) Table() WiringTable {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.tableLocked()
}

func (w *Wiring) tableLocked() WiringTable {
	t := WiringTable{Services: make([]WiredService, 0, len(w.services))}
	if w.external != nil {
		t.ExternalBaseURL = w.external.String()
	}
	t.ScenePaths = append([]string(nil), w.scenePaths...)
	if len(w.services) > 0 {
		t.Entry = w.services[0].name
	}
	for _, s := range w.services {
		t.Services = append(t.Services, WiredService{Name: s.name, Port: s.port, TargetPort: s.target, Address: s.addr, Mode: s.mode, Web: s.web})
	}
	return t
}

// DNS maps each name to its own address for dnsmasq; address ranges are not in DNS and go through rules.
func (w *Wiring) DNS() map[string]string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make(map[string]string, len(w.services))
	for _, s := range w.services {
		if s.addr != "" {
			out[s.name] = s.addr
		}
	}
	return out
}

// Specs is the currently declared services (name, port, targetPort), used to check whether private addresses collide with service names.
func (w *Wiring) Specs() []ServiceSpec {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]ServiceSpec, 0, len(w.services))
	for _, s := range w.services {
		out = append(out, ServiceSpec{Name: s.name, Port: s.port, TargetPort: s.target, Web: s.web})
	}
	return out
}

func (w *Wiring) Names() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.namesLocked()
}

func (w *Wiring) namesLocked() []string {
	names := make([]string, 0, len(w.services))
	for _, s := range w.services {
		names = append(names, s.name)
	}
	sort.Strings(names)
	return names
}

var ErrNoEntry = errors.New("this box has no services declared, so the scene URL has nothing to show")

// ErrNoSceneService means the scene URL <sceneLabel>-<port> has no service to open (404). Undeclared and not-web services get the same message;
// otherwise someone holding a sceneUrl could try ports and learn which hidden services the box declares.
var ErrNoSceneService = errors.New("no scene URL on this port")

// EntryTarget returns where the scene URL goes right now: the first service, 127.0.0.1:targetPort in box mode, externalBaseUrl in external mode.
func (w *Wiring) EntryTarget() (*url.URL, ServiceMode, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.services) == 0 {
		return nil, "", ErrNoEntry
	}
	return w.targetLocked(w.services[0], "the scene URL opens the first service")
}

// ServiceTarget is where the scene URL <sceneLabel>-<port> goes: the service whose targetPort in the box is port and that is marked web or is the first service,
// forwarded according to its current mode, like the entry. Opening only web services (and the entry) is deliberate: otherwise someone
// holding a sceneUrl could append -<port> and reach every declared service in the box.
func (w *Wiring) ServiceTarget(port int) (*url.URL, ServiceMode, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, s := range w.services {
		if s.target == port && (s.web || i == 0) {
			return w.targetLocked(s, "this scene URL opens service "+s.name)
		}
	}
	return nil, "", fmt.Errorf("%w: this box has no web service with targetPort %d; only services declared with web: true, and the first service, get a scene URL of their own", ErrNoSceneService, port)
}

// SetWeb marks (or unmarks) a service as web while the box runs: marked services get their own scene URL <sceneLabel>-<targetPort> (ServiceTarget);
// where it routes (box/external) is unchanged. The first service always has a scene URL (it is the entry). Address ranges have no targetPort to open and are refused.
func (w *Wiring) SetWeb(name string, web bool) (WiringTable, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s, ok := w.byName[name]
	if !ok {
		return w.tableLocked(), fmt.Errorf("%w %q (declared: %s)", ErrUnknownService, name, strings.Join(w.namesLocked(), ", "))
	}
	if s.rng != nil && web {
		return w.tableLocked(), fmt.Errorf("%s is an address range, not one service; a page is opened from a service declared with name and port", name)
	}
	s.web = web
	return w.tableLocked(), nil
}

// targetLocked: box mode goes to 127.0.0.1:targetPort, external mode to externalBaseUrl.
// A targetPort that is one of boxd's own ports is refused: it would loop back into boxd's scene entry, and a single request could wedge boxd.
func (w *Wiring) targetLocked(s *wiredService, what string) (*url.URL, ServiceMode, error) {
	if s.mode == ModeExternal {
		return w.external, ModeExternal, nil
	}
	if own, ok := boxdPorts[s.target]; ok {
		return nil, ModeBox, fmt.Errorf("%s, and its port %d in the box is %s; declare it with targetPort, the port your process listens on", what, s.target, own)
	}
	return &url.URL{Scheme: "http", Host: "127.0.0.1:" + strconv.Itoa(s.target)}, ModeBox, nil
}

// SetScenePaths sets which path prefixes on the scene URL go to externalBaseUrl instead.
//
// Why: pages running in the box often call the environment's own API (dev's /api…).
// The page loads from the scene URL, so calling dev directly is cross-origin and CORS blocks it. Adding the scene URL to dev's
// allowlist would open the door to the whole box domain (any tenant's box could call it), so that is not done:
// the box forwards these paths to externalBaseUrl itself, which is same-origin for the browser and needs no allowlist change.
func (w *Wiring) SetScenePaths(paths []string) ([]string, error) {
	clean := make([]string, 0, len(paths))
	seen := map[string]bool{}
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if !strings.HasPrefix(p, "/") {
			return nil, fmt.Errorf("path must start with /: %q", p)
		}
		if strings.HasPrefix(p, "/_sbx/") || p == "/_sbx" {
			return nil, errors.New("/_sbx belongs to the box (takeover page, streaming, scene bridge) and cannot be forwarded")
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		clean = append(clean, p)
	}
	sort.Strings(clean)
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(clean) > 0 && w.external == nil {
		return nil, errors.New("this box has no externalBaseUrl, so there is nowhere to forward to")
	}
	w.scenePaths = clean
	return append([]string(nil), clean...), nil
}

// ScenePathTarget returns externalBaseUrl if this path should go there; nil otherwise.
func (w *Wiring) ScenePathTarget(path string) *url.URL {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.external == nil {
		return nil
	}
	for _, p := range w.scenePaths {
		if path == p || strings.HasPrefix(path, strings.TrimSuffix(p, "/")+"/") {
			return w.external
		}
	}
	return nil
}

// NewProxy builds a forwarder. Both modes replace Host with the target (a public TLS site for external, 127.0.0.1:<port> for box),
// and the original scene host always goes in X-Forwarded-Host for frameworks that need the public URL.
//
// Why box mode does not keep the original Host: current dev/preview servers block unknown hosts by default (Vite's allowedHosts,
// Next's allowedDevOrigins, webpack-dev-server's allowedHosts). Sending <id>.box.… as is makes
// Vite answer 403 "Blocked request. This host is not allowed", the scene URL turns into a 502,
// and the core use — run the app in the box and look at it through the scene URL — breaks.
// The upstream's own address passes all these checks (Vite allows IPs and localhost); frameworks that need the public host read X-Forwarded-Host.
func NewProxy(target *url.URL) *httputil.ReverseProxy {
	return newProxy(target, nil)
}

// newProxy: when inject is not nil, text/html responses go through it first (the scene bridge uses this to insert its script).
func newProxy(target *url.URL, inject func([]byte, string) ([]byte, bool)) *httputil.ReverseProxy {
	p := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			inProto := pr.In.Header.Get("X-Forwarded-Proto")
			inHost := pr.In.Header.Get("X-Forwarded-Host")
			pr.Out.Header["X-Forwarded-For"] = pr.In.Header["X-Forwarded-For"]
			pr.SetURL(target)
			pr.SetXForwarded()
			if inProto != "" {
				pr.Out.Header.Set("X-Forwarded-Proto", inProto)
			}
			if inHost != "" {
				pr.Out.Header.Set("X-Forwarded-Host", inHost)
			}
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "upstream " + target.String() + ": " + err.Error()})
		},
	}
	if inject == nil {
		return p
	}
	p.ModifyResponse = func(res *http.Response) error {
		allowReviewFraming(res.Header)
		// Check the type before reading the body: reading first would hold back never-ending responses like text/event-stream until the stream ends.
		if res.StatusCode < 200 || res.StatusCode >= 300 || res.Header.Get("Content-Encoding") != "" || !isHTML(res.Header.Get("Content-Type")) {
			return nil
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, maxInjectBytes))
		if err != nil {
			return err
		}
		rest, _ := io.ReadAll(res.Body)
		res.Body.Close()
		body = append(body, rest...)
		out, changed := inject(body, res.Header.Get("Content-Type"))
		res.Body = io.NopCloser(bytes.NewReader(out))
		if changed {
			res.Header.Set("Content-Length", strconv.Itoa(len(out)))
			res.ContentLength = int64(len(out))
			res.Header.Del("Etag")
		}
		return nil
	}
	return p
}

// maxInjectBytes is how much is read into memory to insert the script; HTML pages are far smaller, and anything larger is passed through as is.
const maxInjectBytes = 8 << 20

// isHTML: only text/html gets the script; SSE, JSON, images and the rest are streamed through unread.
func isHTML(contentType string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "text/html")
}

// Add declares one more service while the box runs; the name gets its own address immediately. An existing name has its port and targetPort changed (a name never has two entries).
// A new name follows the mode of the existing names on the same targetPort; when that targetPort has no other names it is external with an externalBaseUrl, box otherwise.
// Without this, declarations could only be given on box start, and a chain like frontend → router → gateway → worker in the box
// would need a box restart, or a WebSocket intercepted and relayed in the page, for every missing name.
func (w *Wiring) Add(spec ServiceSpec) (WiringTable, error) {
	return w.add(spec, "")
}

// AddAt is Add with an address chosen by the caller (already bound on lo, e.g. one TakeOver just removed from a private address).
// It errors when the name is already a service: that address is the caller's to handle. If the rules fail to apply, the address is not returned to the router either; it goes back to the caller.
func (w *Wiring) AddAt(spec ServiceSpec, addr string) (WiringTable, error) {
	return w.add(spec, addr)
}

func (w *Wiring) add(spec ServiceSpec, addr string) (WiringTable, error) {
	if err := validateService("service", spec); err != nil {
		return WiringTable{}, err
	}
	rng, _, _ := ParseServiceAddrRange(spec.Name)
	w.mu.Lock()
	defer w.mu.Unlock()
	if old, ok := w.byName[spec.Name]; ok {
		if addr != "" {
			return w.tableLocked(), fmt.Errorf("%s is already a service in this box", spec.Name)
		}
		if old.port == spec.Port && old.target == spec.target() {
			return w.tableLocked(), nil
		}
		prevPort, prevTarget, prevMode := old.port, old.target, old.mode
		old.port, old.target = spec.Port, spec.target()
		old.mode = w.modeForLocked(old.target, old, old.mode)
		if err := w.applyLocked(); err != nil {
			old.port, old.target, old.mode = prevPort, prevTarget, prevMode
			return w.tableLocked(), err
		}
		return w.tableLocked(), nil
	}
	def := ModeBox
	if w.external != nil {
		def = ModeExternal
	}
	ws := &wiredService{name: spec.Name, port: spec.Port, target: spec.target(), rng: rng, web: spec.Web}
	ws.mode = w.modeForLocked(ws.target, ws, def)
	switch {
	case addr != "":
		ws.addr = addr
	case rng == nil && w.router != nil:
		a, err := w.router.Alloc()
		if err != nil {
			return w.tableLocked(), fmt.Errorf("address for service %s: %w", spec.Name, err)
		}
		ws.addr = a
	}
	w.services = append(w.services, ws)
	w.byName[ws.name] = ws
	if err := w.applyLocked(); err != nil {
		w.services = w.services[:len(w.services)-1]
		delete(w.byName, ws.name)
		if ws.addr != "" && addr == "" {
			w.router.Release(ws.addr)
		}
		return w.tableLocked(), err
	}
	return w.tableLocked(), nil
}
