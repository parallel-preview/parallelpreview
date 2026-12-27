package edge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// The source IP is only the rightmost X-Forwarded-For entry (the one the ALB appends); entries the client sent to its left
// are ignored. With several X-Forwarded-For lines the last one counts; only without X-Forwarded-For is the TCP peer used; if
// the last entry is not an address, the IP is unknown.
func TestClientIPTakesTheRightmostForwardedFor(t *testing.T) {
	cases := []struct {
		name   string
		xff    []string
		remote string
		want   string // empty: unknown
	}{
		{"ALB only", []string{"198.51.100.9"}, "10.0.1.5:43210", "198.51.100.9"},
		{"forged left, ALB right", []string{"203.0.113.4, 198.51.100.9"}, "10.0.1.5:43210", "198.51.100.9"},
		{"forged list without spaces", []string{"203.0.113.4,10.0.0.1,198.51.100.9"}, "10.0.1.5:43210", "198.51.100.9"},
		{"two header lines", []string{"203.0.113.4", "198.51.100.9"}, "10.0.1.5:43210", "198.51.100.9"},
		{"IPv4-mapped IPv6", []string{"::ffff:198.51.100.9"}, "10.0.1.5:43210", "198.51.100.9"},
		{"IPv6", []string{"2001:db8::1"}, "10.0.1.5:43210", "2001:db8::1"},
		{"no X-Forwarded-For", nil, "192.0.2.7:5555", "192.0.2.7"},
		{"no X-Forwarded-For, IPv6 peer", nil, "[2001:db8::7]:5555", "2001:db8::7"},
		{"trailing comma", []string{"203.0.113.4,"}, "10.0.1.5:43210", ""},
		{"empty header", []string{""}, "10.0.1.5:43210", ""},
		{"port on the last one", []string{"198.51.100.9:443"}, "10.0.1.5:43210", ""},
		{"garbage", []string{"203.0.113.4, not-an-ip"}, "10.0.1.5:43210", ""},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "http://x/", nil)
		r.RemoteAddr = c.remote
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		ip, ok := clientIP(r)
		switch {
		case c.want == "" && ok:
			t.Errorf("%s: want unknown, got %s", c.name, ip)
		case c.want != "" && (!ok || ip != netip.MustParseAddr(c.want)):
			t.Errorf("%s: got %s %v want %s", c.name, ip, ok, c.want)
		}
	}
}

func TestIPAllowedMatchesPrefixes(t *testing.T) {
	list := []string{"203.0.113.4/32", "198.51.100.0/24", "2001:db8::/32"}
	for ip, want := range map[string]bool{
		"203.0.113.4": true, "203.0.113.5": false, "198.51.100.200": true, "198.51.101.1": false,
		"2001:db8:1::5": true, "2001:db9::1": false, "10.0.0.1": false,
	} {
		if got := ipAllowed(netip.MustParseAddr(ip), list); got != want {
			t.Errorf("%s: got %v want %v", ip, got, want)
		}
	}
	// An entry that doesn't parse lets nobody in, and doesn't turn the list into no restriction
	if ipAllowed(netip.MustParseAddr("203.0.113.4"), []string{"garbage"}) {
		t.Fatal("an unreadable entry must not let anyone in")
	}
}

// allowEdge starts an edge with three boxes all forwarding to a fake box: limited's account has a list, open's has none,
// and frozen is a frozen box with a list.
func allowEdge(t *testing.T, w Waker) (string, *testLog, *countingUpstream) {
	t.Helper()
	up := newCountingUpstream(t)
	ip, port, _ := strings.Cut(up.hostPort, ":")
	allowed := []string{"203.0.113.0/24", "2001:db8::/32"}
	targets := map[string]boxes.EdgeTarget{
		"limitedbox01": {BoxID: "limitedbox01", Status: boxes.StatusReady, PrivateIP: ip, SceneKey: sceneKey, AllowedIPs: allowed},
		"openbox00001": {BoxID: "openbox00001", Status: boxes.StatusReady, PrivateIP: ip, SceneKey: sceneKey},
		frozenID:       {BoxID: frozenID, Status: boxes.StatusFrozen, PrivateIP: ip, SceneKey: sceneKey, AllowedIPs: allowed},
	}
	e := New(&fakeResolver{targets: targets}, "box.test", atoiOr(port), true)
	e.now = (&clock{t: time.Unix(1_700_000_000, 0)}).now
	logged := &testLog{}
	e.logf = logged.logf
	if w != nil {
		e.EnableWake(w)
	}
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	return srv.URL, logged, up
}

// countingUpstream is a fake box that counts the requests forwarded to it.
type countingUpstream struct {
	mu       sync.Mutex
	hits     int
	hostPort string
}

func newCountingUpstream(t *testing.T) *countingUpstream {
	t.Helper()
	u := &countingUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.hits++
		u.mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":"box"}`))
	}))
	t.Cleanup(srv.Close)
	u.hostPort = strings.TrimPrefix(srv.URL, "http://")
	return u
}

func (u *countingUpstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits
}

func withXFF(xff string, extra map[string]string) map[string]string {
	h := map[string]string{"X-Forwarded-For": xff}
	for k, v := range extra {
		h[k] = v
	}
	return h
}

// A source IP not on the list: sceneUrl, service URLs, the legacy URL and WebSocket all get 403 and nothing reaches the box;
// the JSON has status ip_not_allowed and the caller's IP. A forged X-Forwarded-For (an on-list address stuffed on the left)
// doesn't get through; on-list IPs (IPv6 and IPv4-mapped included) are forwarded; accounts without a list are unrestricted.
func TestAllowListBlocksOtherSourceIPs(t *testing.T) {
	url, logged, up := allowEdge(t, nil)
	limited := "limitedbox01-" + sceneKey + ".box.test"

	blocked := send(t, url, http.MethodGet, limited, "/", withXFF("198.51.100.9", nil))
	if b := blocked.json(); blocked.code != http.StatusForbidden || b["status"] != "ip_not_allowed" || b["ip"] != "198.51.100.9" ||
		b["error"] != "This account only allows IP addresses on its list to open its box URLs. Your IP address is 198.51.100.9; ask the account owner to add it to the list." {
		t.Fatalf("outside the list: %+v", blocked)
	}
	if !strings.HasPrefix(blocked.header.Get("Content-Type"), "application/json") || blocked.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("403 headers: %v", blocked.header)
	}
	assertSceneHeaders(t, "403", blocked.header)

	for name, h := range map[string]map[string]string{
		"forged allowed address on the left":          withXFF("203.0.113.4, 198.51.100.9", nil),
		"forged allowed address, no spaces":           withXFF("203.0.113.4,203.0.113.5,198.51.100.9", nil),
		"forged IPv6 on the left":                     withXFF("2001:db8::1, 198.51.100.9", nil),
		"unreadable rightmost":                        withXFF("203.0.113.4, nope", nil),
		"port on the rightmost":                       withXFF("203.0.113.4:443", nil),
		"WebSocket upgrade from outside":              withXFF("198.51.100.9", map[string]string{"Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ=="}),
		"POST from outside":                           withXFF("198.51.100.9", map[string]string{"Content-Type": "application/json"}),
		"no X-Forwarded-For (loopback is not listed)": nil,
	} {
		method := http.MethodGet
		if strings.HasPrefix(name, "POST") {
			method = http.MethodPost
		}
		if r := send(t, url, method, limited, "/api", h); r.code != http.StatusForbidden || r.json()["status"] != "ip_not_allowed" {
			t.Errorf("%s: want 403 ip_not_allowed, got %d %s", name, r.code, r.body)
		}
	}
	for _, host := range []string{"limitedbox01-" + sceneKey + "-5173.box.test", "limitedbox01.box.test"} {
		if r := send(t, url, http.MethodGet, host, "/", withXFF("198.51.100.9", nil)); r.code != http.StatusForbidden {
			t.Errorf("%s from outside: want 403, got %d %s", host, r.code, r.body)
		}
	}
	if n := up.count(); n != 0 {
		t.Fatalf("blocked requests must not reach the box, %d did", n)
	}

	// Browser page load: a short HTML page with the caller's IP, without box id, key or Host
	page := send(t, url, http.MethodGet, limited, "/", withXFF("203.0.113.4, 198.51.100.9", navigation))
	if page.code != http.StatusForbidden || !strings.HasPrefix(page.header.Get("Content-Type"), "text/html") {
		t.Fatalf("navigation from outside: %d %v", page.code, page.header)
	}
	for _, want := range []string{"<title>This IP address is not allowed</title>", "only allows IP addresses on its list to open its box URLs", "Your IP address is 198.51.100.9"} {
		if !strings.Contains(page.body, want) {
			t.Fatalf("403 page lacks %q:\n%s", want, page.body)
		}
	}
	for _, leak := range []string{"limitedbox01", sceneKey, "box.test", "203.0.113.4", "src="} {
		if strings.Contains(page.body, leak) {
			t.Fatalf("403 page contains %q:\n%s", leak, page.body)
		}
	}

	// Wrong key: still the same 404 as a missing box, so a 403 never reveals the box exists
	if r := send(t, url, http.MethodGet, "limitedbox01-zzzzzzzzzz.box.test", "/", withXFF("198.51.100.9", nil)); r.code != http.StatusNotFound || r.json()["error"] != "no such box" {
		t.Fatalf("wrong key from outside: %d %s", r.code, r.body)
	}

	// On the list: forwarded as usual
	for name, h := range map[string]map[string]string{
		"listed IPv4":               withXFF("203.0.113.77", nil),
		"forged left, listed right": withXFF("198.51.100.9, 203.0.113.77", nil),
		"listed IPv6":               withXFF("2001:db8:5::9", nil),
		"IPv4-mapped listed":        withXFF("::ffff:203.0.113.77", nil),
		"two header lines":          nil,
	} {
		req, _ := http.NewRequest(http.MethodGet, url+"/", nil)
		req.Host = limited
		if h == nil {
			req.Header.Add("X-Forwarded-For", "198.51.100.9")
			req.Header.Add("X-Forwarded-For", "203.0.113.77")
		}
		for k, v := range h {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: want 200, got %d", name, resp.StatusCode)
		}
	}
	if n := up.count(); n != 5 {
		t.Fatalf("listed requests must reach the box: %d of 5 did", n)
	}

	// Account without a list: anyone can open it
	if r := send(t, url, http.MethodGet, "openbox00001-"+sceneKey+".box.test", "/", withXFF("198.51.100.9", nil)); r.code != http.StatusOK {
		t.Fatalf("account without a list: %d %s", r.code, r.body)
	}

	// Same box and IP: logged at most once an hour
	if got := strings.Count(logged.String(), "[edge] ip not allowed box=limitedbox01 ip=198.51.100.9"); got != 1 {
		t.Fatalf("blocked log lines: %s", logged.String())
	}
}

// A frozen box opened from off the list: 403 and no wake-up (page loads included); only an on-list page load wakes it.
func TestAllowListDoesNotWakeFrozenBoxes(t *testing.T) {
	w := &fakeWaker{}
	url, _, up := allowEdge(t, w)
	for name, h := range map[string]map[string]string{
		"page load from outside":        withXFF("198.51.100.9", navigation),
		"forged page load from outside": withXFF("203.0.113.4, 198.51.100.9", navigation),
		"fetch from outside":            withXFF("198.51.100.9", nil),
	} {
		for _, host := range []string{frozenHost, servicePort} {
			if r := send(t, url, http.MethodGet, host, "/", h); r.code != http.StatusForbidden {
				t.Fatalf("%s %s: want 403, got %d %s", name, host, r.code, r.body)
			}
		}
	}
	if n := w.count(frozenID); n != 0 {
		t.Fatalf("a frozen box opened from outside the list must stay frozen, woke %d times", n)
	}
	assertWakingPage(t, "page load from a listed IP", send(t, url, http.MethodGet, frozenHost, "/", withXFF("203.0.113.4", navigation)))
	if n := w.count(frozenID); n != 1 {
		t.Fatalf("a listed page load wakes the box once, woke %d", n)
	}
	if n := up.count(); n != 0 {
		t.Fatalf("nothing is forwarded to a frozen box: %d", n)
	}
}

// The list expires with the box lookup cache (3 seconds): after adding or removing the list, every edge task follows the
// new one within 3 seconds.
func TestAllowListChangesTakeEffectWhenTheCacheExpires(t *testing.T) {
	res := &mutableResolver{target: boxes.EdgeTarget{BoxID: "limitedbox01", Status: boxes.StatusReady, PrivateIP: "10.0.0.7", SceneKey: sceneKey}}
	now := time.Unix(1_700_000_000, 0)
	e := New(res, "box.test", 80, false)
	e.now = func() time.Time { return now }
	allowedNow := func() bool {
		t.Helper()
		target, err := e.lookup(context.Background(), "limitedbox01")
		if err != nil {
			t.Fatal(err)
		}
		return len(target.AllowedIPs) == 0 || ipAllowed(netip.MustParseAddr("198.51.100.9"), target.AllowedIPs)
	}
	if !allowedNow() {
		t.Fatal("no list: everyone is allowed")
	}
	res.mu.Lock()
	res.target.AllowedIPs = []string{"203.0.113.0/24"}
	res.mu.Unlock()
	now = now.Add(2 * time.Second)
	if !allowedNow() {
		t.Fatal("within the cache TTL the old (empty) list still applies")
	}
	now = now.Add(time.Second + time.Millisecond)
	if allowedNow() {
		t.Fatal("after the cache TTL the new list applies")
	}
	res.mu.Lock()
	res.target.AllowedIPs = nil
	res.mu.Unlock()
	now = now.Add(3*time.Second + time.Millisecond)
	if !allowedNow() {
		t.Fatal("clearing the list lets everyone in again after the cache TTL")
	}
}
