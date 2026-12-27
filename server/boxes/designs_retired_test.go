package boxes

import (
	"context"
	"encoding/json"
	"testing"
)

// Designs removed by migration 127: at startup each version's images and report attachments are deleted the same way as deleting a design, then the row is cleared; other files are untouched; a second run does nothing.
func TestDeleteRetiredDesignFilesAgainstPostgres(t *testing.T) {
	h, tenant, _, _, _ := designHarness(t)
	ctx := context.Background()
	artifacts := h.svc.artifacts.(*fakeArtifacts)
	images := []DesignImage{{Key: DesignImageKey(tenant.TenantID, "dsn_retired1-1.png"), Width: 10, Height: 10},
		{Key: DesignImageKey(tenant.TenantID, "dsn_retired2-1.png"), Width: 10, Height: 10}}
	reportFile := reportTarget{tenantID: tenant.TenantID, designID: "dsg_retired"}.filePrefix() + "report-1/shot.png"
	kept := DesignImageKey(tenant.TenantID, "dsn_draft-1.png")
	for _, key := range []string{images[0].Key, images[1].Key, reportFile, kept} {
		if err := artifacts.Put(ctx, key, "image/png", []byte("png")); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(images)
	if _, err := h.pool.Exec(`INSERT INTO retired_designs (id, tenant_id, images) VALUES ('dsg_retired', $1, $2), ('dsg_textonly', $1, '[]')`,
		tenant.TenantID, raw); err != nil {
		t.Fatal(err)
	}
	if n, err := h.svc.DeleteRetiredDesignFiles(ctx); err != nil || n != 2 {
		t.Fatalf("delete: %d %v", n, err)
	}
	for _, key := range []string{images[0].Key, images[1].Key, reportFile} {
		if _, err := artifacts.Get(ctx, key); err == nil {
			t.Fatalf("%s is still stored", key)
		}
	}
	if _, err := artifacts.Get(ctx, kept); err != nil {
		t.Fatalf("another design's picture must stay: %v", err)
	}
	var left int
	if err := h.pool.QueryRow(`SELECT count(*) FROM retired_designs`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("rows left: %d %v", left, err)
	}
	if n, err := h.svc.DeleteRetiredDesignFiles(ctx); err != nil || n != 0 {
		t.Fatalf("second run deletes nothing: %d %v", n, err)
	}
}
