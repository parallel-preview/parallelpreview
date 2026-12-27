package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// List validation and normalization: single addresses become /32 or /128, CIDRs have host bits cleared, IPv4-mapped becomes IPv4,
// surrounding whitespace is ignored, and duplicates are removed in first-seen order.
func TestNormalizeAllowedIPs(t *testing.T) {
	got, err := NormalizeAllowedIPs([]string{
		"203.0.113.4", " 198.51.100.0/24 ", "2001:db8::/32", "198.51.100.7/24", "203.0.113.4/32", "2001:DB8::1",
		"::ffff:192.0.2.9", "::ffff:192.0.2.0/120", "0.0.0.0/0", "2001:db8:0:0::1/128", "10.1.2.3/8",
	})
	want := []string{"203.0.113.4/32", "198.51.100.0/24", "2001:db8::/32", "2001:db8::1/128", "192.0.2.9/32", "192.0.2.0/24", "0.0.0.0/0", "10.0.0.0/8"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("normalize:\n got  %q %v\n want %q", got, err, want)
	}
	if got, err := NormalizeAllowedIPs([]string{}); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty list turns the limit off: %q %v", got, err)
	}

	for _, bad := range []string{"", "  ", "203.0.113", "203.0.113.256", "010.0.0.1", "203.0.113.4/33", "2001:db8::/129", "fe80::1%eth0",
		"203.0.113.4:443", "[2001:db8::1]", "example.com", "203.0.113.0/24/1", "203.0.113.0/", "/24", "203.0.113.4 198.51.100.1", "1.2.3.4/-1"} {
		_, err := NormalizeAllowedIPs([]string{"203.0.113.4", bad})
		var ae *AllowedIPError
		if !errors.As(err, &ae) || ae.Index != 1 || ae.Value != bad || !strings.HasPrefix(ae.Msg, fmt.Sprintf("allowedIps[1] %q is not an IPv4 or IPv6 address or CIDR", bad)) {
			t.Errorf("%q must be rejected as entry 1: %v", bad, err)
		}
	}

	full := make([]string, MaxBoxAccessIPs)
	for i := range full {
		full[i] = fmt.Sprintf("198.51.100.%d", i)
	}
	if got, err := NormalizeAllowedIPs(full); err != nil || len(got) != MaxBoxAccessIPs {
		t.Fatalf("%d entries are allowed: %d %v", MaxBoxAccessIPs, len(got), err)
	}
	_, err = NormalizeAllowedIPs(append(full, "198.51.100.200"))
	var ae *AllowedIPError
	if !errors.As(err, &ae) || ae.Index != -1 || ae.Msg != "allowedIps has 51 entries; at most 50 are allowed" {
		t.Fatalf("51 entries: %v", err)
	}
}

func boxAccessCall(t *testing.T, h *harness, method, token, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, "/v1/box-access", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	h.rest.ServeHTTP(w, req)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s /v1/box-access: %d %s", method, w.Code, w.Body.String())
	}
	return w.Code, out
}

// GET/PUT /v1/box-access: never set means an empty list and null updatedAt; PUT stores the normalized list and returns the same shape;
// malformed input is a 400 naming the entry, leaving the list unchanged; [] turns it off; one list per account; no identity is 401;
// review share link and report receipt tokens are refused.
func TestBoxAccessRESTAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	_, key := seedTenant(t, h.pool, "tenant-ipa", PlanPro, 7101)
	_, other := seedTenant(t, h.pool, "tenant-ipb", PlanPro, 7102)

	code, out := boxAccessCall(t, h, http.MethodGet, key, "")
	if code != 200 || fmt.Sprint(out["allowedIps"]) != "[]" || out["updatedAt"] != nil {
		t.Fatalf("never set: %d %v", code, out)
	}

	code, out = boxAccessCall(t, h, http.MethodPut, key, `{"allowedIps":["203.0.113.4","198.51.100.7/24","2001:db8::/32","203.0.113.4/32"]}`)
	if code != 200 || fmt.Sprint(out["allowedIps"]) != "[203.0.113.4/32 198.51.100.0/24 2001:db8::/32]" || out["updatedAt"] == nil {
		t.Fatalf("put: %d %v", code, out)
	}
	firstUpdate := out["updatedAt"]
	code, out = boxAccessCall(t, h, http.MethodGet, key, "")
	if code != 200 || fmt.Sprint(out["allowedIps"]) != "[203.0.113.4/32 198.51.100.0/24 2001:db8::/32]" || out["updatedAt"] != firstUpdate {
		t.Fatalf("get after put: %d %v", code, out)
	}

	// malformed: 400 naming the entry, list unchanged
	for body, want := range map[string]string{
		`{"allowedIps":["203.0.113.4","10.0.0.300"]}`: `allowedIps[1] "10.0.0.300" is not an IPv4 or IPv6 address or CIDR (for example 203.0.113.4, 198.51.100.0/24 or 2001:db8::/32)`,
		`{"allowedIps":["example.com"]}`:              `allowedIps[0] "example.com" is not an IPv4 or IPv6 address or CIDR (for example 203.0.113.4, 198.51.100.0/24 or 2001:db8::/32)`,
		`{}`:                                          "allowedIps is required: a list of IP addresses or CIDRs, or [] to let every IP address open box URLs",
		`{"allowedIps":null}`:                         "allowedIps is required: a list of IP addresses or CIDRs, or [] to let every IP address open box URLs",
		`{"allowedIps":"1.2.3.4"}`:                    "body: ",
		`{"allowedIps":[1]}`:                          "body: ",
		`not json`:                                    "body: ",
		`{"allowedIps":[` + strings.Repeat(`"203.0.113.4",`, 50) + `"203.0.113.5"]}`: "allowedIps has 51 entries; at most 50 are allowed",
	} {
		code, out := boxAccessCall(t, h, http.MethodPut, key, body)
		msg, _ := out["error"].(string)
		if code != 400 || !strings.HasPrefix(msg, want) {
			t.Errorf("%s: want 400 %q, got %d %v", body, want, code, out)
		}
		if strings.HasPrefix(want, "allowedIps[") && out["index"] == nil {
			t.Errorf("%s: the 400 says which entry: %v", body, out)
		}
	}
	if _, out := boxAccessCall(t, h, http.MethodGet, key, ""); fmt.Sprint(out["allowedIps"]) != "[203.0.113.4/32 198.51.100.0/24 2001:db8::/32]" {
		t.Fatalf("a rejected PUT leaves the list alone: %v", out)
	}

	// one list per account
	if _, out := boxAccessCall(t, h, http.MethodGet, other, ""); fmt.Sprint(out["allowedIps"]) != "[]" || out["updatedAt"] != nil {
		t.Fatalf("another account's list: %v", out)
	}

	// identity: none is 401; review share link (rv1.) and report receipt (rr1.) tokens are 403
	if code, _ := boxAccessCall(t, h, http.MethodGet, "", ""); code != 401 {
		t.Fatalf("no identity: %d", code)
	}
	for _, tok := range []string{reviewAccessTokenVersion + ".x.y", reportReceiptTokenVersion + ".x.y"} {
		for _, m := range []string{http.MethodGet, http.MethodPut} {
			if code, _ := boxAccessCall(t, h, m, tok, `{"allowedIps":[]}`); code != 403 {
				t.Fatalf("%s with %s: want 403, got %d", m, tok, code)
			}
		}
	}

	// [] turns it off: empty list, updatedAt is when it was turned off
	code, out = boxAccessCall(t, h, http.MethodPut, key, `{"allowedIps":[]}`)
	if code != 200 || fmt.Sprint(out["allowedIps"]) != "[]" || out["updatedAt"] == nil {
		t.Fatalf("clear: %d %v", code, out)
	}
	if acc := h.svc.BoxURLAccess(context.Background(), "tenant-ipa"); acc != nil {
		t.Fatalf("no boxUrlAccess once the list is empty: %+v", acc)
	}
}

// edge gets the account's list along with the box: boxes of accounts with a list carry it, accounts without one and warm boxes have none;
// a changed list shows on the next lookup. If edge is deployed before control (no box_url_access table yet) it still finds boxes, with no list.
func TestEdgeTargetCarriesTheAccountAllowListAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-ipc", PlanPro, 7103)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.TenantID != tenant.TenantID {
		t.Fatalf("start: %+v %v", b, err)
	}
	spare := h.spare()

	if got, err := h.store.EdgeTarget(ctx, b.ID); err != nil || got.AllowedIPs != nil || got.SceneKey != b.SceneKey {
		t.Fatalf("no list yet: %+v %v", got, err)
	}
	if _, err := h.store.SetBoxAccess(ctx, tenant.TenantID, []string{"203.0.113.4/32", "2001:db8::/32"}); err != nil {
		t.Fatal(err)
	}
	if got, err := h.store.EdgeTarget(ctx, b.ID); err != nil || !slices.Equal(got.AllowedIPs, []string{"203.0.113.4/32", "2001:db8::/32"}) || got.SceneKey != b.SceneKey || got.Status != b.Status {
		t.Fatalf("with a list: %+v %v", got, err)
	}
	if got, err := h.store.EdgeTarget(ctx, spare.ID); err != nil || got.AllowedIPs != nil {
		t.Fatalf("a spare box has no account and no list: %+v %v", got, err)
	}
	if acc := h.svc.BoxURLAccess(ctx, tenant.TenantID); acc == nil || !slices.Equal(acc.AllowedIPs, []string{"203.0.113.4/32", "2001:db8::/32"}) || !strings.Contains(acc.Note, "403") {
		t.Fatalf("boxUrlAccess: %+v", acc)
	}
	if _, err := h.store.SetBoxAccess(ctx, tenant.TenantID, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := h.store.EdgeTarget(ctx, b.ID); err != nil || got.AllowedIPs != nil {
		t.Fatalf("cleared list: %+v %v", got, err)
	}

	// the list table does not exist yet (edge deployed first, migration 076 not run): lookups still work, with no list
	if _, err := h.pool.Exec(`DROP TABLE box_url_access`); err != nil {
		t.Fatal(err)
	}
	if got, err := h.store.EdgeTarget(ctx, b.ID); err != nil || got.BoxID != b.ID || got.SceneKey != b.SceneKey || got.AllowedIPs != nil {
		t.Fatalf("before migration 076: %+v %v", got, err)
	}
	if _, err := h.store.EdgeTarget(ctx, "nosuchbox001"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("before migration 076, unknown box: %v", err)
	}
}
