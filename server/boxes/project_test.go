package boxes

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// project_test.go — which product line a box belongs to (project.go): starting a box normalizes the spelling, and a spelling that differs only in case reuses the account's existing one;
// sandbox_list, sandbox_status and the App's REST all include it; a draft follows the box it is linked to.

func TestCleanProject(t *testing.T) {
	for in, want := range map[string]string{
		"  Acme  ":              "Acme",
		"Parallel\n\t Preview":  "Parallel Preview",
		"":                      "",
		"   ":                   "",
		strings.Repeat("產", 70): strings.Repeat("產", projectMax),
	} {
		if got := cleanProject(in); got != want {
			t.Errorf("cleanProject(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProjectOnBoxesListsStatusAndDraftsAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "project-owner", PlanPro, 9501)
	h.svc.SetDesignRenderer(&fakeRenderer{})
	start := func(p Principal, project string) *Box {
		t.Helper()
		h.spare()
		b, err := h.svc.Start(ctx, p, StartRequest{Goal: "照產品線分組", Project: project})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	first := start(tenant, "  Acme ")
	again := start(tenant, "acme")
	lumen := start(tenant, "lumen")
	none := start(tenant, "")
	for _, c := range []struct {
		b    *Box
		want string
	}{{first, "Acme"}, {again, "Acme"}, {lumen, "lumen"}, {none, ""}} {
		if c.b.Project != c.want {
			t.Errorf("product line stored at start: want %q, got %q", c.want, c.b.Project)
		}
		if got, _ := h.store.Get(ctx, c.b.ID); got.Project != c.want {
			t.Errorf("product line in the table: want %q, got %q", c.want, got.Project)
		}
	}
	// Another account's spelling does not count: each account has its own product lines
	other, _ := seedTenant(t, h.pool, "project-other", PlanPro, 9502)
	if b := start(other, "ACME"); b.Project != "ACME" {
		t.Fatalf("another account reused this account's spelling: %q", b.Project)
	}

	// The App's list (GET /v1/boxes): each box carries project; boxes without one omit the field
	code, body := h.call(h.rest, http.MethodGet, "/v1/boxes", key, nil, nil)
	var appList struct {
		Boxes []map[string]any `json:"boxes"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &appList) != nil || len(appList.Boxes) != 4 {
		t.Fatalf("App list: %d %s", code, body)
	}
	want := map[string]any{first.ID: "Acme", again.ID: "Acme", lumen.ID: "lumen", none.ID: nil}
	for _, item := range appList.Boxes {
		if item["project"] != want[item["id"].(string)] {
			t.Errorf("project of %s in the App list: want %v, got %v", item["id"], want[item["id"].(string)], item["project"])
		}
	}
	// sandbox_list
	list, err := h.svc.ListBoxes(ctx, tenant.TenantID, false)
	if err != nil || len(list.Boxes) != 4 {
		t.Fatalf("sandbox_list: %+v %v", list, err)
	}
	for _, item := range list.Boxes {
		if w, _ := want[item.ID].(string); item.Project != w {
			t.Errorf("project of %s in sandbox_list: want %q, got %q", item.ID, w, item.Project)
		}
	}
	// sandbox_status and the App's box page (GET /v1/boxes/:id)
	if v := h.svc.Status(ctx, again); v.Project != "Acme" {
		t.Fatalf("sandbox_status project: %q", v.Project)
	}
	if code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+lumen.ID, key, nil, nil); code != http.StatusOK || !strings.Contains(body, `"project":"lumen"`) {
		t.Fatalf("box page: %d %s", code, body)
	}
	// Starting a box over REST also takes project and returns the stored spelling
	h.spare()
	if code, body := h.call(h.rest, http.MethodPost, "/v1/boxes", key, []byte(`{"goal":"從 REST 開","project":" LUMEN "}`), nil); code != http.StatusCreated || !strings.Contains(body, `"project":"lumen"`) {
		t.Fatalf("REST start: %d %s", code, body)
	}

	// A draft follows the box it is linked to; a draft without a box has no project
	dctx := WithAgentID(ctx, "designer")
	spec := json.RawMessage(`{"boards":[]}`)
	boxed, _, err := h.svc.CreateDesign(dctx, tenant.TenantID, first, DesignInput{Topic: "首頁分段", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.svc.CreateDesign(dctx, tenant.TenantID, nil, DesignInput{Topic: "還沒有箱子", Spec: spec}); err != nil {
		t.Fatal(err)
	}
	code, body = h.call(h.rest, http.MethodGet, "/v1/designs?status=open", key, nil, nil)
	var open struct {
		Designs []DesignView `json:"designs"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &open) != nil || len(open.Designs) != 2 {
		t.Fatalf("open drafts: %d %s", code, body)
	}
	for _, d := range open.Designs {
		if w := map[string]string{"首頁分段": "Acme", "還沒有箱子": ""}[d.Topic]; d.Project != w {
			t.Errorf("project of draft %q: want %q, got %q", d.Topic, w, d.Project)
		}
	}
	// When the design page is shown to another account or a signed-out visitor, it omits project, just like the linked box
	_, otherKey := seedTenant(t, h.pool, "project-stranger", PlanPro, 9503)
	for _, token := range []string{key, otherKey, ""} {
		code, body := h.call(h.rest, http.MethodGet, "/v1/designs/"+boxed.DesignID, token, nil, nil)
		if code != http.StatusOK || strings.Contains(body, `"project"`) != (token == key) {
			t.Fatalf("design page (%q): %d %s", token, code, body)
		}
	}
}
