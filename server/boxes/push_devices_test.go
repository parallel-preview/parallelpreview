package boxes

import (
	"context"
	"testing"
)

func TestPushDevicesStore(t *testing.T) {
	pool, _ := openTestDB(t)
	store := NewStore(pool)
	ctx := context.Background()
	seedTenant(t, pool, "tenant-a", "free", 9001)
	seedTenant(t, pool, "tenant-b", "free", 9002)

	if err := store.UpsertPushDevice(ctx, "tenant-a", "token-aaaaaaaaaaaaaaaaaaaa", "ios", "ja-JP"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertPushDevice(ctx, "tenant-a", "token-bbbbbbbbbbbbbbbbbbbb", "android", ""); err != nil {
		t.Fatal(err)
	}
	// The same phone signs in to another account: the token moves to the new tenant
	if err := store.UpsertPushDevice(ctx, "tenant-b", "token-bbbbbbbbbbbbbbbbbbbb", "android", "en"); err != nil {
		t.Fatal(err)
	}
	a, err := store.ListPushDevices(ctx, "tenant-a")
	if err != nil || len(a) != 1 || a[0].Token != "token-aaaaaaaaaaaaaaaaaaaa" || a[0].Platform != "ios" || a[0].Locale != "ja-JP" {
		t.Fatalf("tenant-a devices: %v %v", a, err)
	}
	b, _ := store.ListPushDevices(ctx, "tenant-b")
	if len(b) != 1 || b[0].Locale != "en" {
		t.Fatalf("tenant-b devices: %v", b)
	}
	// Sign-out can only delete one's own
	if err := store.DeletePushDevice(ctx, "tenant-a", "token-bbbbbbbbbbbbbbbbbbbb"); err != nil {
		t.Fatal(err)
	}
	if b, _ = store.ListPushDevices(ctx, "tenant-b"); len(b) != 1 {
		t.Fatalf("tenant-a must not delete tenant-b's device: %v", b)
	}
	if err := store.DeletePushToken(ctx, "token-bbbbbbbbbbbbbbbbbbbb"); err != nil {
		t.Fatal(err)
	}
	if b, _ = store.ListPushDevices(ctx, "tenant-b"); len(b) != 0 {
		t.Fatalf("unregistered token should be gone: %v", b)
	}
}
