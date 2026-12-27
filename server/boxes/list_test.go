package boxes

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// list_test.go — the box list (ListShownByTenant) with archived: archived boxes are limited to the listByTenantLimit most
// recently started, while live boxes and handovers still awaiting review are listed however old, so everything awaiting
// review is visible at once. Needs a real Postgres (skipped when TEST_POSTGRES_URI is unset).

func TestListShownKeepsLiveAndWaitingBoxesAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-list-shown", PlanPro, 3318)
	now := time.Now()
	insert := func(id, status, coldURI string, age time.Duration) {
		t.Helper()
		at := now.Add(-age)
		var frozenAt *time.Time
		if status == StatusFrozen {
			frozenAt = &at
		}
		h.sql(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, placement_kind, claimed_at, frozen_at, scene_host, box_token, cold_uri, created_at)
			VALUES ($1, $2, $3, 'spare', 'spot', 'microvm', $5, $6, $1 || '.box.test', 'tok-' || $1, $4, $5)`, id, tenant.TenantID, status, coldURI, at, frozenAt)
	}
	cold := func(id string) string { return "s3://artifacts/cold/" + id + "/20261130T000000Z/" }
	insert("oldwaiting01", StatusTerminated, cold("oldwaiting01"), 72*time.Hour)
	h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what) VALUES ('rv-oldwaiting01', 'oldwaiting01', $1, 'waiting', 'try it')`, tenant.TenantID)
	insert("olddone00001", StatusTerminated, cold("olddone00001"), 71*time.Hour)
	h.sql(`INSERT INTO reviews (id, box_id, tenant_id, status, what, closed_at) VALUES ('rv-olddone00001', 'olddone00001', $1, 'done', 'try it', now())`, tenant.TenantID)
	insert("oldfrozen001", StatusFrozen, "", 70*time.Hour)
	insert("olddeleted01", StatusTerminated, "", 69*time.Hour)
	for i := range listByTenantLimit {
		id := fmt.Sprintf("newarch%05d", i)
		insert(id, StatusTerminated, cold(id), time.Duration(i)*time.Minute)
	}

	list, err := h.store.ListShownByTenant(ctx, tenant.TenantID, false, true)
	if err != nil {
		t.Fatal(err)
	}
	shown := map[string]bool{}
	for i, b := range list {
		shown[b.ID] = true
		if i > 0 && b.CreatedAt.After(list[i-1].CreatedAt) {
			t.Fatalf("newest first: %s after %s", b.ID, list[i-1].ID)
		}
	}
	if !shown["oldfrozen001"] || !shown["oldwaiting01"] {
		t.Fatalf("a live box and an archived box with a waiting review are listed however old: live=%v waiting=%v", shown["oldfrozen001"], shown["oldwaiting01"])
	}
	if shown["olddone00001"] || shown["olddeleted01"] || len(list) != listByTenantLimit+2 {
		t.Fatalf("other archived boxes are the newest %d only, deleted ones never: %d listed, done=%v deleted=%v",
			listByTenantLimit, len(list), shown["olddone00001"], shown["olddeleted01"])
	}
}
