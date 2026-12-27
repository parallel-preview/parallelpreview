package boxes

import (
	"context"
	"strings"
	"testing"
)

// build_test.go — reusing build output: a second build with the same fingerprint doesn't rebuild, a changed
// fingerprint does, and failed builds leave no artifact.
// Like the other service tests it needs a real Postgres (skipped when TEST_POSTGRES_URI is unset).

// Agents write dir and out as absolute /work/... paths out of sandbox_exec habit: they're accepted as relative
// paths, and paths outside dir get an error explaining how to write them.
func TestBuildPathsAcceptAbsoluteWorkPaths(t *testing.T) {
	got, err := normalizeBuildPaths(BuildRequest{Dir: "/work/app/", Out: []string{"/work/app/test-bin/svc", "dist"}, Exclude: []string{"/work/app/fixtures"}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Dir != "app" || strings.Join(got.Out, ",") != "test-bin/svc,dist" || strings.Join(got.Exclude, ",") != "fixtures" {
		t.Fatalf("got dir=%q out=%v exclude=%v", got.Dir, got.Out, got.Exclude)
	}
	if got, err := normalizeBuildPaths(BuildRequest{Dir: "/work", Out: []string{"/work/bin"}}); err != nil || got.Dir != "." || got.Out[0] != "bin" {
		t.Fatalf("dir /work: %+v %v", got, err)
	}
	if _, err := normalizeBuildPaths(BuildRequest{Dir: "app", Out: []string{"/work/other/dist"}}); err == nil || !strings.Contains(err.Error(), `e.g. "dist" for /work/app/dist`) {
		t.Fatalf("out outside dir must say how to write it: %v", err)
	}
	if _, err := normalizeBuildPaths(BuildRequest{Dir: "app", Out: []string{"/work/app"}}); err == nil {
		t.Fatal("out that is dir itself is not inside it")
	}
}

func TestBuildReusesSameFingerprintAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-build", PlanPro, 2001)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	req := BuildRequest{Dir: "membercenter", Cmd: "go build ./...", Out: []string{"bin/app"}}

	h.boxd.buildFP = strings.Repeat("1", 64)
	first, err := h.svc.Build(ctx, b, req)
	if err != nil {
		t.Fatal(err)
	}
	if first.Reused || !first.Cached || first.ExitCode != 0 || h.boxd.buildRuns != 1 {
		t.Fatalf("first build must run and be stored: %+v runs=%d", first, h.boxd.buildRuns)
	}

	second, err := h.svc.Build(ctx, b, req)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Reused || h.boxd.buildRuns != 1 || h.boxd.buildFetch != 1 {
		t.Fatalf("same fingerprint must reuse, not build again: %+v runs=%d fetch=%d", second, h.boxd.buildRuns, h.boxd.buildFetch)
	}
	if a, err := h.store.LookupBuildArtifact(ctx, tenant.TenantID, first.Fingerprint); err != nil || a == nil || a.Hits != 1 {
		t.Fatalf("reuse must record a hit: %+v %v", a, err)
	}

	// fingerprint changed (source edited) → must rebuild
	h.boxd.buildFP = strings.Repeat("2", 64)
	third, err := h.svc.Build(ctx, b, req)
	if err != nil {
		t.Fatal(err)
	}
	if third.Reused || h.boxd.buildRuns != 2 {
		t.Fatalf("different fingerprint must rebuild: %+v runs=%d", third, h.boxd.buildRuns)
	}

	// another tenant must not pick up this artifact
	other, _ := seedTenant(t, h.pool, "tenant-other", PlanPro, 2002)
	if a, err := h.store.LookupBuildArtifact(ctx, other.TenantID, first.Fingerprint); err != nil || a != nil {
		t.Fatalf("artifacts are reused only within the same tenant: %+v %v", a, err)
	}

	// failed build: no artifact kept; the next build with this fingerprint still runs
	h.boxd.buildFP = strings.Repeat("3", 64)
	bad, err := h.svc.Build(ctx, b, BuildRequest{Dir: "membercenter", Cmd: "go build fail", Out: []string{"bin/app"}})
	if err != nil {
		t.Fatal(err)
	}
	if bad.ExitCode == 0 || bad.Cached || bad.Reused {
		t.Fatalf("a failed build must not keep an artifact: %+v", bad)
	}
	if a, err := h.store.LookupBuildArtifact(ctx, tenant.TenantID, bad.Fingerprint); err != nil || a != nil {
		t.Fatalf("a failed build must not be recorded: %+v %v", a, err)
	}

	// missing out is rejected: without outputs there is nothing to reuse
	if _, err := h.svc.Build(ctx, b, BuildRequest{Dir: "x", Cmd: "true"}); err == nil {
		t.Fatal("out is required")
	}
}

// Go module cache: the first build stores GOMODCACHE; a later build with changed source (different fingerprint) but
// the same go.sum restores it from a download URL; noCache leaves it alone; a failed restore deletes the record so
// the next build stores it again.
func TestBuildGoModCacheAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-gomod", PlanPro, 2101)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	req := BuildRequest{Dir: "svc", Cmd: "go test ./...", Out: []string{"bin"}}
	gk := strings.Repeat("c", 64)
	h.boxd.buildGoModKey = gk
	h.boxd.buildFP = strings.Repeat("5", 64)

	first, err := h.svc.Build(ctx, b, req)
	if err != nil {
		t.Fatal(err)
	}
	if first.GoModCache != "saved" || len(h.boxd.goModRuns) != 1 || h.boxd.goModRuns[0]["put"] == "" || h.boxd.goModRuns[0]["get"] != "" {
		t.Fatalf("first build must get an upload URL and store it: %+v %v", first, h.boxd.goModRuns)
	}
	if a, err := h.store.LookupBuildArtifact(ctx, tenant.TenantID, goModArtifact(gk)); err != nil || a == nil || a.Bytes != 8192 {
		t.Fatalf("module cache must be recorded in build_artifacts: %+v %v", a, err)
	}
	if !strings.Contains(h.boxd.goModRuns[0]["put"], BuildCacheKey(tenant.TenantID, goModArtifact(gk))) {
		t.Fatalf("module cache must live under the tenant's build cache prefix: %v", h.boxd.goModRuns[0])
	}

	// source changed, go.sum unchanged: rebuild, but the module cache gets a download URL
	h.boxd.buildFP = strings.Repeat("6", 64)
	second, err := h.svc.Build(ctx, b, req)
	if err != nil {
		t.Fatal(err)
	}
	if second.Reused || second.GoModCache != "restored" || len(h.boxd.goModRuns) != 2 || h.boxd.goModRuns[1]["get"] == "" || h.boxd.goModRuns[1]["put"] != "" {
		t.Fatalf("the same go.sum must restore the module cache: %+v %v", second, h.boxd.goModRuns)
	}
	if a, _ := h.store.LookupBuildArtifact(ctx, tenant.TenantID, goModArtifact(gk)); a == nil || a.Hits != 1 {
		t.Fatalf("restore must record a hit: %+v", a)
	}

	// noCache: the module cache isn't touched either
	h.boxd.buildFP = strings.Repeat("7", 64)
	if _, err := h.svc.Build(ctx, b, BuildRequest{Dir: "svc", Cmd: "go test ./...", Out: []string{"bin"}, NoCache: true}); err != nil {
		t.Fatal(err)
	}
	if len(h.boxd.goModRuns) != 2 {
		t.Fatalf("noCache must not pass module cache URLs: %v", h.boxd.goModRuns)
	}

	// another tenant can't see this module cache: it gets an upload URL
	other, _ := seedTenant(t, h.pool, "tenant-gomod-other", PlanPro, 2102)
	h.spare()
	ob, err := h.svc.Start(ctx, other, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	h.boxd.buildFP = strings.Repeat("8", 64)
	if res, err := h.svc.Build(ctx, ob, req); err != nil || res.GoModCache != "saved" {
		t.Fatalf("another tenant must store its own copy: %+v %v", res, err)
	}

	// restore fails (object missing from the store): build as usual, delete the record, store again next time
	h.boxd.goModFail = "restore: download: HTTP 404"
	h.boxd.buildFP = strings.Repeat("9", 64)
	failed, err := h.svc.Build(ctx, b, req)
	if err != nil || failed.ExitCode != 0 || failed.GoModCache != "" {
		t.Fatalf("a failed restore must not block the build: %+v %v", failed, err)
	}
	if a, _ := h.store.LookupBuildArtifact(ctx, tenant.TenantID, goModArtifact(gk)); a != nil {
		t.Fatalf("a failed restore must delete the record: %+v", a)
	}
	h.boxd.goModFail = ""
	h.boxd.buildFP = strings.Repeat("a", 64)
	if res, err := h.svc.Build(ctx, b, req); err != nil || res.GoModCache != "saved" {
		t.Fatalf("after deletion it must be stored again: %+v %v", res, err)
	}

	// non-Go build (no goModKey): module cache untouched
	h.boxd.buildGoModKey = ""
	h.boxd.buildFP = strings.Repeat("b", 64)
	runs := len(h.boxd.goModRuns)
	if res, err := h.svc.Build(ctx, b, BuildRequest{Dir: "web", Cmd: "npm run build", Out: []string{"dist"}}); err != nil || res.GoModCache != "" || len(h.boxd.goModRuns) != runs {
		t.Fatalf("a non-Go build must not use the module cache: %+v %v", res, err)
	}
}
