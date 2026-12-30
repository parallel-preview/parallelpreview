package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
)

// persist_egress_test.go — per-account persistent folders (migration 086), run against a real Postgres, fake boxd and fake
// hostd. The fake EC2 address API used by fixed egress IPs (Elastic IPs, egress gateway ENIs and private IPs, and the legacy
// secondary private IPs on host ENIs) also lives here; the fixed egress tests are in egress_gateway_test.go.
// Skipped when TEST_POSTGRES_URI is unset.

// fakeAddresses is the EC2 address API: Elastic IPs, private IPs on ENIs, and associations.
type fakeAddresses struct {
	mu       sync.Mutex
	n        int
	addrs    map[string]*fakeAddr // allocation id → address
	assigned map[string][]string  // eni → private IPs (gateway ENIs, legacy secondary private IPs on host ENIs)
	enis     []*fakeENI           // gateway ENIs (DescribeNetworkInterfaces)
	calls    []string
	// just returned addresses: AWS's list by tag still shows them for a few seconds, and listsReleased keeps listing them
	released      []*fakeAddr
	listsReleased bool
	// before is called before each step of returning an address (describe, disassociate, release): the test does something else in between; an error fails that step with it
	before func(step, alloc string) error
}

// step asks before ahead of one step of returning an address (without the lock: before calls the same fake AWS again).
func (f *fakeAddresses) step(name, alloc string) error {
	f.mu.Lock()
	before := f.before
	f.mu.Unlock()
	if before == nil {
		return nil
	}
	return before(name, alloc)
}

// fakeENI is one ENI on a gateway machine: the first private IP of device 0 is the proxy entry. An empty instance means a
// gateway launched by infrastructure (always attached); for gateways launched by the gateway pool, instance and detached
// decide where it is attached.
type fakeENI struct {
	id       string
	device   int32
	ips      []string
	tags     map[string]string
	subnet   string
	instance string
	detached bool
}

// addGateway adds a fake egress gateway: the device 0 ENI has the entry 10.61.<n>.10 and perENI-1 account addresses, and each
// other ENI has perENI account addresses.
func (f *fakeAddresses) addGateway(id, stage string, enis, perENI int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	base := 5 + len(f.enis)
	for d := 0; d < enis; d++ {
		eni := fmt.Sprintf("eni-%s-%d", id, d)
		var ips []string
		for i := 0; i < perENI; i++ {
			ips = append(ips, fmt.Sprintf("10.61.%d.%d", base+d, 10+i))
		}
		f.assigned[eni] = append(f.assigned[eni], ips...)
		f.enis = append(f.enis, &fakeENI{id: eni, device: int32(d), ips: ips, tags: map[string]string{
			TagEgressGateway: id, TagStage: stage, TagEgressEndpoint: "egress.test.example:443"}})
	}
}

// useEgress wires h's control to the fake EC2 address API, one gateway gw-1 (2 ENIs with 3 addresses each: room for 5
// accounts) and the egress credential key.
func useEgress(h *harness, addrs *fakeAddresses, stage string) {
	addrs.addGateway("gw-1", stage, 2, 3)
	h.svc.egress = newEgressNet(addrs, stage, "ap-northeast-1", nil, []byte("test-egress-secret"))
}

// planIP assigns the account the fixed IP its plan includes: in production the operator's backend calls POST /v1/egress-ips after checking the member's plan.
func planIP(t *testing.T, h *harness, tenantID string) *EgressIP {
	t.Helper()
	e, err := h.svc.EnsureEgressResource(context.Background(), tenantID, "default", "")
	if err != nil {
		t.Fatal(err)
	}
	return e
}

type fakeAddr struct {
	alloc, ip, assoc, eni, privateIP, instance string
	tags                                       map[string]string
	managed                                    ec2types.ServiceManaged // assigned by AWS services such as load balancers themselves, not counted against the quota
}

func (f *fakeAddresses) DescribeNetworkInterfaces(_ context.Context, in *ec2.DescribeNetworkInterfacesInput, _ ...func(*ec2.Options)) (*ec2.DescribeNetworkInterfacesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &ec2.DescribeNetworkInterfacesOutput{}
	for _, e := range f.enis {
		match := len(in.NetworkInterfaceIds) == 0 || slices.Contains(in.NetworkInterfaceIds, e.id)
		for _, flt := range in.Filters {
			name := aws.ToString(flt.Name)
			switch {
			case name == "tag-key":
				for _, v := range flt.Values {
					if _, ok := e.tags[v]; !ok {
						match = false
					}
				}
			case strings.HasPrefix(name, "tag:"):
				if !slices.Contains(flt.Values, e.tags[strings.TrimPrefix(name, "tag:")]) {
					match = false
				}
			}
		}
		if !match {
			continue
		}
		ni := ec2types.NetworkInterface{NetworkInterfaceId: aws.String(e.id), SubnetId: aws.String(e.subnet)}
		if !e.detached {
			ni.Attachment = &ec2types.NetworkInterfaceAttachment{DeviceIndex: aws.Int32(e.device), Status: ec2types.AttachmentStatusAttached, InstanceId: aws.String(e.instance)}
		}
		for i, ip := range e.ips {
			pi := ec2types.NetworkInterfacePrivateIpAddress{PrivateIpAddress: aws.String(ip), Primary: aws.Bool(i == 0)}
			for _, a := range f.addrs {
				if a.assoc != "" && a.eni == e.id && a.privateIP == ip {
					pi.Association = &ec2types.NetworkInterfaceAssociation{PublicIp: aws.String(a.ip)}
				}
			}
			ni.PrivateIpAddresses = append(ni.PrivateIpAddresses, pi)
		}
		for k, v := range e.tags {
			ni.TagSet = append(ni.TagSet, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		out.NetworkInterfaces = append(out.NetworkInterfaces, ni)
	}
	return out, nil
}

func newFakeAddresses() *fakeAddresses {
	return &fakeAddresses{addrs: map[string]*fakeAddr{}, assigned: map[string][]string{}}
}

// addEntry allocates the entry EIP for an infrastructure-launched gateway and associates it with device 0's primary private IP.
func (f *fakeAddresses) addEntry(gw, publicIP string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.enis {
		if e.tags[TagEgressGateway] == gw && e.device == 0 {
			f.n++
			f.addrs["eipalloc-entry-"+gw] = &fakeAddr{alloc: "eipalloc-entry-" + gw, ip: publicIP, assoc: fmt.Sprintf("eipassoc-%d", f.n), eni: e.id, privateIP: e.ips[0],
				tags: map[string]string{"Name": "psbx-test-egress-" + gw + "-entry"}}
		}
	}
}

func awsErr(code string) error { return &smithy.GenericAPIError{Code: code, Message: code} }

func (f *fakeAddresses) record(format string, a ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, a...))
}

func (f *fakeAddresses) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeAddresses) addr(alloc string) fakeAddr {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := f.addrs[alloc]; a != nil {
		return *a
	}
	return fakeAddr{}
}

func (f *fakeAddresses) AllocateAddress(_ context.Context, in *ec2.AllocateAddressInput, _ ...func(*ec2.Options)) (*ec2.AllocateAddressOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	a := &fakeAddr{alloc: fmt.Sprintf("eipalloc-%d", f.n), ip: fmt.Sprintf("198.51.100.%d", f.n), tags: map[string]string{}}
	for _, spec := range in.TagSpecifications {
		for _, t := range spec.Tags {
			a.tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
		}
	}
	f.addrs[a.alloc] = a
	f.record("allocate %s", a.alloc)
	return &ec2.AllocateAddressOutput{AllocationId: aws.String(a.alloc), PublicIp: aws.String(a.ip)}, nil
}

func (f *fakeAddresses) ReleaseAddress(_ context.Context, in *ec2.ReleaseAddressInput, _ ...func(*ec2.Options)) (*ec2.ReleaseAddressOutput, error) {
	if err := f.step("release", aws.ToString(in.AllocationId)); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.addrs[aws.ToString(in.AllocationId)]
	if a == nil {
		return nil, awsErr("InvalidAllocationID.NotFound")
	}
	if a.assoc != "" {
		return nil, awsErr("InvalidIPAddress.InUse")
	}
	delete(f.addrs, a.alloc)
	f.released = append(f.released, a)
	f.record("release %s", a.alloc)
	return &ec2.ReleaseAddressOutput{}, nil
}

func (f *fakeAddresses) DescribeAddresses(_ context.Context, in *ec2.DescribeAddressesInput, _ ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error) {
	if len(in.AllocationIds) == 1 {
		if err := f.step("describe", in.AllocationIds[0]); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &ec2.DescribeAddressesOutput{}
	addrs := slices.Collect(maps.Values(f.addrs))
	if f.listsReleased && len(in.AllocationIds) == 0 {
		addrs = append(addrs, f.released...)
	}
	for _, a := range addrs {
		if len(in.AllocationIds) > 0 && !slices.Contains(in.AllocationIds, a.alloc) {
			continue
		}
		match := true
		for _, flt := range in.Filters {
			name := aws.ToString(flt.Name)
			var have string
			switch name {
			case "network-interface-id":
				have = a.eni
			case "private-ip-address":
				have = a.privateIP
			case "allocation-id":
				have = a.alloc
			default:
				have = a.tags[strings.TrimPrefix(name, "tag:")]
			}
			if !slices.Contains(flt.Values, have) {
				match = false
			}
		}
		if !match {
			continue
		}
		v := ec2types.Address{AllocationId: aws.String(a.alloc), PublicIp: aws.String(a.ip), ServiceManaged: a.managed}
		if a.assoc != "" {
			v.AssociationId = aws.String(a.assoc)
			v.NetworkInterfaceId, v.PrivateIpAddress = aws.String(a.eni), aws.String(a.privateIP)
			if a.instance != "" {
				v.InstanceId = aws.String(a.instance)
			}
		}
		for k, val := range a.tags {
			v.Tags = append(v.Tags, ec2types.Tag{Key: aws.String(k), Value: aws.String(val)})
		}
		out.Addresses = append(out.Addresses, v)
	}
	if len(out.Addresses) < len(in.AllocationIds) { // when one named id does not exist AWS fails the whole call
		return nil, awsErr("InvalidAllocationID.NotFound")
	}
	return out, nil
}

func (f *fakeAddresses) AssociateAddress(_ context.Context, in *ec2.AssociateAddressInput, _ ...func(*ec2.Options)) (*ec2.AssociateAddressOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.addrs[aws.ToString(in.AllocationId)]
	if a == nil {
		return nil, awsErr("InvalidAllocationID.NotFound")
	}
	if eni := aws.ToString(in.NetworkInterfaceId); eni != "" && !slices.Contains(f.assigned[eni], aws.ToString(in.PrivateIpAddress)) {
		return nil, awsErr("InvalidParameterValue")
	}
	if a.assoc != "" && !aws.ToBool(in.AllowReassociation) {
		return nil, awsErr("Resource.AlreadyAssociated")
	}
	for _, other := range f.addrs {
		if other != a && other.assoc != "" && other.eni == aws.ToString(in.NetworkInterfaceId) && other.privateIP == aws.ToString(in.PrivateIpAddress) {
			return nil, awsErr("Resource.AlreadyAssociated")
		}
	}
	f.n++
	a.assoc, a.eni, a.privateIP, a.instance = fmt.Sprintf("eipassoc-%d", f.n), aws.ToString(in.NetworkInterfaceId), aws.ToString(in.PrivateIpAddress), aws.ToString(in.InstanceId)
	f.record("associate %s %s%s/%s", a.alloc, a.eni, a.instance, a.privateIP)
	return &ec2.AssociateAddressOutput{AssociationId: aws.String(a.assoc)}, nil
}

func (f *fakeAddresses) DisassociateAddress(_ context.Context, in *ec2.DisassociateAddressInput, _ ...func(*ec2.Options)) (*ec2.DisassociateAddressOutput, error) {
	if err := f.step("disassociate", ""); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.addrs {
		if a.assoc != "" && a.assoc == aws.ToString(in.AssociationId) {
			f.record("disassociate %s", a.alloc)
			a.assoc, a.eni, a.privateIP, a.instance = "", "", "", ""
			return &ec2.DisassociateAddressOutput{}, nil
		}
	}
	return nil, awsErr("InvalidAssociationID.NotFound")
}

func (f *fakeAddresses) UnassignPrivateIpAddresses(_ context.Context, in *ec2.UnassignPrivateIpAddressesInput, _ ...func(*ec2.Options)) (*ec2.UnassignPrivateIpAddressesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	eni := aws.ToString(in.NetworkInterfaceId)
	for _, ip := range in.PrivateIpAddresses {
		if !slices.Contains(f.assigned[eni], ip) {
			return nil, awsErr("InvalidParameterValue")
		}
		f.assigned[eni] = slices.DeleteFunc(f.assigned[eni], func(x string) bool { return x == ip })
		f.record("unassign %s %s", eni, ip)
	}
	return &ec2.UnassignPrivateIpAddressesOutput{}, nil
}

func (f *fakeAddresses) CreateTags(_ context.Context, in *ec2.CreateTagsInput, _ ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range in.Resources {
		tags := map[string]string(nil)
		if a := f.addrs[r]; a != nil {
			tags = a.tags
		}
		for _, e := range f.enis {
			if e.id == r {
				tags = e.tags
			}
		}
		for _, t := range in.Tags {
			if tags != nil {
				tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
			}
		}
		f.record("tag %s", r)
	}
	return &ec2.CreateTagsOutput{}, nil
}

// persistBoxd makes the fake boxd answer the two persistent-folder scripts with JSON: restore returns the size; save returns
// unchanged when the manifest matches the last one (and skip-if-unchanged was requested), otherwise a new copy. saves records
// the env of every save, restores the env of every restore.
type persistBoxd struct {
	mu       sync.Mutex
	manifest map[string]string // folder → its current manifest in the box
	saves    []map[string]string
	restores []map[string]string
	resumes  []map[string]string
	ended    string // what persistResumeScript answers with: the programs the save had stopped
}

func (p *persistBoxd) install(h *harness) {
	h.boxd.mu.Lock()
	defer h.boxd.mu.Unlock()
	h.boxd.execResult = func(req ExecRequest) *ExecResult {
		p.mu.Lock()
		defer p.mu.Unlock()
		name := req.Env["PSBX_PERSIST_NAME"]
		switch req.Cmd {
		case persistRestoreScript:
			p.restores = append(p.restores, req.Env)
			return &ExecResult{Stdout: `{"bytes":42}` + "\n"}
		case persistSaveScript:
			p.saves = append(p.saves, req.Env)
			m := p.manifest[name]
			if req.Env["PSBX_PERSIST_IF_CHANGED"] == "1" && m == req.Env["PSBX_PERSIST_MANIFEST"] {
				return &ExecResult{Stdout: fmt.Sprintf(`{"unchanged":true,"manifest":%q}`, m) + "\n"}
			}
			return &ExecResult{Stdout: fmt.Sprintf(`{"sha256":"sha-%s","bytes":1234,"manifest":%q}`, m, m) + "\n"}
		}
		if req.Cmd == persistResumeScript {
			p.resumes = append(p.resumes, req.Env)
			return &ExecResult{Stdout: `{"ended":[` + p.ended + "]}\n"}
		}
		if strings.Contains(req.Cmd, `rm -rf "/persist/$PSBX_PERSIST_NAME"`) {
			return &ExecResult{Stdout: "{}\n"}
		}
		return nil
	}
}

func (p *persistBoxd) setManifest(name, m string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.manifest == nil {
		p.manifest = map[string]string{}
	}
	p.manifest[name] = m
}

func (p *persistBoxd) last(list *[]map[string]string) map[string]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(*list) == 0 {
		return nil
	}
	return (*list)[len(*list)-1]
}

// Persistent folders belong to the account: attached at start (empty the first time), and once saved the next box restores
// the same copy; attached to one box at a time; on stop, programs exit before saving, and nothing is re-uploaded if unchanged;
// an attached folder cannot be deleted, and deleting removes the S3 copy too.
func TestPersistFolderFollowsTheAccount(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "tenant-persist", PlanPro, 4101)
	pb := &persistBoxd{}
	pb.install(h)
	pb.setManifest("chrome", "m1")

	if _, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"Bad Name"}}); err == nil || !strings.Contains(err.Error(), "persist names") {
		t.Fatalf("bad name must be refused: %v", err)
	}
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome", "chrome"}})
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != StatusReady || !slices.Equal(b.Persist, []string{"chrome"}) {
		t.Fatalf("box: status=%s persist=%v", b.Status, b.Persist)
	}
	if env := pb.last(&pb.restores); env == nil || env["PSBX_PERSIST_NAME"] != "chrome" || env["PSBX_PERSIST_URL"] != "" {
		t.Fatalf("a new folder is restored empty, without a download: %v", env)
	}
	f, err := h.store.GetPersist(ctx, tenant.TenantID, "chrome")
	if err != nil || f.BoxID != b.ID || f.ObjectKey != "" {
		t.Fatalf("folder after attach: %+v %v", f, err)
	}

	// One box at a time: rejected before starting (the fake boxd plays one box at a time, so no second standby box is added
	// here: it is rejected before claiming)
	if _, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome"}}); err == nil || !strings.Contains(err.Error(), "attached to box "+b.ID) {
		t.Fatalf("second box with the same folder: %v", err)
	}

	// Save now: the box uploads to a presigned URL, and control records sha256, size and manifest
	code, body := h.call(h.rest, "POST", "/v1/boxes/"+b.ID+"/persist/chrome/save", key, nil, nil)
	if code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	env := pb.last(&pb.saves)
	if env["PSBX_PERSIST_QUIESCE"] != "" || !strings.HasPrefix(env["PSBX_PERSIST_URL"], "https://s3.test/put/tenants/"+tenant.TenantID+"/persist/chrome/") {
		t.Fatalf("save env: %v", env)
	}
	f, _ = h.store.GetPersist(ctx, tenant.TenantID, "chrome")
	if f.SHA256 != "sha-m1" || f.Bytes != 1234 || f.Manifest != "m1" || f.SavedAt == nil || f.SavedByBox != b.ID || !strings.HasPrefix(f.ObjectKey, "tenants/"+tenant.TenantID+"/persist/chrome/") {
		t.Fatalf("folder after save: %+v", f)
	}
	firstKey := f.ObjectKey
	// Save again unchanged: no re-upload, the copy stays the same
	if code, body := h.call(h.rest, "POST", "/v1/boxes/"+b.ID+"/persist/chrome/save", key, nil, nil); code != 200 {
		t.Fatalf("second save: %d %s", code, body)
	}
	if f2, _ := h.store.GetPersist(ctx, tenant.TenantID, "chrome"); f2.ObjectKey != firstKey {
		t.Fatalf("an unchanged folder must keep its copy: %s → %s", firstKey, f2.ObjectKey)
	}
	// An attached folder cannot be deleted
	if code, body := h.call(h.rest, "DELETE", "/v1/persist/chrome", key, nil, nil); code != 409 {
		t.Fatalf("delete while attached: %d %s", code, body)
	}

	// Stop: programs holding files exit first (quiesce), then save; it changed, so a new copy is uploaded and the old one
	// deleted; the folder is released
	pb.setManifest("chrome", "m2")
	if err := h.svc.Stop(ctx, b, "test"); err != nil {
		t.Fatal(err)
	}
	env = pb.last(&pb.saves)
	if env["PSBX_PERSIST_QUIESCE"] != "1" || env["PSBX_PERSIST_IF_CHANGED"] != "1" || env["PSBX_PERSIST_MANIFEST"] != "m1" {
		t.Fatalf("stop save env: %v", env)
	}
	f, _ = h.store.GetPersist(ctx, tenant.TenantID, "chrome")
	if f.BoxID != "" || f.SHA256 != "sha-m2" || f.ObjectKey == firstKey {
		t.Fatalf("folder after stop: %+v", f)
	}
	art := h.svc.artifacts.(*fakeArtifacts)
	_ = art

	// The next box restores the same copy: with a download URL and sha256
	h.spare()
	b2, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome"}})
	if err != nil {
		t.Fatal(err)
	}
	env = pb.last(&pb.restores)
	if env["PSBX_PERSIST_URL"] != "https://s3.test/get/"+f.ObjectKey+"?X-Amz-Expires=3600" || env["PSBX_PERSIST_SHA256"] != "sha-m2" {
		t.Fatalf("restore env: %v", env)
	}
	code, body = h.call(h.rest, "GET", "/v1/persist", key, nil, nil)
	var listed struct {
		Folders []PersistView `json:"folders"`
	}
	_ = json.Unmarshal([]byte(body), &listed)
	if code != 200 || len(listed.Folders) != 1 || listed.Folders[0].BoxID != b2.ID || listed.Folders[0].Path != "/persist/chrome" || listed.Folders[0].Bytes != 1234 {
		t.Fatalf("list: %d %s", code, body)
	}
	if v := h.svc.Status(ctx, b2); len(v.Persist) != 1 || v.Persist[0].Name != "chrome" {
		t.Fatalf("status persist: %+v", v.Persist)
	}

	// Detach from the box: saved and released, so it can be attached to another box
	if code, body := h.call(h.rest, "DELETE", "/v1/boxes/"+b2.ID+"/persist/chrome", key, nil, nil); code != 200 {
		t.Fatalf("detach: %d %s", code, body)
	}
	if cur, _ := h.store.Get(ctx, b2.ID); len(cur.Persist) != 0 {
		t.Fatalf("box still lists the folder: %v", cur.Persist)
	}
	if f, _ := h.store.GetPersist(ctx, tenant.TenantID, "chrome"); f.BoxID != "" {
		t.Fatalf("folder still attached: %+v", f)
	}
	// Attach it again to the running box (REST)
	if code, body := h.call(h.rest, "POST", "/v1/boxes/"+b2.ID+"/persist/chrome", key, nil, nil); code != 200 {
		t.Fatalf("attach to a running box: %d %s", code, body)
	}
	if cur, _ := h.store.Get(ctx, b2.ID); !slices.Equal(cur.Persist, []string{"chrome"}) {
		t.Fatalf("box persist after attach: %v", cur.Persist)
	}
	if err := h.svc.Stop(ctx, b2, "test"); err != nil {
		t.Fatal(err)
	}
	f, _ = h.store.GetPersist(ctx, tenant.TenantID, "chrome")
	if code, body := h.call(h.rest, "DELETE", "/v1/persist/chrome", key, nil, nil); code != 200 {
		t.Fatalf("delete: %d %s", code, body)
	}
	if _, err := h.store.GetPersist(ctx, tenant.TenantID, "chrome"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("folder must be gone: %v", err)
	}
	if _, err := art.Get(ctx, f.ObjectKey); err == nil {
		t.Fatal("its saved copy must be deleted")
	}
}

// PUT /v1/persist/{name}/content: replaces content without a box (migrating existing data); must be gzip, and rejected while
// attached.
func TestPersistContentImport(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "tenant-import", PlanPro, 4102)
	if code, _ := h.call(h.rest, "PUT", "/v1/persist/chrome/content", key, []byte("not gzip"), nil); code != 400 {
		t.Fatalf("non-gzip content: %d", code)
	}
	gz := []byte{0x1f, 0x8b, 0x08, 0, 0, 0, 0, 0, 0, 3, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	code, body := h.call(h.rest, "PUT", "/v1/persist/chrome/content", key, gz, nil)
	if code != 200 {
		t.Fatalf("import: %d %s", code, body)
	}
	f, err := h.store.GetPersist(ctx, tenant.TenantID, "chrome")
	if err != nil || f.Bytes != int64(len(gz)) || len(f.SHA256) != 64 || !strings.HasPrefix(f.ObjectKey, "tenants/"+tenant.TenantID+"/persist/chrome/") {
		t.Fatalf("imported folder: %+v %v", f, err)
	}
	if got, err := h.svc.artifacts.Get(ctx, f.ObjectKey); err != nil || string(got) != string(gz) {
		t.Fatalf("stored copy: %v", err)
	}
	if code, body := h.call(h.rest, "GET", "/v1/persist/chrome/content", key, nil, nil); code != 200 || !strings.Contains(body, f.ObjectKey) {
		t.Fatalf("download url: %d %s", code, body)
	}
	pb := &persistBoxd{}
	pb.install(h)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{Persist: []string{"chrome"}})
	if err != nil {
		t.Fatal(err)
	}
	if env := pb.last(&pb.restores); env["PSBX_PERSIST_SHA256"] != f.SHA256 {
		t.Fatalf("the imported copy is what the box restores: %v", env)
	}
	if code, _ := h.call(h.rest, "PUT", "/v1/persist/chrome/content", key, gz, nil); code != 409 {
		t.Fatalf("import into an attached folder: %d", code)
	}
	_ = b
}
