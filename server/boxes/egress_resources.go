package boxes

import (
	"context"
	"errors"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
)

var egressResourceIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)

func normalizedEgressID(id string) string {
	if id == "" {
		return "default"
	}
	return id
}
func egressUsername(e *EgressIP) string {
	if normalizedEgressID(e.ResourceID) == "default" {
		return e.TenantID
	}
	return e.TenantID + "~" + e.ResourceID
}
func (s *Service) TenantEgressResource(ctx context.Context, tenant, id string) (*EgressIP, error) {
	id = normalizedEgressID(id)
	if !egressResourceIDPattern.MatchString(id) {
		return nil, userErr(400, "invalid fixed IP resource id")
	}
	e, err := s.store.ActiveEgressResource(ctx, tenant, id)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return e, err
}
func (a *REST) listEgressResources(c *gin.Context) {
	resources, err := a.svc.store.ListActiveEgressIPs(c.Request.Context(), principal(c).TenantID)
	if err != nil {
		WriteError(c, err)
		return
	}
	out := []*EgressIPView{}
	for _, e := range resources {
		out = append(out, egressIPView(e))
	}
	c.JSON(http.StatusOK, gin.H{"egressIps": out})
}
func (a *REST) getEgressResource(c *gin.Context) {
	e, err := a.svc.TenantEgressResource(c.Request.Context(), principal(c).TenantID, c.Param("resourceId"))
	if err != nil {
		WriteError(c, err)
		return
	}
	if e == nil {
		c.JSON(404, gin.H{"error": "fixed IP resource not found"})
		return
	}
	c.JSON(200, gin.H{"egressIp": egressIPView(e)})
}

// ensureEgressResource is POST /v1/egress-ips: this fixed IP of the account. When the account has none, only the one a plan includes (default) is assigned, and only for
// a request whose plan the operator's backend checked (Principal.FixedIP), in region (empty is the region control runs in).
func (a *REST) ensureEgressResource(c *gin.Context) {
	var req struct {
		ID     string `json:"id"`
		Region string `json:"region"`
	}
	if c.ShouldBindJSON(&req) != nil || !egressResourceIDPattern.MatchString(req.ID) {
		c.JSON(400, gin.H{"error": "a stable fixed IP resource id is required"})
		return
	}
	ctx, p := c.Request.Context(), principal(c)
	var e *EgressIP
	var err error
	if p.FixedIP && req.ID == "default" {
		e, err = a.svc.EnsureEgressResource(ctx, p.TenantID, req.ID, req.Region)
	} else {
		e, err = a.svc.selectEgressResource(ctx, p.TenantID, req.ID)
	}
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(200, gin.H{"egressIp": egressIPView(e)})
}
func (a *REST) releaseEgressResource(c *gin.Context) {
	e, err := a.svc.ReleaseTenantEgressResource(c.Request.Context(), principal(c).TenantID, c.Param("resourceId"))
	if err != nil {
		WriteError(c, err)
		return
	}
	if e == nil {
		c.JSON(404, gin.H{"error": "fixed IP resource not found"})
		return
	}
	c.JSON(200, gin.H{"released": e.PublicIP})
}

// selectEgressResource is the fixed IP the account wants, attached to a gateway. No new one is assigned here: fixed IPs are all assigned by the operator's backend, default being the plan's
// (ensureEgressResource) and the others bought ones (POST /internal/egress-ips), which cannot be picked past their paid-up date. Without one it fails, saying which the account has and
// how the plan's one comes (FixedIPWording); every refusal writes a log line saying which account wanted which one and why.
func (s *Service) selectEgressResource(ctx context.Context, tenantID, resourceID string) (*EgressIP, error) {
	id := normalizedEgressID(resourceID)
	refuse := func(status int, format string, args ...any) (*EgressIP, error) {
		err := userErr(status, format, args...)
		log.Printf("[egress-ips] tenant %s gets no fixed IP %q: %v", tenantID, id, err)
		return nil, err
	}
	e, err := s.TenantEgressResource(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if e != nil {
		if s.pastPaidPeriod(e) {
			return refuse(409, "the fixed IP %q is past its paid period, so nothing leaves from it. %s within %s of its end, it works again at the same address", id, FixedIPWording.Renewed, humanDuration(paidEgressGrace))
		}
		if e, err = s.useEgressIP(ctx, e); err != nil || e != nil {
			return e, err
		}
	}
	resources, err := s.store.ListActiveEgressIPs(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range resources {
		ids = append(ids, e.ResourceID)
	}
	slices.Sort(ids)
	has := strings.Join(ids, ", ")
	switch {
	case id != "default" && has != "":
		return refuse(404, "the account has no fixed IP %q; it has %s", id, has)
	case id != "default":
		return refuse(404, "the account has no fixed IP %q", id)
	case has != "":
		return refuse(403, "the account has no fixed IP from a plan, only bought ones: %s. A box uses one of those by its id (egressId)", has)
	}
	return refuse(403, "the account has no fixed IP. %s", FixedIPWording.HowToGet)
}

// FixedIPWording is what people and agents are told about where fixed IPs come from. A server of your own has no plans: whoever runs it
// assigns them (POST /internal/egress-ips for bought ones, a token with the fixedIp claim for the plan's one). The hosted service sets its own
// wording (which plans include one, where it is renewed) before the MCP server is built.
var FixedIPWording = struct {
	// HowToGet follows "the account has no fixed IP." when a box, PUT egress or the proxy wants one.
	HowToGet string
	// Describe is the sentence in sandbox_start's egress description saying how an account gets one; no double quotes.
	Describe string
	// Renewed starts the sentence saying a bought one past its paid period works again when renewed in time.
	Renewed string
}{
	HowToGet: "Fixed IPs are assigned to accounts by whoever runs this server; until the account has one, use shared egress",
	Describe: "Whoever runs the server assigns it to the account",
	Renewed:  "Renewed",
}

// boxEgressIP is the fixed IP a dedicated box uses (recording it as used now): the one it recorded; if that one was taken back (idle, or given back by the account), the account's current one with the same id,
// recorded instead; nil if the account has none either. No new one is assigned here: only the operator assigns fixed IPs. A bought one past its paid-up date is still reattached, and the gateway holds its outbound connections.
func (s *Service) boxEgressIP(ctx context.Context, b *Box) (*EgressIP, error) {
	e, err := s.store.EgressIPByAllocation(ctx, b.EgressAllocationID)
	if err == nil {
		if e, err = s.useEgressIP(ctx, e); err != nil || e != nil {
			return e, err
		}
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if e, err = s.TenantEgressResource(ctx, b.TenantID, b.EgressID); err != nil || e == nil {
		return nil, err
	}
	if e, err = s.useEgressIP(ctx, e); err != nil || e == nil {
		return nil, err
	}
	if err := s.store.PinBoxEgress(ctx, b.ID, e.AllocationID); err != nil {
		return nil, err
	}
	b.EgressAllocationID = e.AllocationID
	return e, nil
}

// preparePinnedEgress checks, before a stopped dedicated box is restored, that the fixed IP it uses is on a gateway and an egress credential can be issued; if it cannot attach the box is not restored.
// One with no fixed IP to use is still restored, and moves to the ordinary egress on its host (connectEgress).
func (s *Service) preparePinnedEgress(ctx context.Context, b *Box) error {
	e, err := s.boxEgressIP(ctx, b)
	if err != nil || e == nil {
		return err
	}
	_, err = s.EgressProxyForAllocation(ctx, b.TenantID, e.AllocationID, false)
	return err
}

// connectEgress attaches a box's egress once it is on a host (claimed at start, resumed, restored, moved): through the gateway when it has a fixed IP to use (applyEgress), otherwise the ordinary egress.
// A dedicated box moved to another host has its outbound connections held by that host's hostd until here; one not attached is attached on the next call (ensureEgress).
func (s *Service) connectEgress(ctx context.Context, b *Box) error {
	if b.Egress != EgressDedicated {
		return nil
	}
	e, err := s.boxEgressIP(ctx, b)
	if err != nil {
		return err
	}
	if e != nil {
		return s.applyEgress(ctx, b)
	}
	if err := s.useSharedEgress(ctx, b); err != nil {
		return err
	}
	log.Printf("[egress] box %s: its fixed IP went back to AWS while it was stopped; it uses shared egress now", b.ID)
	s.recordNow(ctx, b, eventFields{Kind: EventStart, Summary: "its fixed IP was given back while it was stopped: it leaves from its host's shared address now"})
	return nil
}
