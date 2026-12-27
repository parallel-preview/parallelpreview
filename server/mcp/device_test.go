package mcp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// hosts in sandbox_device list: an online host gives its free slots; an offline one gives its last heartbeat and
// says attach will fail and that it isn't the project's fault.
func TestDeviceHostsViewExplainsAnOfflineHost(t *testing.T) {
	last := time.Date(2026, 9, 26, 1, 23, 55, 0, time.UTC)
	got := deviceHostsView([]boxes.DeviceHostStatus{
		{Platform: "android", Online: true, FreeSlots: 3, OSVersions: []string{"15 (API 35)"}, EgressIPs: []string{"203.0.113.50"}},
		{Platform: "ios", LastHeartbeatAt: &last},
	})
	on := got[0].(map[string]any)
	if on["online"] != true || on["freeSlots"] != 3 || on["note"] != nil {
		t.Fatalf("online host: %v", on)
	}
	if v, _ := on["osVersions"].([]string); len(v) != 1 || v[0] != "15 (API 35)" {
		t.Fatalf("should list the OS versions the host has: %v", on)
	}
	if ips, _ := on["egressIps"].([]string); len(ips) != 1 || !strings.Contains(on["egressNote"].(string), "not from the box") {
		t.Fatalf("should list the phones' egress IPs and say they differ from the box: %v", on)
	}
	off := got[1].(map[string]any)
	note, _ := off["note"].(string)
	if off["online"] != false || off["lastHeartbeatAt"] != "2026-09-26T01:23:55Z" || !strings.Contains(note, "attach ios fails") {
		t.Fatalf("an offline host should give its last heartbeat and a note: %v", off)
	}
}

// A failed phone carries its reason in list; the description explains psbx-ios paths, typing Chinese, and reconnect.
func TestDeviceToolDescribesPathsTypingAndReconnect(t *testing.T) {
	v := deviceView(nil, &boxes.Device{ID: "d1", Platform: "android", Status: boxes.DeviceFailed, FailReason: "the Android emulator exited unexpectedly"}, false)
	if v["reason"] != "the Android emulator exited unexpectedly" || !strings.Contains(v["note"].(string), "attach a new one") {
		t.Fatalf("a failed device should carry its reason: %v", v)
	}
	s := New(nil, fakeAuth{keys: map[string]boxes.Principal{"psk_good": {TenantID: "t1", Plan: "free"}}}, nil, "test")
	srv := httptest.NewServer(s)
	defer srv.Close()
	code, out := rpcWithHeaders(t, srv, "psk_good", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, nil)
	if code != http.StatusOK {
		t.Fatalf("tools/list: %d %v", code, out)
	}
	for _, raw := range out["result"].(map[string]any)["tools"].([]any) {
		tool := raw.(map[string]any)
		if tool["name"] != "sandbox_device" {
			continue
		}
		desc := tool["description"].(string)
		for _, want := range []string{"psbx-ios type", "Chinese and emoji", "work/app", "reconnect", "device host is online",
			"restart reboots", "same serial, apps and data", "outgoing IP", "psbx-webview", "no signing", "buildOnly"} {
			if !strings.Contains(desc, want) {
				t.Errorf("sandbox_device description is missing %q", want)
			}
		}
		enum := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)["action"].(map[string]any)["enum"].([]any)
		if len(enum) != 5 || enum[3] != "reconnect" || enum[4] != "restart" {
			t.Errorf("action should include reconnect and restart: %v", enum)
		}
		return
	}
	t.Fatal("no sandbox_device")
}

func TestDescribeBootTimings(t *testing.T) {
	got := describeBootTimings([]boxes.DeviceStageTime{{Stage: "creating the lease user", Ms: 3140}, {Stage: "booting the simulator", Ms: 130000}})
	if got != "creating the lease user 3.1s, booting the simulator 2m10s" {
		t.Fatalf("stage timings: %q", got)
	}
}

// A build-only lease has no simulator: no model or serial is listed, and next explains how to sync, build with a
// generic destination, and attach a simulator for anything that needs one.
func TestBuildLeaseViewExplainsBuildOnly(t *testing.T) {
	d := &boxes.Device{ID: "b1", Kind: boxes.DeviceKindBuild, Platform: "ios", Status: boxes.DeviceReady}
	v := deviceView(nil, d, true)
	if v["buildOnly"] != true || v["status"] != boxes.DeviceReady {
		t.Fatalf("a build-only lease should be marked buildOnly: %v", v)
	}
	for _, k := range []string{"serial", "model", "osVersion"} {
		if _, ok := v[k]; ok {
			t.Fatalf("a build-only lease has no %s: %v", k, v)
		}
	}
	next := v["next"].(string)
	for _, want := range []string{"psbx-ios sync /work/app", "generic/platform=iOS Simulator", "node_modules", "without buildOnly", "10 idle minutes"} {
		if !strings.Contains(next, want) {
			t.Errorf("next is missing %q: %s", want, next)
		}
	}
	failed := deviceView(nil, &boxes.Device{ID: "b2", Kind: boxes.DeviceKindBuild, Platform: "ios", Status: boxes.DeviceFailed, FailReason: "the device host no longer has this device"}, false)
	if failed["reason"] != "the device host no longer has this device" || !strings.Contains(failed["note"].(string), "buildOnly") {
		t.Fatalf("a failed build-only lease should carry its reason and say how to attach again: %v", failed)
	}
	if _, ok := failed["next"]; ok {
		t.Fatalf("list carries no next: %v", failed)
	}
}

// A frozen iPhone: on boxes with the new image it boots only when wanted (the note says how to wake it); on
// older images it still comes back with the box.
func TestParkedIPhoneNoteSaysHowItComesBack(t *testing.T) {
	parking := &boxes.Box{BoxdFeatures: []string{boxes.FeatureIOSPark}}
	frozen := &boxes.Device{ID: "p1", Platform: "ios", Kind: boxes.DeviceKindPhone, Status: boxes.DeviceFrozen}
	if note, _ := deviceView(parking, frozen, false)["note"].(string); !strings.Contains(note, "nothing used it for 10 minutes") || !strings.Contains(note, "next psbx-ios") {
		t.Errorf("a parked iPhone should say it froze when unused and the next psbx-ios wakes it: %q", note)
	}
	now := time.Now()
	wanted := *frozen
	wanted.WantedAt = &now
	if note, _ := deviceView(parking, &wanted, false)["note"].(string); !strings.Contains(note, "Booting again") {
		t.Errorf("a wanted iPhone should say it is booting again: %q", note)
	}
	if note, _ := deviceView(&boxes.Box{}, frozen, false)["note"].(string); !strings.Contains(note, "Frozen with the box") {
		t.Errorf("on an older image it should still come back with the box: %q", note)
	}
	android := &boxes.Device{ID: "p2", Platform: "android", Kind: boxes.DeviceKindPhone, Status: boxes.DeviceFrozen}
	if note, _ := deviceView(parking, android, false)["note"].(string); !strings.Contains(note, "Frozen with the box") {
		t.Errorf("Android still follows the box: %q", note)
	}
}
