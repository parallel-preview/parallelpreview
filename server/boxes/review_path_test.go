package boxes

import (
	"context"
	"strings"
	"testing"
)

// review_path_test.go — a web review opens on the page where testing starts (path), so the person lands
// straight on the page they can use: path is appended to that port's URL; the URL the person opens and the
// card's picture are both that page; other sites, odd characters, and path with open: box are refused.

func TestReviewPageURL(t *testing.T) {
	const base = "https://bx1-key.box.example.test"
	for _, tc := range []struct{ path, want string }{
		{"", base},
		{"/", base + "/"},
		{"/orders?tab=open", base + "/orders?tab=open"},
		{"/#/inventory/today", base + "/#/inventory/today"},
		{"/%E8%A8%82%E5%96%AE", base + "/%E8%A8%82%E5%96%AE"},
	} {
		if got, err := reviewPageURL(base, tc.path); err != nil || got != tc.want {
			t.Errorf("path %q: %q %v, want %q", tc.path, got, err, tc.want)
		}
	}
	if got, err := reviewPageURL(base+"/", "/orders"); err != nil || got != base+"/orders" {
		t.Errorf("a base ending in / must not double the slash: %q %v", got, err)
	}
	for _, path := range []string{"orders", "//evil.example/x", "/a b", "/a\\b", "/a\x00", "/a\nb", "https://evil.example/", "/" + strings.Repeat("a", reviewPathMax)} {
		if got, err := reviewPageURL(base, path); err == nil {
			t.Errorf("path %q must be refused, got %q", path, got)
		}
	}
}

func TestWebReviewOpensOnItsPathAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "rv-path", "free", 8841)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 5173, Web: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.RequestReview(ctx, b, "Open the orders", ReviewEntry{Open: ReviewOpenBox, Path: "/orders"}); err == nil || !strings.Contains(err.Error(), "path go with open: web") {
		t.Fatalf("path goes with open: web: %v", err)
	}
	if _, err := h.svc.RequestReview(ctx, b, "Open the orders", ReviewEntry{Open: ReviewOpenWeb, Port: 5173, Path: "//evil.example/"}); err == nil {
		t.Fatal("a path to another site must be refused")
	}
	r, err := h.svc.RequestReview(ctx, b, "Opens on the open orders: tap New order", ReviewEntry{Open: ReviewOpenWeb, Port: 5173, Path: "/orders?tab=open"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(r.URL, "/orders?tab=open") {
		t.Fatalf("the review opens on its path: %q", r.URL)
	}
	if h.svc.ReviewURL(b, r) != r.URL {
		t.Fatalf("productUrl is the page with its path: %q", h.svc.ReviewURL(b, r))
	}
	h.boxd.mu.Lock()
	bodies := append([]map[string]any(nil), h.boxd.shotBodies...)
	h.boxd.mu.Unlock()
	if len(bodies) == 0 || bodies[len(bodies)-1]["target"] != "url" || bodies[len(bodies)-1]["url"] != r.URL {
		t.Fatalf("the card's picture is taken of that page: %v", bodies)
	}
	if len(r.ShotPNG) == 0 {
		t.Fatal("the review returned to the agent carries the card's picture")
	}
	// The app's list: opening, preloading and the share page all use review.url
	if code, body := h.call(h.rest, "GET", "/v1/boxes", key, nil, nil); code != 200 || !strings.Contains(body, `"url":"`+r.URL+`"`) {
		t.Fatalf("the app opens the review on its path: %d %s", code, body)
	}
}
