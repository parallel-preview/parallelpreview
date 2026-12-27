package boxes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/parallel-preview/parallelpreview/server/usage"
)

// purge_test.go — a person deleting stored data: DELETE /v1/build-cache, DELETE /v1/versions/{id} together with its registry tag,
// and DELETE /v1/boxes/{id}/media. Other tenants cannot delete it, images still used by a version are kept, and deleted files no
// longer count toward artifact_storage.

type zeroRates struct{}

func (zeroRates) Cost(context.Context, string, float64) (float64, float64, error) { return 0, 0, nil }

func (h *harness) artifacts() *fakeArtifacts { return h.svc.artifacts.(*fakeArtifacts) }

func (h *harness) put(key string, size int) {
	h.t.Helper()
	if err := h.artifacts().Put(context.Background(), key, "application/octet-stream", make([]byte, size)); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) has(key string) bool {
	_, err := h.artifacts().Get(context.Background(), key)
	return err == nil
}

// storageMetered runs one artifact-storage metering pass and returns the bytes recorded for this tenant for the current hour (0 if none).
// The real S3Artifacts records storage changes on write and delete (OnTenantChange); the fake does not, so this does it instead.
func (h *harness) storageMetered(tenantID string) float64 {
	h.t.Helper()
	ctx := context.Background()
	if err := usage.MarkStorageChanged(ctx, h.pool, 0, tenantID); err != nil {
		h.t.Fatal(err)
	}
	if err := usage.NewMeter(h.pool, zeroRates{}, nil, h.artifacts()).MeterStorage(ctx); err != nil {
		h.t.Fatal(err)
	}
	var q float64
	err := h.pool.QueryRowContext(ctx, `SELECT coalesce(max(quantity), 0) FROM usage_events WHERE tenant_id = $1 AND kind = 'artifact_storage' AND at = $2`,
		tenantID, time.Now().UTC().Truncate(time.Hour)).Scan(&q)
	if err != nil {
		h.t.Fatal(err)
	}
	return q
}

func decode[T any](t *testing.T, body string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return v
}

type purgeReply struct {
	OK      bool  `json:"ok"`
	Deleted int   `json:"deleted"`
	Bytes   int64 `json:"bytes"`
}

func TestClearBuildCacheAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	owner, ownerKey := seedTenant(t, h.pool, "tenant-purge-build", PlanPro, 9401)
	other, otherKey := seedTenant(t, h.pool, "tenant-purge-build-2", PlanPro, 9402)
	b := h.readyBox(owner, nil, nil)
	req := BuildRequest{Dir: "app", Cmd: "go build ./...", Out: []string{"bin/app"}}

	h.boxd.buildFP = strings.Repeat("4", 64)
	first, err := h.svc.Build(ctx, b, req)
	if err != nil || !first.Cached {
		t.Fatalf("first build must be stored in the cache: %+v %v", first, err)
	}
	// The fake boxd does not actually upload: put an output at the presigned URL's key, plus an old file not recorded in the table
	// (also under build-cache and also counted as storage).
	h.put(BuildCacheKey(owner.TenantID, first.Fingerprint), 4096)
	h.put(BuildCachePrefix(owner.TenantID)+strings.Repeat("9", 64)+".tar.gz", 100)
	// The same tenant's screens and another tenant's cache must both stay untouched.
	shot := ArtifactKey(owner.TenantID, b.ID, "shots", "keep.png")
	h.put(shot, 10)
	otherFP := strings.Repeat("5", 64)
	if err := h.store.InsertBuildArtifact(ctx, other.TenantID, BuildArtifact{Fingerprint: otherFP, Dir: "x", Cmd: "make", Out: []string{"out"}, Bytes: 7}); err != nil {
		t.Fatal(err)
	}
	h.put(BuildCacheKey(other.TenantID, otherFP), 7)
	if again, err := h.svc.Build(ctx, b, req); err != nil || !again.Reused {
		t.Fatalf("before delete, the same fingerprint must be reused: %+v %v", again, err)
	}

	if code, _ := h.call(h.rest, http.MethodDelete, "/v1/build-cache", "", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("no identity must give 401: %d", code)
	}
	code, body := h.call(h.rest, http.MethodDelete, "/v1/build-cache", ownerKey, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("DELETE /v1/build-cache: %d %s", code, body)
	}
	if got := decode[purgeReply](t, body); !got.OK || got.Deleted != 2 || got.Bytes != 4196 {
		t.Fatalf("must return the number and size of deleted files: %s", body)
	}
	if a, err := h.store.LookupBuildArtifact(ctx, owner.TenantID, first.Fingerprint); err != nil || a != nil {
		t.Fatalf("records must be deleted too: %+v %v", a, err)
	}
	if !h.has(shot) {
		t.Fatal("files outside the build cache must not be touched")
	}
	if a, err := h.store.LookupBuildArtifact(ctx, other.TenantID, otherFP); err != nil || a == nil || !h.has(BuildCacheKey(other.TenantID, otherFP)) {
		t.Fatalf("another tenant's cache must not be touched: %+v %v", a, err)
	}
	// Deleted files no longer count as storage: this hour's measurement covers only that screenshot.
	if q := h.storageMetered(owner.TenantID); q != 10 {
		t.Fatalf("artifact_storage must hold only the 10 undeleted bytes, measured %v", q)
	}

	// Afterwards the same fingerprint must actually rebuild.
	runs := h.boxd.buildRuns
	third, err := h.svc.Build(ctx, b, req)
	if err != nil || third.Reused || h.boxd.buildRuns != runs+1 {
		t.Fatalf("must rebuild after clearing the cache: %+v runs=%d→%d %v", third, runs, h.boxd.buildRuns, err)
	}
	// Deleting again when already empty succeeds and deletes 0 files (the fake boxd did not upload the rebuild's output; only the record exists).
	code, body = h.call(h.rest, http.MethodDelete, "/v1/build-cache", ownerKey, nil, nil)
	if got := decode[purgeReply](t, body); code != http.StatusOK || got.Deleted != 0 || got.Bytes != 0 {
		t.Fatalf("delete again: %d %s", code, body)
	}
	if a, _ := h.store.LookupBuildArtifact(ctx, owner.TenantID, third.Fingerprint); a != nil {
		t.Fatal("deleting again must also clear records")
	}
	// Another tenant deleting its own cache does not touch this tenant's.
	h.put(shot+"2", 1)
	if code, body := h.call(h.rest, http.MethodDelete, "/v1/build-cache", otherKey, nil, nil); code != http.StatusOK || decode[purgeReply](t, body).Deleted != 1 {
		t.Fatalf("another tenant deletes its own: %d %s", code, body)
	}
	if !h.has(shot + "2") {
		t.Fatal("another tenant's delete must not touch this tenant")
	}
}

type versionDeleteReply struct {
	OK           bool   `json:"ok"`
	ImageDeleted bool   `json:"imageDeleted"`
	Reason       string `json:"reason"`
	Error        string `json:"error"`
}

func TestDeleteVersionDropsUnusedImageAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	owner, ownerKey := seedTenant(t, h.pool, "tenant-purge-ver", PlanPro, 9411)
	_, otherKey := seedTenant(t, h.pool, "tenant-purge-ver-2", PlanPro, 9412)
	reg := &fakeRegistry{server: "123456789012.dkr.ecr.ap-northeast-1.amazonaws.com", tags: map[string][]string{TenantRepository(owner.TenantID): {"api-1", "web-1", "solo-1"}}}
	h.svc.registry = reg
	prefix := h.svc.registry.ImagePrefix(owner.TenantID)
	digest := "@sha256:" + strings.Repeat("a", 64)

	publish := func(service, label, image string) string {
		t.Helper()
		code, body := h.call(h.rest, http.MethodPost, "/v1/versions", ownerKey, []byte(fmt.Sprintf(`{"service":%q,"label":%q,"image":%q}`, service, label, image)), nil)
		if code != http.StatusCreated {
			t.Fatalf("publish %s/%s: %d %s", service, label, code, body)
		}
		return decode[struct {
			ID string `json:"id"`
		}](t, body).ID
	}
	del := func(key, id string) (int, versionDeleteReply) {
		t.Helper()
		code, body := h.call(h.rest, http.MethodDelete, "/v1/versions/"+id, key, nil, nil)
		return code, decode[versionDeleteReply](t, body)
	}
	tags := func() []string { return reg.repoTags(owner.TenantID) }
	listed := func(id string) bool {
		t.Helper()
		list, err := h.store.ListVersions(context.Background(), owner.TenantID, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range list {
			if v.ID == id {
				return true
			}
		}
		return false
	}

	apiV1 := publish("api", "v1", prefix+"api-1")
	apiV2 := publish("api", "v2", prefix+"api-1"+digest) // the same tag pinned to a digest counts as the same image
	web := publish("web", "v1", prefix+"web-1")

	// Another version still uses the same tag: delete only the record, keep the image, and say which version uses it.
	code, got := del(ownerKey, apiV1)
	if code != http.StatusOK || !got.OK || got.ImageDeleted || !strings.Contains(got.Reason, "still used by 1 other version(s): api/v2") {
		t.Fatalf("a shared image must not be deleted: %d %+v", code, got)
	}
	if listed(apiV1) || len(reg.deleted()) != 0 || !strings.Contains(strings.Join(tags(), ","), "api-1") {
		t.Fatalf("record must be deleted and registry left alone: listed=%v deletes=%d tags=%v", listed(apiV1), len(reg.deleted()), tags())
	}
	// Deleting the last version that uses it deletes the tag too.
	code, got = del(ownerKey, apiV2)
	if code != http.StatusOK || !got.ImageDeleted || got.Reason != "" {
		t.Fatalf("an unused image must be deleted: %d %+v", code, got)
	}
	if d := reg.deleted(); len(d) != 1 || d[0] != TenantRepository(owner.TenantID)+":api-1" || strings.Contains(strings.Join(tags(), ","), "api-1") {
		t.Fatalf("must delete api-1 by tag in this tenant's repo: %v tags=%v", d, tags())
	}

	// Another tenant cannot delete it: 404, and both the record and the image remain.
	if code, _ := del(otherKey, web); code != http.StatusNotFound || !listed(web) || len(reg.deleted()) != 1 {
		t.Fatalf("another tenant's version must give 404: %d listed=%v", code, listed(web))
	}
	if code, _ := h.call(h.rest, http.MethodDelete, "/v1/versions/"+web, "", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("no identity must give 401: %d", code)
	}
	// The registry fails to delete (e.g. no permission): nothing is deleted, 502 is returned and the record stays, so calling again is enough.
	reg.deleteErr = &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform: ecr:BatchDeleteImage"}
	code, got = del(ownerKey, web)
	if code != http.StatusBadGateway || !strings.Contains(got.Error, "web-1") || !listed(web) {
		t.Fatalf("a registry error must give 502 and keep the record: %d %+v listed=%v", code, got, listed(web))
	}
	reg.deleteErr = nil
	if code, got = del(ownerKey, web); code != http.StatusOK || !got.ImageDeleted || listed(web) {
		t.Fatalf("retry must delete: %d %+v", code, got)
	}

	// Tag already gone from the registry, image outside the tenant's namespace, or no registry configured: the record is still
	// deleted, with imageDeleted false and a reason.
	gone := publish("api", "v3", prefix+"gone-1")
	if code, got = del(ownerKey, gone); code != http.StatusOK || got.ImageDeleted || !strings.Contains(got.Reason, "gone-1 is no longer in your registry") {
		t.Fatalf("tag already gone: %d %+v", code, got)
	}
	foreign := h.publish(owner.TenantID, "legacy", "v1", "123456789012.dkr.ecr.us-east-1.amazonaws.com/other:tag")
	if code, got = del(ownerKey, foreign.ID); code != http.StatusOK || got.ImageDeleted || !strings.Contains(got.Reason, "not a tag in your registry namespace") || len(reg.deleted()) != 4 {
		t.Fatalf("an image outside the namespace must not be touched: %d %+v deletes=%d", code, got, len(reg.deleted()))
	}
	if code, _ := del(ownerKey, foreign.ID); code != http.StatusNotFound {
		t.Fatalf("deleting an already deleted version must give 404: %d", code)
	}
	solo := h.publish(owner.TenantID, "solo", "v1", prefix+"solo-1")
	h.svc.registry = nil
	if code, got = del(ownerKey, solo.ID); code != http.StatusOK || got.ImageDeleted || !strings.Contains(got.Reason, "not configured") || listed(solo.ID) {
		t.Fatalf("registry not configured: %d %+v", code, got)
	}
}

func TestDeleteBoxMediaAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	owner, ownerKey := seedTenant(t, h.pool, "tenant-purge-media", PlanPro, 9421)
	other, otherKey := seedTenant(t, h.pool, "tenant-purge-media-2", PlanPro, 9422)
	b := h.readyBox(owner, nil, nil)
	ob := h.readyBox(other, nil, nil)

	// Per-step automatic recordings (video + last frame), sandbox_shot captures, the frozen cover, and the review card image.
	video, still := ArtifactKey(owner.TenantID, b.ID, "steps", "c1.mp4"), ArtifactKey(owner.TenantID, b.ID, "steps", "c1.jpg")
	shot := ArtifactKey(owner.TenantID, b.ID, "shots", "screen.png")
	poster := ArtifactKey(owner.TenantID, b.ID, "poster", "p.png")
	card := ArtifactKey(owner.TenantID, b.ID, "review", "r.png")
	sizes := map[string]int{video: 1000, still: 200, shot: 300, poster: 40, card: 5}
	var total int64
	for k, n := range sizes {
		h.put(k, n)
		total += int64(n)
	}
	execID, err := h.store.InsertBoxEvent(ctx, owner.TenantID, b.ID, eventFields{Kind: EventExec, Summary: "npm test"}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetBoxEventMedia(ctx, execID, []StepMedia{{Kind: MediaVideo, Key: video, Bytes: 1000}, {Kind: MediaImage, Key: still, Bytes: 200}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.InsertBoxEvent(ctx, owner.TenantID, b.ID, eventFields{Kind: EventShot, Summary: "screen", Media: []StepMedia{{Kind: MediaImage, Key: shot, Bytes: 300}}}, nil, true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SetPoster(ctx, b.ID, poster); err != nil {
		t.Fatal(err)
	}
	h.sql(`UPDATE boxes SET screen_in_use = true WHERE id = $1`, b.ID)
	if _, err := h.store.InsertReview(ctx, &Review{ID: NewID(), BoxID: b.ID, TenantID: owner.TenantID, What: "登入頁", ShotKey: card}); err != nil {
		t.Fatal(err)
	}
	// The same tenant's build cache and another tenant's screens must both stay untouched.
	cache := BuildCacheKey(owner.TenantID, strings.Repeat("6", 64))
	h.put(cache, 70)
	otherShot := ArtifactKey(other.TenantID, ob.ID, "shots", "x.png")
	h.put(otherShot, 9)

	mediaSteps := func(key, id string) int {
		t.Helper()
		code, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+id+"/media", key, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("GET media: %d %s", code, body)
		}
		return len(decode[struct {
			Steps []BoxEvent `json:"steps"`
		}](t, body).Steps)
	}
	card0 := func() (poster, shotURL string, media int) {
		t.Helper()
		_, body := h.call(h.rest, http.MethodGet, "/v1/boxes", ownerKey, nil, nil)
		list := decode[struct {
			Boxes []boxSummary `json:"boxes"`
		}](t, body).Boxes
		for _, s := range list {
			if s.ID == b.ID {
				if s.Review != nil {
					shotURL = s.Review.ShotURL
				}
				return s.PosterURL, shotURL, s.MediaCount
			}
		}
		t.Fatalf("%s missing from the list: %s", b.ID, body)
		return
	}
	if n := mediaSteps(ownerKey, b.ID); n != 2 {
		t.Fatalf("before delete, two steps must have screens: %d", n)
	}
	if p, s, n := card0(); p == "" || s == "" || n != 2 {
		t.Fatalf("before delete, the list must show cover, review image and screen count: %q %q %d", p, s, n)
	}

	// Another tenant cannot delete them: 404, and both files and records remain.
	if code, _ := h.call(h.rest, http.MethodDelete, "/v1/boxes/"+b.ID+"/media", otherKey, nil, nil); code != http.StatusNotFound {
		t.Fatalf("another tenant's box must give 404: %d", code)
	}
	if code, _ := h.call(h.rest, http.MethodDelete, "/v1/boxes/"+b.ID+"/media", "", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("no identity must give 401: %d", code)
	}
	// Someone who came in through a share link can view but not delete.
	if reviewAccessAllowed(http.MethodDelete, "/v1/boxes/:id/media") {
		t.Fatal("review access must not delete screens")
	}
	for k := range sizes {
		if !h.has(k) {
			t.Fatalf("others cannot delete, %s must remain", k)
		}
	}

	// A running box.
	code, body := h.call(h.rest, http.MethodDelete, "/v1/boxes/"+b.ID+"/media", ownerKey, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("DELETE media: %d %s", code, body)
	}
	if got := decode[purgeReply](t, body); !got.OK || got.Deleted != len(sizes) || got.Bytes != total {
		t.Fatalf("must return %d files, %d bytes: %s", len(sizes), total, body)
	}
	for k := range sizes {
		if h.has(k) {
			t.Fatalf("%s must be deleted", k)
		}
	}
	if !h.has(cache) || !h.has(otherShot) {
		t.Fatal("files outside this box must not be touched")
	}
	if n := mediaSteps(ownerKey, b.ID); n != 0 {
		t.Fatalf("after delete, GET media must be empty: %d", n)
	}
	if p, s, n := card0(); p != "" || s != "" || n != 0 {
		t.Fatalf("after delete, the list must not point to deleted images: %q %q %d", p, s, n)
	}
	if events, err := h.store.ListBoxEvents(ctx, b.ID, 50); err != nil || len(events) < 2 {
		t.Fatalf("activity log must remain with only screens removed: %d %v", len(events), err)
	}
	if q := h.storageMetered(owner.TenantID); q != 70 {
		t.Fatalf("artifact_storage must hold only the build cache's 70 bytes, measured %v", q)
	}

	// A stopped box's media can be deleted too.
	if err := h.svc.Stop(ctx, b, "done"); err != nil {
		t.Fatal(err)
	}
	late := ArtifactKey(owner.TenantID, b.ID, "recordings", "screen-late.mp4")
	h.put(late, 33)
	if _, err := h.store.InsertBoxEvent(ctx, owner.TenantID, b.ID, eventFields{Kind: EventShot, Detail: DetailRecord, Media: []StepMedia{{Kind: MediaVideo, Key: late, Bytes: 33}}}, nil, true); err != nil {
		t.Fatal(err)
	}
	code, body = h.call(h.rest, http.MethodDelete, "/v1/boxes/"+b.ID+"/media", ownerKey, nil, nil)
	if got := decode[purgeReply](t, body); code != http.StatusOK || got.Deleted != 1 || got.Bytes != 33 || h.has(late) {
		t.Fatalf("stopped box: %d %s", code, body)
	}
	if n := mediaSteps(ownerKey, b.ID); n != 0 {
		t.Fatalf("after deleting a stopped box's media, GET media must be empty: %d", n)
	}
	if code, _ := h.call(h.rest, http.MethodDelete, "/v1/boxes/nosuchbox000/media", ownerKey, nil, nil); code != http.StatusNotFound {
		t.Fatalf("unknown box must give 404: %d", code)
	}
}

// Deleting from S3 by prefix returns how many objects and bytes were deleted; failed deletions are not counted and return an error.
func TestS3DeleteUnderCounts(t *testing.T) {
	f := &fakeS3{objects: map[string]bool{}, denied: map[string]bool{}}
	for i := 0; i < 1500; i++ {
		f.objects[fmt.Sprintf("tenants/t1/boxes/b1/steps/%05d.jpg", i)] = true
	}
	f.objects["tenants/t1/boxes/b10/steps/keep.jpg"] = true
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	client := s3.New(s3.Options{
		Region: "ap-northeast-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret"}, nil
		}),
	})
	a := NewS3Artifacts(client, "bucket")
	ctx := context.Background()
	f.denied["tenants/t1/boxes/b1/steps/01499.jpg"] = true
	n, size, err := a.DeleteUnder(ctx, BoxArtifactPrefix("t1", "b1"))
	if err == nil || n != 1499 || size != 1499 {
		t.Fatalf("failed deletions must not count and must return an error: n=%d bytes=%d err=%v", n, size, err)
	}
	delete(f.denied, "tenants/t1/boxes/b1/steps/01499.jpg")
	if n, size, err = a.DeleteUnder(ctx, BoxArtifactPrefix("t1", "b1")); err != nil || n != 1 || size != 1 {
		t.Fatalf("deleting again removes the rest: n=%d bytes=%d err=%v", n, size, err)
	}
	if f.left("tenants/t1/boxes/b10/") != 1 {
		t.Fatal("deleting b1 must not also delete b10")
	}
	if _, _, err := a.DeleteUnder(ctx, BoxArtifactPrefix("", "")); err == nil {
		t.Fatal("empty tenant or box must be rejected")
	}
}
