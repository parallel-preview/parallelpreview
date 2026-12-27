package boxes

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// replay_renders_test.go — the public API's rrweb-to-mp4 render (POST /v1/replay-renders): request checks, starting a box for the account
// (billed like an employee box), passing the options to boxd, PUT to the caller's URL, stopping the box when done; boxd failing to render,
// the upload URL rejected, no credits, a new leader resuming, and retrying on a new box when the box stops.
// Database tests need a real Postgres (skipped when TEST_POSTGRES_URI is unset).

func validReplaySpec() ReplayRenderSpec {
	return ReplayRenderSpec{
		ReplayURLs:    []string{"https://s3.example/r/0.json.gz?X-Amz-Signature=a", "https://s3.example/r/1.json.gz?X-Amz-Signature=b"},
		AssetRewrite:  map[string]string{"capacitor://localhost/": "https://assets.example/", "http://localhost:47137/": "https://assets.example/"},
		BlurSelectors: []string{"input", "textarea", "[contenteditable]"},
		Overlays:      []ReplayOverlay{{FromMs: 12000, ToMs: 18000, Text: "此時在系統視窗：Apple 登入（結果：成功）"}},
		SkipInactive:  true,
		PutURL:        "https://s3.example/out/r.mp4?X-Amz-Signature=c",
	}
}

func TestReplayRenderSpecChecks(t *testing.T) {
	spec := validReplaySpec()
	if err := spec.validate(); err != nil || spec.MaxDurationSec != replayAPIDefaultSec {
		t.Fatalf("a valid request passes, maxDurationSec defaults to %d: %v %d", replayAPIDefaultSec, err, spec.MaxDurationSec)
	}
	for _, tc := range []struct {
		name   string
		change func(s *ReplayRenderSpec)
		want   string
	}{
		{"no chunks", func(s *ReplayRenderSpec) { s.ReplayURLs = nil }, "replayUrls"},
		{"too many chunks", func(s *ReplayRenderSpec) { s.ReplayURLs = make([]string, replayAPIMaxURLs+1) }, "replayUrls"},
		{"chunk is not a URL", func(s *ReplayRenderSpec) { s.ReplayURLs[1] = "s3://bucket/1.json.gz" }, "replayUrls[1]"},
		{"no upload URL", func(s *ReplayRenderSpec) { s.PutURL = "" }, "putUrl"},
		{"rewrite value has a quote", func(s *ReplayRenderSpec) { s.AssetRewrite["https://localhost/"] = `https://x/"` }, "assetRewrite"},
		{"rewrite prefix is empty", func(s *ReplayRenderSpec) { s.AssetRewrite[""] = "https://x/" }, "assetRewrite"},
		{"selector has braces", func(s *ReplayRenderSpec) { s.BlurSelectors = []string{"a} body {display:none"} }, "blurSelectors"},
		{"overlay time reversed", func(s *ReplayRenderSpec) { s.Overlays[0].ToMs = 100 }, "overlays[0]"},
		{"overlay has no text", func(s *ReplayRenderSpec) { s.Overlays[0].Text = " " }, "overlays[0]"},
		{"too long", func(s *ReplayRenderSpec) { s.MaxDurationSec = replayAPIMaxSec + 1 }, "maxDurationSec"},
	} {
		s := validReplaySpec()
		s.AssetRewrite = map[string]string{"capacitor://localhost/": "https://assets.example/"}
		s.Overlays = append([]ReplayOverlay(nil), s.Overlays...)
		s.ReplayURLs = append([]string(nil), s.ReplayURLs...)
		tc.change(&s)
		if err := s.validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want an error containing %q, got %v", tc.name, tc.want, err)
		}
	}
}

// Production applies a 1 MiB body limit to every request (bodyLimit in cmd/control): going over returns a clear 413, not a generic 400.
func TestReplayRenderBodyTooLargeAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	_, key := seedTenant(t, h.pool, "replay-api-big", PlanPro, 96701)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
		c.Next()
	})
	NewREST(h.svc, Chain{fakeKeyAuth{}}, h.relay).Register(r)
	spec := validReplaySpec()
	spec.ReplayURLs = nil
	for i := 0; i < 400; i++ {
		spec.ReplayURLs = append(spec.ReplayURLs, "https://s3.example/r/"+strings.Repeat("x", 3000)+".json.gz")
	}
	raw, _ := json.Marshal(spec)
	code, body := h.call(r, http.MethodPost, "/v1/replay-renders", key, raw, nil)
	if code != http.StatusRequestEntityTooLarge || !strings.Contains(body, "over 1048576 bytes") {
		t.Fatalf("over 1 MiB must be 413: %d %s", code, body)
	}
}

// replayJobsOnce runs one pass of ReplayRenderJobs and waits until everything it picked up has been advanced.
func replayJobsOnce(t *testing.T, h *harness) *ReplayRenderJobs {
	t.Helper()
	r := NewReplayRenderJobs(h.svc)
	r.poll = time.Millisecond
	var wg sync.WaitGroup
	r.dispatch(context.Background(), &wg)
	wg.Wait()
	return r
}

func postReplayRender(t *testing.T, h *harness, key string, body any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	code, resp := h.call(h.rest, http.MethodPost, "/v1/replay-renders", key, raw, nil)
	var out map[string]any
	_ = json.Unmarshal([]byte(resp), &out)
	return code, out
}

func getReplayRender(t *testing.T, h *harness, key, id string) (int, ReplayRender) {
	t.Helper()
	code, resp := h.call(h.rest, http.MethodGet, "/v1/replay-renders/"+id, key, nil, nil)
	var out ReplayRender
	_ = json.Unmarshal([]byte(resp), &out)
	return code, out
}

// renderSpare prepares a checked-in spare box whose boxd can render the public API options (Start claims it).
func (h *harness) renderSpare(features ...string) *Box {
	h.t.Helper()
	spare := h.spare()
	if features == nil {
		features = []string{FeatureReplayRender, FeatureReplayRenderAPI}
	}
	h.heartbeat(spare.ID, "spare", "rrtest", features)
	return spare
}

// The whole path: accept 202 → start a box (employee box, billed to this account) → options passed to boxd as is → PUT to putUrl when rendered → done, box stopped, presigned URLs cleared.
func TestReplayRenderAPIAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "replay-api", PlanPro, 96101)
	_, otherKey := seedTenant(t, h.pool, "replay-api-other", PlanPro, 96102)
	spec := validReplaySpec()

	if code, out := postReplayRender(t, h, key, map[string]any{"replayUrls": spec.ReplayURLs, "putUrl": spec.PutURL, "blurSelector": []string{"input"}}); code != http.StatusBadRequest ||
		!strings.Contains(out["error"].(string), "blurSelector") {
		t.Fatalf("a misspelled field must be 400 (otherwise the video is not blurred): %d %v", code, out)
	}
	if code, _ := postReplayRender(t, h, key, map[string]any{"replayUrls": spec.ReplayURLs}); code != http.StatusBadRequest {
		t.Fatalf("no putUrl must be 400: %d", code)
	}
	if code, _ := postReplayRender(t, h, "", spec); code != http.StatusUnauthorized {
		t.Fatalf("no API key must be 401: %d", code)
	}
	code, out := postReplayRender(t, h, key, spec)
	if code != http.StatusAccepted || out["state"] != "pending" || !strings.HasPrefix(out["id"].(string), "rr_") {
		t.Fatalf("accept: %d %v", code, out)
	}
	id := out["id"].(string)
	if code, got := getReplayRender(t, h, key, id); code != http.StatusOK || got.State != "pending" || got.CreatedAt == "" {
		t.Fatalf("progress: %d %+v", code, got)
	}
	if code, _ := getReplayRender(t, h, otherKey, id); code != http.StatusNotFound {
		t.Fatalf("other accounts cannot see it: %d", code)
	}

	spare := h.renderSpare()
	h.boxd.mu.Lock()
	h.boxd.replayBytes, h.boxd.replaySeconds = 4321, 12.5
	h.boxd.mu.Unlock()
	replayJobsOnce(t, h)

	code, got := getReplayRender(t, h, key, id)
	if code != http.StatusOK || got.State != "done" || got.Error != "" || got.BoxID != spare.ID || got.Bytes == nil || *got.Bytes != 4321 ||
		got.DurationSec == nil || *got.DurationSec != 12.5 || got.FinishedAt == "" {
		t.Fatalf("rendered: %d %+v", code, got)
	}
	h.boxd.mu.Lock()
	renders, uploads := h.boxd.replayRenders, h.boxd.replayUploads
	h.boxd.mu.Unlock()
	if len(renders) != 1 {
		t.Fatalf("boxd must receive one job: %+v", renders)
	}
	req := renders[0]
	if req.ID != "api-"+id || req.ReplayURL != "" || strings.Join(req.ReplayURLs, " ") != strings.Join(spec.ReplayURLs, " ") ||
		req.AssetRewrite["http://localhost:47137/"] != "https://assets.example/" || strings.Join(req.BlurSelectors, ",") != "input,textarea,[contenteditable]" ||
		len(req.Overlays) != 1 || req.Overlays[0] != spec.Overlays[0] || !req.SkipInactive || req.MaxDurationSec != replayAPIDefaultSec {
		t.Fatalf("options must reach boxd unchanged: %+v", req)
	}
	if len(uploads) != 1 || uploads[0]["id"] != "api-"+id || uploads[0]["videoUrl"] != spec.PutURL {
		t.Fatalf("output must be PUT to the caller's putUrl: %+v", uploads)
	}
	var employee bool
	var status, name string
	if err := h.pool.QueryRow(`SELECT employee, status, name FROM boxes WHERE id = $1`, spare.ID).Scan(&employee, &status, &name); err != nil {
		t.Fatal(err)
	}
	if !employee || status != StatusTerminated || !strings.Contains(name, id) {
		t.Fatalf("the render box bills this account's credits (employee) and stops when done: employee=%v status=%s name=%q", employee, status, name)
	}
	var request, owner string
	if err := h.pool.QueryRow(`SELECT request::text, lease_owner FROM replay_renders WHERE id = $1`, id).Scan(&request, &owner); err != nil {
		t.Fatal(err)
	}
	if request != "{}" || owner != "" {
		t.Fatalf("presigned URLs dropped and lease released when done: %s %q", request, owner)
	}
	if n, _ := h.store.CountActiveByTenant(context.Background(), tenant.TenantID); n != 0 {
		t.Fatalf("no box may be left running: %d", n)
	}
	replayJobsOnce(t, h)
	h.boxd.mu.Lock()
	again := len(h.boxd.replayRenders)
	h.boxd.mu.Unlock()
	if again != 1 {
		t.Fatalf("finished jobs are not rendered again: %d", again)
	}
}

// The image's boxd does not know the public API options yet: do not render (it would hand back an unblurred video), record failed with a clear reason, stop the box.
func TestReplayRenderNeedsNewBoxdAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	_, key := seedTenant(t, h.pool, "replay-api-oldimage", PlanPro, 96201)
	_, out := postReplayRender(t, h, key, validReplaySpec())
	spare := h.renderSpare(FeatureReplayRender)
	replayJobsOnce(t, h)
	_, got := getReplayRender(t, h, key, out["id"].(string))
	if got.State != "failed" || !strings.Contains(got.Error, "box image") {
		t.Fatalf("old boxd must fail: %+v", got)
	}
	h.boxd.mu.Lock()
	renders := len(h.boxd.replayRenders)
	h.boxd.mu.Unlock()
	if status, _ := h.boxState(spare.ID); renders != 0 || status != StatusTerminated {
		t.Fatalf("must not send to old boxd, box must stop: renders=%d status=%s", renders, status)
	}
}

// boxd failing to render, or the upload URL being rejected: the reason is shown to the caller and it is not re-rendered (it would fail the same way).
func TestReplayRenderFailuresAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	_, key := seedTenant(t, h.pool, "replay-api-fail", PlanPro, 96301)

	_, out := postReplayRender(t, h, key, validReplaySpec())
	h.renderSpare()
	h.boxd.mu.Lock()
	h.boxd.replayState = "failed"
	h.boxd.mu.Unlock()
	replayJobsOnce(t, h)
	if _, got := getReplayRender(t, h, key, out["id"].(string)); got.State != "failed" || got.Error != "player crashed" {
		t.Fatalf("boxd render failed: %+v", got)
	}

	_, out = postReplayRender(t, h, key, validReplaySpec())
	h.renderSpare()
	h.boxd.mu.Lock()
	h.boxd.replayState, h.boxd.replayUploadErr = "", "upload: upload: HTTP 403: <Error><Code>AccessDenied</Code></Error>"
	h.boxd.mu.Unlock()
	replayJobsOnce(t, h)
	if _, got := getReplayRender(t, h, key, out["id"].(string)); got.State != "failed" || !strings.Contains(got.Error, "putUrl was rejected") || !strings.Contains(got.Error, "403") {
		t.Fatalf("upload URL rejected: %+v", got)
	}
	h.boxd.mu.Lock()
	renders := len(h.boxd.replayRenders)
	h.boxd.mu.Unlock()
	if renders != 2 {
		t.Fatalf("rejected jobs are not re-rendered: %d", renders)
	}
}

// No credits: 402 at accept time, nothing queued.
func TestReplayRenderNeedsCreditsAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "replay-api-broke", PlanFree, 96401)
	var asked []bool
	h.svc.canStartBox = func(_ context.Context, tenantID string, employee bool) (CreditGate, error) {
		asked = append(asked, employee)
		return CreditGate{Allowed: tenantID != tenant.TenantID}, nil
	}
	code, out := postReplayRender(t, h, key, validReplaySpec())
	if code != http.StatusPaymentRequired || !strings.Contains(out["error"].(string), "INSUFFICIENT_CREDITS") || len(asked) != 1 || !asked[0] {
		t.Fatalf("no credits must be 402 (using the employee box credit gate): %d %v %v", code, out, asked)
	}
	var n int
	if err := h.pool.QueryRow(`SELECT count(*) FROM replay_renders WHERE tenant_id = $1`, tenant.TenantID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("not queued: %d %v", n, err)
	}
}

// control changes leader: another leader stopped halfway (rendering, box already started); once its lease expires the job resumes without starting a new box; unexpired leases are not taken.
func TestReplayRenderResumesAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "replay-api-resume", PlanPro, 96501)
	_, out := postReplayRender(t, h, key, validReplaySpec())
	id := out["id"].(string)
	b := h.readyBox(tenant, nil, []string{FeatureReplayRender, FeatureReplayRenderAPI})
	h.sql(`UPDATE replay_renders SET state = 'rendering', box_id = $2, started_at = now(), lease_owner = 'old-leader', lease_until = now() + interval '1 minute' WHERE id = $1`, id, b.ID)
	replayJobsOnce(t, h)
	if _, got := getReplayRender(t, h, key, id); got.State != "rendering" {
		t.Fatalf("a job another leader is still advancing is not taken: %+v", got)
	}
	h.sql(`UPDATE replay_renders SET lease_until = now() - interval '1 second' WHERE id = $1`, id)
	replayJobsOnce(t, h)
	_, got := getReplayRender(t, h, key, id)
	h.boxd.mu.Lock()
	renders, uploads := len(h.boxd.replayRenders), len(h.boxd.replayUploads)
	h.boxd.mu.Unlock()
	if got.State != "done" || got.BoxID != b.ID || renders != 0 || uploads != 1 {
		t.Fatalf("resumes to done using the original box: %+v renders=%d uploads=%d", got, renders, uploads)
	}
	if status, _ := h.boxState(b.ID); status != StatusTerminated {
		t.Fatalf("box stops when done: %s", status)
	}
}

// The box disappears mid-render (stopped or reclaimed): render again from the start on a new box and record one retry.
func TestReplayRenderRetriesOnANewBoxAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, key := seedTenant(t, h.pool, "replay-api-retry", PlanPro, 96601)
	_, out := postReplayRender(t, h, key, validReplaySpec())
	id := out["id"].(string)
	dead := h.readyBox(tenant, nil, []string{FeatureReplayRender, FeatureReplayRenderAPI})
	h.sql(`UPDATE boxes SET status = $2, status_reason = 'spot interruption' WHERE id = $1`, dead.ID, StatusInterrupted)
	h.sql(`UPDATE replay_renders SET state = 'rendering', box_id = $2, started_at = now() WHERE id = $1`, id, dead.ID)
	fresh := h.renderSpare()
	replayJobsOnce(t, h)
	_, got := getReplayRender(t, h, key, id)
	var attempts int
	if err := h.pool.QueryRow(`SELECT attempts FROM replay_renders WHERE id = $1`, id).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if got.State != "done" || got.BoxID != fresh.ID || attempts != 1 {
		t.Fatalf("rendered on a new box: %+v attempts=%d", got, attempts)
	}
}
