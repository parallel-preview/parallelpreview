package boxes

import "context"

// The links people get (a version handed over, a version sent out for testing) carry their own permission (rv1, pb1)
// and are long. A server with a link shortener (Deps.ShortLinks) hands out one short link per row, made the first
// time it is needed and kept there; without one, people get the link itself.

// ShortLinks makes short links. The same key gives the same link again.
type ShortLinks interface {
	ShortLink(ctx context.Context, member, source, targetURL, key string) (string, error)
}

func (s *Service) shortLink(ctx context.Context, tenantID, source, targetURL, key string) (string, error) {
	member, err := s.member(ctx, tenantID)
	if err != nil {
		return "", err
	}
	return s.shortLinks.ShortLink(ctx, member, source, targetURL, key)
}

// ReviewShareURL is the review link given to people: the short link of the sign-in-free review page (ReviewAccessURL). Empty when the review ended or expired (no review page to give).
func (s *Service) ReviewShareURL(ctx context.Context, b *Box, r *Review) (string, error) {
	long := s.ReviewAccessURL(b, r)
	if long == "" || s.shortLinks == nil {
		return long, nil
	}
	if r.ShortURL != "" {
		return r.ShortURL, nil
	}
	short, err := s.shortLink(ctx, b.TenantID, "review", long, "review:"+r.ID)
	if err != nil {
		return "", err
	}
	if _, err := s.store.db.ExecContext(ctx, `UPDATE reviews SET short_url=$2 WHERE id=$1`, r.ID, short); err != nil {
		return "", err
	}
	r.ShortURL = short
	return short, nil
}

// PublishShareURL is the link the publisher gives testers: the short link of PublishURL.
func (s *Service) PublishShareURL(ctx context.Context, b *Box, p *Publish) (string, error) {
	long := s.PublishURL(b, p)
	if s.shortLinks == nil {
		return long, nil
	}
	if p.ShortURL != "" {
		return p.ShortURL, nil
	}
	short, err := s.shortLink(ctx, b.TenantID, "publish", long, "publish:"+p.ID)
	if err != nil {
		return "", err
	}
	if _, err := s.store.db.ExecContext(ctx, `UPDATE publishes SET short_url=$2, updated_at=now() WHERE id=$1`, p.ID, short); err != nil {
		return "", err
	}
	p.ShortURL = short
	return short, nil
}
