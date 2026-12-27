package box

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"os/exec"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// routes.go — addresses and forwarding rules in the box, one model for everything:
//   Each name (a service the tenant declared, a private host of the environment) gets an address in 198.18.0.0/15 bound on lo, and dnsmasq resolves the name to it.
//   Connections to "address:port" (or a declared address range, or an environment IP) are DNATed by rule to where they belong: targetPort in the box,
//   boxd's shared forwarder (external mode), or the tunnel entry boxd opens for an environment address.
//   Local processes go through nat OUTPUT and containers through nat PREROUTING; both jump into the same SBX-PRIVATE chain.
// The rule set is rewritten whole and applied atomically with one iptables-restore: switching modes and adding services only swap rules. boxd itself listens only on :80 (scene) and :9095 (API),
// every other port is the tenant's, so an environment ALB at host:80, a service declared on 80, and a tenant process on the same port as an environment address never collide.
//
// Why not forward to 127.0.0.1: packets from containers to 127.0.0.1 are dropped as martian (unless route_localnet is on, which opens the box's
// localhost to every container). Non-127 addresses on lo are reachable from both the host and containers (the same way environment IPs and the 169.254.170.2 credentials endpoint work).

const (
	routeFirst = "198.18.0.1"     // the first address given to a name
	routeLast  = "198.19.255.253" // the last one that can be given; the next one is the shared forwarder
	// forwarderIP is the address boxd's shared HTTP forwarder listens on (every external-mode service goes here); the system picks the port.
	forwarderIP = "198.19.255.254"
	natChain    = "SBX-PRIVATE"
)

// ErrApplyRoutes means the rules could not be applied (iptables failed); the caller answers 500, since the tenant's input is not at fault.
var ErrApplyRoutes = errors.New("could not apply the routing rules in the box")

// NetOps are the actions on the machine's network; tests swap in a fake.
type NetOps interface {
	AddAddr(ip string) error
	DelAddr(ip string) error
	// SetDNAT writes rules as one batch into the nat table's SBX-PRIVATE chain (atomically replacing the old ones); empty clears it.
	SetDNAT(rules []DNATRule) error
}

// DNATRule: tcp connections to Port on Dest (a CIDR; a single IP carries /32 too) are sent to ToIP:ToPort instead.
type DNATRule struct {
	Dest   string
	Port   int
	ToIP   string
	ToPort int
}

// Router allocates addresses, binds them, and applies the rules as a whole. Rules are kept in parts (one for services, one for the environment); when any part changes, everything is rewritten.
type Router struct {
	ops   NetOps
	first uint32
	last  uint32
	fwdIP string

	mu      sync.Mutex
	next    uint32
	bound   []string
	parts   map[string][]DNATRule
	applied bool // the chain currently has rules
}

func NewRouter(ops NetOps) *Router { return newRouter(ops, routeFirst, routeLast, forwarderIP) }

func newRouter(ops NetOps, first, last, fwdIP string) *Router {
	f := ipv4Uint(first)
	return &Router{ops: ops, first: f, last: ipv4Uint(last), fwdIP: fwdIP, next: f, parts: map[string][]DNATRule{}}
}

// ForwarderIP is the address the shared forwarder should listen on.
func (r *Router) ForwarderIP() string { return r.fwdIP }

// Alloc allocates the next address and binds it to lo. Addresses are never reused: a box will never use a hundred and thirty thousand names in its lifetime.
func (r *Router) Alloc() (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.next > r.last {
		return "", errors.New("the box ran out of addresses for names")
	}
	ip := uintIPv4(r.next)
	if err := r.ops.AddAddr(ip); err != nil {
		return "", fmt.Errorf("bind %s on lo: %w", ip, err)
	}
	r.next++
	r.bound = append(r.bound, ip)
	return ip, nil
}

// Bind binds a fixed address (the shared forwarder's) to lo; does nothing if it is already bound.
func (r *Router) Bind(ip string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, b := range r.bound {
		if b == ip {
			return nil
		}
	}
	if err := r.ops.AddAddr(ip); err != nil {
		return fmt.Errorf("bind %s on lo: %w", ip, err)
	}
	r.bound = append(r.bound, ip)
	return nil
}

// Release removes an address that was allocated but not used (when adding a service fails).
func (r *Router) Release(ip string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, b := range r.bound {
		if b == ip {
			if err := r.ops.DelAddr(ip); err != nil {
				log.Printf("[boxd] del addr %s: %v", ip, err)
			}
			r.bound = append(r.bound[:i], r.bound[i+1:]...)
			return
		}
	}
}

// Set replaces the part's rules and reapplies the whole set; if that fails it keeps the previous state and returns ErrApplyRoutes (the chain keeps the old set).
func (r *Router) Set(part string, rules []DNATRule) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := make(map[string][]DNATRule, len(r.parts)+1)
	for k, v := range r.parts {
		next[k] = v
	}
	if len(rules) == 0 {
		delete(next, part)
	} else {
		next[part] = append([]DNATRule(nil), rules...)
	}
	all := flattenRules(next)
	if len(all) == 0 && !r.applied {
		r.parts = next
		return nil
	}
	if r.applied && reflect.DeepEqual(all, flattenRules(r.parts)) {
		r.parts = next
		return nil
	}
	if err := r.ops.SetDNAT(all); err != nil {
		return fmt.Errorf("%w: %v", ErrApplyRoutes, err)
	}
	r.parts, r.applied = next, len(all) > 0
	return nil
}

// Rules is every rule currently applied (for tests and debugging).
func (r *Router) Rules() []DNATRule {
	r.mu.Lock()
	defer r.mu.Unlock()
	return flattenRules(r.parts)
}

// Reset clears every rule, removes the bound addresses, and restarts allocation from the beginning (box teardown, failed claim).
func (r *Router) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.applied {
		if err := r.ops.SetDNAT(nil); err != nil {
			log.Printf("[boxd] clear DNAT: %v", err)
		}
	}
	for _, ip := range r.bound {
		if err := r.ops.DelAddr(ip); err != nil {
			log.Printf("[boxd] del addr %s: %v", ip, err)
		}
	}
	r.bound, r.parts, r.applied, r.next = nil, map[string][]DNATRule{}, false, r.first
}

func flattenRules(parts map[string][]DNATRule) []DNATRule {
	keys := make([]string, 0, len(parts))
	for k := range parts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var all []DNATRule
	for _, k := range keys {
		all = append(all, parts[k]...)
	}
	return all
}

func ipv4Uint(s string) uint32 {
	ip := net.ParseIP(s).To4()
	if ip == nil {
		panic("not an IPv4 address: " + s)
	}
	return binary.BigEndian.Uint32(ip)
}

func uintIPv4(n uint32) string {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], n)
	return net.IP(b[:]).String()
}

// ---- real network actions ----

type hostNetOps struct{}

// HostNetOps changes this machine's network with ip and iptables (boxd runs as root).
func HostNetOps() NetOps { return hostNetOps{} }

func run(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (hostNetOps) AddAddr(ip string) error {
	return run("ip", "addr", "replace", ip+"/32", "dev", "lo")
}

func (hostNetOps) DelAddr(ip string) error {
	return run("ip", "addr", "del", ip+"/32", "dev", "lo")
}

// natRestore is the input for iptables-restore --noflush: declaring an existing custom chain flushes it first,
// so "clear the old rules, write the new ones" takes effect in one COMMIT, with no half-applied moment in between.
func natRestore(rules []DNATRule) string {
	var b strings.Builder
	b.WriteString("*nat\n:" + natChain + " - [0:0]\n")
	for _, r := range rules {
		fmt.Fprintf(&b, "-A %s -d %s -p tcp -m tcp --dport %d -j DNAT --to-destination %s\n",
			natChain, r.Dest, r.Port, net.JoinHostPort(r.ToIP, strconv.Itoa(r.ToPort)))
	}
	b.WriteString("COMMIT\n")
	return b.String()
}

func (hostNetOps) SetDNAT(rules []DNATRule) error {
	cmd := exec.Command("iptables-restore", "-w", "--noflush")
	cmd.Stdin = strings.NewReader(natRestore(rules))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("iptables-restore: %v: %s", err, strings.TrimSpace(string(out)))
	}
	// The jumps can only be added once the chain exists: one from local processes (OUTPUT) and one from containers (PREROUTING), placed first,
	// so docker's own DNAT (ports published with -p) comes after and the name rules decide first.
	for _, hook := range []string{"OUTPUT", "PREROUTING"} {
		if run("iptables", "-w", "-t", "nat", "-C", hook, "-j", natChain) != nil {
			if err := run("iptables", "-w", "-t", "nat", "-I", hook, "1", "-j", natChain); err != nil {
				return err
			}
		}
	}
	return nil
}
