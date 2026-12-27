package envs

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// rest.go — /v1/environments and /v1/aws (tenant identity, same as /v1/boxes), plus /v1/connector where connectors attach (connection token).

type REST struct {
	svc   *Service
	relay *Relay
	auth  boxes.Authenticator
}

func NewREST(svc *Service, relay *Relay, auth boxes.Authenticator) *REST {
	return &REST{svc: svc, relay: relay, auth: auth}
}

func (a *REST) Register(r gin.IRouter) {
	r.GET("/v1/connector", a.relay.ConnectorHandler)

	v1 := r.Group("/v1", boxes.TenantMiddleware(a.auth))
	v1.GET("/environments", a.listEnvironments)
	v1.POST("/environments", a.createEnvironment)
	v1.GET("/environments/:env", a.getEnvironment)
	v1.PUT("/environments/:env", a.updateEnvironment)
	v1.DELETE("/environments/:env", a.deleteEnvironment)
	v1.POST("/environments/:env/connections", a.createConnection)
	v1.DELETE("/environments/:env/connections/:id", a.deleteConnection)
	v1.POST("/environments/:env/connections/:id/token", a.rotateToken)
	v1.PUT("/environments/:env/connections/:id/endpoints", a.setEndpoints)
	v1.GET("/environments/:env/suggested-endpoints", a.suggestedEndpoints)
	v1.GET("/environments/:env/services", a.listServices)
	v1.PUT("/environments/:env/services/:name", a.putService)
	v1.POST("/environments/:env/services/import", a.importService)
	v1.POST("/environments/:env/services/:name/sync", a.syncService)
	v1.DELETE("/environments/:env/services/:name", a.deleteService)
	v1.GET("/aws", a.getAWS)
	v1.PUT("/aws", a.putAWS)
	v1.DELETE("/aws", a.deleteAWS)
	v1.GET("/aws/ecs/services", a.listECS)
}

func tenant(c *gin.Context) string { return boxes.PrincipalOf(c).TenantID }

func bind(c *gin.Context, v any) bool {
	if err := c.ShouldBindJSON(v); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body: " + err.Error()})
		return false
	}
	return true
}

func (a *REST) viewOf(c *gin.Context, name string) {
	e, err := a.svc.Environment(c.Request.Context(), tenant(c), name)
	if err != nil {
		boxes.WriteError(c, err)
		return
	}
	v, err := a.svc.View(c.Request.Context(), e)
	if err != nil {
		boxes.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, v)
}

func (a *REST) listEnvironments(c *gin.Context) {
	list, err := a.svc.Views(c.Request.Context(), tenant(c))
	if err != nil {
		boxes.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"environments": list})
}

func (a *REST) createEnvironment(c *gin.Context) {
	var body struct {
		Name            string `json:"name"`
		ExternalBaseURL string `json:"externalBaseUrl"`
	}
	if !bind(c, &body) {
		return
	}
	e, err := a.svc.CreateEnvironment(c.Request.Context(), tenant(c), body.Name, body.ExternalBaseURL)
	if err != nil {
		boxes.WriteError(c, err)
		return
	}
	a.viewOf(c, e.Name)
}

func (a *REST) getEnvironment(c *gin.Context) { a.viewOf(c, c.Param("env")) }

func (a *REST) updateEnvironment(c *gin.Context) {
	var body struct {
		ExternalBaseURL *string `json:"externalBaseUrl"`
		AWSRoleARN      *string `json:"awsRoleArn"`
		AWSRegion       *string `json:"awsRegion"`
	}
	if !bind(c, &body) {
		return
	}
	e, err := a.svc.UpdateEnvironment(c.Request.Context(), tenant(c), c.Param("env"),
		EnvironmentPatch{ExternalBaseURL: body.ExternalBaseURL, AWSRoleARN: body.AWSRoleARN, AWSRegion: body.AWSRegion})
	if err != nil {
		boxes.WriteError(c, err)
		return
	}
	a.viewOf(c, e.Name)
}

func (a *REST) deleteEnvironment(c *gin.Context) {
	if err := a.svc.DeleteEnvironment(c.Request.Context(), tenant(c), c.Param("env")); err != nil {
		boxes.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

type tokenResponse struct {
	Connection *ConnectionView `json:"connection,omitempty"`
	Token      string          `json:"token"`
	RunCommand string          `json:"runCommand"`
}

func (a *REST) connectionView(ctx context.Context, env, id string, tenantID string) *ConnectionView {
	e, err := a.svc.Environment(ctx, tenantID, env)
	if err != nil {
		return nil
	}
	v, err := a.svc.View(ctx, e)
	if err != nil {
		return nil
	}
	for i := range v.Connections {
		if v.Connections[i].ID == id {
			return &v.Connections[i]
		}
	}
	return nil
}

func (a *REST) createConnection(c *gin.Context) {
	var body struct {
		Name string `json:"name"`
	}
	if !bind(c, &body) {
		return
	}
	conn, token, err := a.svc.CreateConnection(c.Request.Context(), tenant(c), c.Param("env"), body.Name)
	if err != nil {
		boxes.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, tokenResponse{Connection: a.connectionView(c.Request.Context(), c.Param("env"), conn.ID, tenant(c)), Token: token, RunCommand: a.svc.RunCommand(token)})
}

func (a *REST) deleteConnection(c *gin.Context) {
	if err := a.svc.DeleteConnection(c.Request.Context(), tenant(c), c.Param("env"), c.Param("id")); err != nil {
		boxes.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (a *REST) rotateToken(c *gin.Context) {
	token, err := a.svc.RotateConnectionToken(c.Request.Context(), tenant(c), c.Param("env"), c.Param("id"))
	if err != nil {
		boxes.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, tokenResponse{Connection: a.connectionView(c.Request.Context(), c.Param("env"), c.Param("id"), tenant(c)), Token: token, RunCommand: a.svc.RunCommand(token)})
}

func (a *REST) setEndpoints(c *gin.Context) {
	var body struct {
		Endpoints []Endpoint `json:"endpoints"`
	}
	if !bind(c, &body) {
		return
	}
	if _, err := a.svc.SetEndpoints(c.Request.Context(), tenant(c), c.Param("env"), c.Param("id"), body.Endpoints); err != nil {
		boxes.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, a.connectionView(c.Request.Context(), c.Param("env"), c.Param("id"), tenant(c)))
}

func (a *REST) suggestedEndpoints(c *gin.Context) {
	list, err := a.svc.SuggestEndpoints(c.Request.Context(), tenant(c), c.Param("env"))
	if err != nil {
		boxes.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"endpoints": list})
}

func (a *REST) listServices(c *gin.Context) {
	e, err := a.svc.Environment(c.Request.Context(), tenant(c), c.Param("env"))
	if err != nil {
		boxes.WriteError(c, err)
		return
	}
	v, err := a.svc.View(c.Request.Context(), e)
	if err != nil {
		boxes.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"services": v.Services})
}

func serviceView(x *ServiceSetting) ServiceView {
	return ServiceView{Name: x.Name, Source: x.Source, SourceRef: x.SourceRef, Keys: x.Keys, SyncedAt: x.SyncedAt}
}

func (a *REST) putService(c *gin.Context) {
	var body struct {
		Dotenv string `json:"dotenv"`
	}
	if !bind(c, &body) {
		return
	}
	x, err := a.svc.PutDotenv(c.Request.Context(), tenant(c), c.Param("env"), c.Param("name"), body.Dotenv)
	if err != nil {
		boxes.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, serviceView(x))
}

func (a *REST) importService(c *gin.Context) {
	var body ImportRequest
	if !bind(c, &body) {
		return
	}
	x, err := a.svc.ImportECS(c.Request.Context(), tenant(c), c.Param("env"), body)
	if err != nil {
		boxes.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, serviceView(x))
}

func (a *REST) syncService(c *gin.Context) {
	x, err := a.svc.Resync(c.Request.Context(), tenant(c), c.Param("env"), c.Param("name"))
	if err != nil {
		boxes.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, serviceView(x))
}

func (a *REST) deleteService(c *gin.Context) {
	if err := a.svc.DeleteService(c.Request.Context(), tenant(c), c.Param("env"), c.Param("name")); err != nil {
		boxes.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// awsView is everything the "connect AWS account" page needs: the external ID and our role for the customer's read-only role, and the one-click create link.
type awsView struct {
	ExternalID     string     `json:"externalId"`
	Principal      string     `json:"principal"`
	RoleARN        string     `json:"roleArn,omitempty"`
	VerifiedAt     *time.Time `json:"verifiedAt,omitempty"`
	TemplateURL    string     `json:"templateUrl,omitempty"`
	QuickCreateURL string     `json:"quickCreateUrl,omitempty"`
}

func (a *REST) awsView(t *TenantAWS) awsView {
	v := awsView{ExternalID: t.ExternalID, Principal: a.svc.cfg.AWSPrincipal, RoleARN: t.RoleARN, VerifiedAt: t.VerifiedAt, TemplateURL: a.svc.cfg.AWSTemplateURL}
	if v.TemplateURL != "" && v.Principal != "" {
		q := url.Values{}
		q.Set("templateURL", v.TemplateURL)
		q.Set("stackName", "ParallelSandboxReadOnly")
		q.Set("param_ExternalId", t.ExternalID)
		q.Set("param_TrustedPrincipal", v.Principal)
		v.QuickCreateURL = "https://console.aws.amazon.com/cloudformation/home#/stacks/quickcreate?" + q.Encode()
	}
	return v
}

func (a *REST) getAWS(c *gin.Context) {
	t, err := a.svc.awsSetup(c.Request.Context(), tenant(c))
	if err != nil {
		boxes.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, a.awsView(t))
}

func (a *REST) putAWS(c *gin.Context) {
	var body struct {
		RoleARN string `json:"roleArn"`
		Region  string `json:"region"`
	}
	if !bind(c, &body) {
		return
	}
	t, err := a.svc.SetAWSRole(c.Request.Context(), tenant(c), body.RoleARN, body.Region)
	if err != nil {
		boxes.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, a.awsView(t))
}

func (a *REST) deleteAWS(c *gin.Context) {
	if err := a.svc.ClearAWS(c.Request.Context(), tenant(c)); err != nil {
		boxes.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (a *REST) listECS(c *gin.Context) {
	list, err := a.svc.ListECSServices(c.Request.Context(), tenant(c), c.Query("region"))
	if err != nil {
		boxes.WriteError(c, err)
		return
	}
	if list == nil {
		list = []ECSService{}
	}
	c.JSON(http.StatusOK, gin.H{"services": list})
}
