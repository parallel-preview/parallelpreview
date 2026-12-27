package boxes

import (
	"context"
	"net/url"
	"testing"
	"time"
)

// echoShortLinks stands in for the hosted short-link service: the returned URL carries the creator, the target and the key in its query, so tests can read them back from the handed-out link (shortTarget).
type echoShortLinks struct{}

func (echoShortLinks) ShortLink(_ context.Context, member, source, target, key string) (string, error) {
	return "https://pp.example.test/go/" + source + "?" + url.Values{"member": {member}, "to": {target}, "key": {key}}.Encode(), nil
}

// shortTarget is the long URL that a short link built by echoShortLinks points to.
func shortTarget(t *testing.T, link string) string {
	t.Helper()
	u, err := url.Parse(link)
	if err != nil || u.Host != "pp.example.test" || u.Query().Get("to") == "" {
		t.Fatalf("not a short link: %q", link)
	}
	return u.Query().Get("to")
}

// bindMember binds the tenant to a hosted-account member, so handed-out short links are created under the box owner's member.
func bindMember(t *testing.T, h *harness, tenantID string) {
	t.Helper()
	h.sql(`INSERT INTO member_bindings (tenant_id, member_id) VALUES ($1, 'member-' || $1)`, tenantID)
}

// Without a link shortener people get the link itself, and nothing is kept in place of a short one.
func TestReviewLinkWithoutAShortener(t *testing.T) {
	signer, err := NewSigner("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(Deps{Signer: signer, AppURL: "http://localhost:8080", Domain: "localhost"})
	b := &Box{ID: "b1", TenantID: "owner", Status: StatusReady}
	r := &Review{ID: "r1", BoxID: "b1", TenantID: "owner", Status: ReviewWaiting, CreatedAt: time.Now()}
	got, err := s.ReviewShareURL(context.Background(), b, r)
	if err != nil || got == "" || got != s.ReviewAccessURL(b, r) || r.ShortURL != "" {
		t.Fatalf("share link %q (want %q), short %q, %v", got, s.ReviewAccessURL(b, r), r.ShortURL, err)
	}
}
