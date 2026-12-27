package boxes

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// artifacts_cleanup_test.go — box images don't pile up: sandbox_get transfer files don't count as storage, and a new
// poster or handoff shot deletes the old one; plus related details (batch URL shots count as use, the idleTimeoutMin
// cap, ended boxes' end time and last handoff in the list).

func TestTransferKeyIsOutsideTheMeteredPrefixAndUnique(t *testing.T) {
	a := TransferKey("t1", "b1", "a b/c.txt")
	b := TransferKey("t1", "b1", "a b/c.txt")
	if !strings.HasPrefix(a, "transfer/t1/b1/") || !strings.HasPrefix(a, TransferPrefix("t1")) {
		t.Fatalf("transfer key %q", a)
	}
	if strings.HasPrefix(a, TenantPrefix("t1")) || strings.HasPrefix(a, "tenants/") {
		t.Fatalf("transfer files must not live under the metered prefix: %q", a)
	}
	if strings.Count(strings.TrimPrefix(a, "transfer/t1/b1/"), "/") != 0 || !strings.HasSuffix(a, "-a_b_c.txt") {
		t.Fatalf("slashes and spaces in the file name must be replaced: %q", a)
	}
	if a == b {
		t.Fatal("the same file name in the same second must still get different keys")
	}
}

func posterKeys(h *harness, b *Box) []string {
	fa := h.svc.artifacts.(*fakeArtifacts)
	fa.mu.Lock()
	defer fa.mu.Unlock()
	var keys []string
	for k := range fa.puts {
		if strings.HasPrefix(k, "tenants/"+b.TenantID+"/boxes/"+b.ID+"/poster/") {
			keys = append(keys, k)
		}
	}
	return keys
}

func TestNewPosterReplacesTheOldOne(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "poster-swap", "free", 8811)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}

	h.svc.keepPoster(ctx, b)
	first := b.PosterKey
	h.svc.keepPoster(ctx, b)
	second := b.PosterKey
	if first == "" || second == "" || first == second {
		t.Fatalf("each poster must be new: %q %q", first, second)
	}
	if keys := posterKeys(h, b); len(keys) != 1 || keys[0] != second {
		t.Fatalf("a new poster deletes the old one, leaving one: %v", keys)
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.PosterKey != second {
		t.Fatalf("the stored poster is the new one: %q", cur.PosterKey)
	}

	// If the stored poster isn't this box's own (shouldn't happen), don't delete another box's file.
	foreign := "tenants/" + b.TenantID + "/boxes/someoneelse/poster/x.png"
	_ = h.svc.artifacts.Put(ctx, foreign, "image/png", []byte("x"))
	replaced, err := h.store.SetPoster(ctx, b.ID, foreign)
	if err != nil || replaced != second {
		t.Fatalf("SetPoster must return the replaced poster: %q %v", replaced, err)
	}
	_ = h.svc.artifacts.Delete(ctx, replaced)
	h.svc.keepPoster(ctx, b)
	if _, err := h.svc.artifacts.Get(ctx, foreign); err != nil {
		t.Fatal("another box's image must not be deleted")
	}

	// Nothing on screen before freezing: the stored poster is cleared and the image deleted.
	h.svc.clearPoster(ctx, b)
	if keys := posterKeys(h, b); len(keys) != 0 {
		t.Fatalf("clearing the poster must delete the image too: %v", keys)
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.PosterKey != "" || b.PosterKey != "" {
		t.Fatalf("after clearing, the stored poster is empty: %q", cur.PosterKey)
	}
}

func TestReviewAgainDeletesTheOldShot(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "rv-shot", "free", 8812)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
	if err != nil {
		t.Fatal(err)
	}
	first, err := h.svc.RequestReview(ctx, b, "第一版", reviewWeb5173)
	if err != nil || first.ShotKey == "" {
		t.Fatalf("the first handoff must have a shot: %+v %v", first, err)
	}
	second, err := h.svc.RequestReview(ctx, b, "第二版", reviewWeb5173)
	if err != nil || second.ShotKey == "" || second.ShotKey == first.ShotKey {
		t.Fatalf("the second handoff must have its own shot: %+v %v", second, err)
	}
	if _, err := h.svc.artifacts.Get(ctx, first.ShotKey); err == nil {
		t.Fatal("a new handoff deletes the old shot")
	}
	if _, err := h.svc.artifacts.Get(ctx, second.ShotKey); err != nil {
		t.Fatal("the new handoff's shot must be kept")
	}
	var oldKey string
	if err := h.pool.QueryRow(`SELECT shot_key FROM reviews WHERE id = $1`, first.ID).Scan(&oldKey); err != nil || oldKey != "" {
		t.Fatalf("the old handoff must not still point at the deleted shot: %q %v", oldKey, err)
	}
}

func TestBatchURLShotsCountAsUse(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "shot-urls", "free", 8813)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(`UPDATE boxes SET last_used_at = now() - interval '2 hours' WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	files, err := h.svc.ShotURLs(ctx, b, ShotRequest{URLs: []string{"http://localhost:3000/", "http://localhost:3000/about"}})
	if err != nil || len(files) != 2 {
		t.Fatalf("shot urls: %+v %v", files, err)
	}
	cur, _ := h.store.Get(ctx, b.ID)
	if cur.LastUsedAt == nil || time.Since(*cur.LastUsedAt) > time.Minute {
		t.Fatalf("shooting several URLs at once must count as use: lastUsedAt=%v", cur.LastUsedAt)
	}
}

func TestIdleTimeoutIsCappedAtSevenDays(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "idle-cap", "pro", 8814)

	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{IdleTimeoutMin: 20000})
	if err != nil {
		t.Fatal(err)
	}
	if b.IdleTimeoutMin != MaxIdleTimeoutMin || MaxIdleTimeoutMin != 10080 {
		t.Fatalf("over the cap falls back to 7 days: %d", b.IdleTimeoutMin)
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.IdleTimeoutMin != MaxIdleTimeoutMin {
		t.Fatalf("the stored value is the cap: %d", cur.IdleTimeoutMin)
	}
	if IdleTimeoutCapNote(10080) != "" || IdleTimeoutCapNote(60) != "" || !strings.Contains(IdleTimeoutCapNote(20000), "10080") {
		t.Fatal("the note appears only when over the cap")
	}

	h.spare()
	code, body := h.call(h.rest, "POST", "/v1/boxes", key, []byte(`{"idleTimeoutMin":99999}`), nil)
	if code != 201 {
		t.Fatalf("REST start: %d %s", code, body)
	}
	var v StatusView
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	if v.IdleTimeoutMin != MaxIdleTimeoutMin || !strings.Contains(v.IdleTimeoutNote, "7 days") {
		t.Fatalf("REST start must return the adjusted value and note: %d %q", v.IdleTimeoutMin, v.IdleTimeoutNote)
	}

	h.spare()
	code, body = h.call(h.rest, "POST", "/v1/boxes", key, []byte(`{"idleTimeoutMin":120}`), nil)
	if code != 201 || strings.Contains(body, "idleTimeoutNote") {
		t.Fatalf("no note when under the cap: %d %s", code, body)
	}
}

func TestListAllCarriesEndedAtAndTheLastReview(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "list-ended", "pro", 8815)

	h.spare()
	live, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	h.spare()
	gone, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := h.svc.RequestReview(ctx, gone, "結帳改好了", reviewWeb5173)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Stop(ctx, gone, "done"); err != nil {
		t.Fatal(err)
	}

	type item struct {
		ID      string `json:"id"`
		Status  string `json:"status"`
		EndedAt string `json:"endedAt"`
		Review  *struct {
			ID        string `json:"id"`
			What      string `json:"what"`
			CreatedAt string `json:"createdAt"`
			Status    string `json:"status"`
		} `json:"review"`
	}
	list := func(path string) map[string]item {
		t.Helper()
		code, body := h.call(h.rest, "GET", path, key, nil, nil)
		if code != 200 {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		var out struct {
			Boxes []item `json:"boxes"`
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatal(err)
		}
		m := map[string]item{}
		for _, b := range out.Boxes {
			m[b.ID] = b
		}
		return m
	}

	// Without all: only live boxes, and no endedAt.
	plain := list("/v1/boxes")
	if _, ok := plain[gone.ID]; ok {
		t.Fatal("without all, ended boxes aren't listed")
	}
	if plain[live.ID].EndedAt != "" {
		t.Fatalf("a live box has no endedAt: %+v", plain[live.ID])
	}

	all := list("/v1/boxes?all=1")
	g, ok := all[gone.ID]
	if !ok {
		t.Fatal("all=1 must list ended boxes")
	}
	ended, err := time.Parse(time.RFC3339, g.EndedAt)
	if err != nil || time.Since(ended) > time.Minute {
		t.Fatalf("an ended box must carry endedAt (RFC3339): %+v %v", g, err)
	}
	if g.Review == nil || g.Review.ID != r.ID || g.Review.What != "結帳改好了" || g.Review.Status == "" || g.Review.Status == "waiting" {
		t.Fatalf("an ended box carries its last handoff: %+v", g.Review)
	}
	if all[live.ID].EndedAt != "" || all[live.ID].Review != nil {
		t.Fatalf("a live box with no handoff has neither: %+v", all[live.ID])
	}
}
