package boxes

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// origin_test.go — a box's origin (X-Psbx-Origin-Url): recorded once when the box opens, only for the
// registered app schemes, and returned in the app's JSON.

// allowOriginSchemes registers the test apps' schemes for one test.
func allowOriginSchemes(t *testing.T) {
	t.Helper()
	prev := OriginSchemes
	OriginSchemes = map[string]bool{"myapp": true, "otherapp": true}
	t.Cleanup(func() { OriginSchemes = prev })
}

// With no scheme registered, no origin is kept.
func TestCleanOriginURLWithoutSchemes(t *testing.T) {
	prev := OriginSchemes
	OriginSchemes = map[string]bool{}
	t.Cleanup(func() { OriginSchemes = prev })
	if got := CleanOriginURL("myapp://session/s-1"); got != "" {
		t.Fatalf("CleanOriginURL with no schemes = %q, want empty", got)
	}
}

func TestCleanOriginURL(t *testing.T) {
	allowOriginSchemes(t)
	long := "myapp://session/" + strings.Repeat("a", originURLMax-len("myapp://session/"))
	for _, c := range []struct {
		name, raw, want string
	}{
		{"myapp with agent", "myapp://session/s-1?agent=a-1", "myapp://session/s-1?agent=a-1"},
		{"myapp without agent", "myapp://session/s-1", "myapp://session/s-1"},
		{"otherapp", "otherapp://session/s-2", "otherapp://session/s-2"},
		{"surrounding whitespace trimmed", "  myapp://session/s-3\t", "myapp://session/s-3"},
		{"scheme is case-insensitive", "MyApp://session/s-4", "MyApp://session/s-4"},
		{"exactly 512", long, long},
		{"over 512", long + "b", ""},
		{"web page", "https://example.com/session/s-1", ""},
		{"javascript", "javascript://alert(1)", ""},
		{"file", "file:///etc/passwd", ""},
		{"another app", "slack://open", ""},
		{"prefix before scheme", "x-myapp://session/s-1", ""},
		{"scheme only", "myapp://", ""},
		{"no //", "myapp:session/s-1", ""},
		{"whitespace inside", "myapp://session/s 1", ""},
		{"line break", "myapp://session/s-1\r\nX-Evil: 1", ""},
		{"absent", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := CleanOriginURL(c.raw); got != c.want {
				t.Fatalf("CleanOriginURL(%q) = %q, want %q", c.raw, got, c.want)
			}
		})
	}
}

func TestStartKeepsOriginURLAgainstPostgres(t *testing.T) {
	allowOriginSchemes(t)
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "tenant-origin", PlanPro, 97001)
	const origin = "myapp://session/sess-1?agent=agent-1"

	// Claiming a spare: the origin passed at start is recorded on the box.
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{OriginURL: origin, ClientName: "myapp-worker"})
	if err != nil {
		t.Fatal(err)
	}
	if b.OriginURL != origin {
		t.Fatalf("started box origin = %q", b.OriginURL)
	}
	if got, err := h.store.Get(ctx, b.ID); err != nil || got.OriginURL != origin {
		t.Fatalf("stored origin = %q, %v", got.OriginURL, err)
	}

	// A scheme not on the allowlist is treated as absent.
	h.spare()
	web, err := h.svc.Start(ctx, tenant, StartRequest{OriginURL: "https://evil.example.com/phish"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := h.store.Get(ctx, web.ID); got.OriginURL != "" {
		t.Fatalf("non-allowlisted scheme stored: %q", got.OriginURL)
	}

	// The app's list and single-box view both carry originUrl; boxes without one omit the field.
	code, body := h.call(h.rest, http.MethodGet, "/v1/boxes", key, nil, nil)
	var list struct{ Boxes []boxSummary }
	if code != http.StatusOK || json.Unmarshal([]byte(body), &list) != nil {
		t.Fatalf("list: %d %s", code, body)
	}
	seen := map[string]string{}
	for _, sum := range list.Boxes {
		seen[sum.ID] = sum.OriginURL
	}
	if seen[b.ID] != origin || seen[web.ID] != "" {
		t.Fatalf("list originUrl: %v", seen)
	}
	if !strings.Contains(body, `"originUrl":"`+origin+`"`) {
		t.Fatalf("list JSON must carry originUrl: %s", body)
	}
	code, body = h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID, key, nil, nil)
	var one StatusView
	if code != http.StatusOK || json.Unmarshal([]byte(body), &one) != nil || one.OriginURL != origin {
		t.Fatalf("get box: %d %s", code, body)
	}
	if code, body = h.call(h.rest, http.MethodGet, "/v1/boxes/"+web.ID, key, nil, nil); code != http.StatusOK || strings.Contains(body, "originUrl") {
		t.Fatalf("box without origin must omit originUrl: %d %s", code, body)
	}
}

func TestOriginURLOnReviewPageAgainstPostgres(t *testing.T) {
	allowOriginSchemes(t)
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "tenant-origin-review", PlanPro, 97002)
	const origin = "otherapp://session/sess-9"
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{OriginURL: origin})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.InsertReview(ctx, &Review{ID: NewID(), BoxID: b.ID, TenantID: b.TenantID, What: "Try the page"}); err != nil {
		t.Fatal(err)
	}
	rev, err := h.store.GetWaitingReviewByBox(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The account owner's review page carries originUrl.
	code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/review-access", key, nil, nil)
	var meta boxSummary
	if code != http.StatusOK || json.Unmarshal([]byte(body), &meta) != nil || meta.OriginURL != origin || meta.Review == nil {
		t.Fatalf("owner review page: %d %s", code, body)
	}
	// Someone arriving through the share link cannot see the owner's conversation address.
	token := h.svc.ReviewAccessToken(b, rev)
	if token == "" {
		t.Fatal("no review capability for the waiting review")
	}
	for _, path := range []string{"/v1/boxes/" + b.ID + "/review-access", "/v1/boxes/" + b.ID} {
		code, body := h.call(h.rest, http.MethodGet, path, token, nil, nil)
		if code != http.StatusOK || strings.Contains(body, "originUrl") || strings.Contains(body, origin) {
			t.Fatalf("guest %s disclosed the origin: %d %s", path, code, body)
		}
	}
}

func TestOriginURLColdInsertAndReleaseAgainstPostgres(t *testing.T) {
	allowOriginSchemes(t)
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-origin-cold", PlanPro, 97003)
	const origin = "myapp://session/sess-cold"

	// Cold starts (EC2 and microVM both go through InsertCold) record it too.
	id, sceneKey := NewBoxID(), NewSceneKey()
	cold := &Box{ID: id, TenantID: tenant.TenantID, Status: StatusClaimed, Lifecycle: LifecycleSpot, SceneKey: sceneKey,
		SceneHost: SceneHost(id, sceneKey, "box.example.com"), BoxToken: NewBoxToken(), Services: []ServiceSpec{}, SecretNames: []string{}, Toolchains: []string{},
		OriginURL: origin}
	if err := h.store.InsertCold(ctx, cold); err != nil {
		t.Fatal(err)
	}
	if got, err := h.store.Get(ctx, id); err != nil || got.OriginURL != origin {
		t.Fatalf("cold insert origin = %q, %v", got.OriginURL, err)
	}

	// A failed spare claim returned to spare: cleared together with client_name, so the next tenant to claim it does not inherit the previous person's conversation address.
	spare := h.spare()
	claimed, err := h.store.ClaimSpare(ctx, ClaimParams{TenantID: tenant.TenantID, BoxToken: NewBoxToken(), SecretNames: []string{}, Toolchains: []string{},
		ClientName: "myapp-worker", OriginURL: origin})
	if err != nil {
		t.Fatal(err)
	}
	if claimed.ID != spare.ID || claimed.OriginURL != origin {
		t.Fatalf("claimed %s origin = %q", claimed.ID, claimed.OriginURL)
	}
	if err := h.store.Release(ctx, spare.ID, h.signer.BootToken(spare.ID)); err != nil {
		t.Fatal(err)
	}
	released, err := h.store.Get(ctx, spare.ID)
	if err != nil {
		t.Fatal(err)
	}
	if released.Status != StatusSpare || released.OriginURL != "" || released.ClientName != "" {
		t.Fatalf("released spare kept the origin: status=%s origin=%q client=%q", released.Status, released.OriginURL, released.ClientName)
	}
}
