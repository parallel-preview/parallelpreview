package boxes

import (
	"context"
	"errors"
	"net/http"
	"regexp"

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
func (a *REST) ensureEgressResource(c *gin.Context) {
	var req struct {
		ID      string `json:"id"`
		Managed bool   `json:"managed"`
		Region  string `json:"region"`
	}
	if c.ShouldBindJSON(&req) != nil || !egressResourceIDPattern.MatchString(req.ID) {
		c.JSON(400, gin.H{"error": "a stable fixed IP resource id is required"})
		return
	}
	e, err := a.svc.EnsureEgressResource(c.Request.Context(), principal(c).TenantID, req.ID, req.Region)
	if err != nil {
		WriteError(c, err)
		return
	}
	if req.Managed {
		if _, err = a.svc.store.db.ExecContext(c.Request.Context(), `UPDATE egress_ips SET managed=true WHERE tenant_id=$1 AND resource_id=$2 AND released_at IS NULL`, principal(c).TenantID, req.ID); err != nil {
			WriteError(c, err)
			return
		}
	}
	c.JSON(200, gin.H{"egressIp": egressIPView(e)})
}
func (a *REST) releaseEgressResource(c *gin.Context) {
	ctx := c.Request.Context()
	tenant, id := principal(c).TenantID, c.Param("resourceId")
	e, err := a.svc.TenantEgressResource(ctx, tenant, id)
	if err != nil {
		WriteError(c, err)
		return
	}
	if e == nil {
		c.JSON(404, gin.H{"error": "fixed IP resource not found"})
		return
	}
	if a.svc.egress == nil {
		WriteError(c, a.svc.egressUnavailable())
		return
	}
	unlock := a.svc.egress.lock(e.AllocationID)
	defer unlock()
	var used bool
	if err = a.svc.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM boxes WHERE tenant_id=$1 AND egress_id=$2 AND egress='dedicated' AND status IN `+activeBoxStatuses+`)`, tenant, id).Scan(&used); err != nil {
		WriteError(c, err)
		return
	}
	if used {
		c.JSON(409, gin.H{"error": "fixed IP resource is in use"})
		return
	}
	if err = a.svc.releaseAddress(ctx, e); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(200, gin.H{"released": e.PublicIP})
}

func (s *Service) preparePinnedEgress(ctx context.Context, b *Box) error {
	_, err := s.EgressProxyForAllocation(ctx, b.TenantID, b.EgressAllocationID, false)
	return err
}
