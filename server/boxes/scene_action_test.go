package boxes

import (
	"context"
	"testing"
)

// A page a person opens via the scene URL renders on their own device, not on the box's virtual screen;
// this is the only way for the agent to reach that page.
func TestSceneActionRunsInThePageThePersonHasOpenAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-scene", PlanPro, 2111)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173}}})
	if err != nil {
		t.Fatalf("start: %+v %v", b, err)
	}
	res, err := h.svc.SceneAction(ctx, b, "document.title", 5)
	if err != nil {
		t.Fatalf("scene action: %v", err)
	}
	if string(res.Result) != `"ran: document.title"` || res.Pages != 1 {
		t.Fatalf("result=%s pages=%d", res.Result, res.Pages)
	}
}
