package box

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"
)

// devicewatch.go — the box watches attached Android devices and reconnects them itself when they drop; also sandbox_device restart.
//
// When adb sees a device that is not in the device state, or its tunnel is down, two checks in a row (about 20 seconds) trigger a reconnect,
// retried every 30 seconds until it is back or the device is detached; the agent no longer has to release, re-attach, reinstall the APK and sign in again.
// When the emulator crashes or hangs on the device host, deviced restarts it in the same slot
// (same port and serial, apps and data kept), and the next retry here reconnects it with nothing for the agent to do.

const (
	deviceWatchEvery = 10 * time.Second
	deviceWatchBad   = 2
	deviceRetryEvery = 30 * time.Second
	// deviceRebootMax: how long to wait for an Android reboot or an iPhone shutdown-and-boot (a cold boot takes from half a minute to a minute and a half).
	deviceRebootMax = 3 * time.Minute
)

func (b *Box) deviceWatchLoop(ctx context.Context) {
	t := time.NewTicker(deviceWatchEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for _, id := range b.checkDevices(time.Now(), adbStates) {
			go b.autoReconnect(id)
		}
	}
}

// checkDevices checks the attached Android devices once and returns the ones due for a reconnect this round. adb is asked once, without holding devices.mu.
// Devices already reconnecting or restarting are skipped.
func (b *Box) checkDevices(now time.Time, states func() map[string]string) []string {
	b.devices.mu.Lock()
	watched := false
	for _, att := range b.devices.d {
		if att.req.Platform == "android" && !att.reconnecting && !att.restarting {
			watched = true
			break
		}
	}
	b.devices.mu.Unlock()
	if !watched {
		return nil
	}
	adb := states()
	b.devices.mu.Lock()
	defer b.devices.mu.Unlock()
	var due []string
	for id, att := range b.devices.d {
		if att.req.Platform != "android" || att.reconnecting || att.restarting {
			continue
		}
		if adb[att.req.Serial] == "device" && alive(att.tunnelDone) {
			att.bad, att.lastReconnectErr = 0, ""
			continue
		}
		att.bad++
		if att.bad >= deviceWatchBad && now.Sub(att.lastTry) >= deviceRetryEvery {
			att.lastTry = now
			due = append(due, id)
		}
	}
	return due
}

// autoReconnect is a reconnect started by deviceWatch itself: the result is recorded on the device and shown by sandbox_device list.
func (b *Box) autoReconnect(id string) {
	_, err := b.reconnectAndroid(id, adbSettleMax)
	b.devices.mu.Lock()
	defer b.devices.mu.Unlock()
	att, ok := b.devices.d[id]
	if !ok {
		return
	}
	att.autoReconnects++
	att.lastReconnectAt = time.Now()
	if err != nil {
		att.lastReconnectErr = err.Error()
		log.Printf("[device] %s adb dropped; reconnect failed (retrying in %s): %v", id, deviceRetryEvery, err)
		return
	}
	att.lastReconnectErr = ""
	log.Printf("[device] %s adb dropped; reconnected (serial %s)", id, att.req.Serial)
}

// RestartDevice restarts an attached phone: same device, same serial, installed apps and data kept (sandbox_device restart).
// Android: adb reboot (the emulator process on the device host stays, the system inside reboots), reconnect, wait for boot, wake and unlock, restart the screen.
// iPhone: simctl shutdown then boot and wait for boot; system settings (appearance and the like) take effect only after a restart, stuck system dialogs are cleared too, and apps must be launched again.
func (b *Box) RestartDevice(deviceID string) (DeviceAttachResult, error) {
	b.devices.mu.Lock()
	att, ok := b.devices.d[deviceID]
	if !ok {
		b.devices.mu.Unlock()
		return DeviceAttachResult{}, fmt.Errorf("no attached device %s", deviceID)
	}
	if att.restarting || att.reconnecting {
		b.devices.mu.Unlock()
		return DeviceAttachResult{}, fmt.Errorf("device %s is already restarting or reconnecting; check sandbox_device list in a moment", deviceID)
	}
	att.restarting = true
	req := att.req
	b.devices.mu.Unlock()
	defer func() {
		b.devices.mu.Lock()
		att.restarting = false
		att.bad = 0
		b.devices.mu.Unlock()
	}()
	if req.Platform == "ios" {
		return restartIOS(req)
	}
	return b.restartAndroid(deviceID, req)
}

func restartIOS(req DeviceAttachRequest) (DeviceAttachResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), deviceRebootMax)
	defer cancel()
	_ = psbxIOSInternal(ctx, "shutdown").Run() // fine if it is already shut down
	if out, err := psbxIOSInternal(ctx, "boot").CombinedOutput(); err != nil && !strings.Contains(string(out), "Booted") {
		return DeviceAttachResult{}, fmt.Errorf("boot the simulator: %v: %s", err, tailString(string(out), 300))
	}
	if out, err := psbxIOSInternal(ctx, "simctl", "bootstatus", "{udid}").CombinedOutput(); err != nil {
		return DeviceAttachResult{}, fmt.Errorf("wait for the simulator to boot: %v: %s", err, tailString(string(out), 300))
	}
	log.Printf("[device] %s iPhone restarted", req.DeviceID)
	return DeviceAttachResult{DeviceID: req.DeviceID, Serial: req.Serial}, nil
}

// restartAndroid: after adb reboot the old adb connection is dead, so reconnect as reconnect does (waiting up to deviceRebootMax),
// then wait for sys.boot_completed. scrcpy cannot start before the system is up, so start it again after boot.
func (b *Box) restartAndroid(deviceID string, req DeviceAttachRequest) (DeviceAttachResult, error) {
	if err := adbRun(adbCallMax, "-s", req.Serial, "reboot"); err != nil {
		return DeviceAttachResult{}, fmt.Errorf("adb reboot %s: %w (the emulator does not answer adb: if it crashed or hung, its device host restarts it by itself within about two minutes and the box reconnects it; sandbox_device list shows it)", req.Serial, err)
	}
	deadline := time.Now().Add(deviceRebootMax)
	time.Sleep(3 * time.Second) // wait for the adb connection to really drop, or the pre-reboot connection would look connected
	res, err := b.reconnectAndroid(deviceID, time.Until(deadline))
	if err != nil {
		return DeviceAttachResult{}, err
	}
	for {
		out, _ := adbOutput(adbCallMax, "-s", res.Serial, "shell", "getprop", "sys.boot_completed")
		if strings.TrimSpace(string(out)) == "1" {
			break
		}
		if time.Now().After(deadline) {
			return DeviceAttachResult{}, fmt.Errorf("the emulator did not finish booting within %s", deviceRebootMax)
		}
		time.Sleep(2 * time.Second)
	}
	for _, args := range [][]string{{"input", "keyevent", "KEYCODE_WAKEUP"}, {"wm", "dismiss-keyguard"}} {
		_ = adbRun(adbCallMax, append([]string{"-s", res.Serial, "shell"}, args...)...)
	}
	b.devices.mu.Lock()
	defer b.devices.mu.Unlock()
	if att, ok := b.devices.d[deviceID]; ok {
		stopCmd(att.screen)
		att.screen = nil
		if screen, err := startScrcpy(res.Serial); err == nil {
			att.screen = screen
			res.Screen = true
		}
	}
	log.Printf("[device] %s Android restarted (serial %s)", deviceID, res.Serial)
	return res, nil
}
