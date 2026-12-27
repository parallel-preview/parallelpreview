package boxes

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The takeover URL carries the account language (the takeover page is signed out and cannot read it); GET /v1/takeovers returns the token and the app deep link directly;
// the takeover URL lasts 30 minutes from creation, extended to 30 minutes after the person first opens it, and the URL issued at creation keeps working until the extended expiry.
func TestTakeoverLinkLanguageTokenAndExpiryFromOpeningAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "tenant-takeover-link", PlanPro, 3121)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	h.svc.now = func() time.Time { return now }
	tk, err := h.svc.RequestTakeover(ctx, b, "please sign in", false)
	if err != nil {
		t.Fatal(err)
	}
	if link := h.svc.TakeoverLink(ctx, b, tk); strings.Contains(link, "lang=") || link != h.svc.TakeoverURL(b, tk) {
		t.Fatalf("no language chosen yet: no lang in %s", link)
	}
	if _, err := h.pool.Exec(`UPDATE tenants SET language = 'zh-Hant' WHERE id = $1`, tenant.TenantID); err != nil {
		t.Fatal(err)
	}
	if link := h.svc.TakeoverLink(ctx, b, tk); link != h.svc.TakeoverURL(b, tk)+"&lang=zh-Hant" {
		t.Fatalf("the link carries the account language: %s", link)
	}
	if st := h.svc.Status(ctx, b); st.Takeover == nil || !strings.HasSuffix(st.Takeover.URL, "&lang=zh-Hant") {
		t.Fatalf("sandbox_status gives the same link: %+v", st.Takeover)
	}
	token := h.svc.TakeoverToken(b.ID, tk)
	code, body := h.call(h.rest, "GET", "/v1/takeovers", key, nil, nil)
	if code != 200 || !strings.Contains(body, `"token":"`+token+`"`) || !strings.Contains(body, `"appLink":"parallelsandbox://box/`+b.ID+`?t=`+token+`"`) || !strings.Contains(body, `lang=zh-Hant`) {
		t.Fatalf("GET /v1/takeovers: %d %s", code, body)
	}

	// The person opens it 25 minutes later: extended to 30 minutes after opening
	created := tk.ExpiresAt
	now = now.Add(25 * time.Minute)
	got, err := h.svc.AuthorizeTakeoverToken(ctx, b, token)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.ActivateTakeover(ctx, got.ID); err != nil {
		t.Fatal(err)
	}
	opened, err := h.store.GetTakeover(ctx, tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if opened.Status != TakeoverActive || opened.ExpiresAt.Sub(now.Add(TakeoverTTL)).Abs() > time.Second {
		t.Fatalf("opening extends to 30 minutes from then: %s %s (now %s)", opened.Status, opened.ExpiresAt, now)
	}
	// Connecting again (reload, a second tab) does not extend it further
	now = now.Add(time.Minute)
	_ = h.svc.ActivateTakeover(ctx, tk.ID)
	if again, _ := h.store.GetTakeover(ctx, tk.ID); !again.ExpiresAt.Equal(opened.ExpiresAt) {
		t.Fatalf("only the first opening extends: %s -> %s", opened.ExpiresAt, again.ExpiresAt)
	}
	// Past the token's own expiry (35 minutes after creation), the URL still works
	now = created.Add(5 * time.Minute)
	if _, err := h.svc.AuthorizeTakeoverToken(ctx, b, token); err != nil {
		t.Fatalf("the link from before the opening keeps working until the extended expiry: %v", err)
	}
	if _, err := h.svc.AuthorizeTakeoverToken(ctx, b, token[:len(token)-2]+"xx"); err == nil {
		t.Fatal("a token with a bad signature is still refused")
	}
	// Past the extended expiry too: rejected
	now = opened.ExpiresAt.Add(time.Second)
	if _, err := h.svc.AuthorizeTakeoverToken(ctx, b, token); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("past the extended expiry the link is refused: %v", err)
	}
}
