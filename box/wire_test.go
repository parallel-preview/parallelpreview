package box

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestValidateServices(t *testing.T) {
	bad := []struct {
		specs []ServiceSpec
		want  string
	}{
		{[]ServiceSpec{{Name: "API", Port: 3000}}, "must be a hostname"},
		{[]ServiceSpec{{Name: "-api", Port: 3000}}, "must be a hostname"},
		{[]ServiceSpec{{Name: "api", Port: 0}}, "outside 1 to 65535"},
		{[]ServiceSpec{{Name: "api", Port: 70000}}, "outside 1 to 65535"},
		{[]ServiceSpec{{Name: "api", Port: 3000, TargetPort: 70000}}, "targetPort 70000"},
		{[]ServiceSpec{{Name: "api", Port: 3000}, {Name: "api", Port: 3001}}, "duplicate name"},
		// 80 and 9095 are boxd's own ports in the box: refuse them without targetPort, and the error must say how to fix it
		{[]ServiceSpec{{Name: "api.test.internal", Port: 80}}, "port 80 in the box is boxd's scene entry; add targetPort, the port your process listens on — callers keep dialing api.test.internal:80"},
		{[]ServiceSpec{{Name: "api", Port: 9095}}, "boxd's API; add targetPort"},
		{[]ServiceSpec{{Name: "api", Port: 3000, TargetPort: 80}}, "targetPort 80 in the box is boxd's scene entry"},
		{[]ServiceSpec{{Name: "172.16.0.0/16", Port: 80}}, "add targetPort"},
	}
	for i, c := range bad {
		err := ValidateServices(c.specs)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("case %d %v: want error containing %q, got %v", i, c.specs, c.want, err)
		}
	}
	good := []ServiceSpec{{Name: "api", Port: 3000}, {Name: "shop-dev.corp.internal", Port: 3007}, {Name: "alb.internal", Port: 80, TargetPort: 18080}, {Name: "b", Port: 9095, TargetPort: 19095}}
	if err := ValidateServices(good); err != nil {
		t.Errorf("valid specs rejected: %v", err)
	}
}

func TestParseExternalBaseURL(t *testing.T) {
	for _, raw := range []string{"dev.example.com", "ftp://x", "https://", "https://a.com/?x=1", "https://u:p@a.com"} {
		if _, err := ParseExternalBaseURL(raw); err == nil {
			t.Errorf("%q should be rejected", raw)
		}
	}
	u, err := ParseExternalBaseURL("https://dev.example.com/base/")
	if err != nil || u.String() != "https://dev.example.com/base" {
		t.Fatalf("got %v %v", u, err)
	}
	if u, err := ParseExternalBaseURL(""); err != nil || u != nil {
		t.Fatalf("empty should be nil: %v %v", u, err)
	}
}

func TestWiringInitialModes(t *testing.T) {
	specs := []ServiceSpec{{Name: "api", Port: 3000}, {Name: "worker", Port: 8081}}
	w, err := NewWiring(specs, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range w.Table().Services {
		if s.Mode != ModeBox {
			t.Errorf("without externalBaseUrl %s should be box, got %s", s.Name, s.Mode)
		}
	}
	// The error must point the way: nothing to wire; to reach dev, start the box with environment or externalBaseUrl.
	if _, err := w.Wire("api", ModeExternal); err == nil || !strings.Contains(err.Error(), "nothing to wire") || !strings.Contains(err.Error(), "start a box with environment") {
		t.Errorf("external without base url must fail and say what to do: %v", err)
	}
	w2, err := NewWiring(specs, "https://dev.example.com")
	if err != nil {
		t.Fatal(err)
	}
	table := w2.Table()
	if table.Entry != "api" || table.ExternalBaseURL != "https://dev.example.com" {
		t.Errorf("table %+v", table)
	}
	for _, s := range table.Services {
		if s.Mode != ModeExternal || s.TargetPort != s.Port {
			t.Errorf("with externalBaseUrl %s should start external with targetPort = port, got %+v", s.Name, s)
		}
	}
	if _, err := w2.Wire("nope", ModeBox); err == nil || !strings.Contains(err.Error(), "unknown service") {
		t.Errorf("unknown service error: %v", err)
	}
	if _, err := w2.Wire("api", "dev"); err == nil {
		t.Error("bad mode must fail")
	}
}

func getJSON(t *testing.T, url string, host string) map[string]any {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if host != "" {
		req.Host = host
	}
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	var m map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatal(err)
	}
	return m
}

func startedWiring(t *testing.T, specs []ServiceSpec, external string) (*Wiring, *Router, *fakeNetOps) {
	t.Helper()
	w, err := NewWiring(specs, external)
	if err != nil {
		t.Fatal(err)
	}
	ops := &fakeNetOps{}
	r := testRouter(ops)
	if err := w.Start(r, "10.0.1.23"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)
	return w, r, ops
}

func forwarderOf(t *testing.T, w *Wiring) (string, int) {
	t.Helper()
	host, port, err := net.SplitHostPort(w.ForwarderAddr())
	if err != nil {
		t.Fatalf("forwarder not running: %v", err)
	}
	p, _ := strconv.Atoi(port)
	return host, p
}

// The rules are the whole wiring: name's address:port → targetPort (box) or the shared forwarder (external); address range → box IP:targetPort or the forwarder;
// in external mode localhost:port in the box also goes to the forwarder, except boxd's own ports and ports a box-mode process listens on.
func TestWiringRules(t *testing.T) {
	specs := []ServiceSpec{
		{Name: "api.test.internal", Port: 80, TargetPort: 18080},
		{Name: "web", Port: 3000},
		{Name: "172.16.0.0/16", Port: 9090},
		{Name: "w1", Port: 8080, TargetPort: 18081},
		{Name: "w2", Port: 8080, TargetPort: 18082},
	}
	w, r, ops := startedWiring(t, specs, "https://dev.example.com")
	fip, fport := forwarderOf(t, w)
	if fip != "127.0.100.254" {
		t.Fatalf("the forwarder must listen on the address the router gives: %s", fip)
	}
	dns := w.DNS()
	want := map[string]string{"api.test.internal": "127.0.100.1", "web": "127.0.100.2", "w1": "127.0.100.3", "w2": "127.0.100.4"}
	if !reflect.DeepEqual(dns, want) {
		t.Fatalf("each name gets its own address, address ranges stay out of DNS: %v", dns)
	}
	if !reflect.DeepEqual(ops.added, []string{"127.0.100.1", "127.0.100.2", "127.0.100.3", "127.0.100.4", "127.0.100.254"}) {
		t.Fatalf("bound addresses: %v", ops.added)
	}
	fwd := func(dest string, port int) DNATRule {
		return DNATRule{Dest: dest, Port: port, ToIP: fip, ToPort: fport}
	}
	all := []DNATRule{
		fwd("127.0.100.1/32", 80), // localhost:80 is boxd's scene entry, not taken
		fwd("127.0.100.2/32", 3000), fwd("127.0.0.1/32", 3000),
		fwd("172.16.0.0/16", 9090), fwd("127.0.0.1/32", 9090),
		fwd("127.0.100.3/32", 8080), fwd("127.0.0.1/32", 8080),
		fwd("127.0.100.4/32", 8080),
	}
	if got := r.Rules(); !reflect.DeepEqual(got, all) {
		t.Fatalf("external rules:\n got %+v\nwant %+v", got, all)
	}

	// api to box: api:80 → api:18080, nothing else changes
	if _, err := w.Wire("api.test.internal", ModeBox); err != nil {
		t.Fatal(err)
	}
	all[0] = DNATRule{Dest: "127.0.100.1/32", Port: 80, ToIP: "127.0.100.1", ToPort: 18080}
	if got := ops.lastDNAT(); !reflect.DeepEqual(got, all) {
		t.Fatalf("api to box:\n got %+v\nwant %+v", got, all)
	}
	// web to box: port equals targetPort and the name's address is the box itself, so no rule; localhost:3000 goes back to web too
	if _, err := w.Wire("web", ModeBox); err != nil {
		t.Fatal(err)
	}
	all = append(all[:1], all[3:]...)
	if got := ops.lastDNAT(); !reflect.DeepEqual(got, all) {
		t.Fatalf("web to box:\n got %+v\nwant %+v", got, all)
	}
	// address range to box: range:9090 → box IP:9090
	if _, err := w.Wire("172.16.0.0/16", ModeBox); err != nil {
		t.Fatal(err)
	}
	all = append([]DNATRule{all[0], {Dest: "172.16.0.0/16", Port: 9090, ToIP: "10.0.1.23", ToPort: 9090}}, all[3:]...)
	if got := ops.lastDNAT(); !reflect.DeepEqual(got, all) {
		t.Fatalf("address range to box:\n got %+v\nwant %+v", got, all)
	}
	// two names on the same port with different targetPorts switch separately
	if _, err := w.Wire("w1", ModeBox); err != nil {
		t.Fatal(err)
	}
	table := w.Table()
	modes := map[string]ServiceMode{}
	for _, s := range table.Services {
		modes[s.Name] = s.Mode
	}
	if modes["w1"] != ModeBox || modes["w2"] != ModeExternal {
		t.Fatalf("same port, different targetPort must not switch together: %v", modes)
	}
	last := ops.lastDNAT()
	if !reflect.DeepEqual(last[2], DNATRule{Dest: "127.0.100.3/32", Port: 8080, ToIP: "127.0.100.3", ToPort: 18081}) {
		t.Fatalf("w1 → 18081: %+v", last)
	}
	for _, rule := range last {
		if rule.Dest == "127.0.0.1/32" && rule.Port == 80 {
			t.Fatal("localhost:80 must not be redirected")
		}
	}
	// the table shows targetPort and the name's address
	if table.Services[0].TargetPort != 18080 || table.Services[0].Address != "127.0.100.1" || table.Services[2].Address != "" {
		t.Fatalf("table: %+v", table.Services)
	}
}

// When the rules cannot be applied (iptables fails) the mode stays, and the error is ErrApplyRoutes (the server answers 500).
func TestWireKeepsModeWhenRulesFail(t *testing.T) {
	w, _, ops := startedWiring(t, []ServiceSpec{{Name: "api", Port: 3000}}, "https://dev.example.com")
	ops.failDNAT = errors.New("iptables-restore: exit status 1")
	if _, err := w.Wire("api", ModeBox); !errors.Is(err, ErrApplyRoutes) {
		t.Fatalf("want ErrApplyRoutes, got %v", err)
	}
	if w.Table().Services[0].Mode != ModeExternal {
		t.Fatal("the mode must not change when the rules cannot be applied")
	}
	if _, err := w.Add(ServiceSpec{Name: "worker", Port: 8081}); !errors.Is(err, ErrApplyRoutes) {
		t.Fatalf("add: want ErrApplyRoutes, got %v", err)
	}
	if len(w.Table().Services) != 1 || w.DNS()["worker"] != "" {
		t.Fatalf("a service that failed to be added must not stay: %+v", w.Table().Services)
	}
	if len(ops.del) != 1 || ops.del[0] != ops.added[len(ops.added)-1] {
		t.Fatalf("the address of a failed add must be removed: added=%v del=%v", ops.added, ops.del)
	}
}

// Shared forwarder: requests to it go to externalBaseUrl (path appended to the base path, Host replaced with the target's).
// Switching modes only changes rules and leaves the forwarder running: open connections keep working.
func TestWiringExternalForwarder(t *testing.T) {
	ext := httptest.NewServer(echoHandler("external"))
	defer ext.Close()
	w, _, _ := startedWiring(t, []ServiceSpec{{Name: "api", Port: 3000}}, ext.URL+"/base")
	fwd := "http://" + w.ForwarderAddr()
	m := getJSON(t, fwd+"/shop/api/items?x=1", "api:3000")
	if m["upstream"] != "external" || m["path"] != "/base/shop/api/items" || m["query"] != "x=1" {
		t.Errorf("forwarded wrong: %v", m)
	}
	if m["host"] != strings.TrimPrefix(ext.URL, "http://") {
		t.Errorf("Host should be rewritten to external host, got %v", m["host"])
	}
	if m["proto"] != "https" || m["fhost"] != "api:3000" {
		t.Errorf("X-Forwarded-* wrong: %v", m)
	}

	// open a keep-alive connection; after switching to box the same connection still works
	c, err := net.Dial("tcp", w.ForwarderAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	br := bufio.NewReader(c)
	get := func(path string) string {
		fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: api:3000\r\n\r\n", path)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("keep-alive %s: %v", path, err)
		}
		defer resp.Body.Close()
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return fmt.Sprint(body["path"])
	}
	if p := get("/one"); p != "/base/one" {
		t.Fatalf("first: %s", p)
	}
	if _, err := w.Wire("api", ModeBox); err != nil {
		t.Fatal(err)
	}
	if p := get("/two"); p != "/base/two" {
		t.Fatalf("an open connection must keep working after a mode switch: %s", p)
	}
	if _, err := w.Wire("api", ModeExternal); err != nil {
		t.Fatalf("wire external again: %v", err)
	}
	if _, err := w.Wire("api", ModeExternal); err != nil {
		t.Fatalf("same mode twice must be a no-op: %v", err)
	}
}

func TestEntryTarget(t *testing.T) {
	w, _ := NewWiring(nil, "")
	if _, _, err := w.EntryTarget(); err == nil {
		t.Error("no services must error")
	}
	w, _ = NewWiring([]ServiceSpec{{Name: "api", Port: 80, TargetPort: 18080}, {Name: "worker", Port: 8081}}, "https://dev.example.com/x")
	u, mode, err := w.EntryTarget()
	if err != nil || mode != ModeExternal || u.String() != "https://dev.example.com/x" {
		t.Errorf("external entry: %v %s %v", u, mode, err)
	}
	if _, err := w.Wire("api", ModeBox); err != nil {
		t.Fatal(err)
	}
	u, mode, _ = w.EntryTarget()
	if mode != ModeBox || u.String() != "http://127.0.0.1:18080" {
		t.Errorf("box entry must be the targetPort: %v %s", u, mode)
	}
	// even if validation is bypassed, a targetPort that is boxd's own port is not forwarded: it would loop back into the scene entry
	loop := &Wiring{byName: map[string]*wiredService{}, services: []*wiredService{{name: "api", port: 80, target: 80, mode: ModeBox}}}
	if _, _, err := loop.EntryTarget(); err == nil || !strings.Contains(err.Error(), "targetPort") {
		t.Fatalf("entry on boxd's own port must be refused: %v", err)
	}
}

// Forwarding always replaces Host with the upstream's own address and puts the original scene host in X-Forwarded-Host.
// This is for the host allowlists of Vite/Next/webpack-dev-server: sending <id>.box.… as is gets a 403 from them,
// and the scene URL turns into a 502 (Vite preview does this).
func TestProxyHostHandling(t *testing.T) {
	up := httptest.NewServer(echoHandler("up"))
	defer up.Close()
	target, _ := ParseExternalBaseURL(up.URL)
	upHost := strings.TrimPrefix(up.URL, "http://")
	for _, mode := range []ServiceMode{ModeBox, ModeExternal} {
		srv := httptest.NewServer(NewProxy(target))
		m := getJSON(t, srv.URL+"/p", "abc.box.example.com")
		srv.Close()
		if m["host"] != upHost {
			t.Errorf("%s: host=%v want %s (send the upstream's own host so the dev server's allowlist lets it through)", mode, m["host"], upHost)
		}
		if m["fhost"] != "abc.box.example.com" || m["proto"] != "https" || m["ffor"] == "" {
			t.Errorf("%s: forwarded headers %v", mode, m)
		}
	}
	// a dead upstream answers 502 JSON
	dead, _ := ParseExternalBaseURL("http://127.0.0.1:1")
	srv := httptest.NewServer(NewProxy(dead))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("dead upstream: HTTP %d", resp.StatusCode)
	}
}

// SSE through the scene URL: a proxy that reads the whole body before checking for HTML holds text/event-stream until the stream ends
// (first byte after 14.5 s, long-lived connections never get a first event). The upstream sends one event and stays open; it must arrive through the scene proxy right away.
func TestSceneStreamsServerSentEvents(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
		fmt.Fprint(w, "data: last\n\n")
	}))
	defer upstream.Close()
	defer close(release)
	scene := httptest.NewServer(env.box.SceneHandler())
	defer scene.Close()
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest([]ServiceSpec{{Name: "web", Port: freePort(t)}}, upstream.URL), http.StatusOK)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, scene.URL+"/stream", nil)
	req.Header.Set("Accept", "text/event-stream")
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE through the scene: %v (the proxy held the stream back)", err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type %q", ct)
	}
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || line != "data: first\n" {
		t.Fatalf("first event: %q %v", line, err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("first event took %v; it should arrive while the stream is still open", d)
	}
}

// A service name written as a private address range: only private ranges are accepted, it stays out of DNS, and rules send the box's connections to that range into the box's targetPort.
func TestServiceAddrRange(t *testing.T) {
	for _, name := range []string{"8.8.8.0/24", "1.2.3.4", "172.16.0.0/11", "10.0.0.0/33", "fd00::/8", "172.16.0.0/"} {
		if err := ValidateServices([]ServiceSpec{{Name: name, Port: 9090}}); err == nil {
			t.Errorf("%q should be refused", name)
		}
	}
	for _, name := range []string{"172.16.0.0/16", "10.0.0.0/8", "192.168.1.0/24", "10.1.2.3", "100.64.0.0/10"} {
		if err := ValidateServices([]ServiceSpec{{Name: name, Port: 9090}}); err != nil {
			t.Errorf("%q should be accepted: %v", name, err)
		}
	}
	w, r, _ := startedWiring(t, []ServiceSpec{{Name: "api", Port: 3000}, {Name: "172.16.0.0/16", Port: 9090, TargetPort: 19090}}, "")
	if dns := w.DNS(); len(dns) != 1 || dns["api"] == "" {
		t.Fatalf("address ranges must not be in DNS: %v", dns)
	}
	want := []DNATRule{{Dest: "172.16.0.0/16", Port: 9090, ToIP: "10.0.1.23", ToPort: 19090}}
	if got := r.Rules(); !reflect.DeepEqual(got, want) {
		t.Fatalf("rules: %+v", got)
	}
	if len(w.Table().Services) != 2 {
		t.Fatalf("the wiring table must list both: %+v", w.Table().Services)
	}
	if _, err := w.Wire("172.16.0.0/16", ModeBox); err != nil {
		t.Fatalf("address ranges must be wireable too: %v", err)
	}
}

// Names on the same targetPort (a hostname and an address range both pointing at the same process in the box) switch together.
func TestServiceNamesSharingATargetPort(t *testing.T) {
	specs := []ServiceSpec{{Name: "worker-dev.corp.internal", Port: 8000}, {Name: "172.16.0.0/16", Port: 8000}}
	if err := ValidateServices(specs); err != nil {
		t.Fatalf("the same port under different names should be allowed: %v", err)
	}
	w, _, _ := startedWiring(t, specs, "https://dev.example.com")
	table, err := w.Wire("172.16.0.0/16", ModeBox)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range table.Services {
		if s.Mode != ModeBox {
			t.Fatalf("names on the same targetPort must switch together: %+v", table.Services)
		}
	}
	if _, err := w.Wire("worker-dev.corp.internal", ModeExternal); err != nil {
		t.Fatalf("back to external: %v", err)
	}
	for _, s := range w.Table().Services {
		if s.Mode != ModeExternal {
			t.Fatalf("back to external must switch together: %+v", w.Table().Services)
		}
	}
}

// Adding services to a running box: a new name gets its own address at once and follows the mode of the existing names on its targetPort; redeclaring a name changes its port and targetPort.
func TestWiringAdd(t *testing.T) {
	w, r, _ := startedWiring(t, []ServiceSpec{{Name: "api", Port: 3000}}, "https://dev.example.com")
	if _, err := w.Wire("api", ModeBox); err != nil {
		t.Fatal(err)
	}
	table, err := w.Add(ServiceSpec{Name: "api-alias", Port: 80, TargetPort: 3000})
	if err != nil {
		t.Fatal(err)
	}
	alias := table.Services[1]
	if alias.Mode != ModeBox || alias.Address == "" || alias.TargetPort != 3000 {
		t.Fatalf("a new name on the same targetPort follows box: %+v", alias)
	}
	if w.DNS()["api-alias"] != alias.Address {
		t.Fatalf("the new name must be in DNS: %v", w.DNS())
	}
	if !reflect.DeepEqual(r.Rules(), []DNATRule{{Dest: alias.Address + "/32", Port: 80, ToIP: alias.Address, ToPort: 3000}}) {
		t.Fatalf("rules: %+v", r.Rules())
	}
	table, err = w.Add(ServiceSpec{Name: "worker", Port: 8081})
	if err != nil || table.Services[2].Mode != ModeExternal {
		t.Fatalf("a new name in its own group starts as external because of externalBaseUrl: %+v %v", table.Services, err)
	}
	table, err = w.Add(ServiceSpec{Name: "worker", Port: 8081, TargetPort: 18081})
	if err != nil || len(table.Services) != 3 || table.Services[2].TargetPort != 18081 {
		t.Fatalf("redeclaring a name only changes port/targetPort: %+v %v", table.Services, err)
	}
	if _, err := w.Add(ServiceSpec{Name: "bad", Port: 80}); err == nil || !strings.Contains(err.Error(), "add targetPort") {
		t.Fatalf("adding a declaration must refuse 80 too: %v", err)
	}
}

// A page loaded from the scene URL that calls the environment's API directly is cross-origin and CORS blocks it. Declared paths are forwarded by the box,
// which is same-origin for the browser and needs no allowlist change.
func TestScenePathsGoToExternal(t *testing.T) {
	ext, _ := url.Parse("https://dev.example.com")
	w := &Wiring{external: ext, byName: map[string]*wiredService{}}
	got, err := w.SetScenePaths([]string{"/shop/api", "/accounts/api", "/shop/api", " "})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "/accounts/api,/shop/api" {
		t.Fatalf("must dedupe, trim blanks and sort: %v", got)
	}
	for _, p := range []string{"/shop/api", "/shop/api/items", "/accounts/api/dev/login"} {
		if w.ScenePathTarget(p) == nil {
			t.Fatalf("%s should go external", p)
		}
	}
	for _, p := range []string{"/", "/index.html", "/shop/apix", "/shop"} {
		if w.ScenePathTarget(p) != nil {
			t.Fatalf("%s should not go external (whole path segments are compared, not string prefixes)", p)
		}
	}
}

func TestScenePathsRefuseWhatIsNotOurs(t *testing.T) {
	ext, _ := url.Parse("https://dev.example.com")
	w := &Wiring{external: ext, byName: map[string]*wiredService{}}
	if _, err := w.SetScenePaths([]string{"shop/api"}); err == nil {
		t.Fatal("a path without a leading / must be refused")
	}
	if _, err := w.SetScenePaths([]string{"/_sbx/bridge.js"}); err == nil {
		t.Fatal("/_sbx belongs to the box and must not be forwarded")
	}
	none := &Wiring{byName: map[string]*wiredService{}}
	if _, err := none.SetScenePaths([]string{"/api"}); err == nil {
		t.Fatal("without externalBaseUrl it must say there is nowhere to forward to")
	}
	if none.ScenePathTarget("/api") != nil {
		t.Fatal("without an external URL nothing should be forwarded")
	}
}
