package box

import (
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
)

// DNS manages dnsmasq's addn-hosts file: on claim it points each tenant service name and each private host name
// of the environment at its own address (routes.go), and clears them on release. dnsmasq itself is a systemd unit
// in the AMI; this only rewrites the file and asks it to reload.

type DNS struct {
	hostsPath string
	reload    func() error
	mu        sync.Mutex
	entries   map[string]string
	private   map[string]string
}

func NewDNS(hostsPath string, reload func() error) *DNS {
	return &DNS{hostsPath: hostsPath, reload: reload, entries: map[string]string{}, private: map[string]string{}}
}

// ReloadDnsmasq reloads dnsmasq on the machine: Debian's dnsmasq.service has ExecReload (SIGHUP).
func ReloadDnsmasq() error { return ReloadCommand("systemctl reload dnsmasq.service")() }

// ReloadCommand wraps a shell command line as a reload func; environments without systemd (local smoke containers) use pkill -HUP -x dnsmasq.
func ReloadCommand(command string) func() error {
	return func() error {
		out, err := exec.Command("sh", "-c", command).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s: %v: %s", command, err, strings.TrimSpace(string(out)))
		}
		return nil
	}
}

// SetServices sets the tenant's service names (name -> address); the environment's names are left alone.
func (d *DNS) SetServices(hosts map[string]string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.entries = make(map[string]string, len(hosts))
	for n, ip := range hosts {
		d.entries[n] = ip
	}
	return d.flushLocked()
}

// SetPrivate sets the environment's private host names (name -> local IP boxd listens on); service names are left alone.
func (d *DNS) SetPrivate(hosts map[string]string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.private = make(map[string]string, len(hosts))
	for n, ip := range hosts {
		d.private[n] = ip
	}
	return d.flushLocked()
}

func (d *DNS) Clear() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.entries = map[string]string{}
	d.private = map[string]string{}
	return d.flushLocked()
}

func (d *DNS) Entries() map[string]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]string, len(d.entries)+len(d.private))
	for k, v := range d.entries {
		out[k] = v
	}
	for k, v := range d.private {
		out[k] = v
	}
	return out
}

func (d *DNS) flushLocked() error {
	all := make(map[string]string, len(d.entries)+len(d.private))
	for n, ip := range d.entries {
		all[n] = ip
	}
	for n, ip := range d.private {
		all[n] = ip
	}
	names := make([]string, 0, len(all))
	for n := range all {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		fmt.Fprintf(&b, "%s %s\n", all[n], n)
	}
	if err := os.WriteFile(d.hostsPath, []byte(b.String()), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", d.hostsPath, err)
	}
	return d.reload()
}
