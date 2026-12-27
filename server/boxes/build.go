package boxes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/lib/pq"
)

// build.go — reusing build output.
// Flow: the box fingerprints the build inputs → if the tenant's artifact store has that fingerprint, the previous
// output is pulled back into the box (no rebuild); otherwise it builds for real and, on success, packs and uploads
// the output and records it in build_artifacts. Reuse is only within the same tenant.

const (
	// Size limit for one artifact; larger ones aren't stored (usually node_modules or similar swept in whole).
	buildArtifactMaxBytes = 2 << 30
	// Total cache limit per tenant; beyond it, least recently used artifacts are deleted.
	buildCacheTenantMaxBytes = 20 << 30
	buildFetchTimeout        = 10 * time.Minute
)

type BuildRequest struct {
	Dir        string            `json:"dir"`
	Cmd        string            `json:"cmd"`
	Out        []string          `json:"out"`
	Env        map[string]string `json:"env,omitempty"`
	Exclude    []string          `json:"exclude,omitempty"`
	TimeoutSec int               `json:"timeoutSec,omitempty"`
	NoCache    bool              `json:"noCache,omitempty"`
	Note       string            `json:"-"` // one-line note from the agent, shown to people only
	// Go module cache (set by Build, not by callers): with goModKey set, exactly one of a download URL (already in
	// the artifact store) or an upload URL (not yet).
	goModKey, goModURL, goModUploadURL string
}

type BuildResult struct {
	Reused      bool   `json:"reused"`
	Fingerprint string `json:"fingerprint"`
	MS          int64  `json:"ms"`
	Bytes       int64  `json:"bytes"`
	Cached      bool   `json:"cached"` // whether this output was stored in the cache
	ExitCode    int    `json:"exitCode"`
	Stdout      string `json:"stdout,omitempty"`
	Stderr      string `json:"stderr,omitempty"`
	TimedOut    bool   `json:"timedOut,omitempty"`
	// GoModCache: what happened to a Go project's module cache. restored/present = no module download needed,
	// saved = stored for later boxes.
	GoModCache string `json:"goModCache,omitempty"`
}

// BuildCacheKey is the artifact's S3 key; same tenant prefix as other artifacts, and boxes only get presigned URLs.
func BuildCacheKey(tenantID, fingerprint string) string {
	return BuildCachePrefix(tenantID) + fingerprint + ".tar.gz"
}

// goModArtifact is the Go module cache's fingerprint in build_artifacts (also its S3 file name). It shares the table
// and prefix with build artifacts: reused only within the tenant, counted toward the tenant's cache limit, and
// cleared together by DELETE /v1/build-cache.
func goModArtifact(goModKey string) string { return "gomod-" + goModKey }

var goModKeyRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// BuildCachePrefix is the prefix of all the tenant's build cache (DELETE /v1/build-cache removes it whole).
func BuildCachePrefix(tenantID string) string {
	return TenantPrefix(tenantID) + "build-cache/"
}

type BuildArtifact struct {
	Fingerprint string
	Dir         string
	Cmd         string
	Out         []string
	Bytes       int64
	Hits        int
}

func (s *Store) LookupBuildArtifact(ctx context.Context, tenantID, fingerprint string) (*BuildArtifact, error) {
	var a BuildArtifact
	err := s.db.QueryRowContext(ctx, `SELECT fingerprint, dir, cmd, out, bytes, hits
		FROM build_artifacts WHERE tenant_id = $1 AND fingerprint = $2`, tenantID, fingerprint).
		Scan(&a.Fingerprint, &a.Dir, &a.Cmd, pq.Array(&a.Out), &a.Bytes, &a.Hits)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func (s *Store) InsertBuildArtifact(ctx context.Context, tenantID string, a BuildArtifact) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO build_artifacts (tenant_id, fingerprint, dir, cmd, out, bytes)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (tenant_id, fingerprint) DO UPDATE SET last_used_at = now(), bytes = EXCLUDED.bytes`,
		tenantID, a.Fingerprint, a.Dir, a.Cmd, pq.Array(a.Out), a.Bytes)
	return err
}

func (s *Store) TouchBuildArtifact(ctx context.Context, tenantID, fingerprint string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE build_artifacts SET last_used_at = now(), hits = hits + 1
		WHERE tenant_id = $1 AND fingerprint = $2`, tenantID, fingerprint)
	return err
}

func (s *Store) DeleteBuildArtifact(ctx context.Context, tenantID, fingerprint string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM build_artifacts WHERE tenant_id = $1 AND fingerprint = $2`, tenantID, fingerprint)
	return err
}

// EvictBuildArtifacts trims the tenant's cache to within maxBytes and returns the evicted fingerprints (the caller
// deletes the S3 objects).
func (s *Store) EvictBuildArtifacts(ctx context.Context, tenantID string, maxBytes int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT fingerprint, bytes FROM build_artifacts
		WHERE tenant_id = $1 ORDER BY last_used_at DESC`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var total int64
	var evict []string
	for rows.Next() {
		var fp string
		var bytes int64
		if err := rows.Scan(&fp, &bytes); err != nil {
			return nil, err
		}
		total += bytes
		if total > maxBytes {
			evict = append(evict, fp)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, fp := range evict {
		if err := s.DeleteBuildArtifact(ctx, tenantID, fp); err != nil {
			return nil, err
		}
	}
	return evict, nil
}

// normalizeBuildPaths turns the absolute paths agents write out of sandbox_exec habit into the relative paths the
// box expects: dir /work/app becomes app; out/exclude /work/app/dist (under dir) becomes dist, and paths outside dir
// are an error. Without this, agents passing /work/... hit "path must be relative to /work" and "must be a relative
// path inside the build directory".
func normalizeBuildPaths(req BuildRequest) (BuildRequest, error) {
	dir := strings.TrimSpace(req.Dir)
	if dir == "/work" || strings.HasPrefix(dir, "/work/") {
		dir = path.Clean("./" + strings.TrimPrefix(dir, "/work"))
	}
	req.Dir = dir
	base := path.Join("/work", dir)
	under := func(field string, list []string) ([]string, error) {
		out := make([]string, 0, len(list))
		for _, p := range list {
			p = strings.TrimSpace(p)
			if !strings.HasPrefix(p, "/") {
				out = append(out, p)
				continue
			}
			rel, ok := strings.CutPrefix(path.Clean(p), base+"/")
			if !ok {
				return nil, userErr(400, "%s %q is not inside dir %s: give paths relative to dir, e.g. \"dist\" for %s/dist", field, p, base, base)
			}
			out = append(out, rel)
		}
		return out, nil
	}
	var err error
	if req.Out, err = under("out", req.Out); err != nil {
		return req, err
	}
	if req.Exclude, err = under("exclude", req.Exclude); err != nil {
		return req, err
	}
	return req, nil
}

func validateBuild(req BuildRequest) error {
	if strings.TrimSpace(req.Dir) == "" {
		return userErr(400, "dir is required (a directory under /work)")
	}
	if strings.TrimSpace(req.Cmd) == "" {
		return userErr(400, "cmd is required")
	}
	if len(req.Out) == 0 {
		return userErr(400, "out is required: list what the build produces, e.g. [\"bin/app\"], so it can be reused next time")
	}
	for _, p := range req.Out {
		if strings.TrimSpace(p) == "" {
			return userErr(400, "out must not contain empty paths")
		}
	}
	return nil
}

// Build runs a reusable build. With a matching fingerprint it pulls the previous output back into the box instead
// of rebuilding.
func (s *Service) Build(ctx context.Context, b *Box, req BuildRequest) (BuildResult, error) {
	req, err := normalizeBuildPaths(req)
	if err != nil {
		return BuildResult{}, err
	}
	if err := validateBuild(req); err != nil {
		return BuildResult{}, err
	}
	if err := s.ready(ctx, b); err != nil {
		return BuildResult{}, err
	}
	defer func() { _ = s.store.Touch(ctx, b.ID) }()

	fp, err := s.boxd.BuildFingerprint(ctx, b, b.BoxToken, req)
	if err != nil {
		return BuildResult{}, s.mapBoxdError(ctx, b, err)
	}

	if !req.NoCache && s.artifacts != nil {
		if res, ok := s.reuseBuild(ctx, b, req, fp.Fingerprint); ok {
			s.record(ctx, b, eventFields{Kind: EventBuild, Summary: req.Cmd, Target: topDir(req.Dir), Note: req.Note, Detail: DetailReused}, s.now().Add(-time.Duration(res.MS)*time.Millisecond), nil)
			return res, nil
		}
	}

	uploadURL := ""
	key := BuildCacheKey(b.TenantID, fp.Fingerprint)
	if s.artifacts != nil {
		if uploadURL, err = s.boxFiles.PresignPut(ctx, key, presignPutTTL); err != nil {
			return BuildResult{}, err
		}
		s.prepareGoMod(ctx, b, &req, fp.GoModKey)
	}
	run, err := s.boxd.BuildRun(ctx, b, b.BoxToken, req, uploadURL)
	if err != nil {
		return BuildResult{}, s.mapBoxdError(ctx, b, err)
	}
	s.finishGoMod(ctx, b, req, run)
	res := BuildResult{Fingerprint: fp.Fingerprint, MS: run.MS, Bytes: run.Bytes, ExitCode: run.RC,
		Stdout: run.Stdout, Stderr: run.Stderr, TimedOut: run.TimedOut, GoModCache: run.GoMod}
	s.record(ctx, b, eventFields{Kind: EventBuild, Summary: req.Cmd, Target: topDir(req.Dir), Note: req.Note}, s.now().Add(-time.Duration(run.MS)*time.Millisecond), errFromRC(run.RC))
	if !run.Packed {
		return res, nil
	}
	if run.Bytes > buildArtifactMaxBytes {
		log.Printf("[build] tenant %s output of %d bytes exceeds the limit; not cached (%s)", b.TenantID, run.Bytes, fp.Fingerprint[:12])
		return res, nil
	}
	if err := s.store.InsertBuildArtifact(ctx, b.TenantID, BuildArtifact{
		Fingerprint: fp.Fingerprint, Dir: req.Dir, Cmd: req.Cmd, Out: req.Out, Bytes: run.Bytes}); err != nil {
		log.Printf("[build] record artifact failed tenant=%s fp=%s: %v", b.TenantID, fp.Fingerprint[:12], err)
		return res, nil
	}
	res.Cached = true
	s.evictBuildCache(ctx, b.TenantID)
	return res, nil
}

// reuseBuild pulls the previous output back into the box on a fingerprint hit. If it can't (artifact cleared, URL
// expired) it counts as a miss and the build runs normally.
func (s *Service) reuseBuild(ctx context.Context, b *Box, req BuildRequest, fingerprint string) (BuildResult, bool) {
	a, err := s.store.LookupBuildArtifact(ctx, b.TenantID, fingerprint)
	if err != nil {
		log.Printf("[build] look up artifact failed tenant=%s: %v", b.TenantID, err)
		return BuildResult{}, false
	}
	if a == nil {
		return BuildResult{}, false
	}
	url, err := s.boxFiles.PresignGet(ctx, BuildCacheKey(b.TenantID, fingerprint), buildFetchTimeout)
	if err != nil {
		log.Printf("[build] presign download URL failed: %v", err)
		return BuildResult{}, false
	}
	fetch, err := s.boxd.BuildFetch(ctx, b, b.BoxToken, req.Dir, url)
	if err != nil {
		log.Printf("[build] fetch artifact failed tenant=%s fp=%s: %v; rebuilding", b.TenantID, fingerprint[:12], err)
		_ = s.store.DeleteBuildArtifact(ctx, b.TenantID, fingerprint)
		return BuildResult{}, false
	}
	_ = s.store.TouchBuildArtifact(ctx, b.TenantID, fingerprint)
	return BuildResult{Reused: true, Fingerprint: fingerprint, MS: fetch.MS, Bytes: fetch.Bytes, Cached: true}, true
}

// prepareGoMod decides, before a real build of a Go project (the box returned a goModKey), how the module cache is
// handled: if the tenant's artifact store has it, pass a download URL and the box unpacks it into GOMODCACHE before
// building; otherwise pass an upload URL and the box packs and uploads it after a successful build. If no URL can
// be presigned, neither is passed and the build runs normally.
func (s *Service) prepareGoMod(ctx context.Context, b *Box, req *BuildRequest, goModKey string) {
	if !goModKeyRe.MatchString(goModKey) || req.NoCache {
		return
	}
	name := goModArtifact(goModKey)
	objKey := BuildCacheKey(b.TenantID, name)
	a, err := s.store.LookupBuildArtifact(ctx, b.TenantID, name)
	if err != nil {
		log.Printf("[build] look up module cache failed tenant=%s: %v", b.TenantID, err)
		return
	}
	if a != nil {
		if req.goModURL, err = s.boxFiles.PresignGet(ctx, objKey, buildFetchTimeout); err != nil {
			log.Printf("[build] presign module cache download URL failed: %v", err)
			return
		}
	} else if req.goModUploadURL, err = s.boxFiles.PresignPut(ctx, objKey, presignPutTTL); err != nil {
		log.Printf("[build] presign module cache upload URL failed: %v", err)
		return
	}
	req.goModKey = goModKey
}

// finishGoMod records the module cache result the box reported: a saved cache is recorded, a restored one counts
// a hit, and one that failed to restore is deleted so the next build stores it again.
func (s *Service) finishGoMod(ctx context.Context, b *Box, req BuildRequest, run BuildRunResult) {
	if req.goModKey == "" {
		return
	}
	name := goModArtifact(req.goModKey)
	switch {
	case run.GoMod == "saved" && run.GoModBytes <= buildArtifactMaxBytes:
		if err := s.store.InsertBuildArtifact(ctx, b.TenantID, BuildArtifact{
			Fingerprint: name, Dir: req.Dir, Cmd: "GOMODCACHE", Out: []string{"cache/download"}, Bytes: run.GoModBytes}); err != nil {
			log.Printf("[build] record module cache failed tenant=%s: %v", b.TenantID, err)
			return
		}
		s.evictBuildCache(ctx, b.TenantID)
	case run.GoMod == "restored" || run.GoMod == "present":
		_ = s.store.TouchBuildArtifact(ctx, b.TenantID, name)
	case req.goModURL != "" && run.GoModError != "":
		log.Printf("[build] module cache restore failed tenant=%s key=%s: %s; deleted, stored again next time", b.TenantID, req.goModKey[:12], run.GoModError)
		_ = s.store.DeleteBuildArtifact(ctx, b.TenantID, name)
	}
}

func (s *Service) evictBuildCache(ctx context.Context, tenantID string) {
	gone, err := s.store.EvictBuildArtifacts(ctx, tenantID, buildCacheTenantMaxBytes)
	if err != nil {
		log.Printf("[build] evict cache failed tenant=%s: %v", tenantID, err)
		return
	}
	for _, fp := range gone {
		if err := s.artifacts.Delete(ctx, BuildCacheKey(tenantID, fp)); err != nil {
			log.Printf("[build] delete artifact %s failed: %v", fp[:12], err)
		}
	}
	if len(gone) > 0 {
		log.Printf("[build] tenant %s cache over %d GB; evicted %d", tenantID, buildCacheTenantMaxBytes>>30, len(gone))
	}
}

func userBuildHint(res BuildResult) string {
	if res.Reused {
		return fmt.Sprintf("reused a previous build with the same inputs (%s), nothing was compiled", res.Fingerprint[:12])
	}
	return ""
}

func errFromRC(rc int) error {
	if rc == 0 {
		return nil
	}
	return fmt.Errorf("exit %d", rc)
}
