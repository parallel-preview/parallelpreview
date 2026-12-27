package boxes

import (
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// persist_rest.go — REST for the account's persistent folders and dedicated egress IP:
//
//	GET    /v1/persist                         the account's folders (name, size, last saved, which box mounts it)
//	DELETE /v1/persist/{name}                  delete a folder and its saved content (not while mounted)
//	PUT    /v1/persist/{name}/content          replace the content without a box (body is a tar.gz whose top level is the folder's contents)
//	GET    /v1/persist/{name}/content          download URL of the current copy (one hour)
//	POST   /v1/boxes/{id}/persist/{name}       mount a folder on a running box (restored to /persist/<name>)
//	POST   /v1/boxes/{id}/persist/{name}/save  save now
//	DELETE /v1/boxes/{id}/persist/{name}       save and unmount (it can then be mounted on another box)
//	GET    /v1/egress-ip                       the account's fixed egress IP (null if none)
//	POST   /v1/egress-ip                       the same; 403 if there is none
//	POST   /v1/egress-ip/proxy                 {"rotate":bool} attach it to a gateway, return {publicIp, proxyUrl} (with egress credentials); 403 if there is none
//	DELETE /v1/egress-ip                       return it to AWS (one assigned later is a different address; the egress credentials stop working too)
//	PUT    /v1/boxes/{id}/egress               {"mode":"dedicated"|"shared"}: change a running box's egress

func (a *REST) registerPersist(v1 *gin.RouterGroup) {
	v1.GET("/persist", a.listPersist)
	v1.DELETE("/persist/:name", a.deletePersist)
	v1.PUT("/persist/:name/content", a.putPersistContent)
	v1.GET("/persist/:name/content", a.getPersistContent)
	v1.POST("/boxes/:id/persist/:name", a.attachPersist)
	v1.POST("/boxes/:id/persist/:name/save", a.savePersist)
	v1.DELETE("/boxes/:id/persist/:name", a.detachPersist)
	v1.GET("/egress-ips", a.listEgressResources)
	v1.POST("/egress-ips", a.ensureEgressResource)
	v1.GET("/egress-ips/:resourceId", a.getEgressResource)
	v1.DELETE("/egress-ips/:resourceId", a.releaseEgressResource)
	v1.GET("/egress-ip", a.getEgressIP)
	v1.POST("/egress-ip", a.useEgressIP)
	v1.POST("/egress-ip/proxy", a.egressProxy)
	v1.DELETE("/egress-ip", a.releaseEgressIP)
	v1.PUT("/boxes/:id/egress", a.setBoxEgress)
}

func (a *REST) listPersist(c *gin.Context) {
	list, err := a.svc.ListPersistFolders(c.Request.Context(), principal(c).TenantID)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"folders": list})
}

func (a *REST) deletePersist(c *gin.Context) {
	if err := a.svc.DeletePersistFolder(c.Request.Context(), principal(c).TenantID, c.Param("name")); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "name": c.Param("name")})
}

func (a *REST) putPersistContent(c *gin.Context) {
	v, err := a.svc.PutPersistContent(c.Request.Context(), principal(c).TenantID, c.Param("name"), c.Request.Body)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, v)
}

func (a *REST) getPersistContent(c *gin.Context) {
	url, until, err := a.svc.PersistContentURL(c.Request.Context(), principal(c).TenantID, c.Param("name"))
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"url": url, "expiresAt": until.UTC().Format(time.RFC3339)})
}

func (a *REST) attachPersist(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	v, err := a.svc.AttachPersistToBox(c.Request.Context(), b, c.Param("name"))
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, v)
}

func (a *REST) savePersist(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	v, err := a.svc.SavePersistOfBox(c.Request.Context(), b, c.Param("name"))
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, v)
}

func (a *REST) detachPersist(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	v, err := a.svc.DetachPersistFromBox(c.Request.Context(), b, c.Param("name"))
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, v)
}

func (a *REST) getEgressIP(c *gin.Context) {
	e, err := a.svc.TenantEgressIP(c.Request.Context(), principal(c).TenantID)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"egressIp": egressIPView(e)})
}

func (a *REST) useEgressIP(c *gin.Context) {
	e, err := a.svc.selectEgressResource(c.Request.Context(), principal(c).TenantID, "default")
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"egressIp": egressIPView(e)})
}

// egressProxy: the body may be empty; {"rotate": true} issues new credentials and the old ones stop working immediately.
func (a *REST) egressProxy(c *gin.Context) {
	var body struct {
		Rotate bool `json:"rotate"`
	}
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&body); err != nil && !errors.Is(err, io.EOF) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "body: " + err.Error()})
			return
		}
	}
	p, err := a.svc.EgressProxyFor(c.Request.Context(), principal(c).TenantID, body.Rotate)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, p)
}

func (a *REST) releaseEgressIP(c *gin.Context) {
	e, err := a.svc.ReleaseTenantEgressResource(c.Request.Context(), principal(c).TenantID, "default")
	if err != nil {
		WriteError(c, err)
		return
	}
	out := gin.H{"ok": true}
	if e != nil {
		out["released"] = e.PublicIP
	}
	c.JSON(http.StatusOK, out)
}

func (a *REST) setBoxEgress(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	var body struct {
		Mode     string `json:"mode"`
		EgressID string `json:"egressId"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body: " + err.Error()})
		return
	}
	b, err := a.svc.SetBoxEgressResource(c.Request.Context(), b, body.Mode, normalizedEgressID(body.EgressID))
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, a.svc.EgressStatus(c.Request.Context(), b))
}
