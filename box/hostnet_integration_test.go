package box

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Verifies the full addressing and forwarding setup on a real box (root, dnsmasq, docker, iptables, with
// boxd holding :80 and :9095): local programs, containers on the default bridge and containers on custom
// networks must all reach the right place when connecting to names, environment private addresses and
// address ranges. It runs only on a box and changes this machine's /etc/sbx/hosts, lo addresses and the
// SBX-PRIVATE nat chain (cleaned up afterwards), so run it in a dedicated box with no declared services and
// no environment attached:
//
//	SBX_HOSTNET_IT=1 go test -count=1 -run 'TestHostNet' ./box/
func requireHostNet(t *testing.T) {
	t.Helper()
	if os.Getenv("SBX_HOSTNET_IT") != "1" {
		t.Skip("runs only on a real box: SBX_HOSTNET_IT=1")
	}
}

type itNet struct {
	router *Router
	wiring *Wiring
	priv   *PrivateNet
	dns    *DNS
}

// startITNet applies wiring, environment addresses and DNS to this machine in Box.Claim order, and tears them down after the test.
func startITNet(t *testing.T, specs []ServiceSpec, external string, eps []PrivateEndpoint, dial PrivateTunnel) *itNet {
	t.Helper()
	n := &itNet{router: NewRouter(HostNetOps()), priv: NewPrivateNet(dial, ""), dns: NewDNS("/etc/sbx/hosts", ReloadDnsmasq)}
	w, err := NewWiring(specs, external)
	if err != nil {
		t.Fatal(err)
	}
	n.wiring = w
	t.Cleanup(func() {
		w.Stop()
		n.priv.Stop()
		n.router.Reset()
		_ = n.dns.Clear()
	})
	if err := w.Start(n.router, itBoxIP(t)); err != nil {
		t.Fatal(err)
	}
	hosts, err := n.priv.Start(eps, n.router)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.dns.SetServices(w.DNS()); err != nil {
		t.Fatal(err)
	}
	if err := n.dns.SetPrivate(hosts); err != nil {
		t.Fatal(err)
	}
	for name, ip := range n.dns.Entries() {
		itWaitResolve(t, name, ip)
	}
	return n
}

func itBoxIP(t *testing.T) string {
	t.Helper()
	probe, err := net.Dial("udp", "10.255.255.255:9")
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	return probe.LocalAddr().(*net.UDPAddr).IP.String()
}

// itWaitResolve waits for dnsmasq to reload hosts (SIGHUP is asynchronous).
func itWaitResolve(t *testing.T, name, want string) {
	t.Helper()
	var got []string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		got, _ = net.DefaultResolver.LookupHost(context.Background(), name)
		if len(got) == 1 && got[0] == want {
			return
		}
	}
	t.Fatalf("%s resolves to %v, want %s", name, got, want)
}

// itServe starts an HTTP server standing in for a tenant program; it answers "<text> <path>".
func itServe(t *testing.T, addr, text string) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("tenant listen %s: %v", addr, err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s %s", text, r.URL.Path)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

func itHTTP(t *testing.T, url string) string {
	t.Helper()
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := c.Get(url)
	if err != nil {
		t.Fatalf("GET %s from the box: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

func itTCP(t *testing.T, addr, msg string) string {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s from the box: %v", addr, err)
	}
	defer c.Close()
	_, _ = c.Write([]byte(msg))
	_ = c.(*net.TCPConn).CloseWrite()
	return readAllWithin(t, c)
}

const itImage = "alpine:3.20"

// itNetwork creates a custom docker network (the kind compose creates) and removes it after the test.
func itNetwork(t *testing.T) string {
	t.Helper()
	const name = "sbx-it"
	_ = exec.Command("docker", "network", "rm", name).Run()
	if out, err := exec.Command("docker", "network", "create", name).CombinedOutput(); err != nil {
		t.Fatalf("docker network create: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", name).Run() })
	return name
}

// itContainer runs a one-off container on network and returns its output.
func itContainer(t *testing.T, network, script string) string {
	t.Helper()
	out, err := exec.Command("docker", "run", "--rm", "--network", network, itImage, "sh", "-c", script).CombinedOutput()
	if err != nil {
		t.Fatalf("container on %s: %v\n%s", network, err, out)
	}
	return string(out)
}

func itNetworks(t *testing.T) []string { return []string{"bridge", itNetwork(t)} }

func mustContain(t *testing.T, where, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Fatalf("%s: want %q in:\n%s", where, w, got)
		}
	}
}

// No rule may hijack boxd's own :80: 127.0.0.1:80 from the host is still boxd's scene entry.
func itSceneStillBoxd(t *testing.T) {
	t.Helper()
	body := itHTTP(t, "http://127.0.0.1:80/")
	if strings.Contains(body, "tenant") || strings.Contains(body, "external") {
		t.Fatalf("127.0.0.1:80 must stay boxd's scene entry, got %q", body)
	}
}

// A name declared on port 80 with the program on 18080: name:80 from the host, the default bridge and a custom network all reach 18080; boxd's :80 is unaffected.
func TestHostNetPort80ToTargetPort(t *testing.T) {
	requireHostNet(t)
	itServe(t, ":18080", "tenant-18080")
	startITNet(t, []ServiceSpec{{Name: "api.it.internal", Port: 80, TargetPort: 18080}}, "", nil, nil)
	mustContain(t, "host", itHTTP(t, "http://api.it.internal/from-host"), "tenant-18080 /from-host")
	for _, network := range itNetworks(t) {
		mustContain(t, network, itContainer(t, network, "wget -qO- http://api.it.internal/from-container"), "tenant-18080 /from-container")
	}
	itSceneStillBoxd(t)
}

// External mode with the service on port 80: name:80 from the host and containers reaches externalBaseUrl;
// boxd holds neither 80 nor 18080. The tenant program starts on 18080 first, and once wired to box the same
// name reaches it. In external mode localhost:<port> also reaches the external URL.
func TestHostNetExternalOnPort80(t *testing.T) {
	requireHostNet(t)
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "external %s host=%s", r.URL.Path, r.Host)
	}))
	defer ext.Close()
	itServe(t, ":18080", "tenant-18080")
	n := startITNet(t, []ServiceSpec{{Name: "api.it.internal", Port: 80, TargetPort: 18080}, {Name: "web.it.internal", Port: 13000}}, ext.URL, nil, nil)
	mustContain(t, "host", itHTTP(t, "http://api.it.internal/x"), "external /x")
	mustContain(t, "host localhost", itHTTP(t, "http://127.0.0.1:13000/lh"), "external /lh")
	for _, network := range itNetworks(t) {
		mustContain(t, network, itContainer(t, network, "wget -qO- http://api.it.internal/c; echo; wget -qO- http://web.it.internal:13000/w"), "external /c", "external /w")
	}
	itSceneStillBoxd(t)

	if _, err := n.wiring.Wire("api.it.internal", ModeBox); err != nil {
		t.Fatal(err)
	}
	mustContain(t, "host after wire box", itHTTP(t, "http://api.it.internal/y"), "tenant-18080 /y")
	mustContain(t, "container after wire box", itContainer(t, "bridge", "wget -qO- http://api.it.internal/z"), "tenant-18080 /z")
	// web switched to box with the tenant's own program on 13000: localhost:13000 goes back to it
	itServe(t, ":13000", "tenant-13000")
	if _, err := n.wiring.Wire("web.it.internal", ModeBox); err != nil {
		t.Fatal(err)
	}
	mustContain(t, "localhost after wire box", itHTTP(t, "http://127.0.0.1:13000/mine"), "tenant-13000 /mine")
	mustContain(t, "name after wire box", itHTTP(t, "http://web.it.internal:13000/mine"), "tenant-13000 /mine")
}

// An environment private address on port 80 (a team's internal ALB): boxd's tunnel entry listens on a random
// port and :80 stays boxd's own; host:80, host:5432 and IP:6379 from the host and containers all go through
// the tunnel. A tenant program can still listen on 0.0.0.0:5432 (its own test database): name:5432 still
// goes to the environment, while localhost:5432 and the docker gateway's :5432 belong to the tenant.
func TestHostNetEnvironmentAddresses(t *testing.T) {
	requireHostNet(t)
	echo := startEchoServer(t)
	dial := func(ctx context.Context, host string, port int) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", echo)
	}
	eps := []PrivateEndpoint{{"alb.it.internal", 80}, {"db.it.internal", 5432}, {"10.123.45.67", 6379}}
	n := startITNet(t, nil, "", eps, dial)
	for _, st := range n.priv.Status() {
		if st.LocalPort == st.Port {
			t.Fatalf("tunnel entry must not listen on the real port: %+v", st)
		}
	}
	// A tenant program on the same port as an environment address: if boxd listened on 198.18.0.x:5432 this would fail with address already in use
	tenant, err := net.Listen("tcp", ":5432")
	if err != nil {
		t.Fatalf("a tenant process must be able to bind the port of an environment address: %v", err)
	}
	defer tenant.Close()
	go func() {
		for {
			c, err := tenant.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("tenant-5432"))
			_ = c.Close()
		}
	}()
	for _, addr := range []string{"alb.it.internal:80", "db.it.internal:5432", "10.123.45.67:6379"} {
		if got := itTCP(t, addr, "host "+addr); got != "host "+addr {
			t.Fatalf("host → %s: %q", addr, got)
		}
	}
	if got := itTCP(t, "127.0.0.1:5432", ""); got != "tenant-5432" {
		t.Fatalf("localhost:5432 must be the tenant's own process: %q", got)
	}
	script := "printf alb | nc -w 3 alb.it.internal 80; echo; printf db | nc -w 3 db.it.internal 5432; echo; printf ip | nc -w 3 10.123.45.67 6379; echo; nc -w 3 172.17.0.1 5432 </dev/null; echo"
	for _, network := range itNetworks(t) {
		out := itContainer(t, network, script)
		mustContain(t, network, out, "alb\n", "db\n", "ip\n")
		if network == "bridge" {
			mustContain(t, network, out, "tenant-5432")
		}
	}
	itSceneStillBoxd(t)
}

// Two names both on :8080, with their programs on 18081 and 18082.
func TestHostNetTwoNamesOnOnePort(t *testing.T) {
	requireHostNet(t)
	itServe(t, ":18081", "tenant-18081")
	itServe(t, ":18082", "tenant-18082")
	startITNet(t, []ServiceSpec{{Name: "w1.it.internal", Port: 8080, TargetPort: 18081}, {Name: "w2.it.internal", Port: 8080, TargetPort: 18082}}, "", nil, nil)
	mustContain(t, "host w1", itHTTP(t, "http://w1.it.internal:8080/a"), "tenant-18081 /a")
	mustContain(t, "host w2", itHTTP(t, "http://w2.it.internal:8080/b"), "tenant-18082 /b")
	for _, network := range itNetworks(t) {
		mustContain(t, network, itContainer(t, network, "wget -qO- http://w1.it.internal:8080/c; echo; wget -qO- http://w2.it.internal:8080/d"), "tenant-18081 /c", "tenant-18082 /d")
	}
}

// The service program is itself a container (docker run -p): name:80 -> targetPort 18090 published by
// docker; a name whose port equals its targetPort (18091) skips our rules and is left to docker's own DNAT.
func TestHostNetDockerPublishedTarget(t *testing.T) {
	requireHostNet(t)
	for _, c := range []struct{ name, port string }{{"sbx-it-web", "18090"}, {"sbx-it-web2", "18091"}} {
		_ = exec.Command("docker", "rm", "-f", c.name).Run()
		out, err := exec.Command("docker", "run", "-d", "--name", c.name, "-p", c.port+":80", "nginx:alpine", "sh", "-c",
			"echo docker-"+c.port+" > /usr/share/nginx/html/index.html && exec nginx -g 'daemon off;'").CombinedOutput()
		if err != nil {
			t.Fatalf("docker run %s: %v %s", c.name, err, out)
		}
		name := c.name
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	}
	startITNet(t, []ServiceSpec{{Name: "web.it.internal", Port: 80, TargetPort: 18090}, {Name: "web2.it.internal", Port: 18091}}, "", nil, nil)
	var body string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if body = itHTTPMaybe("http://web.it.internal/"); strings.Contains(body, "docker-18090") {
			break
		}
	}
	mustContain(t, "host → docker -p target", body, "docker-18090")
	mustContain(t, "host → docker -p same port", itHTTP(t, "http://web2.it.internal:18091/"), "docker-18091")
	for _, network := range itNetworks(t) {
		mustContain(t, network, itContainer(t, network, "wget -qO- http://web.it.internal/; wget -qO- http://web2.it.internal:18091/"), "docker-18090", "docker-18091")
	}
}

func itHTTPMaybe(url string) string {
	c := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := c.Get(url)
	if err != nil {
		return err.Error()
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// Switching modes only swaps rules: open connections keep going to the original side (conntrack remembers them), new ones go to the new side.
func TestHostNetSwitchKeepsOpenConnections(t *testing.T) {
	requireHostNet(t)
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "external %s", r.URL.Path)
	}))
	defer ext.Close()
	itServe(t, ":18080", "tenant-18080")
	n := startITNet(t, []ServiceSpec{{Name: "api.it.internal", Port: 80, TargetPort: 18080}}, ext.URL, nil, nil)

	conn, err := net.DialTimeout("tcp", "api.it.internal:80", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	br := bufio.NewReader(conn)
	get := func(path string) string {
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: api.it.internal\r\n\r\n", path)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("keep-alive %s: %v", path, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}
	mustContain(t, "open connection before the switch", get("/before"), "external /before")
	if _, err := n.wiring.Wire("api.it.internal", ModeBox); err != nil {
		t.Fatal(err)
	}
	mustContain(t, "new connection after the switch", itHTTP(t, "http://api.it.internal/new"), "tenant-18080 /new")
	mustContain(t, "open connection after the switch", get("/after"), "external /after")
}

// A service name given as an address range: that port on any address in the range, from the host or containers, lands on the box's targetPort.
func TestHostNetAddrRangeIntegration(t *testing.T) {
	requireHostNet(t)
	for _, port := range []string{"19090", "29090"} {
		ln, err := net.Listen("tcp", ":"+port)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
			}
		}()
	}
	startITNet(t, []ServiceSpec{{Name: "172.16.0.0/16", Port: 19090}, {Name: "192.168.77.0/24", Port: 9090, TargetPort: 29090}}, "", nil, nil)
	if got := itTCP(t, "172.16.7.7:19090", "from-host"); got != "from-host" {
		t.Fatalf("host → range: %q", got)
	}
	if got := itTCP(t, "192.168.77.5:9090", "remapped"); got != "remapped" {
		t.Fatalf("host → range with targetPort: %q", got)
	}
	out := itContainer(t, "bridge", "printf from-container | nc -w 3 172.16.31.200 19090; echo; printf remap-container | nc -w 3 192.168.77.9 9090")
	mustContain(t, "container → range", out, "from-container", "remap-container")
}

// iptables-restore accepts the input we generate and replaces the whole chain (rather than appending rule by rule).
func TestHostNetRestoreReplacesChain(t *testing.T) {
	requireHostNet(t)
	ops := HostNetOps()
	t.Cleanup(func() { _ = ops.SetDNAT(nil) })
	if err := ops.SetDNAT([]DNATRule{{Dest: "198.18.200.1/32", Port: 1, ToIP: "198.18.200.1", ToPort: 2}, {Dest: "198.18.200.2/32", Port: 3, ToIP: "198.18.200.2", ToPort: 4}}); err != nil {
		t.Fatal(err)
	}
	if err := ops.SetDNAT([]DNATRule{{Dest: "198.18.200.3/32", Port: 5, ToIP: "198.18.200.3", ToPort: 6}}); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("iptables", "-w", "-t", "nat", "-S", natChain).CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if strings.Count(string(out), "-j DNAT") != 1 || !strings.Contains(string(out), "198.18.200.3") {
		t.Fatalf("chain must hold exactly the last rule set:\n%s", out)
	}
	for _, hook := range []string{"OUTPUT", "PREROUTING"} {
		out, _ := exec.Command("iptables", "-w", "-t", "nat", "-S", hook).CombinedOutput()
		if strings.Count(string(out), "-j "+natChain) != 1 {
			t.Fatalf("%s must jump to %s exactly once:\n%s", hook, natChain, out)
		}
	}
	if err := ops.SetDNAT([]DNATRule{{Dest: "not-an-address", Port: 5, ToIP: "198.18.200.3", ToPort: 6}}); err == nil {
		t.Fatal("a bad rule set must fail")
	}
	out, _ = exec.Command("iptables", "-w", "-t", "nat", "-S", natChain).CombinedOutput()
	if !strings.Contains(string(out), "198.18.200.3") {
		t.Fatalf("a failed restore must leave the previous rules in place:\n%s", out)
	}
}

// Box B has a link {api.link.internal:80, fromBox: A, fromPort: 18180}. On B it is just a private address
// (the tunnel entry listens on a random port). The tunnel here plays control: it calls A's real
// GET /link?port=18180 (with A's box token), and A connects to its own 127.0.0.1:18180. api.link.internal:80
// from the host, the default bridge and a custom network all reach A's program; boxd's own :80 is unaffected.
func TestHostNetLinkOnPort80(t *testing.T) {
	requireHostNet(t)
	itServe(t, "127.0.0.1:18180", "box-a")
	a := newTestBox(t)
	aAPI := newAPI(t, a)
	aAPI.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	dial := func(ctx context.Context, host string, port int) (net.Conn, error) {
		if host != "api.link.internal" || port != 80 {
			return nil, fmt.Errorf("unexpected tunnel %s:%d", host, port)
		}
		h := http.Header{}
		h.Set("Authorization", "Bearer "+testBoxToken)
		ws, resp, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(aAPI.url, "http")+"/link?port=18180", h)
		if err != nil {
			if resp != nil {
				resp.Body.Close()
				return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
			}
			return nil, err
		}
		return newWSConn(ws), nil
	}
	startITNet(t, nil, "", []PrivateEndpoint{{"api.link.internal", 80}}, dial)
	mustContain(t, "host", itHTTP(t, "http://api.link.internal/from-host"), "box-a /from-host")
	for _, network := range itNetworks(t) {
		mustContain(t, network, itContainer(t, network, "wget -qO- http://api.link.internal/from-container"), "box-a /from-container")
	}
	waitServedLinks(t, a.box, 0)
	itSceneStillBoxd(t)
	a.box.Shutdown("end")
}
