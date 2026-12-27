package boxes

import (
	"log"
	"net"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/parallel-preview/parallelpreview/server/ratelimit"
)

// internal_devices.go — the deviced protocol, which unlike hostd is pull-based:
// a device host may be in another cloud or behind NAT (Scaleway's Macs are), and should not open a port just so control can reach it.
// So deviced reports its full state every few seconds, and control compares it with the database and says in the response which
// devices to open and which to remove.

// DeviceHostReportBody is the full state deviced sends each cycle.
type DeviceHostReportBody struct {
	Kind      string   `json:"kind"`
	Address   string   `json:"address"`
	SSHUser   string   `json:"sshUser"`
	Platforms []string `json:"platforms"`
	Slots     struct {
		Total int `json:"total"`
		// Build: how many concurrent iOS build-only leases (DEVICED_BUILD_SLOTS); older deviced versions do not report it, so 0 (this host
		// takes none).
		Build int `json:"build"`
	} `json:"slots"`
	Draining bool `json:"draining"`
	// What deviced supports; only hosts with freeze are asked to freeze phones (see DeviceHostFeatureFreeze).
	Features []string `json:"features"`
	Devices  []struct {
		DeviceID  string `json:"deviceId"`
		Status    string `json:"status"`
		Serial    string `json:"serial"`
		OSVersion string `json:"osVersion"`
		Model     string `json:"model"`
		Port      int    `json:"port"`
		SSHUser   string `json:"sshUser"`
		Reason    string `json:"reason"`
		// Stage is the step still in progress; Timings is how long each finished step took (progress while attach waits, per-step times
		// once open).
		Stage   string            `json:"stage,omitempty"`
		Timings []DeviceStageTime `json:"timings,omitempty"`
		// How many times deviced restarted the Android emulator in the same slot after it crashed or hung (restarting while status is
		// restarting).
		Restarts      int    `json:"restarts,omitempty"`
		RestartedAt   string `json:"restartedAt,omitempty"`
		RestartReason string `json:"restartReason,omitempty"`
		// IdleSec: how long no box has connected to a build-only lease (seconds the user on the Mac has had no SSH session); the sweep
		// reclaims idle ones by it.
		IdleSec *int `json:"idleSec,omitempty"`
	} `json:"devices"`
	// OSVersions lists, per platform, the OS versions this host can open (the Android image version, the iOS runtimes on the Mac).
	OSVersions map[string][]string `json:"osVersions,omitempty"`
	// EgressIP is not reported by deviced: control records it from this report's source address (the last one the ALB adds to
	// X-Forwarded-For).
	// Phones on the device host also reach the internet from this address, which differs from the boxes' egress (listed in sandbox_device
	// list's hosts).
	EgressIP string `json:"egressIp,omitempty"`
}

// DeviceStageTime is one step of opening a device and how many milliseconds it took.
type DeviceStageTime struct {
	Stage string `json:"stage"`
	Ms    int64  `json:"ms"`
}

// DeviceRestarting is the status deviced reports while restarting an Android emulator in the same slot. control does not change the
// database (it stays ready and keeps billing);
// it is only shown in sandbox_device list.
const DeviceRestarting = "restarting"

// DeviceWork is one device control asks deviced to open.
type DeviceWork struct {
	DeviceID string `json:"deviceId"`
	// Kind is build when only the lease user is created, without an emulator (iOS build-only lease); empty for phones, so older deviced
	// versions that do not know this field still open a phone.
	Kind      string `json:"kind,omitempty"`
	Platform  string `json:"platform"`
	OSVersion string `json:"osVersion"`
	Model     string `json:"model"`
	// This lease's public key: deviced writes it to authorized_keys after the emulator is up, restricted to forwarding only that
	// emulator's port.
	PublicKey string `json:"publicKey"`
}

// DeviceThawWork is one frozen device control asks deviced to bring back, with this restore's new public key (the old one was revoked
// at freeze).
type DeviceThawWork struct {
	DeviceID  string `json:"deviceId"`
	Platform  string `json:"platform"`
	PublicKey string `json:"publicKey"`
}

// deviceHostReport receives deviced's registration and heartbeats and returns what it should do.
func (a *InternalAPI) deviceHostReport(c *gin.Context) {
	id := c.Param("id")
	if !hostIDRe.MatchString(id) || !a.svc.signer.HostTokenMatches(id, BearerToken(c.Request)) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "bad host token"})
		return
	}
	ctx := c.Request.Context()
	if _, err := a.svc.store.GetDeviceHost(ctx, id); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "unknown device host; register it with POST /internal/device-hosts first"})
		return
	}
	var rep DeviceHostReportBody
	if err := c.ShouldBindJSON(&rep); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body: " + err.Error()})
		return
	}
	rep.EgressIP = publicIP(ratelimit.ClientIP(c.Request))
	if rep.Kind != DeviceHostMetal && rep.Kind != DeviceHostMac {
		c.JSON(http.StatusBadRequest, gin.H{"error": "kind must be metal or mac"})
		return
	}
	for _, p := range rep.Platforms {
		if !ValidPlatform(p) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "platforms must be android or ios"})
			return
		}
	}

	in := DeviceHostReportInput{
		Kind: rep.Kind, Address: rep.Address, SSHUser: rep.SSHUser, Platforms: rep.Platforms,
		SlotsTotal: rep.Slots.Total, BuildSlots: rep.Slots.Build, Draining: rep.Draining, Features: rep.Features, Report: rep,
	}
	if err := a.svc.store.UpsertDeviceHost(ctx, id, in); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// When deviced says a device is ready or dead, record it as said. deviced is the only one that knows the emulator's real state.
	reported := map[string]bool{}
	for _, d := range rep.Devices {
		reported[d.DeviceID] = true
		switch d.Status {
		case DeviceReady:
			if err := a.svc.store.MarkDeviceReady(ctx, d.DeviceID, d.Serial, d.OSVersion, d.Model, d.SSHUser, d.Port); err != nil && err != ErrNotFound {
				log.Printf("[devices] mark %s as ready: %v", d.DeviceID, err)
			}
		case DeviceFailed:
			if err := a.svc.store.MarkDeviceFailed(ctx, d.DeviceID, d.Reason); err != nil && err != ErrNotFound {
				log.Printf("[devices] mark %s as failed: %v", d.DeviceID, err)
			}
		case DeviceFrozen:
			// Only devices control asked to freeze (freezing) become frozen: the slot is returned to the host and metering stops at this
			// moment. Devices already frozen or thawing are left alone.
			if err := a.svc.store.MarkDeviceFrozen(ctx, d.DeviceID, a.svc.meterFrozenDevice); err != nil && err != ErrNotFound {
				log.Printf("[devices] mark %s as frozen: %v", d.DeviceID, err)
			}
		}
	}
	reportedStatus := map[string]string{}
	for _, d := range rep.Devices {
		reportedStatus[d.DeviceID] = d.Status
	}

	// Reconcile: in the database but not reported by deviced → tell it to open; reported by deviced but already removed in the database
	// → tell it to remove.
	live, err := a.svc.store.ListDevicesOnHost(ctx, id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	start := []DeviceWork{}
	freeze := []string{}
	thaw := []DeviceThawWork{}
	known := map[string]bool{}
	for _, d := range live {
		known[d.ID] = true
		got := reportedStatus[d.ID]
		switch {
		case d.Status == DeviceStarting && !reported[d.ID]:
			w := DeviceWork{DeviceID: d.ID, Platform: d.Platform, OSVersion: d.OSVersion, Model: d.Model, PublicKey: d.SSHPublicKey}
			if d.BuildOnly() {
				w.Kind = DeviceKindBuild
			}
			start = append(start, w)
		case d.Status == DeviceFreezing && got == DeviceReady:
			freeze = append(freeze, d.ID)
		case d.Status == DeviceThawing && got == DeviceFrozen:
			thaw = append(thaw, DeviceThawWork{DeviceID: d.ID, Platform: d.Platform, PublicKey: d.SSHPublicKey})
		case (d.Status == DeviceReady || d.Status == DeviceFreezing || d.Status == DeviceFrozen || d.Status == DeviceThawing) && !reported[d.ID]:
			// deviced reports every device it holds each time (frozen ones too); one reported before but missing now is gone
			// (deviced restarted, the host rebooted or was replaced, and the frozen snapshot went with it).
			// If not removed, an open one would keep billing by the minute and the box could never reach it again; a frozen one could not be
			// brought back when the box is restored.
			if err := a.svc.store.MarkDeviceFailed(ctx, d.ID, "the device host no longer has this device (it restarted); attach a new one"); err != nil && err != ErrNotFound {
				log.Printf("[devices] mark %s as failed: %v", d.ID, err)
			}
		}
	}
	release := []string{}
	for _, d := range rep.Devices {
		if !known[d.DeviceID] {
			release = append(release, d.DeviceID)
		}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "start": start, "freeze": freeze, "thaw": thaw, "release": release})
}

// createDeviceHost registers a device host and returns its token.
func (a *InternalAPI) createDeviceHost(c *gin.Context) {
	if !tokenEqual(a.internalToken, c.GetHeader("X-Internal-Token")) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "bad internal token"})
		return
	}
	var body struct {
		HostID string `json:"hostId"`
		Kind   string `json:"kind"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || !hostIDRe.MatchString(body.HostID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "hostId must match ^[A-Za-z0-9._-]{1,64}$"})
		return
	}
	if body.Kind != DeviceHostMetal && body.Kind != DeviceHostMac {
		c.JSON(http.StatusBadRequest, gin.H{"error": "kind must be metal or mac"})
		return
	}
	if err := a.svc.store.InsertDeviceHost(c.Request.Context(), body.HostID, body.Kind); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "device host exists or cannot be created: " + err.Error()})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"hostId": body.HostID, "token": a.svc.signer.HostToken(body.HostID)})
}

func (a *InternalAPI) listDeviceHosts(c *gin.Context) {
	if !tokenEqual(a.internalToken, c.GetHeader("X-Internal-Token")) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "bad internal token"})
		return
	}
	hosts, err := a.svc.store.ListDeviceHosts(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	out := []gin.H{}
	for _, h := range hosts {
		out = append(out, gin.H{
			"hostId": h.HostID, "kind": h.Kind, "address": h.Address, "platforms": h.Platforms,
			"slotsTotal": h.SlotsTotal, "slotsUsed": h.SlotsUsed, "state": h.State, "lastHeartbeatAt": h.LastHeartbeatAt,
		})
	}
	c.JSON(http.StatusOK, gin.H{"hosts": out})
}

// publicIP returns ip itself, or an empty string for addresses that are not public such as private or loopback (a host connecting
// from inside the VPC does not reveal its egress).
func publicIP(ip string) string {
	p := net.ParseIP(ip)
	if p == nil || p.IsPrivate() || p.IsLoopback() || p.IsLinkLocalUnicast() || p.IsUnspecified() || p.IsMulticast() {
		return ""
	}
	return p.String()
}
