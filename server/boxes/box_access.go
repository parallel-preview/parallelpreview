package boxes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

// box_access.go — the account-level IP allowlist for box URLs: GET/PUT /v1/box-access (same identities as the rest of /v1: API key,
// OAuth access token, app session; review share link and report receipt tokens are refused, see reviewAccessAllowed).
// An empty list means no restriction; with a list, edge only lets requests from listed source IPs open this account's box URLs and
// answers 403 to the rest (ipallow.go in internal/edge). The takeover page, the app's screen stream and API through control, and the
// control REST for review share links do not go through edge and are not restricted by the list.
// The list stores normalized CIDRs (single addresses as /32 or /128, host bits cleared, deduplicated, in first-seen order), at most MaxBoxAccessIPs entries.

// MaxBoxAccessIPs is the maximum number of entries (the CHECK in migration 076 uses the same number).
const MaxBoxAccessIPs = 50

// BoxAccess is an account's box URL IP allowlist; a nil UpdatedAt means it was never set.
type BoxAccess struct {
	AllowedIPs []string
	UpdatedAt  *time.Time
}

// AllowedIPError is the malformed entry in the list (Index from 0); Index -1 means a problem with the whole list (too many entries).
type AllowedIPError struct {
	Index int
	Value string
	Msg   string
}

func (e *AllowedIPError) Error() string { return e.Msg }

// NormalizeAllowedIPs validates and normalizes the list: each entry is a single IPv4/IPv6 address or CIDR (surrounding whitespace ignored).
// Single addresses become /32 or /128; CIDRs have host bits cleared (198.51.100.7/24 → 198.51.100.0/24); IPv4-mapped IPv6 (::ffff:203.0.113.4)
// is treated as IPv4; duplicates are removed, keeping first-seen order. Malformed entries or more than MaxBoxAccessIPs return *AllowedIPError.
func NormalizeAllowedIPs(in []string) ([]string, error) {
	if len(in) > MaxBoxAccessIPs {
		return nil, &AllowedIPError{Index: -1, Msg: fmt.Sprintf("allowedIps has %d entries; at most %d are allowed", len(in), MaxBoxAccessIPs)}
	}
	out := make([]string, 0, len(in))
	seen := make(map[netip.Prefix]bool, len(in))
	for i, raw := range in {
		p, ok := parseAllowedIP(raw)
		if !ok {
			return nil, &AllowedIPError{Index: i, Value: raw,
				Msg: fmt.Sprintf("allowedIps[%d] %q is not an IPv4 or IPv6 address or CIDR (for example 203.0.113.4, 198.51.100.0/24 or 2001:db8::/32)", i, raw)}
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p.String())
	}
	return out, nil
}

// parseAllowedIP turns one entry into a prefix with host bits cleared; zones (fe80::1%eth0), leading zeros (010.0.0.1) and ports are rejected.
func parseAllowedIP(raw string) (netip.Prefix, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Prefix{}, false
	}
	var p netip.Prefix
	if strings.Contains(s, "/") {
		var err error
		if p, err = netip.ParsePrefix(s); err != nil {
			return netip.Prefix{}, false
		}
	} else {
		a, err := netip.ParseAddr(s)
		if err != nil || a.Zone() != "" {
			return netip.Prefix{}, false
		}
		p = netip.PrefixFrom(a, a.BitLen())
	}
	// edge unmaps source addresses to IPv4 before matching, so IPv4-mapped entries must become IPv4 to match
	if a := p.Addr(); a.Is4In6() && p.Bits() >= 96 {
		p = netip.PrefixFrom(a.Unmap(), p.Bits()-96)
	}
	return p.Masked(), true
}

// BoxAccess returns the account's list; if never set, an empty list and nil UpdatedAt.
func (s *Store) BoxAccess(ctx context.Context, tenantID string) (BoxAccess, error) {
	var ips pq.StringArray
	var at time.Time
	err := s.db.QueryRowContext(ctx, `SELECT allowed_ips, updated_at FROM box_url_access WHERE tenant_id = $1`, tenantID).Scan(&ips, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return BoxAccess{AllowedIPs: []string{}}, nil
	}
	if err != nil {
		return BoxAccess{}, err
	}
	return BoxAccess{AllowedIPs: nonNilStrings(ips), UpdatedAt: &at}, nil
}

// SetBoxAccess replaces the account's whole list (callers run NormalizeAllowedIPs first); an empty list still writes a row, recording when it was turned off.
func (s *Store) SetBoxAccess(ctx context.Context, tenantID string, ips []string) (BoxAccess, error) {
	var out pq.StringArray
	var at time.Time
	err := s.db.QueryRowContext(ctx, `INSERT INTO box_url_access (tenant_id, allowed_ips, updated_at) VALUES ($1, $2, now())
		ON CONFLICT (tenant_id) DO UPDATE SET allowed_ips = EXCLUDED.allowed_ips, updated_at = now()
		RETURNING allowed_ips, updated_at`, tenantID, pq.Array(nonNilStrings(ips))).Scan(&out, &at)
	if err != nil {
		return BoxAccess{}, err
	}
	return BoxAccess{AllowedIPs: nonNilStrings(out), UpdatedAt: &at}, nil
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// BoxURLAccessView is boxUrlAccess in sandbox_start/sandbox_status: present only when the account restricts box URLs by IP, so the agent
// knows requests to box URLs from outside the list (including from the box itself) get 403.
type BoxURLAccessView struct {
	AllowedIPs []string `json:"allowedIps"`
	Note       string   `json:"note"`
}

const boxURLAccessNote = "This account only lets these IP addresses open its box URLs (sceneUrl, webUrl, services[].url); requests from other addresses get 403 with status ip_not_allowed. " +
	"Requests the box makes to its own URLs come from its host's public IP and are refused too unless it is listed, so inside the box use localhost or the service name."

// BoxURLAccess returns the account's boxUrlAccess; nil if the list is empty or the lookup fails (failures are logged and do not block sandbox_start/sandbox_status).
func (s *Service) BoxURLAccess(ctx context.Context, tenantID string) *BoxURLAccessView {
	if tenantID == "" || s.store == nil {
		return nil
	}
	a, err := s.store.BoxAccess(ctx, tenantID)
	if err != nil {
		log.Printf("[boxes] box url access tenant=%s: %v", tenantID, err)
		return nil
	}
	if len(a.AllowedIPs) == 0 {
		return nil
	}
	return &BoxURLAccessView{AllowedIPs: a.AllowedIPs, Note: boxURLAccessNote}
}

func boxAccessJSON(a BoxAccess) gin.H {
	var updated any
	if a.UpdatedAt != nil {
		updated = a.UpdatedAt.UTC().Format(time.RFC3339)
	}
	return gin.H{"allowedIps": nonNilStrings(a.AllowedIPs), "updatedAt": updated}
}

func (a *REST) getBoxAccess(c *gin.Context) {
	acc, err := a.svc.store.BoxAccess(c.Request.Context(), principal(c).TenantID)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, boxAccessJSON(acc))
}

func (a *REST) putBoxAccess(c *gin.Context) {
	var body struct {
		AllowedIPs *[]string `json:"allowedIps"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body: " + err.Error()})
		return
	}
	if body.AllowedIPs == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "allowedIps is required: a list of IP addresses or CIDRs, or [] to let every IP address open box URLs"})
		return
	}
	ips, err := NormalizeAllowedIPs(*body.AllowedIPs)
	if err != nil {
		var ae *AllowedIPError
		if errors.As(err, &ae) && ae.Index >= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": ae.Msg, "index": ae.Index, "value": ae.Value})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	p := principal(c)
	acc, err := a.svc.store.SetBoxAccess(c.Request.Context(), p.TenantID, ips)
	if err != nil {
		WriteError(c, err)
		return
	}
	log.Printf("[rest] box url access tenant=%s: %d entries", p.TenantID, len(acc.AllowedIPs))
	c.JSON(http.StatusOK, boxAccessJSON(acc))
}
