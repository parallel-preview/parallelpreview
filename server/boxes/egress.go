package boxes

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"

	"github.com/parallel-preview/parallelpreview/server/placement"
)

// egress.go — dedicated egress IP (sandbox_start { egress: "dedicated" }, POST /v1/egress-ip/proxy).
//
// An account's fixed IP is an Elastic IP (the address stays the same until it is given back to AWS). Once assigned it is associated
// one-to-one with a private IP on an egress gateway ENI and stays there; it does not move with boxes. The gateway is an authenticated
// HTTPS proxy: once the account id and egress credential check out, it connects out using that private IP as the source, so the outside
// world sees the account's Elastic IP.
//   - Gateway machines are opened by the hosted control plane's gateway pool (RegisterGatewayPool; gateways may also be opened by
//     hand): their ENIs carry the tags psbx:egress-gateway=<id>, psbx:stage and psbx:egress-endpoint=<domain>:<port>, with private
//     IPs pre-assigned to capacity. Gateways are found by tag here, and an account gets a free private IP from the lowest-numbered
//     gateway first (the primary private IP of the device-0 ENI is the proxy entry and is never given to an account).
//     A gateway without psbx:egress-endpoint is still being opened and not yet verified, and is not given to accounts. Every time
//     an address is assigned, the gateway pool checks whether enough free slots remain (Check).
//   - Egress credential: derived as HMAC(EGRESS_PROXY_SECRET, account, allocation, generation); the table stores only the
//     generation (proxy_generation), and gateways only receive the hash (POST /v1/internal/egress-gateways/{id}/sync).
//     Rotating = generation + 1; the old credential stops working at the gateway's next sync and open connections are dropped.
//   - Boxes with egress: dedicated: control calls PUT /v1/boxes/{id}/egress {proxyUrl, proxyAddr} on the hostd of the box's host;
//     hostd routes that slot's outbound TCP into its own transparent proxy and CONNECTs out through the gateway; UDP is blocked.
//     Several dedicated boxes of the same account can use the same IP at the same time. Restoring on another host does the same
//     PUT (hostd blocks egress until then); the IP never moves. Only hosts with egressProxy are used; EC2 boxes are not supported.
//   - Fixed IPs are only ever assigned by the operator's backend: default, the one a plan includes, through POST /v1/egress-ips with a
//     token whose claims say the plan was checked (fixedIp, Principal.FixedIP); others the member bought through POST /internal/egress-ips.
//     Starting a box, PUT egress, the proxy, the person's own sign-in and API key only use one the account already has
//     (selectEgressResource), and are refused without one. A server with no such backend assigns none.
//   - When the IP was last used (last_used_at): whenever it is wanted (assigned, a box started or attached, a proxy URL fetched), when a box
//     leaves it, and proxy usage brought back by gateway syncs.
//   - Idle release: an IP with no dedicated box that has not ended, last used and its last box ended longer than egressIdleRelease ago
//     (EGRESS_IP_IDLE_RELEASE_DAYS), and not held (POST /internal/egress-ips/hold, for plans that include it), is taken back from the
//     account by the sweep and given back to AWS. A bought one follows its paid-up date: past it the gateway stops passing it
//     (GatewayEgressIPs) and it cannot be picked (selectEgressResource); boxes already on it start, run and stop as usual with only their
//     outbound connections held; it is given back if not renewed within paidEgressGrace.
//     When an archived box is restored after its IP was given back, it takes the account's current one, or the ordinary egress when the
//     account has none (connectEgress).
//   - The scheme before 2026/12 (a secondary private IP on the host ENI per box, SNAT, the Elastic IP bound to it and moved between hosts) is
//     gone. IPs still bound to a box that way (egress_ips.box_id set, gateway_id empty) are moved to a gateway by the sweep after that box
//     ends, and the host's private IP is returned; boxes still running on such an old host are left as they are.

const (
	EgressDedicated = "dedicated"
	// HostFeatureEgressProxy: hostd supports dedicated egress via the gateway (PUT/DELETE /v1/boxes/{id}/egress with proxyUrl; on restore
	// it reconnects or blocks egress first).
	// The older egressProxy mode (secondary private IP on the host ENI + SNAT) is no longer used.
	HostFeatureEgressProxy = "egressProxy"
	// egressHostAttempts: how many hosts one box start tries when dedicated egress cannot be connected on a host.
	egressHostAttempts = 3
	// gatewayCacheTTL: how long the gateways' ENIs and addresses are cached (gateways rarely change).
	gatewayCacheTTL = time.Minute
)

// TagEgressGateway and TagEgressEndpoint are set on every ENI of a gateway (by infrastructure).
const (
	TagEgressGateway  = "psbx:egress-gateway"
	TagEgressEndpoint = "psbx:egress-endpoint"
)

// egressCallTimeout: the longest one call to hostd to connect dedicated egress may take (shortened in tests). A stuck host must not use
// up the whole claim time; there must be time left to switch hosts.
var egressCallTimeout = 30 * time.Second

// egressHostReason prefixes the error when dedicated egress cannot be connected on a host, followed by the host id. It is also the box's
// start failure reason (status_reason):
// boxes started from a snapshot recognize it to switch hosts (the claim runs in the background, possibly on another control task).
const egressHostReason = "dedicated egress on host "

// egressHostError: dedicated egress cannot be connected on this host (hostd refused). Another host usually works: box starts retry on
// another host (startWarm, startSnapshot),
// up to egressHostAttempts hosts per start.
type egressHostError struct {
	HostID string
	Err    error
}

func (e *egressHostError) Error() string { return egressHostReason + e.HostID + ": " + e.Err.Error() }
func (e *egressHostError) Unwrap() error { return e.Err }

// egressTries holds the hosts where dedicated egress failed during one box start; later warm-box and host picks skip them
// (ClaimParams.excludedHosts).
type egressTries struct {
	hosts []string
	err   error // reason of the last failure
}

// retry records that host failed and reports whether another host may be tried.
func (t *egressTries) retry(host string, err error) bool {
	t.hosts = append(t.hosts, host)
	t.err = err
	return len(t.hosts) < egressHostAttempts
}

// failure is the error returned to the caller when every tried host failed.
func (t *egressTries) failure() error {
	return userErr(502, "could not connect the dedicated egress IP on host(s) %s: %v", strings.Join(t.hosts, ", "), t.err)
}

// AddressAPI is the EC2 API used by dedicated egress (implemented by *ec2.Client; fakes in tests).
type AddressAPI interface {
	AllocateAddress(ctx context.Context, in *ec2.AllocateAddressInput, optFns ...func(*ec2.Options)) (*ec2.AllocateAddressOutput, error)
	ReleaseAddress(ctx context.Context, in *ec2.ReleaseAddressInput, optFns ...func(*ec2.Options)) (*ec2.ReleaseAddressOutput, error)
	DescribeAddresses(ctx context.Context, in *ec2.DescribeAddressesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error)
	AssociateAddress(ctx context.Context, in *ec2.AssociateAddressInput, optFns ...func(*ec2.Options)) (*ec2.AssociateAddressOutput, error)
	DisassociateAddress(ctx context.Context, in *ec2.DisassociateAddressInput, optFns ...func(*ec2.Options)) (*ec2.DisassociateAddressOutput, error)
	// UnassignPrivateIpAddresses is only used to return the secondary private IPs the legacy scheme assigned on host ENIs (after moving to a gateway).
	UnassignPrivateIpAddresses(ctx context.Context, in *ec2.UnassignPrivateIpAddressesInput, optFns ...func(*ec2.Options)) (*ec2.UnassignPrivateIpAddressesOutput, error)
	DescribeNetworkInterfaces(ctx context.Context, in *ec2.DescribeNetworkInterfacesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeNetworkInterfacesOutput, error)
	CreateTags(ctx context.Context, in *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error)
}

// TagTenant is set on the account's Elastic IP: if control dies mid-allocation, the next attempt claims it back by this tag instead of
// allocating another.
const TagTenant = "psbx:tenant"

// requiredHostFeatures lists what the host's hostd must support for this egress: dedicated egress only goes to hosts with egressProxy.
func requiredHostFeatures(egress string) []string {
	if egress == EgressDedicated {
		return []string{HostFeatureEgressProxy}
	}
	return nil
}

// CleanEgress validates sandbox_start's egress: empty or "shared" is the shared egress (returns ""), "dedicated" is the account's dedicated IP.
func CleanEgress(v string) (string, error) {
	switch strings.TrimSpace(v) {
	case "", "shared":
		return "", nil
	case EgressDedicated:
		return EgressDedicated, nil
	}
	return "", fmt.Errorf(`egress must be "shared" or "dedicated"`)
}

// GatewaySlot is a private IP on a gateway that can be given to an account.
type GatewaySlot struct {
	Gateway   string
	ENI       string
	PrivateIP string
}

// Gateway is one gateway: its proxy entry (Endpoint is the proxyUrl's host:port, EntryIP is the in-VPC address to reach it,
// EntryPublicIP is the entry EIP)
// and the private IPs that can be given to accounts.
type Gateway struct {
	ID            string
	Endpoint      string
	EntryIP       string
	EntryPublicIP string
	Slots         []GatewaySlot
	// Retiring: the gateway pool is retiring it (after egress_gateways.retiring is set); it gets no new accounts, existing ones keep using it.
	Retiring bool
}

// egressNet is the dedicated egress part of Service: the EC2 API, the egress credential key and the gateway list cache.
type egressNet struct {
	api     AddressAPI
	region  string
	regions map[string]*gatewayCache
	stage   string
	secret  []byte // EGRESS_PROXY_SECRET; empty means no egress credentials can be issued

	mu    sync.Mutex
	locks map[string]*sync.Mutex // allocation or tenant → serializes actions on the same IP

	gwMu sync.Mutex
}

type gatewayCache struct {
	gateways  []*Gateway
	gwSeen    []string // every gateway id seen in ENI tags (including ones still being opened and not given to accounts)
	gwFetched time.Time
}

func newEgressNet(api AddressAPI, stage, region string, regions []string, secret []byte) *egressNet {
	n := &egressNet{api: api, stage: stage, region: region, secret: secret, regions: map[string]*gatewayCache{}}
	for _, r := range append(slices.Clone(regions), region) {
		n.regions[r] = &gatewayCache{}
	}
	return n
}

func egressRegion(region string) func(*ec2.Options) {
	return func(o *ec2.Options) { o.Region = region }
}

func (n *egressNet) lock(key string) func() {
	n.mu.Lock()
	if n.locks == nil {
		n.locks = map[string]*sync.Mutex{}
	}
	m, ok := n.locks[key]
	if !ok {
		m = &sync.Mutex{}
		n.locks[key] = m
	}
	n.mu.Unlock()
	m.Lock()
	return m.Unlock
}

func awsCode(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

// egressUnavailable: this control plane has no EC2 address API (tests or not configured), so dedicated egress cannot be used.
func (s *Service) egressUnavailable() error {
	return userErr(503, "dedicated egress is not available on this control plane")
}

// ListGateways finds this stage's gateways by ENI tag (cached for gatewayCacheTTL; fresh forces a new lookup).
func (s *Service) ListGateways(ctx context.Context, region string, fresh bool) ([]*Gateway, error) {
	n := s.egress
	n.gwMu.Lock()
	defer n.gwMu.Unlock()
	c, ok := n.regions[region]
	if !ok {
		return nil, userErr(503, "fixed IP region %s is not configured", region)
	}
	if !fresh && c.gateways != nil && s.now().Sub(c.gwFetched) < gatewayCacheTTL {
		return c.gateways, nil
	}
	out, err := n.api.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{Filters: []ec2types.Filter{
		{Name: aws.String("tag-key"), Values: []string{TagEgressGateway}},
		{Name: aws.String("tag:" + TagStage), Values: []string{n.stage}},
	}}, egressRegion(region))
	if err != nil {
		return nil, fmt.Errorf("look up the egress gateways: %w", err)
	}
	byID := map[string]*Gateway{}
	var seen []string
	for _, ni := range out.NetworkInterfaces {
		tags := map[string]string{}
		for _, t := range ni.TagSet {
			tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
		}
		id := tags[TagEgressGateway]
		if id != "" && !slices.Contains(seen, id) {
			seen = append(seen, id)
		}
		if id == "" || ni.Attachment == nil || ni.NetworkInterfaceId == nil {
			continue // ENI not yet attached to a gateway machine
		}
		g := byID[id]
		if g == nil {
			g = &Gateway{ID: id}
			byID[id] = g
		}
		if ep := tags[TagEgressEndpoint]; ep != "" {
			g.Endpoint = ep
		}
		entry := aws.ToInt32(ni.Attachment.DeviceIndex) == 0
		for _, p := range ni.PrivateIpAddresses {
			ip := aws.ToString(p.PrivateIpAddress)
			if ip == "" {
				continue
			}
			if entry && aws.ToBool(p.Primary) {
				g.EntryIP = ip
				if p.Association != nil {
					g.EntryPublicIP = aws.ToString(p.Association.PublicIp)
				}
				continue
			}
			g.Slots = append(g.Slots, GatewaySlot{Gateway: id, ENI: aws.ToString(ni.NetworkInterfaceId), PrivateIP: ip})
		}
	}
	list := make([]*Gateway, 0, len(byID))
	for _, g := range byID {
		if g.Endpoint == "" {
			continue // the gateway pool is still opening it; not verified yet
		}
		if g.EntryIP == "" {
			log.Printf("[egress] gateway %s has no entry ENI (device 0); not used", g.ID)
			continue
		}
		sort.Slice(g.Slots, func(i, j int) bool { return g.Slots[i].ENI+g.Slots[i].PrivateIP < g.Slots[j].ENI+g.Slots[j].PrivateIP })
		list = append(list, g)
	}
	retiring, err := s.store.RetiringEgressGatewayIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("retiring egress gateways: %w", err)
	}
	for _, g := range list {
		g.Retiring = retiring[g.ID]
	}
	// Sort by number (gw-2 before gw-10): lower gateways fill first so higher ones drain and the gateway pool can retire them
	slices.SortFunc(list, func(a, b *Gateway) int { return GatewayCompare(a.ID, b.ID) })
	c.gateways, c.gwSeen, c.gwFetched = list, seen, s.now()
	return list, nil
}

// GatewayNumber returns N of gw-<N>, or -1 for any other form.
func GatewayNumber(id string) int {
	n, err := strconv.Atoi(id[strings.LastIndex(id, "-")+1:])
	if err != nil || !strings.HasPrefix(id, "gw-") || n < 0 {
		return -1
	}
	return n
}

// GatewayCompare sorts by number (gw-2 before gw-10); ids not of the form gw-<N> sort after, by string.
func GatewayCompare(a, b string) int {
	na, nb := GatewayNumber(a), GatewayNumber(b)
	switch {
	case na >= 0 && nb >= 0 && na != nb:
		return na - nb
	case na >= 0 && nb < 0:
		return -1
	case na < 0 && nb >= 0:
		return 1
	}
	return strings.Compare(a, b)
}

// ForgetGateways drops the gateway list cache (the gateway pool just verified a gateway, so the next IP assignment sees it).
func (s *Service) ForgetGateways(region string) {
	if s.egress == nil {
		return
	}
	s.egress.gwMu.Lock()
	defer s.egress.gwMu.Unlock()
	if c := s.egress.regions[region]; c != nil {
		c.gateways, c.gwFetched = nil, time.Time{}
	}
}

func (s *Service) SeenGatewayIDs(region string) []string {
	if s.egress == nil {
		return nil
	}
	s.egress.gwMu.Lock()
	defer s.egress.gwMu.Unlock()
	if c := s.egress.regions[region]; c != nil {
		return slices.Clone(c.gwSeen)
	}
	return nil
}

func (s *Service) checkGatewayPool(ctx context.Context, region string) {
	if p := s.gatewayPools[region]; p != nil {
		p.Check(ctx)
	}
}

func (s *Service) gatewayByID(ctx context.Context, region, id string) (*Gateway, error) {
	for _, fresh := range []bool{false, true} {
		list, err := s.ListGateways(ctx, region, fresh)
		if err != nil {
			return nil, err
		}
		for _, g := range list {
			if g.ID == id {
				return g, nil
			}
		}
	}
	return nil, fmt.Errorf("egress gateway %s not found", id)
}

// EgressIPView is the dedicated IP returned by GET /v1/egress-ip.
type EgressIPView struct {
	Region    string `json:"region"`
	ID        string `json:"id"`
	PublicIP  string `json:"publicIp"`
	CreatedAt string `json:"createdAt"`
}

func egressIPView(e *EgressIP) *EgressIPView {
	if e == nil {
		return nil
	}
	return &EgressIPView{Region: e.Region, ID: normalizedEgressID(e.ResourceID), PublicIP: e.PublicIP, CreatedAt: e.CreatedAt.UTC().Format(time.RFC3339)}
}

// TenantEgressIP returns the account's dedicated IP (nil if none).
func (s *Service) TenantEgressIP(ctx context.Context, tenantID string) (*EgressIP, error) {
	e, err := s.store.ActiveEgressIP(ctx, tenantID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return e, err
}

// EnsureEgressResource returns this fixed IP of the account, assigning one in region if missing (empty is the region control runs in) and
// attaching it to a gateway. An address left by a crash mid-allocation (has the account tag, not in the table) is claimed back first
// instead of allocating another. Whether one may be assigned is checked by the caller (ensureEgressResource, the internal endpoint).
func (s *Service) EnsureEgressResource(ctx context.Context, tenantID, resourceID, region string) (*EgressIP, error) {
	return s.ensureEgressUntil(ctx, tenantID, resourceID, region, time.Time{})
}

// ensureEgressUntil is EnsureEgressResource; a non-zero paidUntil marks one a member bought, and its paid-up date is recorded before it is used.
func (s *Service) ensureEgressUntil(ctx context.Context, tenantID, resourceID, region string, paidUntil time.Time) (*EgressIP, error) {
	for range 2 { // the one the account had was taken back this very moment: assign again; a freshly assigned one is not taken back
		e, err := s.allocateEgressResource(ctx, tenantID, resourceID, region)
		if err != nil {
			return nil, err
		}
		if !paidUntil.IsZero() {
			if e, err = s.store.HoldEgressIP(ctx, e.AllocationID, paidUntil, true); errors.Is(err, ErrNotFound) {
				continue
			} else if err != nil {
				return nil, err
			}
		}
		if e, err = s.useEgressIP(ctx, e); err != nil || e != nil {
			return e, err
		}
	}
	return nil, errEgressIPJustReleased
}

// errEgressIPJustReleased: the account's IP was taken back just as one was wanted; calling again is enough.
var errEgressIPJustReleased = userErr(503, "the account's fixed IP was given back a moment ago; try again")

// useEgressIP is wanting this fixed IP now: records that it is used (so it is not taken back for a while) and attaches it to a gateway if needed. One already taken back from the account returns nil,
// the same as the account not having it.
func (s *Service) useEgressIP(ctx context.Context, e *EgressIP) (*EgressIP, error) {
	if ok, err := s.store.UseEgressIP(ctx, e.AllocationID); err != nil || !ok {
		return nil, err
	}
	if e.GatewayID != "" && e.AssociationID != "" {
		return e, nil
	}
	unlock := s.egress.lock(e.AllocationID)
	defer unlock()
	return s.attachToGateway(ctx, e.AllocationID)
}

// pastPaidPeriod: a fixed IP a member bought is past its paid-up date: the gateway does not pass it, and boxes using it are not moved to another address. The address is still kept for them (paidEgressGrace) and works again once renewed.
func (s *Service) pastPaidPeriod(e *EgressIP) bool {
	return e.Managed && (e.HoldUntil == nil || !e.HoldUntil.After(s.now()))
}

func (s *Service) allocateEgressResource(ctx context.Context, tenantID, resourceID, region string) (*EgressIP, error) {
	if !egressResourceIDPattern.MatchString(resourceID) {
		return nil, userErr(400, "invalid fixed IP resource id")
	}
	if s.egress == nil {
		return nil, s.egressUnavailable()
	}
	if e, err := s.TenantEgressResource(ctx, tenantID, resourceID); err != nil || e != nil {
		return e, err
	}
	unlock := s.egress.lock("tenant:" + tenantID + ":" + resourceID)
	defer unlock()
	if e, err := s.TenantEgressResource(ctx, tenantID, resourceID); err != nil || e != nil {
		return e, err
	}
	if region == "" {
		region = s.egress.region
	}
	if _, ok := s.egress.regions[region]; !ok {
		return nil, userErr(503, "fixed IP region %s is not configured", region)
	}
	found, err := s.egress.api.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{Filters: []ec2types.Filter{
		{Name: aws.String("tag:" + TagTenant), Values: []string{tenantID}},
		{Name: aws.String("tag:" + TagStage), Values: []string{s.egress.stage}},
	}}, egressRegion(region))
	if err != nil {
		return nil, fmt.Errorf("look up the account's egress IP: %w", err)
	}
	var e *EgressIP
	for _, a := range found.Addresses {
		matches := resourceID == "default"
		for _, tag := range a.Tags {
			if aws.ToString(tag.Key) == "psbx:egress-resource" {
				matches = aws.ToString(tag.Value) == resourceID
			}
		}
		if !matches || a.AllocationId == nil || a.PublicIp == nil {
			continue
		}
		known, err := s.store.EgressIPByAllocation(ctx, *a.AllocationId)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		if known != nil && known.ReleasedAt != nil {
			continue // taken back: AWS still lists it for a few seconds before and after it is given back
		}
		e = &EgressIP{Region: region, AllocationID: *a.AllocationId, TenantID: tenantID, ResourceID: resourceID, PublicIP: *a.PublicIp}
		break
	}
	if e == nil {
		out, err := s.egress.api.AllocateAddress(ctx, &ec2.AllocateAddressInput{Domain: ec2types.DomainTypeVpc, NetworkBorderGroup: aws.String(region), TagSpecifications: []ec2types.TagSpecification{{
			ResourceType: ec2types.ResourceTypeElasticIp,
			Tags: []ec2types.Tag{
				{Key: aws.String(TagTenant), Value: aws.String(tenantID)},
				{Key: aws.String(TagStage), Value: aws.String(s.egress.stage)},
				{Key: aws.String("psbx:egress-resource"), Value: aws.String(resourceID)},
				{Key: aws.String("Name"), Value: aws.String("psbx-egress-" + tenantID)},
			},
		}}}, egressRegion(region))
		if err != nil {
			if awsCode(err) == "AddressLimitExceeded" {
				log.Printf("[egress-ips] ALERT no Elastic IP left in %s for tenant %s: %v", region, tenantID, err)
				return nil, userErr(503, "no dedicated egress IP can be allocated right now; try again later")
			}
			return nil, fmt.Errorf("allocate the account's egress IP: %w", err)
		}
		e = &EgressIP{Region: region, AllocationID: aws.ToString(out.AllocationId), TenantID: tenantID, ResourceID: resourceID, PublicIP: aws.ToString(out.PublicIp)}
		log.Printf("[egress] tenant %s: allocated %s (%s)", tenantID, e.PublicIP, e.AllocationID)
	}
	inserted, err := s.store.InsertEgressIP(ctx, e)
	if err != nil {
		return nil, err
	}
	cur, err := s.TenantEgressResource(ctx, tenantID, resourceID)
	if err != nil {
		return nil, err
	}
	if !inserted && (cur == nil || cur.AllocationID != e.AllocationID) {
		// Another task assigned one for this account at the same time: use theirs and release ours (not when the one claimed back is theirs)
		if _, rerr := s.egress.api.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{AllocationId: aws.String(e.AllocationID)}, egressRegion(e.Region)); rerr != nil {
			log.Printf("[egress] release the extra address %s of %s: %v", e.AllocationID, tenantID, rerr)
		}
	}
	if cur == nil {
		return nil, errEgressIPJustReleased
	}
	return cur, nil
}

// attachToGateway attaches the dedicated IP to a free private IP on a gateway (the caller holds this allocation's lock). If already
// attached, it checks AWS still has it and re-attaches if not.
// An IP still bound to a host ENI by the legacy scheme is moved too: the Elastic IP is re-associated to the gateway
// (AllowReassociation) and the host's private IP is returned.
func (s *Service) attachToGateway(ctx context.Context, allocationID string) (*EgressIP, error) {
	e, err := s.store.EgressIPByAllocation(ctx, allocationID)
	if err != nil {
		return nil, err
	}
	if e.ReleasedAt != nil {
		return nil, fmt.Errorf("egress IP %s was released", e.PublicIP)
	}
	legacyENI, legacyIP := "", ""
	var slot GatewaySlot
	if e.GatewayID != "" {
		slot = GatewaySlot{Gateway: e.GatewayID, ENI: e.ENIID, PrivateIP: e.PrivateIP}
	} else {
		legacyENI, legacyIP = e.ENIID, e.PrivateIP
		slot, err = s.reserveGatewaySlot(ctx, e)
		if err != nil {
			return nil, err
		}
	}
	// Check with AWS: no need to associate if it is already on this private IP
	cur, err := s.egress.api.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{AllocationIds: []string{e.AllocationID}}, egressRegion(e.Region))
	if err != nil {
		return nil, fmt.Errorf("look up egress IP %s: %w", e.PublicIP, err)
	}
	assoc := ""
	for _, a := range cur.Addresses {
		if aws.ToString(a.NetworkInterfaceId) == slot.ENI && aws.ToString(a.PrivateIpAddress) == slot.PrivateIP && a.AssociationId != nil {
			assoc = aws.ToString(a.AssociationId)
		}
	}
	if assoc == "" {
		// That private IP must not already carry another Elastic IP (if the table and AWS disagree, do not take someone else's)
		taken, err := s.egress.api.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{Filters: []ec2types.Filter{
			{Name: aws.String("network-interface-id"), Values: []string{slot.ENI}},
			{Name: aws.String("private-ip-address"), Values: []string{slot.PrivateIP}},
		}}, egressRegion(e.Region))
		if err != nil {
			return nil, fmt.Errorf("look up gateway address %s: %w", slot.PrivateIP, err)
		}
		for _, a := range taken.Addresses {
			if aws.ToString(a.AllocationId) != e.AllocationID {
				_ = s.store.ClearGatewaySlot(ctx, e.AllocationID)
				return nil, fmt.Errorf("gateway %s address %s already holds %s; not taking it", slot.Gateway, slot.PrivateIP, aws.ToString(a.PublicIp))
			}
		}
		out, err := s.egress.api.AssociateAddress(ctx, &ec2.AssociateAddressInput{AllocationId: aws.String(e.AllocationID),
			NetworkInterfaceId: aws.String(slot.ENI), PrivateIpAddress: aws.String(slot.PrivateIP), AllowReassociation: aws.Bool(true)}, egressRegion(e.Region))
		if err != nil {
			return nil, fmt.Errorf("attach egress IP %s to gateway %s: %w", e.PublicIP, slot.Gateway, err)
		}
		assoc = aws.ToString(out.AssociationId)
		log.Printf("[egress] tenant %s: %s on gateway %s (%s)", e.TenantID, e.PublicIP, slot.Gateway, slot.PrivateIP)
	}
	if err := s.store.SetGatewayAssociation(ctx, e.AllocationID, assoc); err != nil {
		return nil, err
	}
	if legacyENI != "" && legacyIP != "" {
		s.unassignPrivateIP(ctx, e.Region, legacyENI, legacyIP)
		log.Printf("[egress] tenant %s: %s moved from host ENI %s (%s) to gateway %s", e.TenantID, e.PublicIP, legacyENI, legacyIP, slot.Gateway)
	}
	return s.store.EgressIPByAllocation(ctx, e.AllocationID)
}

// reserveGatewaySlot reserves a free gateway private IP for this IP in the table (a unique index stops two tasks from picking the same one).
func (s *Service) reserveGatewaySlot(ctx context.Context, e *EgressIP) (GatewaySlot, error) {
	for _, fresh := range []bool{false, true} {
		list, err := s.ListGateways(ctx, e.Region, fresh)
		if err != nil {
			return GatewaySlot{}, err
		}
		used, err := s.store.UsedGatewaySlots(ctx)
		if err != nil {
			return GatewaySlot{}, err
		}
	gateways:
		for _, g := range list {
			if g.Retiring {
				continue // the gateway pool is retiring it
			}
			for _, slot := range g.Slots {
				if used[slot.Gateway+"/"+slot.PrivateIP] {
					continue
				}
				err := s.store.ReserveGatewaySlot(ctx, e.AllocationID, slot.Gateway, slot.ENI, slot.PrivateIP)
				if errors.Is(err, ErrEgressInUse) {
					continue // another task just took it
				}
				if errors.Is(err, ErrGatewayClosed) {
					continue gateways
				}
				if err != nil {
					return GatewaySlot{}, err
				}
				s.checkGatewayPool(ctx, e.Region)
				return slot, nil
			}
		}
	}
	if s.gatewayPools[e.Region] != nil {
		log.Printf("[egress-gateways] ALERT no free address on any egress gateway for tenant %s; the gateway pool opens another (see [egress-gateways] logs)", e.TenantID)
	} else {
		log.Printf("[egress-gateways] ALERT no free address on any egress gateway for tenant %s; the gateway pool is not configured (EGRESS_GATEWAY_*)", e.TenantID)
	}
	s.checkGatewayPool(ctx, e.Region)
	return GatewaySlot{}, userErr(503, "no dedicated egress IP can be connected right now; try again later")
}

func (s *Service) unassignPrivateIP(ctx context.Context, region, eni, ip string) {
	_, err := s.egress.api.UnassignPrivateIpAddresses(ctx, &ec2.UnassignPrivateIpAddressesInput{NetworkInterfaceId: aws.String(eni), PrivateIpAddresses: []string{ip}}, egressRegion(region))
	switch code := awsCode(err); {
	case err == nil, code == "InvalidNetworkInterfaceID.NotFound", code == "InvalidParameterValue":
		// The host is gone (and its ENI with it), or this address is no longer on the ENI
	default:
		log.Printf("[egress] unassign %s from %s: %v", ip, eni, err)
	}
}

// ---- Egress credentials -------------------------------------------------------------------------------------------

// EgressProxy is what POST /v1/egress-ip/proxy returns: the account's dedicated IP and the proxy URL (with egress credential) that
// exits from it through the gateway.
type EgressProxy struct {
	PublicIP string `json:"publicIp"`
	ProxyURL string `json:"proxyUrl"`
	// proxyAddr is the gateway's in-VPC address (for hostd, avoiding the public internet); it is not returned to the account
	proxyAddr string
}

// proxyCredential derives the egress credential from the key, account, allocation and generation (43 base64url characters).
func (n *egressNet) proxyCredential(e *EgressIP) string {
	m := hmac.New(sha256.New, n.secret)
	m.Write([]byte("psbx-egress-proxy\x00" + e.TenantID + "\x00" + e.AllocationID + "\x00" + strconv.Itoa(e.ProxyGeneration)))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func credentialSHA256(c string) string {
	sum := sha256.Sum256([]byte(c))
	return hex.EncodeToString(sum[:])
}

// EgressProxyFor is POST /v1/egress-ip/proxy: attaches the account's fixed IP to a gateway and returns the proxy URL. Repeated calls for
// the same account return the same one; rotate issues a new credential (the old one stops working at the gateway's next sync, and open
// connections are dropped).
func (s *Service) EgressProxyFor(ctx context.Context, tenantID string, rotate bool) (*EgressProxy, error) {
	return s.EgressProxyForResource(ctx, tenantID, "default", rotate)
}
func (s *Service) EgressProxyForResource(ctx context.Context, tenantID, resourceID string, rotate bool) (*EgressProxy, error) {
	if s.egress == nil {
		return nil, s.egressUnavailable()
	}
	if len(s.egress.secret) == 0 {
		return nil, userErr(503, "the egress proxy is not available on this control plane")
	}
	e, err := s.selectEgressResource(ctx, tenantID, resourceID)
	if err != nil {
		return nil, err
	}
	return s.proxyForAllocatedIP(ctx, e, rotate)
}
func (s *Service) EgressProxyForAllocation(ctx context.Context, tenantID, allocationID string, rotate bool) (*EgressProxy, error) {
	if s.egress == nil || len(s.egress.secret) == 0 {
		return nil, s.egressUnavailable()
	}
	e, err := s.store.EgressIPByAllocation(ctx, allocationID)
	if err != nil {
		return nil, err
	}
	if e.TenantID == tenantID {
		if e, err = s.useEgressIP(ctx, e); err != nil {
			return nil, err
		}
		if e != nil {
			return s.proxyForAllocatedIP(ctx, e, rotate)
		}
	}
	return nil, userErr(409, "the assigned fixed IP is no longer available")
}
func (s *Service) proxyForAllocatedIP(ctx context.Context, e *EgressIP, rotate bool) (*EgressProxy, error) {
	tenantID := e.TenantID
	var err error
	if rotate || e.ProxyGeneration == 0 {
		if e, err = s.store.NextProxyGeneration(ctx, e.AllocationID, rotate); err != nil {
			return nil, err
		}
		if rotate {
			log.Printf("[egress] tenant %s: rotated the egress proxy credential (generation %d)", tenantID, e.ProxyGeneration)
		}
	}
	g, err := s.gatewayByID(ctx, e.Region, e.GatewayID)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "https", User: url.UserPassword(egressUsername(e), s.egress.proxyCredential(e)), Host: g.Endpoint}
	_, port, err := net.SplitHostPort(g.Endpoint)
	if err != nil {
		port = "443"
	}
	if rotate {
		s.reconnectDedicatedBoxes(ctx, tenantID)
	}
	entry := g.EntryIP
	if e.Region != s.egress.region {
		if g.EntryPublicIP == "" {
			return nil, userErr(503, "the fixed IP gateway has no public TLS entry")
		}
		entry = g.EntryPublicIP
	}
	return &EgressProxy{PublicIP: e.PublicIP, ProxyURL: u.String(), proxyAddr: net.JoinHostPort(entry, port)}, nil
}

// reconnectDedicatedBoxes gives the new credential to the hostd of the account's running dedicated boxes after a rotation: the old one
// stops working at the gateway's next sync,
// and without this those boxes would lose all outbound access. Frozen boxes are skipped; applyEgress picks up the new one on restore.
func (s *Service) reconnectDedicatedBoxes(ctx context.Context, tenantID string) {
	ids, err := s.store.RunningDedicatedBoxes(ctx, tenantID)
	if err != nil {
		log.Printf("[egress] tenant %s: list the running dedicated boxes after rotating: %v", tenantID, err)
		return
	}
	for _, id := range ids {
		b, err := s.store.Get(ctx, id)
		if err == nil {
			err = s.applyEgress(ctx, b)
		}
		if err != nil {
			log.Printf("[egress] box %s: give it the rotated egress credential: %v", id, err)
		}
	}
}

// GatewayAccount is one account returned by a gateway sync.
type GatewayAccount struct {
	TenantID         string `json:"tenantId"`
	PrivateIP        string `json:"privateIp"`
	PublicIP         string `json:"publicIp"`
	CredentialSHA256 string `json:"credentialSha256"`
	ExpiresAt        string `json:"expiresAt,omitempty"`
}

// GatewayUsage is one account's proxy usage reported by a gateway (since the previous sync).
type GatewayUsage struct {
	TenantID    string `json:"tenantId"`
	Connections int64  `json:"connections"`
	BytesUp     int64  `json:"bytesUp"`
	BytesDown   int64  `json:"bytesDown"`
	LastUsedAt  string `json:"lastUsedAt"`
}

// GatewaySync is POST /v1/internal/egress-gateways/{id}/sync: records each account's proxy usage (when the IP was last used),
// and returns the accounts attached to this gateway that have been issued a credential (private IP and credential hash).
func (s *Service) GatewaySync(ctx context.Context, gatewayID string, usage []GatewayUsage) ([]GatewayAccount, error) {
	if s.egress == nil {
		return nil, s.egressUnavailable()
	}
	if len(s.gatewayPools) > 0 {
		// A gateway opened by the gateway pool counts as ready only after it has synced with control
		if err := s.store.RecordEgressGatewaySync(ctx, gatewayID); err != nil {
			return nil, err
		}
	}
	for _, u := range usage {
		if u.Connections <= 0 && u.BytesUp <= 0 && u.BytesDown <= 0 {
			continue
		}
		at, err := time.Parse(time.RFC3339, u.LastUsedAt)
		if err != nil || at.After(s.now()) {
			at = s.now()
		}
		if err := s.store.RecordProxyUse(ctx, gatewayID, u.TenantID, at); err != nil {
			return nil, err
		}
	}
	out := []GatewayAccount{}
	if len(s.egress.secret) == 0 {
		return out, nil // no credentials can be issued: no accounts on the gateway
	}
	list, err := s.store.GatewayEgressIPs(ctx, gatewayID)
	if err != nil {
		return nil, err
	}
	for _, e := range list {
		expiry := ""
		if e.Managed && e.HoldUntil != nil {
			expiry = e.HoldUntil.UTC().Format(time.RFC3339)
		}
		out = append(out, GatewayAccount{TenantID: egressUsername(e), PrivateIP: e.PrivateIP, PublicIP: e.PublicIP,
			CredentialSHA256: credentialSHA256(s.egress.proxyCredential(e)), ExpiresAt: expiry})
	}
	return out, nil
}

// HoldEgressIP is POST /internal/egress-ips/hold: the fixed IP of a member whose plan includes it is not reclaimed as idle before until.
// The operator's billing side extends it when it rechecks eligibility every hour. Returns 404 if the account has no fixed IP.
func (s *Service) HoldEgressIP(ctx context.Context, tenantID string, until time.Time) (*EgressIP, error) {
	return s.HoldEgressResource(ctx, tenantID, "default", until)
}
func (s *Service) HoldEgressResource(ctx context.Context, tenantID, resourceID string, until time.Time) (*EgressIP, error) {
	e, err := s.TenantEgressResource(ctx, tenantID, resourceID)
	if err != nil {
		return nil, err
	}
	if e == nil {
		return nil, userErr(404, "tenant %s has no fixed IP %q", tenantID, normalizedEgressID(resourceID))
	}
	return s.store.HoldEgressIP(ctx, e.AllocationID, until, false)
}

// ProvisionEgressResource is POST /internal/egress-ips: the operator assigns a member a fixed IP they bought (how many and until when is checked by the operator's billing),
// usable until the paid-up until; one already assigned is the same address, and only until changes.
func (s *Service) ProvisionEgressResource(ctx context.Context, tenantID, resourceID, region string, until time.Time) (*EgressIP, error) {
	return s.ensureEgressUntil(ctx, tenantID, resourceID, region, until)
}

// ---- Boxes ---------------------------------------------------------------------------------------------------------

// ReleaseTenantEgressResource gives this fixed IP of the account back to AWS (DELETE /v1/egress-ip is default, DELETE /v1/egress-ips/{id}):
// one assigned later is a different address, and the egress credential stops working. Not while a box that has not ended uses it; nil if the account has none.
func (s *Service) ReleaseTenantEgressResource(ctx context.Context, tenantID, resourceID string) (*EgressIP, error) {
	e, err := s.TenantEgressResource(ctx, tenantID, resourceID)
	if err != nil || e == nil {
		return nil, err
	}
	if s.egress == nil {
		return nil, s.egressUnavailable()
	}
	if box, err := s.store.ActiveDedicatedBox(ctx, tenantID, normalizedEgressID(resourceID)); err != nil {
		return nil, err
	} else if box != "" {
		return nil, userErr(409, "the fixed IP %s is in use by box %s; stop the boxes that use it, or switch them to shared egress (PUT /v1/boxes/{id}/egress), first", e.PublicIP, box)
	}
	return e, s.releaseEgressIP(ctx, e)
}

// releaseEgressIP takes the fixed IP back from its account (the gateway's next sync no longer gets this account, so the credential stops working), then gives it back to AWS; a failed return is retried by the sweep.
func (s *Service) releaseEgressIP(ctx context.Context, e *EgressIP) error {
	if ok, err := s.store.ReleaseEgressIP(ctx, e.AllocationID); err != nil || !ok {
		return err
	}
	log.Printf("[egress] tenant %s: released %s (%s)", e.TenantID, e.PublicIP, e.AllocationID)
	if err := s.returnEgressIP(ctx, e); err != nil {
		log.Printf("[egress] %s (%s) is not back with AWS yet, the sweep tries again: %v", e.PublicIP, e.AllocationID, err)
	}
	return nil
}

// returnEgressIP gives an Elastic IP already taken back from its account to AWS: anything it is still associated with (a gateway, or a
// host under the old scheme) is disassociated first so ReleaseAddress does not return InUse. One AWS cannot find is still released once
// (a freshly allocated one may not show yet): not found again, or no permission (control's permissions follow the address's tags, which
// are gone with it), means it is already back.
func (s *Service) returnEgressIP(ctx context.Context, e *EgressIP) error {
	unlock := s.egress.lock(e.AllocationID)
	defer unlock()
	out, err := s.egress.api.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{AllocationIds: []string{e.AllocationID}}, egressRegion(e.Region))
	gone := awsCode(err) == "InvalidAllocationID.NotFound"
	if err != nil && !gone {
		return fmt.Errorf("look up egress IP %s: %w", e.PublicIP, err)
	}
	if !gone {
		for _, a := range out.Addresses {
			if a.AssociationId != nil {
				if _, err := s.egress.api.DisassociateAddress(ctx, &ec2.DisassociateAddressInput{AssociationId: a.AssociationId}, egressRegion(e.Region)); err != nil && awsCode(err) != "InvalidAssociationID.NotFound" {
					return fmt.Errorf("disassociate egress IP %s before releasing it: %w", e.PublicIP, err)
				}
			}
		}
	}
	if _, err := s.egress.api.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{AllocationId: aws.String(e.AllocationID)}, egressRegion(e.Region)); err != nil {
		if code := awsCode(err); code != "InvalidAllocationID.NotFound" && !(gone && code == "UnauthorizedOperation") {
			return fmt.Errorf("release egress IP %s: %w", e.PublicIP, err)
		}
	}
	if e.GatewayID == "" && e.ENIID != "" && e.PrivateIP != "" {
		s.unassignPrivateIP(ctx, e.Region, e.ENIID, e.PrivateIP) // assigned on the host ENI by the legacy scheme
	}
	return s.store.MarkEgressIPReturned(ctx, e.AllocationID)
}

// prepareEgress prepares a dedicated box start: the account's fixed IP is attached to a gateway and the egress credential issued; refused
// when the account has no fixed IP.
func (s *Service) prepareEgress(ctx context.Context, tenantID, resourceID string) error {
	if s.egress == nil {
		return s.egressUnavailable()
	}
	_, err := s.EgressProxyForResource(ctx, tenantID, resourceID, false)
	return err
}

// egressPlacement is the host the box is on now (microVM), or "ec2:<instance>" for EC2 boxes.
func egressPlacement(b *Box) string {
	if b.PlacementKind == PlacementMicroVM {
		host, _, _ := strings.Cut(b.PlacementRef, "/")
		return host
	}
	if b.InstanceID == "" {
		return ""
	}
	return "ec2:" + b.InstanceID
}

// legacyBound: this box still uses the legacy scheme (private IP on the host ENI + SNAT; the dedicated IP not yet moved to a gateway) and
// is on an old host without egressProxy:
// it keeps running as is, and the sweep moves the IP to a gateway after the box ends.
func (s *Service) legacyBound(ctx context.Context, b *Box) bool {
	e, err := s.TenantEgressResource(ctx, b.TenantID, normalizedEgressID(b.EgressID))
	if err != nil || e == nil || e.GatewayID != "" || e.BoxID != b.ID || b.PlacementKind != PlacementMicroVM || s.microvm == nil {
		return false
	}
	h, err := s.microvm.hostOf(ctx, b)
	return err == nil && !h.HasFeature(HostFeatureEgressProxy)
}

// applyEgress makes a box with egress: dedicated exit from the account's dedicated IP via the gateway (called on claim, restore, host
// change and after PUT egress; idempotent).
// Boxes on the shared egress are left alone.
func (s *Service) applyEgress(ctx context.Context, b *Box) error {
	if b.Egress != EgressDedicated {
		return nil
	}
	if s.egress == nil {
		return s.egressUnavailable()
	}
	where := egressPlacement(b)
	if where == "" {
		return userErr(409, "box %s has no machine yet; dedicated egress is set up when it starts", b.ID)
	}
	if b.PlacementKind != PlacementMicroVM || s.microvm == nil {
		return userErr(409, "box %s cannot use the dedicated egress IP; start a new box with egress: \"dedicated\"", b.ID)
	}
	if s.legacyBound(ctx, b) {
		return nil
	}
	h, err := s.microvm.hostOf(ctx, b)
	if err != nil {
		return err
	}
	if !h.HasFeature(HostFeatureEgressProxy) {
		return userErr(409, "box %s is on a host that cannot use a dedicated egress IP; start a new box with egress: \"dedicated\"", b.ID)
	}
	p, err := s.EgressProxyForAllocation(ctx, b.TenantID, b.EgressAllocationID, false)
	if err != nil {
		return err
	}
	hctx, cancel := context.WithTimeout(ctx, egressCallTimeout)
	defer cancel()
	if err := s.microvm.client.SetEgress(hctx, s.microvm.Target(h), b.ID, p.ProxyURL, p.proxyAddr); err != nil {
		return fmt.Errorf("set the dedicated egress of box %s on its host: %w", b.ID, err)
	}
	if err := s.store.SetBoxEgressApplied(ctx, b.ID, where); err != nil {
		return err
	}
	log.Printf("[egress] box %s exits from %s via the egress gateway (host %s)", b.ID, p.PublicIP, h.HostID)
	return nil
}

// releaseEgress runs when a box ends (stopped, interrupted or reaped): an IP bound to this box by the old scheme is moved to a gateway.
func (s *Service) releaseEgress(ctx context.Context, b *Box) {
	if s.egress == nil || b.TenantID == "" {
		return
	}
	if err := s.store.ClearBoxEgressApplied(ctx, b.ID); err != nil {
		log.Printf("[egress] clear the egress record of %s: %v", b.ID, err)
	}
	e, err := s.TenantEgressResource(ctx, b.TenantID, normalizedEgressID(b.EgressID))
	if err != nil || e == nil {
		return
	}
	if e.GatewayID == "" && e.BoxID == b.ID {
		unlock := s.egress.lock(e.AllocationID)
		defer unlock()
		if _, err := s.attachToGateway(ctx, e.AllocationID); err != nil {
			log.Printf("[egress] box %s ended; move %s to the gateway: %v (the sweep retries)", b.ID, e.PublicIP, err)
		}
	}
}

// SweepEgress is one step of the sweep:
//   - fixed IPs bound by the old scheme to boxes that have ended (or no longer exist) and not yet on a gateway are moved there
//     (the host's private IP is returned);
//   - IPs on gateways are checked against AWS once: if the Elastic IP is not on the recorded private IP (gateway machine replaced,
//     changed by hand), it is re-attached;
//   - IPs idle too long are taken back from their accounts (ReleaseIdleEgressIPs), and those taken back are given back to AWS.
func (s *Service) SweepEgress(ctx context.Context) {
	if s.egress == nil {
		return
	}
	movable, err := s.store.LegacyEgressIPsToMove(ctx)
	if err != nil {
		log.Printf("[egress] legacy egress IPs: %v", err)
	} else {
		for _, e := range movable {
			unlock := s.egress.lock(e.AllocationID)
			if _, err := s.attachToGateway(ctx, e.AllocationID); err != nil {
				log.Printf("[egress] move %s (%s) of %s to the gateway: %v", e.PublicIP, e.AllocationID, e.TenantID, err)
			}
			unlock()
		}
	}
	s.reconcileGatewayIPs(ctx)
	s.ReleaseIdleEgressIPs(ctx)
	s.returnEgressIPs(ctx)
}

// reconcileGatewayIPs checks that fixed IPs on gateways are still associated with the recorded private IP in AWS and re-attaches them if
// not; one associated but not yet recorded (the response was lost the moment it was bound, or control was shut down) is recorded, so the
// gateway gets this account.
func (s *Service) reconcileGatewayIPs(ctx context.Context) {
	list, err := s.store.GatewayBoundEgressIPs(ctx)
	if err != nil || len(list) == 0 {
		if err != nil {
			log.Printf("[egress] gateway egress IPs: %v", err)
		}
		return
	}
	byRegion := map[string][]*EgressIP{}
	for _, e := range list {
		byRegion[e.Region] = append(byRegion[e.Region], e)
	}
	for region, ips := range byRegion {
		s.reconcileRegionGatewayIPs(ctx, region, ips)
	}
}

func (s *Service) reconcileRegionGatewayIPs(ctx context.Context, region string, list []*EgressIP) {
	ids := make([]string, 0, len(list))
	for _, e := range list {
		ids = append(ids, e.AllocationID)
	}
	where := map[string]string{}               // addresses AWS lists → what they are bound to (empty when not bound)
	for part := range slices.Chunk(ids, 200) { // one EC2 filter takes at most 200 values
		// by filter, not by id: when one named id does not exist AWS fails the whole call, and none of the others can be matched
		out, err := s.egress.api.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{Filters: []ec2types.Filter{{Name: aws.String("allocation-id"), Values: part}}}, egressRegion(region))
		if err != nil {
			log.Printf("[egress] reconcile gateway egress IPs: %v", err)
			return
		}
		for _, a := range out.Addresses {
			at := ""
			if a.AssociationId != nil {
				at = aws.ToString(a.NetworkInterfaceId) + "/" + aws.ToString(a.PrivateIpAddress)
			}
			where[aws.ToString(a.AllocationId)] = at
		}
	}
	for _, e := range list {
		at, listed := where[e.AllocationID]
		if !listed {
			// freshly assigned: AWS's list sometimes takes a few seconds to show it
			log.Printf("%s AWS does not list %s (%s) of %s; leaving it for the next round", s.egressSweepLine(e.CreatedAt), e.PublicIP, e.AllocationID, e.TenantID)
			continue
		}
		if at == e.ENIID+"/"+e.PrivateIP && e.AssociationID != "" {
			continue
		}
		log.Printf("[egress] %s of %s is not on gateway %s %s (AWS: %q, association %q); attaching it again", e.PublicIP, e.TenantID, e.GatewayID, e.PrivateIP, at, e.AssociationID)
		unlock := s.egress.lock(e.AllocationID)
		if err := s.store.SetGatewayAssociation(ctx, e.AllocationID, ""); err == nil {
			if _, err := s.attachToGateway(ctx, e.AllocationID); err != nil {
				log.Printf("[egress] attach %s again: %v", e.PublicIP, err)
			}
		}
		unlock()
	}
}

// ReleaseIdleEgressIPs takes fixed IPs idle too long back from their accounts, as DELETE /v1/egress-ip does (the row is kept as a billing
// record); which count as idle is in Store.ReleaseIdleEgressIPs. Runs only in the sweep (leader).
func (s *Service) ReleaseIdleEgressIPs(ctx context.Context) {
	if s.egress == nil || s.egressIdleRelease <= 0 {
		return
	}
	idle, err := s.store.ReleaseIdleEgressIPs(ctx, s.now().Add(-s.egressIdleRelease), s.now())
	if err != nil {
		log.Printf("[egress] idle egress IPs: %v", err)
		return
	}
	for _, e := range idle {
		why := "nothing used it for " + humanDuration(s.egressIdleRelease)
		if e.Managed {
			why = "it was paid for until " + humanDuration(paidEgressGrace) + " ago"
		}
		log.Printf("[egress] tenant %s: released %s (%s), %s", e.TenantID, e.PublicIP, e.AllocationID, why)
	}
}

// egressSweepLine starts the line the sweep writes again every round: stuck for longer than egressStuckAfter since since does not fix itself, so it says "[egress-ips] ALERT",
// which an alert on the logs can watch for: someone has to look.
func (s *Service) egressSweepLine(since time.Time) string {
	if s.now().Sub(since) > egressStuckAfter {
		return "[egress-ips] ALERT"
	}
	return "[egress]"
}

// returnEgressIPs gives fixed IPs taken back from their accounts back to AWS: those taken back this round, and earlier ones that failed (AWS throttling, control shut down midway).
func (s *Service) returnEgressIPs(ctx context.Context) {
	list, err := s.store.EgressIPsToReturn(ctx)
	if err != nil {
		log.Printf("[egress] egress IPs to return: %v", err)
		return
	}
	for _, e := range list {
		if err := s.returnEgressIP(ctx, e); err != nil {
			log.Printf("%s return %s (%s) to AWS, the next sweep tries again: %v", s.egressSweepLine(*e.ReleasedAt), e.PublicIP, e.AllocationID, err)
		}
	}
}

// ensureEgress checks before each operation that dedicated egress is connected on the box's current host: a box restored on another host
// whose connection failed during Thaw is fixed here.
func (s *Service) ensureEgress(ctx context.Context, b *Box) error {
	if b.Egress != EgressDedicated || s.egress == nil {
		return nil
	}
	host, err := s.store.BoxEgressApplied(ctx, b.ID)
	if err != nil {
		return err
	}
	if host != "" && host == egressPlacement(b) {
		return nil
	}
	if err := s.connectEgress(ctx, b); err != nil {
		var ue *UserError
		if errors.As(err, &ue) {
			return err
		}
		log.Printf("[egress] box %s: %v", b.ID, err)
		return userErr(503, "box %s uses a dedicated egress IP that is not connected yet (its outbound connections are held until it is); try again in a moment", b.ID)
	}
	return nil
}

// SetBoxEgress is PUT /v1/boxes/{id}/egress: switches a running box to the account's dedicated IP, or back to the shared egress.
func (s *Service) SetBoxEgress(ctx context.Context, b *Box, mode string) (*Box, error) {
	return s.SetBoxEgressResource(ctx, b, mode, normalizedEgressID(b.EgressID))
}
func (s *Service) SetBoxEgressResource(ctx context.Context, b *Box, mode, resourceID string) (*Box, error) {
	resourceID = normalizedEgressID(resourceID)
	if !egressResourceIDPattern.MatchString(resourceID) {
		return nil, userErr(400, "invalid fixed IP resource id")
	}
	egress, err := CleanEgress(mode)
	if err != nil {
		return nil, userErr(400, "%v", err)
	}
	if err := s.awake(ctx, b); err != nil {
		return nil, err
	}
	if egress == b.Egress && normalizedEgressID(b.EgressID) == resourceID {
		if egress == EgressDedicated {
			if err := s.applyEgress(ctx, b); err != nil {
				return nil, err
			}
		}
		return b, nil
	}
	if b.Egress == EgressDedicated {
		// the box is moving off it: the one it used counts as unused only from now
		if _, err := s.store.UseEgressIP(ctx, b.EgressAllocationID); err != nil {
			return nil, err
		}
	}
	if egress == EgressDedicated {
		if err := s.prepareEgress(ctx, b.TenantID, resourceID); err != nil {
			return nil, err
		}
		assigned, err := s.TenantEgressResource(ctx, b.TenantID, resourceID)
		if err != nil {
			return nil, err
		}
		if assigned == nil {
			return nil, userErr(409, "fixed IP unavailable")
		}
		b.EgressAllocationID = assigned.AllocationID
		b.EgressID = resourceID
		b.Egress = EgressDedicated
		if err := s.applyEgress(ctx, b); err != nil {
			b.Egress = ""
			return nil, err
		}
		if _, err := s.store.db.ExecContext(ctx, `UPDATE boxes SET egress_id=$2,egress_allocation_id=$3 WHERE id=$1`, b.ID, resourceID, b.EgressAllocationID); err != nil {
			return nil, err
		}
		if err := s.store.SetBoxEgress(ctx, b.ID, EgressDedicated); err != nil {
			return nil, err
		}
		return b, nil
	}
	if err := s.useSharedEgress(ctx, b); err != nil {
		return nil, err
	}
	return b, nil
}

// useSharedEgress moves a box to the ordinary egress (its host's address): a box on a host has hostd remove its fixed egress first.
func (s *Service) useSharedEgress(ctx context.Context, b *Box) error {
	if b.PlacementKind == PlacementMicroVM && s.microvm != nil {
		t, err := s.microvm.HostOf(ctx, b)
		if err == nil {
			err = s.microvm.client.ClearEgress(ctx, t, b.ID)
		}
		// a host or box already gone needs nothing removed; any other error (including not finding its host) stops here: the host has not let it out, so the table must not record it on the ordinary egress first
		if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, placement.ErrNotFound) {
			return fmt.Errorf("switch box %s back to shared egress: %w", b.ID, err)
		}
	}
	if err := s.store.SetBoxEgress(ctx, b.ID, ""); err != nil {
		return err
	}
	b.Egress = ""
	if s.egress != nil {
		_ = s.store.ClearBoxEgressApplied(ctx, b.ID)
	}
	return nil
}

// AdoptEgressIP records an Elastic IP transferred into this AWS account (cross-account transfer) as a tenant's dedicated IP
// (POST /internal/egress-ips/adopt) and attaches it to a gateway.
// The address must already be in control's AWS account and not associated with anything; refused if the tenant already has a dedicated IP.
func (s *Service) AdoptEgressIP(ctx context.Context, tenantID, allocationID string) (*EgressIP, error) {
	if s.egress == nil {
		return nil, s.egressUnavailable()
	}
	if cur, err := s.TenantEgressIP(ctx, tenantID); err != nil {
		return nil, err
	} else if cur != nil {
		if cur.AllocationID == allocationID {
			return cur, nil
		}
		return nil, userErr(409, "tenant %s already has dedicated egress IP %s", tenantID, cur.PublicIP)
	}
	out, err := s.egress.api.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{AllocationIds: []string{allocationID}}, egressRegion(s.egress.region))
	if err != nil {
		return nil, userErr(404, "address %s is not in this account: %v", allocationID, err)
	}
	if len(out.Addresses) != 1 {
		return nil, userErr(404, "address %s is not in this account", allocationID)
	}
	a := out.Addresses[0]
	if a.AssociationId != nil {
		return nil, userErr(409, "address %s is still associated (%s); disassociate it first", allocationID, aws.ToString(a.AssociationId))
	}
	for _, t := range a.Tags {
		if aws.ToString(t.Key) == TagTenant && aws.ToString(t.Value) != tenantID {
			return nil, userErr(409, "address %s belongs to tenant %s", allocationID, aws.ToString(t.Value))
		}
	}
	if _, err := s.egress.api.CreateTags(ctx, &ec2.CreateTagsInput{Resources: []string{allocationID}, Tags: []ec2types.Tag{
		{Key: aws.String(TagTenant), Value: aws.String(tenantID)},
		{Key: aws.String(TagStage), Value: aws.String(s.egress.stage)},
		{Key: aws.String("Name"), Value: aws.String("psbx-egress-" + tenantID)},
	}}, egressRegion(s.egress.region)); err != nil {
		return nil, fmt.Errorf("tag address %s: %w", allocationID, err)
	}
	e := &EgressIP{Region: s.egress.region, AllocationID: allocationID, TenantID: tenantID, PublicIP: aws.ToString(a.PublicIp)}
	if inserted, err := s.store.InsertEgressIP(ctx, e); err != nil {
		return nil, err
	} else if !inserted {
		return nil, userErr(409, "tenant %s already has a dedicated egress IP", tenantID)
	}
	log.Printf("[egress] tenant %s adopted %s (%s)", tenantID, e.PublicIP, allocationID)
	unlock := s.egress.lock(allocationID)
	defer unlock()
	if attached, err := s.attachToGateway(ctx, allocationID); err == nil {
		return attached, nil
	} else {
		log.Printf("[egress] adopted %s: attach to the gateway: %v (the sweep retries)", e.PublicIP, err)
	}
	return s.TenantEgressIP(ctx, tenantID)
}

// ReleaseEgressForTenant is one step of deleting an account: all of the account's dedicated IPs are released to AWS (its boxes have
// already stopped).
func (s *Service) ReleaseEgressForTenant(ctx context.Context, tenantID string) error {
	if s.egress == nil {
		return nil
	}
	list, err := s.store.ListActiveEgressIPs(ctx, tenantID)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range list {
		if err := s.releaseEgressIP(ctx, e); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// BoxEgressView is this box's egress as returned by sandbox_status and sandbox_start: shared is the host's IP; dedicated is the account's
// fixed IP; pending means its outbound connections are held right now: not yet connected to a gateway (restored on another host and not yet
// reconnected), or a bought fixed IP past its paid-up date.
type BoxEgressView struct {
	Mode     string `json:"mode"`
	PublicIP string `json:"publicIp,omitempty"`
	Pending  bool   `json:"pending,omitempty"`
}

// EgressStatus returns the box's current egress.
func (s *Service) EgressStatus(ctx context.Context, b *Box) *BoxEgressView {
	if b.Egress != EgressDedicated {
		return &BoxEgressView{Mode: "shared"}
	}
	v := &BoxEgressView{Mode: EgressDedicated}
	if cur, _ := s.store.EgressIPByAllocation(ctx, b.EgressAllocationID); cur != nil && cur.TenantID == b.TenantID {
		v.Pending = cur.ReleasedAt != nil || s.pastPaidPeriod(cur)
		v.PublicIP = cur.PublicIP
	}
	if Final(b.Status) {
		return v
	}
	if s.legacyBound(ctx, b) {
		return v
	}
	host, _ := s.store.BoxEgressApplied(ctx, b.ID)
	v.Pending = v.Pending || host == "" || host != egressPlacement(b)
	return v
}
