package boxes

import (
	"context"
	"errors"
	"testing"
)

// After the AMI changes, spares booted from the old AMI cannot be claimed (their boxd does not understand the newer claim fields); spares on the current AMI are claimed as usual.
func TestClaimSpareOnlyCurrentImage(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-image", PlanPro, 4201)
	spare := h.spare()
	if err := h.store.SetInstance(ctx, spare.ID, "i-"+spare.ID, "r8id.large", "ap-northeast-1a", "127.0.0.1", LifecycleSpot, "ami-old"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.ClaimSpare(ctx, ClaimParams{TenantID: tenant.TenantID, BoxToken: NewBoxToken(), Services: []ServiceSpec{}, SecretNames: []string{}, Toolchains: []string{}, ImageID: "ami-new"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a spare on the old AMI must not be claimed: %v", err)
	}
	b, err := h.store.ClaimSpare(ctx, ClaimParams{TenantID: tenant.TenantID, BoxToken: NewBoxToken(), Services: []ServiceSpec{}, SecretNames: []string{}, Toolchains: []string{}, ImageID: "ami-old"})
	if err != nil || b.ID != spare.ID || b.ImageID != "ami-old" {
		t.Fatalf("a spare on the same AMI is claimed as usual: %+v %v", b, err)
	}
}
