package boxes

import (
	"log"
	"net/http"
	"regexp"
	"time"

	"github.com/gin-gonic/gin"
)

var hostIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// HostImageReport is the state of one box image on a host.
type HostImageReport struct {
	ImageID     string `json:"imageId"`
	GoldenReady bool   `json:"goldenReady"`
	// Sizes are the box sizes this image has golden snapshots for (hostd's ImageInfo.GoldenSizes).
	// Older hostd does not send this field and control treats it as {1} only: it starts 2 vCPU + 8 GiB whatever size it
	// gets, so giving it a large box would charge double for a single-size machine.
	Sizes []Size `json:"goldenSizes"` // numbers; a half slot is 0.5
}

// HostVMReport is one VM a host reports (hostd's Slot). Parked frozen boxes are included too: Parked, Slot -1.
type HostVMReport struct {
	VMID  string `json:"vmId"`
	State string `json:"state"`
	// EgressBytes is this box's cumulative outbound bytes: on older hostd it is the slot's nft counter (reset when the slot
	// starts); hostd with parkFrozen sends the total from before slot changes plus the current slot's, so it keeps
	// accumulating across slot and host changes.
	// Older hostd, or hostd unable to read the counter, does not send it; absent is not 0, and this round leaves the box's total alone.
	EgressBytes *int64 `json:"egressBytes"`
	Parked      bool   `json:"parked"`
	// FirecrackerAlive: the Firecracker process of the VM in the slot is still running (parked boxes have none).
	FirecrackerAlive bool `json:"firecrackerAlive"`
	// DiskOnly: only the data disk of this parked box is left, its VM is gone (hostd's HostFeatureParkDead).
	DiskOnly bool `json:"diskOnly"`
	// Exported is the S3 prefix a parked box was exported to (an export control requested finishes in the background and the heartbeat carries it back).
	Exported string `json:"exported"`
	// BurstSlotMs is the cumulative extra slot·milliseconds this box used on this host through automatic burst (hostd
	// burst.go). Only boxes booted with more than their slot count have it; it restarts from 0 on a new host. Older hostd
	// and boxes that cannot burst do not send it.
	BurstSlotMs *int64 `json:"burstSlotMs"`
}

// HostReportBody is the body of a hostd registration or heartbeat (hostd's GET /v1/host).
type HostReportBody struct {
	HostID       string `json:"hostId"`
	InstanceID   string `json:"instanceId"`
	InstanceType string `json:"instanceType"`
	AZ           string `json:"az"`
	IP           string `json:"ip"`
	Slots        struct {
		Total  Size `json:"total"` // slot count; may be .5 when there are half-slot boxes
		Used   Size `json:"used"`
		Frozen Size `json:"frozen"` // frozen boxes still holding a slot
		Parked Size `json:"parked"` // frozen boxes parked without holding a slot (absent on older hostd)
		Burst  Size `json:"burst"`  // memory lent to bursting boxes, in slots; already included in Used (absent on older hostd)
		Free   Size `json:"free"`
	} `json:"slots"`
	Images []HostImageReport `json:"images"`
	VMs    []HostVMReport    `json:"vms"`
	Spot   *struct {
		Action string `json:"action"`
		Time   string `json:"time"`
	} `json:"spot"`
	Draining bool     `json:"draining"`
	Features []string `json:"features"`
	// At is when hostd assembled this report (RFC3339): reconciliation (hostvms.go) does not change records from a report older than control's last change to the box.
	At string `json:"at"`
	// Disk is the space of $PSBX_ROOT (NVMe): parked frozen boxes, imported boxes and the data disks of running boxes all live on it (hostdisk.go).
	// hostd always sends freeBytes; only newer hostd sends totalBytes. Fields not sent are nil and stored as NULL.
	Disk *struct {
		FreeBytes  *int64 `json:"freeBytes"`
		TotalBytes *int64 `json:"totalBytes"`
	} `json:"disk"`
}

// hostReport receives hostd registrations and heartbeats: verifies the HMAC token, updates hosts, and returns the VMs control does not know so hostd tears them down.
func (a *InternalAPI) hostReport(c *gin.Context) {
	id := c.Param("id")
	if !hostIDRe.MatchString(id) || !a.svc.signer.HostTokenMatches(id, BearerToken(c.Request)) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "bad host token"})
		return
	}
	ctx := c.Request.Context()
	if _, err := a.svc.store.GetHost(ctx, id); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "unknown host; register it with POST /internal/hosts first"})
		return
	}
	var rep HostReportBody
	if err := c.ShouldBindJSON(&rep); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body: " + err.Error()})
		return
	}
	imageID := ""
	if a.svc.microvm != nil {
		imageID = a.svc.microvm.ImageID()
	}
	golden := false
	var sizes []Size
	for _, im := range rep.Images {
		if im.ImageID == imageID && im.GoldenReady {
			golden = true
			sizes = im.Sizes
		}
	}
	in := HostReportInput{
		InstanceID: rep.InstanceID, PrivateIP: rep.IP, InstanceType: rep.InstanceType, AZ: rep.AZ, ImageID: imageID,
		SlotsTotal: rep.Slots.Total, SlotsUsed: rep.Slots.Used, SlotsFrozen: rep.Slots.Frozen, SlotsParked: rep.Slots.Parked, GoldenReady: golden, GoldenSizes: sizes,
		Features: rep.Features, Draining: rep.Draining || rep.Spot != nil, Report: rep,
	}
	if rep.Disk != nil {
		in.DiskFreeBytes, in.DiskTotalBytes = rep.Disk.FreeBytes, rep.Disk.TotalBytes
	}
	if err := a.svc.store.UpsertHostReport(ctx, id, in); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	counters := map[string]int64{}
	bursts := map[string]int64{}
	exported := map[string]string{}
	for _, vm := range rep.VMs {
		if vm.EgressBytes != nil && *vm.EgressBytes >= 0 {
			counters[vm.VMID] = *vm.EgressBytes
		}
		if vm.BurstSlotMs != nil && *vm.BurstSlotMs >= 0 {
			bursts[vm.VMID] = *vm.BurstSlotMs
		}
		if vm.Parked && vm.Exported != "" {
			exported[vm.VMID] = vm.Exported
		}
	}
	// A failure to record does not block the heartbeat: counters are cumulative, so the next report makes up this round's difference.
	if err := a.svc.store.RecordEgressCounters(ctx, id, counters); err != nil {
		log.Printf("[hosts] host %s egress counters: %v", id, err)
	}
	if err := a.svc.store.RecordBurstCounters(ctx, id, bursts); err != nil {
		log.Printf("[hosts] host %s burst counters: %v", id, err)
	}
	// What a box looks like on its host follows the report (hostvms.go): boxes already parked are recorded frozen first, so their export locations can be recorded.
	at, _ := time.Parse(time.RFC3339, rep.At)
	a.svc.ReconcileHostVMs(ctx, id, at, rep)
	recorded, err := a.svc.store.RecordParkedExports(ctx, id, exported)
	if err != nil {
		log.Printf("[hosts] host %s parked exports: %v", id, err)
	}
	// What was recorded is the box's current state (the host waits for the data disk to be complete before freezing), so the box's earlier exports are no longer needed.
	for box, uri := range recorded {
		a.svc.dropFrozenExports(ctx, box, uri)
	}
	// The host is draining or got a spot notice: its warm boxes are retired right away (only if still spare) and show up in
	// this reply's unknown list; nobody can claim them any more either (claims only pick boxes on ready hosts).
	if rep.Draining || rep.Spot != nil {
		if ids, err := a.svc.store.ListWarmOnHost(ctx, id); err == nil {
			for _, wid := range ids {
				if _, err := a.svc.store.RetireSpareIfUnclaimed(ctx, wid, "its host is draining"); err != nil {
					log.Printf("[hosts] retire warm box %s on draining host %s: %v", wid, id, err)
				}
			}
		}
	}
	// The reply lists the warm boxes on this host: during a spot rescue hostd handles them last, so rescue time is not spent on boxes nobody uses.
	spare, err := a.svc.store.ListWarmOnHost(ctx, id)
	if err != nil {
		log.Printf("[hosts] host %s warm boxes: %v", id, err)
	}
	if spare == nil {
		spare = []string{}
	}
	live, err := a.svc.store.LiveBoxIDsOnHost(ctx, id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	unknown := []string{}
	for _, vm := range rep.VMs {
		if !live[vm.VMID] {
			unknown = append(unknown, vm.VMID)
		}
	}
	if rep.Spot != nil {
		log.Printf("[hosts] host %s reports spot %s at %s; not placing new boxes there", id, rep.Spot.Action, rep.Spot.Time)
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "imageId": imageID, "unknown": unknown, "spare": spare})
}

// createHost registers a microVM host and returns its token (HMAC-derived, recomputable at any time; placed in the host's hostd.env).
func (a *InternalAPI) createHost(c *gin.Context) {
	if !tokenEqual(a.internalToken, c.GetHeader("X-Internal-Token")) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "bad internal token"})
		return
	}
	var body struct {
		HostID string `json:"hostId"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || !hostIDRe.MatchString(body.HostID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "hostId must match ^[A-Za-z0-9._-]{1,64}$"})
		return
	}
	if err := a.svc.store.InsertHost(c.Request.Context(), body.HostID); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "host exists or cannot be created: " + err.Error()})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"hostId": body.HostID, "token": a.svc.signer.HostToken(body.HostID)})
}

func (a *InternalAPI) listHosts(c *gin.Context) {
	if !tokenEqual(a.internalToken, c.GetHeader("X-Internal-Token")) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "bad internal token"})
		return
	}
	hosts, err := a.svc.store.ListHosts(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	out := make([]gin.H, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, gin.H{
			"hostId": h.HostID, "instanceId": h.InstanceID, "privateIp": h.PrivateIP, "instanceType": h.InstanceType, "az": h.AvailabilityZone,
			"imageId": h.ImageID, "slots": gin.H{"total": h.SlotsTotal, "used": h.SlotsUsed, "frozen": h.SlotsFrozen, "parked": h.SlotsParked, "free": h.FreeSlots()},
			"goldenReady": h.GoldenReady, "features": h.Features, "state": h.State, "lastHeartbeatAt": fmtTime(h.LastHeartbeatAt),
			"disk": gin.H{"freeBytes": h.DiskFreeBytes, "totalBytes": h.DiskTotalBytes},
		})
	}
	c.JSON(http.StatusOK, gin.H{"hosts": out})
}
