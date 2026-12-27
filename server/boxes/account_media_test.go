package boxes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// account_media_test.go — screenshots and their step are kept 30 days; recordings are deleted after 7 days and removed from the step;
// steps without screenshots are deleted after 7 days. sandbox_media queries across boxes by time (stopped ones included, no 100-box limit)
// and sees only the caller's own account.

func insertMediaBox(t *testing.T, pool *sql.DB, id, tenant, status, name, goal string) {
	t.Helper()
	if _, err := pool.Exec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, claimed_at, scene_host, box_token, scene_key, placement_kind, name, goal)
		VALUES ($1, $2, $3, 'spare', 'spot', now(), $1 || '-host', $1 || '-token', 'k3y9x2m8p1', 'microvm', $4, $5)`, id, tenant, status, name, goal); err != nil {
		t.Fatal(err)
	}
}

func insertMediaStep(t *testing.T, pool *sql.DB, tenant, box string, at time.Time, kind, summary, note string, media ...StepMedia) int64 {
	t.Helper()
	var raw any
	if len(media) > 0 {
		b, err := json.Marshal(media)
		if err != nil {
			t.Fatal(err)
		}
		raw = string(b)
	}
	var id int64
	if err := pool.QueryRow(`INSERT INTO box_events (tenant_id, box_id, at, kind, summary, note, media) VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`,
		tenant, box, at, kind, summary, note, raw).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestStepMediaRetention(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	seedTenant(t, h.pool, "rt-a", "free", 9201)
	art := h.svc.artifacts.(*fakeArtifacts)
	day := 24 * time.Hour
	now := time.Now()
	key := func(name string) string { return "tenants/rt-a/boxes/rtbox00001/steps/" + name }
	img := func(name string) StepMedia { return StepMedia{Kind: MediaImage, Key: key(name + ".jpg"), Bytes: 10} }
	vid := func(name string) StepMedia {
		return StepMedia{Kind: MediaVideo, Key: key(name + ".mp4"), Bytes: 20, DurationSec: 3}
	}
	step := func(name string, age time.Duration, media ...StepMedia) int64 {
		for _, m := range media {
			if err := art.Put(ctx, m.Key, "", []byte(name)); err != nil {
				t.Fatal(err)
			}
		}
		return insertMediaStep(t, h.pool, "rt-a", "rtbox00001", now.Add(-age), EventExec, name, "", media...)
	}
	ids := map[string]int64{
		"plain-8d": step("plain-8d", 8*day),
		"plain-6d": step("plain-6d", 6*day),
		"shot-8d":  step("shot-8d", 8*day, img("shot-8d")),
		"shot-31d": step("shot-31d", 31*day, img("shot-31d")),
		"exec-8d":  step("exec-8d", 8*day, vid("exec-8d"), img("exec-8d")),
		"exec-6d":  step("exec-6d", 6*day, vid("exec-6d"), img("exec-6d")),
		"rec-8d":   step("rec-8d", 8*day, vid("rec-8d")),
		"exec-31d": step("exec-31d", 31*day, vid("exec-31d"), img("exec-31d")),
	}

	// reap pass: delete steps, remove recordings, and delete the files for every key returned
	NewReaper(h.svc).cleanEvents(ctx)

	left := map[int64][]StepMedia{}
	rows, err := h.pool.Query(`SELECT id, media FROM box_events WHERE box_id = 'rtbox00001'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id int64
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			t.Fatal(err)
		}
		var media []StepMedia
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &media); err != nil {
				t.Fatal(err)
			}
		}
		left[id] = media
	}
	rows.Close()
	for _, gone := range []string{"plain-8d", "shot-31d", "rec-8d", "exec-31d"} {
		if _, ok := left[ids[gone]]; ok {
			t.Errorf("%s must be deleted", gone)
		}
	}
	for _, kept := range []string{"plain-6d", "shot-8d", "exec-8d", "exec-6d"} {
		if _, ok := left[ids[kept]]; !ok {
			t.Errorf("%s must be kept", kept)
		}
	}
	if m := left[ids["exec-8d"]]; !reflect.DeepEqual(m, []StepMedia{img("exec-8d")}) {
		t.Errorf("recordings older than 7 days are removed from the step, screenshots kept as-is: %+v", m)
	}
	if m := left[ids["exec-6d"]]; !reflect.DeepEqual(m, []StepMedia{vid("exec-6d"), img("exec-6d")}) {
		t.Errorf("recordings within 7 days are untouched: %+v", m)
	}
	if m := left[ids["shot-8d"]]; !reflect.DeepEqual(m, []StepMedia{img("shot-8d")}) {
		t.Errorf("steps with only screenshots are kept as-is: %+v", m)
	}

	art.mu.Lock()
	files := map[string]bool{}
	for k := range art.puts {
		files[k] = true
	}
	art.mu.Unlock()
	for _, k := range []string{"shot-8d.jpg", "exec-8d.jpg", "exec-6d.mp4", "exec-6d.jpg"} {
		if !files[key(k)] {
			t.Errorf("%s must not be deleted", k)
		}
	}
	for _, k := range []string{"shot-31d.jpg", "exec-8d.mp4", "rec-8d.mp4", "exec-31d.mp4", "exec-31d.jpg"} {
		if files[key(k)] {
			t.Errorf("%s file must be deleted", k)
		}
	}

	// a second run has nothing to clean
	if n, keys, err := h.store.DeleteOldBoxEvents(ctx, time.Now()); err != nil || n != 0 || len(keys) != 0 {
		t.Fatalf("the second run must clean nothing: %d %v %v", n, keys, err)
	}
}

func TestAccountMediaAcrossBoxes(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	seedTenant(t, h.pool, "am-a", "free", 9301)
	seedTenant(t, h.pool, "am-b", "free", 9302)
	insertMediaBox(t, h.pool, "amlive0001", "am-a", StatusReady, "booking site", "Ship the booking page")
	insertMediaBox(t, h.pool, "amdone0001", "am-a", StatusTerminated, "週報 demo", "整理更新")
	insertMediaBox(t, h.pool, "amother001", "am-b", StatusReady, "booking site", "not yours")
	day := 24 * time.Hour
	base := time.Now().Truncate(time.Second)
	img := func(box, name string) StepMedia {
		return StepMedia{Kind: MediaImage, Key: "tenants/am/boxes/" + box + "/steps/" + name + ".jpg", Bytes: 1234}
	}
	vid := func(box, name string) StepMedia {
		return StepMedia{Kind: MediaVideo, Key: "tenants/am/boxes/" + box + "/steps/" + name + ".mp4", Bytes: 5678, DurationSec: 9}
	}
	e1 := insertMediaStep(t, h.pool, "am-a", "amlive0001", base.Add(-10*day), EventExec, "npx playwright test", "測訂課流程",
		vid("amlive0001", "e1"), img("amlive0001", "e1"))
	e2 := insertMediaStep(t, h.pool, "am-a", "amdone0001", base.Add(-9*day), EventShot, "http://localhost:3000/weekly", "", img("amdone0001", "e2"))
	e3 := insertMediaStep(t, h.pool, "am-a", "amlive0001", base.Add(-9*day), EventShot, "screen", "Booking 完成頁", img("amlive0001", "e3"))
	insertMediaStep(t, h.pool, "am-a", "amlive0001", base.Add(-8*day), EventExec, "go test ./...", "沒有畫面的步驟")
	insertMediaStep(t, h.pool, "am-b", "amother001", base.Add(-8*day), EventShot, "screen", "別的帳號", img("amother001", "x"))
	insertMediaStep(t, h.pool, "am-a", "amlive0001", base.Add(-20*day), EventShot, "screen", "太早", img("amlive0001", "early"))
	insertMediaStep(t, h.pool, "am-a", "amlive0001", base.Add(-1*day), EventShot, "screen", "太晚", img("amlive0001", "late"))
	e8 := insertMediaStep(t, h.pool, "am-a", "amdone0001", base.Add(-3*day), EventExec, "npm run build", "", img("amdone0001", "e8"))

	since, until := base.Add(-14*day), base.Add(-2*day)
	page := func(q AccountMediaQuery) *AccountMediaPage {
		t.Helper()
		q.Since, q.Until = since, until
		p, err := h.svc.AccountMedia(ctx, "am-a", q)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	idsOf := func(steps []AccountMediaStep) []int64 {
		var out []int64
		for _, s := range steps {
			out = append(out, s.id)
		}
		return out
	}
	same := func(a, b []int64) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i] != b[i] {
				return false
			}
		}
		return true
	}

	// across boxes, stopped ones included, oldest first; steps without captures, other accounts' and out-of-range ones are excluded
	all := page(AccountMediaQuery{})
	if got := idsOf(all.Steps); !same(got, []int64{e1, e2, e3, e8}) || all.NextCursor != "" {
		t.Fatalf("steps with captures in range: %v (want %v) next=%q", got, []int64{e1, e2, e3, e8}, all.NextCursor)
	}
	first := all.Steps[0]
	if first.BoxID != "amlive0001" || first.BoxName != "booking site" || first.Goal != "Ship the booking page" || first.Kind != EventExec ||
		first.Summary != "npx playwright test" || first.Note != "測訂課流程" || !first.At.Equal(base.Add(-10*day)) {
		t.Fatalf("step and box fields: %+v", first)
	}
	if len(first.Media) != 2 || first.Media[0].Kind != MediaVideo || first.Media[0].Bytes != 5678 || first.Media[0].DurationSec != 9 ||
		first.Media[1].Kind != MediaImage || first.Media[1].Bytes != 1234 ||
		!strings.HasPrefix(first.Media[1].URL, "https://s3.test/get/tenants/am/boxes/amlive0001/steps/e1.jpg") {
		t.Fatalf("captures must have signed URLs: %+v", first.Media)
	}
	if all.Steps[1].BoxID != "amdone0001" || all.Steps[1].BoxName != "週報 demo" {
		t.Fatalf("stopped boxes must be included: %+v", all.Steps[1])
	}
	if raw, _ := json.Marshal(all); strings.Contains(string(raw), `"key"`) {
		t.Fatalf("bucket keys must not be exposed: %s", raw)
	}

	// page through one at a time: two steps in the same second (e2, e3) are ordered by id, none skipped or repeated
	var paged []int64
	q := AccountMediaQuery{Limit: 1}
	for i := 0; ; i++ {
		p := page(q)
		paged = append(paged, idsOf(p.Steps)...)
		if p.NextCursor == "" {
			break
		}
		if i > 10 {
			t.Fatal("pagination never ends")
		}
		q.Cursor = p.NextCursor
	}
	if !same(paged, []int64{e1, e2, e3, e8}) {
		t.Fatalf("pagination: %v", paged)
	}

	// query matches box name and goal and step note and summary, case-insensitively
	for _, tc := range []struct {
		query string
		want  []int64
	}{
		{"BOOKING", []int64{e1, e3}},
		{"週報", []int64{e2, e8}},
		{"整理更新", []int64{e2, e8}},
		{"weekly", []int64{e2}},
		{"訂課", []int64{e1}},
		{"完成頁", []int64{e3}},
		{"沒有畫面", nil},
		{"別的帳號", nil},
	} {
		if got := idsOf(page(AccountMediaQuery{Query: tc.query}).Steps); !same(got, tc.want) {
			t.Errorf("query %q: %v (want %v)", tc.query, got, tc.want)
		}
	}

	// another account sees only its own
	other, err := h.svc.AccountMedia(ctx, "am-b", AccountMediaQuery{Since: since, Until: until})
	if err != nil || len(other.Steps) != 1 || other.Steps[0].BoxID != "amother001" {
		t.Fatalf("other account: %+v %v", other, err)
	}

	// bad cursor, reversed range
	var ue *UserError
	if _, err := h.svc.AccountMedia(ctx, "am-a", AccountMediaQuery{Cursor: "not-a-cursor"}); !errors.As(err, &ue) || ue.Status != 400 {
		t.Fatalf("bad cursor must be 400: %v", err)
	}
	if _, err := h.svc.AccountMedia(ctx, "am-a", AccountMediaQuery{Since: until, Until: since}); !errors.As(err, &ue) || ue.Status != 400 {
		t.Fatalf("until before since must be 400: %v", err)
	}
}

// With more boxes than the 100 sandbox_list returns, old boxes' screenshots are still found; limit defaults to 20, max 50.
func TestAccountMediaBeyondListLimit(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	seedTenant(t, h.pool, "am-c", "free", 9303)
	if _, err := h.pool.Exec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, claimed_at, scene_host, box_token, scene_key, placement_kind, name)
		SELECT 'many' || lpad(i::text, 6, '0'), 'am-c', CASE WHEN i % 2 = 0 THEN 'terminated' ELSE 'ready' END, 'spare', 'spot', now(),
			'many-host-' || i, 'many-token-' || i, 'k3y9x2m8p1', 'microvm', 'box ' || i
		FROM generate_series(1, 105) i`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(`INSERT INTO box_events (tenant_id, box_id, kind, summary, at, media)
		SELECT 'am-c', 'many' || lpad(i::text, 6, '0'), 'shot', 'screen', now() - interval '5 days' + i * interval '1 second',
			jsonb_build_array(jsonb_build_object('kind', 'image', 'key', 'tenants/am-c/boxes/many/' || i || '.jpg', 'bytes', 100))
		FROM generate_series(1, 105) i`); err != nil {
		t.Fatal(err)
	}
	if p, err := h.svc.AccountMedia(ctx, "am-c", AccountMediaQuery{}); err != nil || len(p.Steps) != 20 || p.NextCursor == "" {
		t.Fatalf("default page size 20: %v %v", p, err)
	}
	boxes := map[string]bool{}
	q := AccountMediaQuery{Limit: 500}
	for pages := 0; ; pages++ {
		p, err := h.svc.AccountMedia(ctx, "am-c", q)
		if err != nil {
			t.Fatal(err)
		}
		if len(p.Steps) > 50 {
			t.Fatalf("at most 50 per page: %d", len(p.Steps))
		}
		for _, s := range p.Steps {
			boxes[s.BoxID] = true
		}
		if p.NextCursor == "" {
			break
		}
		if pages > 5 {
			t.Fatal("pagination never ends")
		}
		q.Cursor = p.NextCursor
	}
	if len(boxes) != 105 || !boxes["many000001"] {
		t.Fatalf("screenshots from all 105 boxes must be found: %d", len(boxes))
	}
}
