package box

import (
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"syscall"
	"time"
)

// reload.go: the supported way to replace boxd, and how a new boxd is tested inside a box:
//
//	install -m 0755 /work/boxd.new /usr/local/bin/boxd && curl -fsS -X POST http://127.0.0.1:9095/admin/reload
//
// boxd returns 202 and this sandbox_exec ends normally; once the foreground commands running in the box (including the
// one that sent the curl) have all finished, it sends itself SIGTERM, and systemd (Restart=always, RestartSec=2) starts
// the new binary, which checks in with control, and control claims it again.
// boxd stops itself instead of scheduling a restart with systemd-run --on-active: that fires 7 to 30 seconds late, and
// waiting for it within the same exec cuts off the caller's own call.
// Only requests from inside the box (loopback) are accepted, without a box token: whoever is in the box is already root and could run systemctl restart boxd directly.

var (
	// reloadSignal ends this boxd (replaced in tests).
	reloadSignal = func() error { return syscall.Kill(os.Getpid(), syscall.SIGTERM) }
	reloadPoll   = 200 * time.Millisecond
	// reloadGrace: wait a little after all foreground commands finish so the last exec's response reaches control.
	reloadGrace = 2 * time.Second
)

// reloadWaitMax is the longest to wait for foreground commands; a command running longer does not block the update (it still runs to completion, but its result cannot be returned).
const reloadWaitMax = 10 * time.Minute

func (b *Box) handleReload(w http.ResponseWriter, r *http.Request) {
	if !fromLoopback(r) {
		writeErr(w, http.StatusForbidden, errors.New("reload is only accepted from inside the box: curl -X POST http://127.0.0.1:9095/admin/reload"))
		return
	}
	if !b.reloading.CompareAndSwap(false, true) {
		writeJSON(w, http.StatusAccepted, map[string]any{"reload": "already scheduled", "version": b.cfg.Version})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"reload":  "scheduled",
		"version": b.cfg.Version,
		"note":    "boxd restarts from /usr/local/bin/boxd once the foreground commands running now have finished, this one included; it is back a few seconds later. Check it from a new sandbox_exec (journalctl -u boxd | grep version=), not by waiting in this one",
	})
	go b.reloadWhenIdle()
}

func (b *Box) reloadWhenIdle() {
	deadline := time.Now().Add(reloadWaitMax)
	for b.procs != nil && len(b.procs.Foreground()) > 0 && time.Now().Before(deadline) {
		time.Sleep(reloadPoll)
	}
	time.Sleep(reloadGrace)
	log.Printf("[boxd] reload requested from inside the box: exiting so systemd starts /usr/local/bin/boxd again")
	if err := reloadSignal(); err != nil {
		log.Printf("[boxd] reload: %v", err)
		b.reloading.Store(false)
	}
}

func fromLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
