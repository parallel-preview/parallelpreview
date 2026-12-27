package boxes

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"
)

// devicehost_watch.go — device host offline alerts. After 90s without a heartbeat the reaper marks a host gone and stops provisioning devices on it,
// but nobody is told: without an alert, an offline host is only noticed when a tenant's attach fails.
// On the hosted version the device host pool replaces Android hosts automatically; iOS Macs are long-term rentals that nothing replaces, so someone has to look.
//
// This checks once a minute and logs a "[device-hosts] ALERT …" line once a heartbeat has been missing for over 15 minutes (repeated hourly, plus one line on recovery).
// The deployment can put a metric filter on the string "[device-hosts] ALERT" in control's log group and wire it to an alarm and notification topic.
// Only singletons that start or stop machines need to run on the leader; this one only logs, but runs on the leader too so each control does not log its own copy.
//
// There are two kinds of alerts: a platform with no online host at all (attach on it fails for the agent), and a long-term host (Mac, registered by hand) going offline
// while other hosts of the platform are online (less capacity). Pool-launched hosts (dh- prefix) are replaced by the pool, so no per-host alert; if replacement fails, the platform alert fires.
// Idle-stopped (stopped) and booting (waking) hosts count as online: attach wakes them; a boot that takes too long is alerted by the host pool itself (checkWaking).
// A host whose start EC2 rejected (no capacity) stops counting as online after 15 minutes, so the alert fires if no other host of the platform is online (the replacement did not come up either).

const (
	DeviceHostWatchInterval = time.Minute
	deviceHostAlertAfter    = 15 * time.Minute
	deviceHostAlertRepeat   = time.Hour
	// Hosts without a heartbeat for this long are treated as retired (replaced or removed): no more alerts, and excluded from the host status in sandbox_device list.
	deviceHostWatchHorizon = 7 * 24 * time.Hour
)

type DeviceHostWatch struct {
	store    *Store
	ios      bool // iOS hosts are watched only when iOS is enabled
	interval time.Duration
	now      func() time.Time
	logf     func(format string, args ...any)
	// alerted records which alerts are firing and when each was last logged: the same alert is logged hourly, plus one line on recovery.
	alerted map[string]alertState
}

type alertState struct {
	at  time.Time
	msg string
}

func NewDeviceHostWatch(store *Store, iosEnabled bool) *DeviceHostWatch {
	return &DeviceHostWatch{store: store, ios: iosEnabled, interval: DeviceHostWatchInterval, now: time.Now, logf: log.Printf,
		alerted: map[string]alertState{}}
}

func (w *DeviceHostWatch) Run(ctx context.Context) {
	t := time.NewTicker(w.interval)
	defer t.Stop()
	for {
		if err := w.Once(ctx); err != nil {
			w.logf("[device-hosts] watch: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// PoolManagedHost reports a host launched by the hosted version's device host pool (id starts with dh-). The pool replaces it, so it gets no per-host alert.
func PoolManagedHost(hostID string) bool { return strings.HasPrefix(hostID, "dh-") }

func (w *DeviceHostWatch) Once(ctx context.Context) error {
	now := w.now()
	hosts, err := w.store.ListDeviceHostsSeenSince(ctx, now.Add(-deviceHostWatchHorizon))
	if err != nil {
		return fmt.Errorf("list device hosts: %w", err)
	}
	platforms := []string{PlatformAndroid}
	if w.ios {
		platforms = append(platforms, PlatformIOS)
	}
	firing := map[string]string{}
	for _, p := range platforms {
		var online, offline []*DeviceHost
		var last *time.Time
		for _, h := range hosts {
			if !h.Supports(p) || h.LastHeartbeatAt == nil {
				continue // hosts that never reported (just launched by the pool) do not count
			}
			if (h.State == DeviceHostStopped || h.State == DeviceHostWaking) &&
				(h.StartFailedAt == nil || now.Sub(*h.StartFailedAt) < deviceHostAlertAfter) {
				// A start rejected by EC2 (no capacity) for over deviceHostAlertAfter is not online: the platform alert fires when the pool's replacement has not come up either.
				online = append(online, h)
				continue
			}
			if last == nil || h.LastHeartbeatAt.After(*last) {
				last = h.LastHeartbeatAt
			}
			if h.State != HostGone && now.Sub(*h.LastHeartbeatAt) < deviceHostAlertAfter {
				online = append(online, h)
			} else if now.Sub(*h.LastHeartbeatAt) >= deviceHostAlertAfter {
				offline = append(offline, h)
			}
		}
		if last == nil {
			continue // this platform never had a host: nothing can be offline
		}
		if len(online) == 0 {
			if now.Sub(*last) < deviceHostAlertAfter {
				continue
			}
			var ids []string
			for _, h := range offline {
				ids = append(ids, h.HostID)
			}
			firing["platform:"+p] = fmt.Sprintf("no %s device host has reported for %s (last heartbeat %s, hosts %s): sandbox_device attach %s fails until one is back",
				p, now.Sub(*last).Round(time.Minute), last.UTC().Format(time.RFC3339), strings.Join(ids, ","), p)
			continue
		}
		for _, h := range offline {
			if PoolManagedHost(h.HostID) {
				continue
			}
			firing["host:"+h.HostID] = fmt.Sprintf("device host %s (%s, %s) has not reported for %s (last heartbeat %s); %d other %s host(s) online",
				h.HostID, h.Kind, strings.Join(h.Platforms, ","), now.Sub(*h.LastHeartbeatAt).Round(time.Minute),
				h.LastHeartbeatAt.UTC().Format(time.RFC3339), len(online), p)
		}
	}

	keys := make([]string, 0, len(firing))
	for k := range firing {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		prev, ok := w.alerted[k]
		if ok && now.Sub(prev.at) < deviceHostAlertRepeat {
			continue
		}
		w.logf("[device-hosts] ALERT %s", firing[k])
		w.alerted[k] = alertState{at: now, msg: firing[k]}
	}
	for k, prev := range w.alerted {
		if _, still := firing[k]; !still {
			w.logf("[device-hosts] recovered: %s no longer firing (was: %s)", k, prev.msg)
			delete(w.alerted, k)
		}
	}
	return nil
}
