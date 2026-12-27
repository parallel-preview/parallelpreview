package boxes

import (
	"database/sql"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/parallel-preview/parallelpreview/server/brand"
)

// internal_egress.go — internal endpoints for fixed egress IPs:
//   - POST /internal/egress-ips/adopt (X-Internal-Token): records an Elastic IP transferred from another AWS account as an account's fixed egress IP
//     (e.g. a fixed IP a linked member account already had moves into this deployment, so the member's sign-in location stays the same). The account is given by tenantId,
//     or by a linked member id (memberId, resolved to the account through member_bindings). The address must already be in this AWS account and not associated with anything.
//     memberId accepts production members only: a dev: member (from the member service's test site) gets 400; to move one, use tenantId.
//   - POST /internal/egress-ips/hold (X-Internal-Token): {memberId or tenantId, until}; the fixed IP of a member whose plan includes it is not reclaimed
//     when idle until `until`; the operator's billing side extends it when it rechecks eligibility every hour. dev: members are accepted too (for test-site verification).
//   - POST /internal/egress-ips (X-Internal-Token): {memberId, resourceId, region, until}: the operator assigns a member a fixed IP they bought,
//     kept until the paid-up `until`; calling again returns the same address and only changes until. default, the one a plan includes, is not assigned here. dev: members are accepted too.
//   - POST /v1/internal/egress-gateways/{id}/sync (Authorization: Bearer EGRESS_GATEWAY_TOKEN): an egress gateway reports each account's proxy usage
//     and pulls the accounts attached to it (private IP and the hash of the egress credential).

func (a *InternalAPI) adoptEgressIP(c *gin.Context) {
	if !tokenEqual(a.internalToken, c.GetHeader("X-Internal-Token")) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "bad internal token"})
		return
	}
	var body struct {
		TenantID     string `json:"tenantId"`
		MemberID     string `json:"memberId"`
		AllocationID string `json:"allocationId"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || !strings.HasPrefix(body.AllocationID, "eipalloc-") || (body.TenantID == "") == (body.MemberID == "") || strings.HasPrefix(body.MemberID, DevMemberPrefix) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body: {allocationId: \"eipalloc-…\", and tenantId or memberId}"})
		return
	}
	tenant := body.TenantID
	if body.MemberID != "" {
		var ok bool
		if tenant, ok = a.tenantOfMember(c, body.MemberID); !ok {
			return
		}
	}
	e, err := a.svc.AdoptEgressIP(c.Request.Context(), tenant, body.AllocationID)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"tenantId": tenant, "egressIp": egressIPView(e)})
}

// tenantOfMember finds the account bound to a linked member through member_bindings; if none, or the account was deleted, it responds 404 (the response is already written).
func (a *InternalAPI) tenantOfMember(c *gin.Context, memberID string) (string, bool) {
	var tenant string
	err := a.svc.store.db.QueryRowContext(c.Request.Context(), `SELECT b.tenant_id FROM member_bindings b JOIN tenants t ON t.id = b.tenant_id
		WHERE b.member_id = $1 AND t.deleted_at IS NULL`, memberID).Scan(&tenant)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "member " + memberID + " has no " + brand.Name + " account yet"})
		return "", false
	}
	if err != nil {
		WriteError(c, err)
		return "", false
	}
	return tenant, true
}

// maxEgressHold is the furthest ahead one hold may reach.
const maxEgressHold = 400 * 24 * time.Hour

func (a *InternalAPI) holdEgressIP(c *gin.Context) {
	if !tokenEqual(a.internalToken, c.GetHeader("X-Internal-Token")) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "bad internal token"})
		return
	}
	var body struct {
		ResourceID string    `json:"resourceId"`
		TenantID   string    `json:"tenantId"`
		MemberID   string    `json:"memberId"`
		Until      time.Time `json:"until"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || (body.TenantID == "") == (body.MemberID == "") || body.Until.IsZero() {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body: {until: RFC3339, and tenantId or memberId}"})
		return
	}
	if body.Until.After(time.Now().Add(maxEgressHold)) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "until is too far ahead (at most 400 days)"})
		return
	}
	tenant := body.TenantID
	if body.MemberID != "" {
		var ok bool
		if tenant, ok = a.tenantOfMember(c, body.MemberID); !ok {
			return
		}
	}
	e, err := a.svc.HoldEgressResource(c.Request.Context(), tenant, normalizedEgressID(body.ResourceID), body.Until)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"tenantId": tenant, "publicIp": e.PublicIP, "holdUntil": e.HoldUntil.UTC().Format(time.RFC3339)})
}

func (a *InternalAPI) provisionEgressIP(c *gin.Context) {
	if !tokenEqual(a.internalToken, c.GetHeader("X-Internal-Token")) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "bad internal token"})
		return
	}
	var body struct {
		ResourceID string    `json:"resourceId"`
		MemberID   string    `json:"memberId"`
		Region     string    `json:"region"`
		Until      time.Time `json:"until"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.MemberID == "" || normalizedEgressID(body.ResourceID) == "default" ||
		!egressResourceIDPattern.MatchString(body.ResourceID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body: {memberId, resourceId: the id of the fixed IP the member bought (not \"default\"), region, until: RFC3339}"})
		return
	}
	now := a.svc.now()
	if !body.Until.After(now) || body.Until.After(now.Add(maxEgressHold)) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "until must be in the future, at most 400 days ahead"})
		return
	}
	tenant, ok := a.tenantOfMember(c, body.MemberID)
	if !ok {
		return
	}
	e, err := a.svc.ProvisionEgressResource(c.Request.Context(), tenant, body.ResourceID, body.Region, body.Until)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"tenantId": tenant, "egressIp": egressIPView(e), "holdUntil": e.HoldUntil.UTC().Format(time.RFC3339)})
}

func (a *InternalAPI) egressGatewaySync(c *gin.Context) {
	if !tokenEqual(a.egressGatewayToken, BearerToken(c.Request)) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "bad gateway token"})
		return
	}
	var body struct {
		Usage    []GatewayUsage `json:"usage"`
		LocalIPs []string       `json:"localIps"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body: " + err.Error()})
		return
	}
	accounts, err := a.svc.GatewaySync(c.Request.Context(), c.Param("id"), body.Usage)
	if err != nil {
		WriteError(c, err)
		return
	}
	// A private IP assigned to an account is missing from the gateway's interfaces: every connection the gateway makes for that account will fail (infra did not assign it, or the ENI is not attached)
	if len(body.LocalIPs) > 0 {
		have := map[string]bool{}
		for _, ip := range body.LocalIPs {
			have[ip] = true
		}
		for _, acc := range accounts {
			if !have[acc.PrivateIP] && missingIPAlertDue(c.Param("id")+"/"+acc.PrivateIP) {
				log.Printf("[egress-ips] ALERT gateway %s does not have %s (tenant %s) on its interfaces", c.Param("id"), acc.PrivateIP, acc.TenantID)
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"accounts": accounts})
}

// missingIPAlerts: gateways sync every 5 seconds; alerts for the same address are logged at most once an hour.
var missingIPAlerts sync.Map

func missingIPAlertDue(key string) bool {
	now := time.Now()
	if v, ok := missingIPAlerts.Load(key); ok && now.Sub(v.(time.Time)) < time.Hour {
		return false
	}
	missingIPAlerts.Store(key, now)
	return true
}
