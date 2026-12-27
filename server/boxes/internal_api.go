package boxes

import (
	"crypto/subtle"
	"errors"
	"io"
	"log"
	"net/http"

	"github.com/gin-gonic/gin"
)

// internal_api.go — endpoints not exposed to tenants:
//   POST /v1/internal/boxes/:id/report     boxd boot check-in (Bearer boot token)
//   POST /v1/internal/boxes/:id/heartbeat  boxd heartbeat, body is Health (Bearer boot token or claim token)
//   GET  /v1/internal/boxes/:id/tunnel     WebSocket boxd uses to reach private-network addresses for the box (Bearer claim token), see tunnel_api.go
//   GET  /v1/internal/boxes/:id/aws-identity  short-lived identity proof boxd exchanges at STS for the customer role's temporary credentials (Bearer boot/claim token)
//   POST /v1/internal/boxes/:id/wake       edge wakes a frozen box for someone opening its page in a browser (X-Internal-Token), see wake.go
//   POST /v1/internal/events               EC2 events from an EventBridge API destination (X-Event-Token)
//   POST /internal/api-keys/verify         log service verifies an API key (X-Log-Service-Token), returns {tenant, plan, member}
//   /internal/feedback                     team management of usage feedback (X-Internal-Token), see internal_feedback.go

type InternalAPI struct {
	svc           *Service
	keys          KeyVerifier
	eventToken    string
	internalToken string
	// logServiceToken is the service secret the log service sends to /internal/api-keys/verify (LOG_SERVICE_TOKEN); when unset, every call is rejected.
	logServiceToken string
	// egressGatewayToken is the token the egress gateway sends when syncing (EGRESS_GATEWAY_TOKEN); when unset, every call is rejected.
	egressGatewayToken string
	tunnels            TunnelDialer
	open               openTunnels
}

func NewInternalAPI(svc *Service, keys KeyVerifier, eventToken, internalToken string) *InternalAPI {
	return &InternalAPI{svc: svc, keys: keys, eventToken: eventToken, internalToken: internalToken}
}

// SetLogServiceToken sets the log service's service secret.
func (a *InternalAPI) SetLogServiceToken(token string) { a.logServiceToken = token }

// SetEgressGatewayToken sets the token used for egress gateway sync.
func (a *InternalAPI) SetEgressGatewayToken(token string) { a.egressGatewayToken = token }

func (a *InternalAPI) Register(r gin.IRouter) {
	r.POST("/v1/internal/boxes/:id/report", a.report)
	r.POST("/v1/internal/boxes/:id/heartbeat", a.heartbeat)
	r.POST("/v1/internal/boxes/:id/devices/:deviceId/wake", a.wakeDevice)
	r.GET("/v1/internal/boxes/:id/tunnel", a.tunnel)
	r.GET("/v1/internal/boxes/:id/aws-identity", a.awsIdentity)
	r.POST("/v1/internal/boxes/:id/wake", a.wake)
	r.POST("/v1/internal/events", a.events)
	r.POST("/internal/api-keys/verify", a.verifyKey)
	r.POST("/internal/egress-ips/adopt", a.adoptEgressIP)
	r.POST("/internal/egress-ips/hold", a.holdEgressIP)
	r.POST("/internal/egress-ips", a.provisionEgressIP)
	// Egress gateway (egressgw): reports proxy usage and pulls the accounts attached to it.
	r.POST("/v1/internal/egress-gateways/:id/sync", a.egressGatewaySync)
	a.registerFeedback(r)
	// microVM hosts (hostd): check-in and heartbeat; registering a host returns its token.
	r.POST("/v1/internal/hosts/:id/report", a.hostReport)
	r.POST("/v1/internal/hosts/:id/heartbeat", a.hostReport)
	r.POST("/internal/hosts", a.createHost)
	r.GET("/internal/hosts", a.listHosts)
	// Device pool (deviced): pull protocol; reports full state and gets back the lists of devices to start and to release.
	r.POST("/v1/internal/device-hosts/:id/report", a.deviceHostReport)
	r.POST("/internal/device-hosts", a.createDeviceHost)
	r.GET("/internal/device-hosts", a.listDeviceHosts)
}

func tokenEqual(a, b string) bool {
	return a != "" && b != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// boxFromBoot accepts the boot token (bootToken is derived from the box id) or the box's claim token, and returns the box.
func (a *InternalAPI) boxFromBoot(c *gin.Context) *Box {
	id := c.Param("id")
	token := BearerToken(c.Request)
	b, err := a.svc.store.Get(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "unknown box"})
		return nil
	}
	if !a.svc.signer.BootTokenMatches(id, token) && !tokenEqual(b.BoxToken, token) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "bad token"})
		return nil
	}
	return b
}

func (a *InternalAPI) report(c *gin.Context) {
	b := a.boxFromBoot(c)
	if b == nil {
		return
	}
	var rep Report
	if err := c.ShouldBindJSON(&rep); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body: " + err.Error()})
		return
	}
	if rep.PrivateIP == "" || rep.InstanceID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "privateIp and instanceId are required"})
		return
	}
	if Final(b.Status) {
		c.JSON(http.StatusGone, gin.H{"error": "box is " + b.Status, "status": b.Status})
		return
	}
	if b.InstanceID != "" && b.InstanceID != rep.InstanceID {
		c.JSON(http.StatusConflict, gin.H{"error": "instance id does not match this box"})
		return
	}
	ctx := c.Request.Context()
	// On a microVM, the IP boxd reports is the in-box address and the placement layer writes the endpoint; only EC2 uses the reported IP.
	var err error
	if b.PlacementKind == PlacementMicroVM {
		err = a.svc.store.ReportIdentity(ctx, b.ID, rep.PublicIP, rep.AZ, rep.InstanceType, rep.BoxdVersion, rep.Features)
	} else {
		err = a.svc.store.Report(ctx, b.ID, rep.PrivateIP, rep.PublicIP, rep.AZ, rep.InstanceType, rep.BoxdVersion, rep.Features)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	fresh, err := a.svc.store.Get(ctx, b.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	log.Printf("[boxes] box %s reported instance=%s ip=%s public=%s boxd=%s features=%v placement=%s", b.ID, rep.InstanceID, rep.PrivateIP, rep.PublicIP, rep.BoxdVersion, rep.Features, b.PlacementKind)
	if fresh.Status == StatusClaimed && fresh.ReadyAt == nil && fresh.Reported() {
		a.svc.ClaimReported(fresh)
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "status": fresh.Status})
}

func (a *InternalAPI) heartbeat(c *gin.Context) {
	b := a.boxFromBoot(c)
	if b == nil {
		return
	}
	var h Health
	if err := c.ShouldBindJSON(&h); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body: " + err.Error()})
		return
	}
	ctx := c.Request.Context()
	if Final(b.Status) {
		c.JSON(http.StatusGone, gin.H{"error": "box is " + b.Status, "status": b.Status})
		return
	}
	if err := a.svc.store.HeartbeatBoxd(ctx, b.ID, h.BoxdVersion, h.Features, h.ScreenInUse, h.ScreenStillSec); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	a.svc.NoteDeviceUse(ctx, b, h.Devices)
	action := ""
	switch {
	case h.Interrupted != nil:
		action = "interrupted"
		if err := a.svc.MarkInterrupted(ctx, b, "spot: "+h.Interrupted.Reason); err != nil {
			log.Printf("[boxes] heartbeat interrupted %s: %v", b.ID, err)
		}
	case (h.State == "terminated" || h.State == "stopping") && Active(b.Status):
		action = "stopped"
		reason := h.StopReason
		if reason == "" {
			reason = "box shut down"
		}
		if err := a.svc.reclaim(ctx, b, reason); err != nil {
			log.Printf("[boxes] heartbeat stop %s: %v", b.ID, err)
		}
	case (h.State == "spare" || h.State == "booting") && (Operable(b.Status) || (b.Status == StatusClaimed && b.Reported())):
		action = "reclaim"
		a.svc.ClaimReported(b)
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "status": b.Status, "action": action})
}

// wakeDevice handles psbx-ios in the box finding a frozen iPhone: boxd calls it every few seconds; a frozen device is queued to
// start again. Returns ready, waking, queued or gone.
func (a *InternalAPI) wakeDevice(c *gin.Context) {
	b := a.boxFromBoot(c)
	if b == nil {
		return
	}
	if !Operable(b.Status) {
		c.JSON(http.StatusOK, DeviceWake{State: DeviceWakeGone, Message: "box is " + b.Status})
		return
	}
	w, err := a.svc.WantDevice(c.Request.Context(), b, c.Param("deviceId"))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, w)
}

func (a *InternalAPI) events(c *gin.Context) {
	if !tokenEqual(a.eventToken, c.GetHeader("X-Event-Token")) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "bad event token"})
		return
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ev, err := ParseEC2Event(raw)
	if errors.Is(err, ErrEventIgnored) {
		c.JSON(http.StatusOK, gin.H{"ok": true, "ignored": ev.DetailType})
		return
	}
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ctx := c.Request.Context()
	b, err := a.svc.store.GetByInstance(ctx, ev.InstanceID)
	if errors.Is(err, ErrNotFound) {
		c.JSON(http.StatusOK, gin.H{"ok": true, "ignored": "unknown instance " + ev.InstanceID})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	reason := ev.InterruptionReason()
	switch {
	case reason == "":
		log.Printf("[boxes] event %s for box %s (%s): no action", ev.DetailType, b.ID, ev.InstanceID)
		c.JSON(http.StatusOK, gin.H{"ok": true, "box": b.ID, "action": "none"})
	case Final(b.Status) || b.Status == StatusStopping:
		c.JSON(http.StatusOK, gin.H{"ok": true, "box": b.ID, "action": "none", "status": b.Status})
	default:
		if err := a.svc.MarkInterrupted(ctx, b, reason); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "box": b.ID, "action": "interrupted"})
	}
}

// verifyKey lets the log service identify a psbx_ key: returns the tenant, plan, and the member id of the linked member account
// (member, which the log service uses as the owner; omitted when no account is linked).
// A wrong service secret returns 403 (so the log service knows the two sides' secrets disagree); an unknown key returns 401.
func (a *InternalAPI) verifyKey(c *gin.Context) {
	if !tokenEqual(a.logServiceToken, c.GetHeader("X-Log-Service-Token")) {
		c.JSON(http.StatusForbidden, gin.H{"error": "bad log service token"})
		return
	}
	var body struct {
		Key string `json:"key"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Key == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "key is required"})
		return
	}
	p, err := a.keys.VerifyKey(c.Request.Context(), body.Key)
	if errors.Is(err, ErrUnauthorized) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	out := gin.H{"tenant": p.TenantID, "plan": p.Plan}
	member, err := a.svc.TenantMember(c.Request.Context(), p.TenantID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if member != "" {
		out["member"] = member
	}
	c.JSON(http.StatusOK, out)
}

func (a *InternalAPI) awsIdentity(c *gin.Context) {
	b := a.boxFromBoot(c)
	if b == nil {
		return
	}
	id, err := a.svc.AWSIdentity(c.Request.Context(), b)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, id)
}
