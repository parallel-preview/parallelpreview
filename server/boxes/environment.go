package boxes

import (
	"context"
	"net"
)

// EnvironmentSource is implemented by the envs package: identifies the tenant's environment when a box starts, and hands over the
// service settings and private endpoints at claim time.
type EnvironmentSource interface {
	// Resolve finds the tenant's environment by name and returns its id and externalBaseUrl; returns *UserError if not found.
	Resolve(ctx context.Context, tenantID, name string) (id, externalBaseURL string, err error)
	// ForClaim returns each service's full settings in the environment (decrypted) and the private endpoints the box may reach.
	ForClaim(ctx context.Context, tenantID, environmentID string) (map[string]map[string]string, []PrivateEndpoint, error)
	// Name returns the environment's name (shown by sandbox_status); empty if the environment was deleted.
	Name(ctx context.Context, tenantID, environmentID string) string
	// AWSRole returns the AWS role and region this environment grants to boxes; empty strings if not set.
	AWSRole(ctx context.Context, tenantID, environmentID string) (roleARN, region string, err error)
}

// TunnelDialer is implemented by the envs relay: connects a box to a private endpoint in its environment.
type TunnelDialer interface {
	DialForBox(ctx context.Context, tenantID, environmentID, host string, port int) (net.Conn, error)
}

// withoutServiceHosts drops private endpoints that conflict with services the box declares: a modified service runs inside the box,
// so that name (or address range)
// must point to the box itself; other, unmodified services still reach dev through the connector. When a service is declared as an
// address range, endpoints on the same port that fall inside the range are dropped too.
func withoutServiceHosts(eps []PrivateEndpoint, services []ServiceSpec) []PrivateEndpoint {
	if len(services) == 0 {
		return eps
	}
	names := make(map[string]bool, len(services))
	var ranges []addrRangeService
	for _, s := range services {
		names[s.Name] = true
		if rng, _, _ := ParseServiceAddrRange(s.Name); rng != nil {
			ranges = append(ranges, addrRangeService{rng: rng, port: s.Port})
		}
	}
	out := make([]PrivateEndpoint, 0, len(eps))
	for _, e := range eps {
		if names[e.Host] {
			continue
		}
		if ip := net.ParseIP(e.Host); ip != nil && inAnyRange(ranges, ip, e.Port) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// addrRangeService is a service declared as an address range (range + port).
type addrRangeService struct {
	rng  *net.IPNet
	port int
}

func inAnyRange(ranges []addrRangeService, ip net.IP, port int) bool {
	for _, r := range ranges {
		if r.port == port && r.rng.Contains(ip) {
			return true
		}
	}
	return false
}
