package boxes

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// internal_feedback.go — the ParallelPreview team manages usage feedback across all tenants (X-Internal-Token):
//   GET    /internal/feedback         list, newest first; ?status= &tenant= &box= &since=(RFC3339) &before=<id> &limit=
//   GET    /internal/feedback/:id
//   POST   /internal/feedback         {tenantId, boxId?, clientName?, task, usage, problems, suggestions}
//   PATCH  /internal/feedback/:id     {status?, teamNote?, task?, usage?, problems?, suggestions?}
//   DELETE /internal/feedback/:id

func (a *InternalAPI) registerFeedback(r gin.IRouter) {
	g := r.Group("/internal/feedback", a.requireInternalToken)
	g.GET("", a.listFeedback)
	g.GET("/:id", a.getFeedback)
	g.POST("", a.createFeedback)
	g.PATCH("/:id", a.patchFeedback)
	g.DELETE("/:id", a.deleteFeedback)
}

func (a *InternalAPI) requireInternalToken(c *gin.Context) {
	if !tokenEqual(a.internalToken, c.GetHeader("X-Internal-Token")) {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "bad internal token"})
	}
}

func feedbackID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "id must be a positive integer"})
		return 0, false
	}
	return id, true
}

func (a *InternalAPI) listFeedback(c *gin.Context) {
	q := FeedbackFilter{Status: c.Query("status"), TenantID: c.Query("tenant"), BoxID: c.Query("box")}
	if q.Status != "" && !feedbackStatuses[q.Status] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "status must be open, done or wontfix"})
		return
	}
	if v := c.Query("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "since must be RFC3339"})
			return
		}
		q.Since = t
	}
	q.Before, _ = strconv.ParseInt(c.Query("before"), 10, 64)
	q.Limit, _ = strconv.Atoi(c.Query("limit"))
	if q.Limit <= 0 || q.Limit > 500 {
		q.Limit = 100
	}
	list, err := a.svc.store.ListFeedback(c.Request.Context(), q)
	if err != nil {
		WriteError(c, err)
		return
	}
	out := gin.H{"feedback": list}
	if len(list) == q.Limit {
		out["nextBefore"] = list[len(list)-1].ID
	}
	c.JSON(http.StatusOK, out)
}

func (a *InternalAPI) getFeedback(c *gin.Context) {
	id, ok := feedbackID(c)
	if !ok {
		return
	}
	f, err := a.svc.store.GetFeedback(c.Request.Context(), id)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, f)
}

func (a *InternalAPI) createFeedback(c *gin.Context) {
	var body Feedback
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	body.TenantID = strings.TrimSpace(body.TenantID)
	if body.TenantID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "tenantId is required"})
		return
	}
	id, err := a.svc.SubmitFeedback(c.Request.Context(), body)
	if err != nil {
		WriteError(c, err)
		return
	}
	f, err := a.svc.store.GetFeedback(c.Request.Context(), id)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusCreated, f)
}

func (a *InternalAPI) patchFeedback(c *gin.Context) {
	id, ok := feedbackID(c)
	if !ok {
		return
	}
	var p FeedbackPatch
	if err := c.ShouldBindJSON(&p); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	f, err := a.svc.EditFeedback(c.Request.Context(), id, p)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, f)
}

func (a *InternalAPI) deleteFeedback(c *gin.Context) {
	id, ok := feedbackID(c)
	if !ok {
		return
	}
	if err := a.svc.store.DeleteFeedback(c.Request.Context(), id); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"deleted": id})
}
