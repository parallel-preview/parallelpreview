package boxes

import (
	"context"
	"errors"
	"net"
	"slices"
)

// links.go — box-to-box links (F1). B declares {name, port, fromBox: A, fromPort} (in sandbox_start, or with sandbox_wire while running),
// stored in B's services. B's boxd treats it as a private address: connections to name:port go out through control's tunnel;
// the tunnel recognizes a link and calls GET /link?port=<fromPort> on A's boxd (with A's box token), then splices the two sides as-is.
// Only boxes of the same tenant are linked: checked once when the link is created and again on every connection. Errors go back to B's boxd in English and are written to B's private-endpoints.log.

// resolveLinks validates and completes links when they are created (sandbox_start, sandbox_wire): fromBox must be a box of the same tenant that has not been reaped,
// and not the box itself; if the other box has already checked in it must support links; when fromPort is not given it is the targetPort of the other box's service with the same name, or port if there is none.
func (s *Service) resolveLinks(ctx context.Context, tenantID, selfID string, specs []ServiceSpec) ([]ServiceSpec, error) {
	out := make([]ServiceSpec, len(specs))
	for i, spec := range specs {
		out[i] = spec
		if !spec.IsLink() {
			continue
		}
		if spec.FromBox == selfID {
			return nil, userErr(400, "link %s: a box cannot link to itself", spec.Name)
		}
		a, err := s.store.GetOwned(ctx, tenantID, spec.FromBox)
		if errors.Is(err, ErrNotFound) {
			return nil, userErr(400, "link %s: box %s is not a box in this account", spec.Name, spec.FromBox)
		}
		if err != nil {
			return nil, err
		}
		if Final(a.Status) || a.Status == StatusStopping {
			return nil, userErr(410, "link %s: box %s is %s (%s); link to a running box", spec.Name, a.ID, a.Status, a.StatusReason)
		}
		if a.BoxdVersion != "" && !slices.Contains(a.BoxdFeatures, FeatureLink) {
			return nil, userErr(409, "link %s: box %s runs an older image (boxd %s) that cannot serve links; start a new box for it and link to that one", spec.Name, a.ID, a.BoxdVersion)
		}
		if out[i].FromPort == 0 {
			out[i].FromPort = spec.Port
			for _, other := range a.Services {
				if other.Name == spec.Name && !other.IsLink() {
					out[i].FromPort = other.Target()
				}
			}
		}
		if what, own := boxdPorts[out[i].FromPort]; own {
			return nil, userErr(400, "link %s: port %d in box %s is %s; pass fromPort, the port your process listens on there", spec.Name, out[i].FromPort, a.ID, what)
		}
	}
	return out, nil
}

// linkFor returns the link b declared whose name and port both match.
func linkFor(b *Box, host string, port int) (ServiceSpec, bool) {
	for _, s := range b.Services {
		if s.IsLink() && s.Name == host && s.Port == port {
			return s, true
		}
	}
	return ServiceSpec{}, false
}

// DialLink connects one of b's links to fromBox's boxd. The other box's state decides the outcome:
//
//	frozen, or being frozen by cleanup  thaw first (wait for an in-progress freeze; the credit gate applies as usual; one thaw per box at a time), then connect
//	claimed (still booting)            409 still starting
//	terminated, interrupted, stopping  410 with the reason; re-point it with sandbox_wire
//	older image (no links)             409 runs an older image
//	nothing listens on that port      502 nothing listens on port N in box A (A's boxd's own message)
func (s *Service) DialLink(ctx context.Context, b *Box, l ServiceSpec) (net.Conn, error) {
	a, err := s.store.Get(ctx, l.FromBox)
	if errors.Is(err, ErrNotFound) || (err == nil && a.TenantID != b.TenantID) {
		return nil, userErr(403, "link %s: box %s is not a box in this account; re-point the link with sandbox_wire", l.Name, l.FromBox)
	}
	if err != nil {
		return nil, err
	}
	if Final(a.Status) || a.Status == StatusStopping {
		reason := a.StatusReason
		if reason == "" {
			reason = "no reason recorded"
		}
		return nil, userErr(410, "link %s: box %s is %s (%s); start a new box and re-point the link with sandbox_wire", l.Name, a.ID, a.Status, reason)
	}
	if a.Asleep() {
		if a, err = s.thawShared(ctx, a); err != nil {
			return nil, err
		}
	}
	if a.Status == StatusClaimed || !a.Reported() {
		return nil, userErr(409, "link %s: box %s is still starting; retry once it is ready", l.Name, a.ID)
	}
	if !Operable(a.Status) {
		return nil, userErr(409, "link %s: box %s is %s", l.Name, a.ID, a.Status)
	}
	if !slices.Contains(a.BoxdFeatures, FeatureLink) {
		return nil, userErr(409, "link %s: box %s runs an older image (boxd %s) that cannot serve links; start a new box for it and re-point the link with sandbox_wire", l.Name, a.ID, a.BoxdVersion)
	}
	conn, err := s.boxd.Link(ctx, a, a.BoxToken, l.FromPort)
	if err != nil {
		var be *BoxdError
		switch {
		case errors.As(err, &be) && be.Status == 404:
			return nil, userErr(409, "link %s: box %s runs an older image that cannot serve links; start a new box for it and re-point the link with sandbox_wire", l.Name, a.ID)
		case errors.As(err, &be):
			return nil, userErr(be.Status, "link %s: %s", l.Name, be.Message)
		case errors.Is(err, ErrBoxUnreachable):
			return nil, userErr(502, "link %s: box %s did not answer (its boxd may be restarting); retry in a moment", l.Name, a.ID)
		}
		return nil, err
	}
	_ = s.store.Touch(ctx, a.ID)
	return conn, nil
}

// linkEndpoints turns links into private addresses B's boxd understands, and drops environment endpoints on the same host:port as a link (the link wins).
func linkEndpoints(endpoints []PrivateEndpoint, links []ServiceSpec) []PrivateEndpoint {
	if len(links) == 0 {
		return endpoints
	}
	taken := map[PrivateEndpoint]bool{}
	for _, l := range links {
		taken[PrivateEndpoint{Host: l.Name, Port: l.Port}] = true
	}
	out := make([]PrivateEndpoint, 0, len(endpoints)+len(links))
	for _, e := range endpoints {
		if !taken[e] {
			out = append(out, e)
		}
	}
	for _, l := range links {
		out = append(out, PrivateEndpoint{Host: l.Name, Port: l.Port})
	}
	return out
}

// LinkView is links[] in sandbox_status: each of B's links, the other box's current state, and the connection count and latest failure reason reported by B's boxd.
type LinkView struct {
	Name       string `json:"name"`
	Port       int    `json:"port"`
	FromBox    string `json:"fromBox"`
	FromPort   int    `json:"fromPort"`
	FromStatus string `json:"fromStatus"`
	Active     int    `json:"active"`
	Opened     int    `json:"opened"`
	Failed     int    `json:"failed"`
	LastError  string `json:"lastError,omitempty"`
}

// linkViews builds B's links[]; h is B's health (without it, only the declaration and the other box's state).
func (s *Service) linkViews(ctx context.Context, b *Box, h *Health) []LinkView {
	var out []LinkView
	for _, l := range b.Services {
		if !l.IsLink() {
			continue
		}
		v := LinkView{Name: l.Name, Port: l.Port, FromBox: l.FromBox, FromPort: l.FromPort, FromStatus: "gone"}
		if a, err := s.store.Get(ctx, l.FromBox); err == nil && a.TenantID == b.TenantID {
			v.FromStatus = a.Status
		}
		if h != nil {
			for _, st := range h.PrivateEndpoints {
				if st.Host == l.Name && st.Port == l.Port {
					v.Active, v.Opened, v.Failed, v.LastError = st.Active, st.Opened, st.Failed, st.LastError
				}
			}
		}
		out = append(out, v)
	}
	return out
}
