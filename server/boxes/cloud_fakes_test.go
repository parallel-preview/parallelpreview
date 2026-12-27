package boxes

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
)

// cloud_fakes_test.go — cloud machine fakes for Service tests: EC2 boxes (BoxLauncher) and the tenant registry
// (ImageRegistry). The real implementations are in the hosted version; these only record calls per the interfaces.

func mustSigner() *Signer {
	s, _ := NewSigner("unit-test-secret-at-least-16-chars")
	return s
}

// fakeLauncher launches EC2 boxes: runs records the box id of each Launch, and Launch always returns hardFail when
// it is set; terminated records terminated machines (i-gone counts as already gone and still succeeds); described is
// what ListTagged and Describe see.
type fakeLauncher struct {
	mu         sync.Mutex
	runs       []string
	hardFail   error
	terminated []string
	described  []InstanceInfo
	nextID     int
}

// testBoxAMI is the AMI fakeLauncher launches boxes from (ImageID).
const testBoxAMI = "ami-123"

var testSizeSuffix = map[Size]string{SizeHalf: "large", SizeOne: "large", 2 * SizeOne: "xlarge", 4 * SizeOne: "2xlarge"}

func (f *fakeLauncher) ImageID() string { return testBoxAMI }

func (f *fakeLauncher) Launch(_ context.Context, boxID string, size Size) (Launched, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	suffix, ok := testSizeSuffix[size.OrOne()]
	if !ok {
		return Launched{}, fmt.Errorf("no instance type for a %s-unit box", size)
	}
	f.runs = append(f.runs, boxID)
	if f.hardFail != nil {
		return Launched{}, fmt.Errorf("RunInstances spot r8id.%s: %w", suffix, f.hardFail)
	}
	f.nextID++
	return Launched{InstanceID: fmt.Sprintf("i-00000%c", rune('a'+f.nextID)), InstanceType: "r8id." + suffix, AvailabilityZone: "ap-northeast-1a",
		PrivateIP: "10.0.0.9", Lifecycle: LifecycleSpot}, nil
}

func (f *fakeLauncher) Terminate(_ context.Context, instanceID string) error {
	if instanceID == "" {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.terminated = append(f.terminated, instanceID)
	return nil
}

func (f *fakeLauncher) ListTagged(context.Context) ([]InstanceInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.described), nil
}

func (f *fakeLauncher) Describe(_ context.Context, instanceIDs []string) (map[string]InstanceInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]InstanceInfo{}
	for _, info := range f.described {
		if slices.Contains(instanceIDs, info.InstanceID) {
			out[info.InstanceID] = info
		}
	}
	return out, nil
}

// fakeRegistry is a tenant registry: tags holds each tenant repository's current tags, DeleteImage deletes by tag
// (always returning deleteErr when set), and Login returns password as the token.
type fakeRegistry struct {
	mu        sync.Mutex
	server    string
	tags      map[string][]string
	deletes   []string // "repo:tag" for every DeleteImage call (failed ones too)
	deleteErr error
	password  string
}

func (r *fakeRegistry) Server() string { return r.server }

func (r *fakeRegistry) ImagePrefix(tenantID string) string {
	return r.Server() + "/" + TenantRepository(tenantID) + ":"
}

func (r *fakeRegistry) DeleteImage(_ context.Context, tenantID, tag string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	repo := TenantRepository(tenantID)
	r.deletes = append(r.deletes, repo+":"+tag)
	if r.deleteErr != nil {
		return false, fmt.Errorf("delete image %s:%s: %w", repo, tag, r.deleteErr)
	}
	i := slices.Index(r.tags[repo], tag)
	if i < 0 {
		return false, nil
	}
	r.tags[repo] = slices.Delete(r.tags[repo], i, i+1)
	return true, nil
}

func (r *fakeRegistry) repoTags(tenantID string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.tags[TenantRepository(tenantID)])
}

func (r *fakeRegistry) deleted() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.deletes)
}

func (r *fakeRegistry) ClaimLogin(ctx context.Context, tenantID string, _ time.Duration) (RegistryLogin, error) {
	return r.Login(ctx, tenantID)
}

func (r *fakeRegistry) Login(context.Context, string) (RegistryLogin, error) {
	return RegistryLogin{Server: r.Server(), Username: "AWS", Password: r.password, ExpiresAt: time.Now().Add(12 * time.Hour).UTC().Format(time.RFC3339)}, nil
}
