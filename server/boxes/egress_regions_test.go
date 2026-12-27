package boxes

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
)

type regionalAddresses struct{ clients map[string]*fakeAddresses }

func (r *regionalAddresses) client(opts []func(*ec2.Options)) (*fakeAddresses, error) {
	var o ec2.Options
	for _, opt := range opts {
		opt(&o)
	}
	f := r.clients[o.Region]
	if f == nil {
		return nil, fmt.Errorf("unexpected AWS region %q", o.Region)
	}
	return f, nil
}
func (r *regionalAddresses) AllocateAddress(ctx context.Context, in *ec2.AllocateAddressInput, opts ...func(*ec2.Options)) (*ec2.AllocateAddressOutput, error) {
	f, err := r.client(opts)
	if err != nil {
		return nil, err
	}
	return f.AllocateAddress(ctx, in, opts...)
}
func (r *regionalAddresses) ReleaseAddress(ctx context.Context, in *ec2.ReleaseAddressInput, opts ...func(*ec2.Options)) (*ec2.ReleaseAddressOutput, error) {
	f, err := r.client(opts)
	if err != nil {
		return nil, err
	}
	return f.ReleaseAddress(ctx, in, opts...)
}
func (r *regionalAddresses) DescribeAddresses(ctx context.Context, in *ec2.DescribeAddressesInput, opts ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error) {
	f, err := r.client(opts)
	if err != nil {
		return nil, err
	}
	return f.DescribeAddresses(ctx, in, opts...)
}
func (r *regionalAddresses) AssociateAddress(ctx context.Context, in *ec2.AssociateAddressInput, opts ...func(*ec2.Options)) (*ec2.AssociateAddressOutput, error) {
	f, err := r.client(opts)
	if err != nil {
		return nil, err
	}
	return f.AssociateAddress(ctx, in, opts...)
}
func (r *regionalAddresses) DisassociateAddress(ctx context.Context, in *ec2.DisassociateAddressInput, opts ...func(*ec2.Options)) (*ec2.DisassociateAddressOutput, error) {
	f, err := r.client(opts)
	if err != nil {
		return nil, err
	}
	return f.DisassociateAddress(ctx, in, opts...)
}
func (r *regionalAddresses) UnassignPrivateIpAddresses(ctx context.Context, in *ec2.UnassignPrivateIpAddressesInput, opts ...func(*ec2.Options)) (*ec2.UnassignPrivateIpAddressesOutput, error) {
	f, err := r.client(opts)
	if err != nil {
		return nil, err
	}
	return f.UnassignPrivateIpAddresses(ctx, in, opts...)
}
func (r *regionalAddresses) DescribeNetworkInterfaces(ctx context.Context, in *ec2.DescribeNetworkInterfacesInput, opts ...func(*ec2.Options)) (*ec2.DescribeNetworkInterfacesOutput, error) {
	f, err := r.client(opts)
	if err != nil {
		return nil, err
	}
	return f.DescribeNetworkInterfaces(ctx, in, opts...)
}
func (r *regionalAddresses) CreateTags(ctx context.Context, in *ec2.CreateTagsInput, opts ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	f, err := r.client(opts)
	if err != nil {
		return nil, err
	}
	return f.CreateTags(ctx, in, opts...)
}

func TestEgressResourcesKeepTheirAWSRegionAndCrossRegionRoute(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tokyo, taipei := newFakeAddresses(), newFakeAddresses()
	taipei.n = 100
	tokyo.addGateway("gw-1", "test", 1, 3)
	taipei.addGateway("gw-ap-east-2-1", "test", 1, 3)
	taipei.addEntry("gw-ap-east-2-1", "203.0.113.88")
	h.svc.egress = newEgressNet(&regionalAddresses{clients: map[string]*fakeAddresses{"ap-northeast-1": tokyo, "ap-east-2": taipei}}, "test", "ap-northeast-1", []string{"ap-east-2"}, []byte("test-egress-secret"))
	owner, _ := seedTenant(t, h.pool, "regional-owner", PlanPro, 9391)
	old, err := h.svc.EnsureEgressResource(ctx, owner.TenantID, "default", "ap-northeast-1")
	if err != nil {
		t.Fatal(err)
	}
	added, err := h.svc.EnsureEgressResource(ctx, owner.TenantID, "second", "ap-east-2")
	if err != nil {
		t.Fatal(err)
	}
	if old.Region != "ap-northeast-1" || added.Region != "ap-east-2" || old.GatewayID != "gw-1" || added.GatewayID != "gw-ap-east-2-1" {
		t.Fatalf("persisted region and gateway: old=%+v added=%+v", old, added)
	}
	same, err := h.svc.EnsureEgressResource(ctx, owner.TenantID, "default", "ap-east-2")
	if err != nil || same.AllocationID != old.AllocationID || same.Region != old.Region {
		t.Fatalf("existing allocation must stay in its region: %+v %v", same, err)
	}
	local, err := h.svc.EgressProxyForResource(ctx, owner.TenantID, "default", false)
	if err != nil {
		t.Fatal(err)
	}
	remote, err := h.svc.EgressProxyForResource(ctx, owner.TenantID, "second", false)
	if err != nil {
		t.Fatal(err)
	}
	if local.proxyAddr != "10.61.5.10:443" || remote.proxyAddr != "203.0.113.88:443" {
		t.Fatalf("reachable gateway entries: local=%s remote=%s", local.proxyAddr, remote.proxyAddr)
	}
	before := tokyo.count("associate") + taipei.count("associate")
	h.svc.reconcileGatewayIPs(ctx)
	if after := tokyo.count("associate") + taipei.count("associate"); before != after {
		t.Fatalf("regional reconciliation rebound healthy IPs: %d -> %d", before, after)
	}
	if egressIPView(added).Region != "ap-east-2" {
		t.Fatal("API view lost the actual region")
	}
	if err := h.svc.releaseEgressIP(ctx, added); err != nil {
		t.Fatal(err)
	}
	still, err := h.svc.TenantEgressIP(ctx, owner.TenantID)
	if err != nil || still.AllocationID != old.AllocationID {
		t.Fatalf("releasing Taiwan affected Tokyo: %+v %v", still, err)
	}
	if _, err := h.svc.EnsureEgressResource(ctx, owner.TenantID, "third", "us-east-1"); err == nil {
		t.Fatal("unconfigured region must fail without allocating elsewhere")
	}
	if tokyo.count("allocate") != 1 || taipei.count("allocate") != 1 {
		t.Fatalf("unexpected allocation: Tokyo=%v Taipei=%v", tokyo.calls, taipei.calls)
	}
}

func TestEgressGatewayBootingIsScopedToRegion(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for _, region := range []string{"ap-northeast-1", "ap-east-2"} {
		ok, err := h.store.ClaimEgressGateway(ctx, "gw-"+region+"-1", region, "gateway.example:443", time.Now())
		if err != nil || !ok {
			t.Fatalf("first gateway in %s: %t %v", region, ok, err)
		}
		ok, err = h.store.ClaimEgressGateway(ctx, "gw-"+region+"-2", region, "gateway2.example:443", time.Now())
		if err != nil || ok {
			t.Fatalf("concurrent gateway in same region: %t %v", ok, err)
		}
		g, err := h.store.BootingEgressGateway(ctx, region)
		if err != nil || g == nil || g.Region != region {
			t.Fatalf("region-scoped lookup: %+v %v", g, err)
		}
	}
}

type egressHTTP func(*http.Request) (*http.Response, error)

func (f egressHTTP) Do(req *http.Request) (*http.Response, error) { return f(req) }

func TestEgressAWSOperationUsesRequestedRegionEndpointAndSignature(t *testing.T) {
	calls := 0
	client := ec2.NewFromConfig(aws.Config{
		Region: "ap-northeast-1",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
		}),
		HTTPClient: egressHTTP(func(req *http.Request) (*http.Response, error) {
			calls++
			if req.URL.Host != "ec2.ap-east-2.amazonaws.com" || !strings.Contains(req.Header.Get("Authorization"), "/ap-east-2/ec2/aws4_request") {
				t.Fatalf("wrong regional endpoint or signature: %s %s", req.URL.Host, req.Header.Get("Authorization"))
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/xml"}}, Body: io.NopCloser(strings.NewReader(`<DescribeAddressesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>test</requestId><addressesSet/></DescribeAddressesResponse>`))}, nil
		}),
	})
	if _, err := client.DescribeAddresses(context.Background(), &ec2.DescribeAddressesInput{}, egressRegion("ap-east-2")); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("expected one regional request, got %d", calls)
	}
}

func TestEgressGatewayReservationRejectsDifferentRegion(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	owner, _ := seedTenant(t, h.pool, "region-binding-owner", PlanPro, 9392)
	if ok, err := h.store.InsertEgressIP(ctx, &EgressIP{AllocationID: "regional-binding", TenantID: owner.TenantID, PublicIP: "203.0.113.50", ResourceID: "default", Region: "ap-northeast-1"}); err != nil || !ok {
		t.Fatalf("seed address: %t %v", ok, err)
	}
	if ok, err := h.store.ClaimEgressGateway(ctx, "gw-ap-east-2-1", "ap-east-2", "gateway.example:443", time.Now()); err != nil || !ok {
		t.Fatalf("seed gateway: %t %v", ok, err)
	}
	if err := h.store.MarkEgressGatewayAvailable(ctx, "gw-ap-east-2-1", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := h.store.ReserveGatewaySlot(ctx, "regional-binding", "gw-ap-east-2-1", "eni-taipei", "10.1.1.2"); err != ErrGatewayClosed {
		t.Fatalf("cross-region binding must be rejected: %v", err)
	}
	e, err := h.store.EgressIPByAllocation(ctx, "regional-binding")
	if err != nil || e.GatewayID != "" {
		t.Fatalf("address changed after rejected region binding: %+v %v", e, err)
	}
}
