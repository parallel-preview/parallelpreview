package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/parallel-preview/parallelpreview/box/replayrender"
)

// replay_render.go — renders the rrweb replay recorded by the review toolbar on product pages into an mp4.
//
// Playback itself is in replayrender (virtual display + Chromium + ffmpeg); this is the endpoint control calls: accept
// the job, download, hand over the result. Images and fonts load from the product's scene URL, so rendering has to
// happen while the box still exists.
//
// control's public API (POST /v1/replay-renders) goes through here too, with extra options: a replay split into
// several chunks (replayUrls, joined in order), asset URL rewriting before playback (assetRewrite), blurred elements
// (blurSelectors), text overlays on the video (overlays), and skipping idle stretches (skipInactive). Review reports
// send none of these.

// ---- Endpoints control calls (requireBox): start a render, check progress, upload the result ----
//
// Two-phase like step capture: rendering can take minutes, and control signs the upload URL only once it is done
// (presigned URLs are short-lived). A box renders one job at a time; a finished file is kept for an hour for control to
// collect, and resending the same id returns that job's progress.

var replayIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{8,96}$`)

const (
	replayMaxGzipBytes  = 64 << 20
	replayMaxEventBytes = 160 << 20
	replayMaxAudioBytes = 112 << 20
	replayKeep          = time.Hour

	// Limits on public API options (control enforces the same numbers on intake). Chunk sizes together count against the single-replay limits.
	replayMaxChunks         = 1000
	replayChunkDownloads    = 8
	replayMaxRewrites       = 32
	replayMaxRewriteLen     = 2048
	replayMaxBlurSelectors  = 50
	replayMaxSelectorLen    = 500
	replayMaxOverlays       = 200
	replayMaxOverlayTextLen = 500
)

type replayJob struct {
	ID    string `json:"id"`
	State string `json:"state"` // running, done, failed
	Error string `json:"error,omitempty"`
	Bytes int64  `json:"bytes,omitempty"`
	// DurationSec is the length of the result (measured by ffprobe; omitted when it cannot be measured).
	DurationSec float64 `json:"durationSec,omitempty"`
	path        string
	dir         string
	finished    time.Time
}

type replayJobs struct {
	mu   sync.Mutex
	jobs map[string]*replayJob
}

func (j *replayJobs) get(id string) (replayJob, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	job, ok := j.jobs[id]
	if !ok {
		return replayJob{}, false
	}
	return *job, true
}

// begin registers a new job; for an id it already has it returns false (its progress is reported as before), and it errors while another job is rendering.
func (j *replayJobs) begin(id, dir string) (*replayJob, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.jobs == nil {
		j.jobs = map[string]*replayJob{}
	}
	now := time.Now()
	for key, job := range j.jobs {
		if job.State != "running" && now.Sub(job.finished) > replayKeep {
			_ = os.RemoveAll(job.dir)
			delete(j.jobs, key)
		}
	}
	if job, ok := j.jobs[id]; ok {
		return job, false, nil
	}
	for _, job := range j.jobs {
		if job.State == "running" {
			return nil, false, errors.New("another replay is being rendered in this box; try again shortly")
		}
	}
	job := &replayJob{ID: id, State: "running", dir: dir}
	j.jobs[id] = job
	return job, true, nil
}

func (j *replayJobs) finish(job *replayJob, path string, seconds float64, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	job.finished = time.Now()
	if err != nil {
		job.State, job.Error = "failed", err.Error()
		return
	}
	job.State, job.path, job.DurationSec = "done", path, seconds
	if st, statErr := os.Stat(path); statErr == nil {
		job.Bytes = st.Size()
	}
}

func (j *replayJobs) take(id string) (*replayJob, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	job, ok := j.jobs[id]
	if !ok || job.State != "done" {
		return nil, false
	}
	delete(j.jobs, id)
	return job, true
}

type replayRenderRequest struct {
	ID        string `json:"id"`
	ReplayURL string `json:"replayUrl"`
	AudioURL  string `json:"audioUrl"`
	// AudioOffsetMs is how many milliseconds after the replay's first event the audio starts (control computes it from the audio's startedAt).
	AudioOffsetMs  int64 `json:"audioOffsetMs"`
	StartedAt      int64 `json:"startedAt"`
	MaxDurationSec int   `json:"maxDurationSec"`

	// The fields below come only from the public API (control's /v1/replay-renders).
	// ReplayURLs are the chunks of one replay (each a gzipped array of rrweb events), joined in order; use either this or ReplayURL.
	ReplayURLs []string `json:"replayUrls,omitempty"`
	// AssetRewrite replaces these prefixes in the raw text after decompressing and before parsing (capacitor://localhost/ and other URLs only the recording device can reach).
	AssetRewrite  map[string]string      `json:"assetRewrite,omitempty"`
	BlurSelectors []string               `json:"blurSelectors,omitempty"`
	Overlays      []replayrender.Overlay `json:"overlays,omitempty"`
	SkipInactive  bool                   `json:"skipInactive,omitempty"`
}

func (b *Box) replaysDir() string { return filepath.Join(b.cfg.WorkDir, ".sbx", "replays") }

func (b *Box) handleReplayRender(w http.ResponseWriter, r *http.Request) {
	var req replayRenderRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := checkReplayRequest(req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	dir := filepath.Join(b.replaysDir(), req.ID)
	job, fresh, err := b.replays.begin(req.ID, dir)
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	if fresh {
		go func() {
			path, err := b.runReplayRender(req, dir)
			var seconds float64
			if err == nil {
				seconds = videoSeconds(path)
			}
			b.replays.finish(job, path, seconds, err)
			if err != nil {
				log.Printf("[replay] %s failed: %v", req.ID, err)
			} else {
				log.Printf("[replay] %s rendered", req.ID)
			}
		}()
	}
	current, _ := b.replays.get(req.ID)
	writeJSON(w, http.StatusAccepted, current)
}

// checkReplayRequest rejects requests that cannot be played or would break the event JSON. control already checks the same limits on intake; this is the box's own check.
func checkReplayRequest(req replayRenderRequest) error {
	if !replayIDRe.MatchString(req.ID) || (req.ReplayURL == "") == (len(req.ReplayURLs) == 0) {
		return errors.New("id and either replayUrl or replayUrls are required")
	}
	if len(req.ReplayURLs) > replayMaxChunks {
		return fmt.Errorf("replayUrls has %d chunks; at most %d", len(req.ReplayURLs), replayMaxChunks)
	}
	if len(req.AssetRewrite) > replayMaxRewrites {
		return fmt.Errorf("assetRewrite has %d entries; at most %d", len(req.AssetRewrite), replayMaxRewrites)
	}
	for from, to := range req.AssetRewrite {
		// Replacement text goes straight into the raw event JSON: quotes, backslashes and control characters would break it.
		if from == "" || !plainReplayText(from, replayMaxRewriteLen) || !plainReplayText(to, replayMaxRewriteLen) {
			return fmt.Errorf("assetRewrite %q: keys cannot be empty, and keys and values must be at most %d characters without quotes, backslashes or control characters", from, replayMaxRewriteLen)
		}
	}
	if len(req.BlurSelectors) > replayMaxBlurSelectors {
		return fmt.Errorf("blurSelectors has %d entries; at most %d", len(req.BlurSelectors), replayMaxBlurSelectors)
	}
	for _, selector := range req.BlurSelectors {
		// Selectors reach the player page through /options.json (JSON-encoded), so quotes and backslashes work as in CSS; braces would start another rule and are rejected.
		if strings.TrimSpace(selector) == "" || strings.ContainsAny(selector, "{}") || hasControlChar(selector) || utf8.RuneCountInString(selector) > replayMaxSelectorLen {
			return fmt.Errorf("blurSelectors %q: each must be one CSS selector of at most %d characters, without braces", selector, replayMaxSelectorLen)
		}
	}
	if len(req.Overlays) > replayMaxOverlays {
		return fmt.Errorf("overlays has %d entries; at most %d", len(req.Overlays), replayMaxOverlays)
	}
	for i, o := range req.Overlays {
		if o.FromMs < 0 || o.ToMs <= o.FromMs || strings.TrimSpace(o.Text) == "" || utf8.RuneCountInString(o.Text) > replayMaxOverlayTextLen {
			return fmt.Errorf("overlays[%d]: needs 0 <= fromMs < toMs and a text of 1 to %d characters", i, replayMaxOverlayTextLen)
		}
	}
	if req.MaxDurationSec < 0 {
		return errors.New("maxDurationSec must not be negative")
	}
	return nil
}

// plainReplayText reports whether s is at most limit characters with no quotes, backslashes or control characters.
func plainReplayText(s string, limit int) bool {
	return utf8.RuneCountInString(s) <= limit && !strings.ContainsAny(s, `"\`) && !hasControlChar(s)
}

func hasControlChar(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0
}

func (b *Box) runReplayRender(req replayRenderRequest, dir string) (string, error) {
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	ctx := context.Background()
	var events []byte
	if req.ReplayURL != "" {
		gz := filepath.Join(dir, "replay.json.gz")
		if n, err := GetPresignedFile(ctx, req.ReplayURL, gz); err != nil {
			return "", fmt.Errorf("download replay: %w", err)
		} else if n > replayMaxGzipBytes {
			return "", fmt.Errorf("replay is too large (%d bytes)", n)
		}
		var err error
		if events, err = replayrender.Gunzip(gz, replayMaxEventBytes); err != nil {
			return "", err
		}
	} else {
		chunks, err := downloadReplayChunks(ctx, req.ReplayURLs, dir)
		if err != nil {
			return "", err
		}
		if events, err = joinReplayChunks(chunks); err != nil {
			return "", err
		}
	}
	events = rewriteReplayAssets(events, req.AssetRewrite)
	in := replayrender.Input{Events: events, WorkDir: dir,
		Options: replayrender.Options{SkipInactive: req.SkipInactive, BlurSelectors: req.BlurSelectors, Overlays: req.Overlays}}
	if req.AudioURL != "" {
		audio := filepath.Join(dir, "audio")
		if n, err := GetPresignedFile(ctx, req.AudioURL, audio); err != nil {
			log.Printf("[replay] %s: audio not merged: %v", req.ID, err)
		} else if n <= replayMaxAudioBytes {
			in.Audio = audio
			in.AudioOffset = time.Duration(req.AudioOffsetMs) * time.Millisecond
			if req.StartedAt > 0 {
				if meta, err := replayrender.ReadMeta(events); err == nil {
					in.AudioOffset = time.Duration(req.StartedAt-meta.First) * time.Millisecond
				}
			}
		}
	}
	if req.MaxDurationSec > 0 {
		in.MaxDuration = time.Duration(req.MaxDurationSec) * time.Second
	}
	return replayrender.Render(ctx, in)
}

// downloadReplayChunks downloads and decompresses each chunk (at most replayChunkDownloads at once) and returns them in
// URL order. Together they must fit the single-replay limits: replayMaxGzipBytes compressed, replayMaxEventBytes decompressed.
func downloadReplayChunks(ctx context.Context, urls []string, dir string) ([][]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	chunks := make([][]byte, len(urls))
	var gzTotal, rawTotal atomic.Int64
	var once sync.Once
	var firstErr error
	fail := func(err error) {
		once.Do(func() { firstErr = err; cancel() })
	}
	slots := make(chan struct{}, replayChunkDownloads)
	var wg sync.WaitGroup
	for i, url := range urls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-slots }()
			gz := filepath.Join(dir, fmt.Sprintf("chunk-%04d.json.gz", i))
			defer os.Remove(gz)
			n, err := GetPresignedFile(ctx, url, gz)
			if err != nil {
				fail(fmt.Errorf("download replay chunk %d: %w", i+1, err))
				return
			}
			if gzTotal.Add(n) > replayMaxGzipBytes {
				fail(fmt.Errorf("replay chunks are too large together (over %d bytes compressed)", replayMaxGzipBytes))
				return
			}
			data, err := replayrender.Gunzip(gz, replayMaxEventBytes-rawTotal.Load())
			if err == nil && rawTotal.Add(int64(len(data))) > replayMaxEventBytes {
				err = fmt.Errorf("replay is too large once unzipped (over %d bytes)", replayMaxEventBytes)
			}
			if err != nil {
				fail(fmt.Errorf("replay chunk %d: %w", i+1, err))
				return
			}
			chunks[i] = data
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return chunks, nil
}

// joinReplayChunks joins the chunks (each a JSON array of rrweb events) in order into one array; empty chunks are skipped.
func joinReplayChunks(chunks [][]byte) ([]byte, error) {
	size := 2
	for _, c := range chunks {
		size += len(c) + 1
	}
	out := make([]byte, 0, size)
	out = append(out, '[')
	joined := 0
	for i, c := range chunks {
		c = bytes.TrimSpace(c)
		if len(c) < 2 || c[0] != '[' || c[len(c)-1] != ']' || !json.Valid(c) {
			return nil, fmt.Errorf("replay chunk %d is not a JSON array of rrweb events", i+1)
		}
		inner := bytes.TrimSpace(c[1 : len(c)-1])
		if len(inner) == 0 {
			continue
		}
		if joined > 0 {
			out = append(out, ',')
		}
		out = append(out, inner...)
		joined++
	}
	return append(out, ']'), nil
}

// rewriteReplayAssets replaces URL prefixes only the recording device can reach with ones playback can reach
// (assetRewrite), directly in the raw text after decompressing and before parsing, so url() in CSS that inlineStylesheet
// made absolute is covered too. It makes one pass and never rewrites replaced text; at each position longer prefixes are
// tried first, so http://localhost:47137/ is not taken by http://localhost:.
func rewriteReplayAssets(events []byte, rewrite map[string]string) []byte {
	if len(rewrite) == 0 {
		return events
	}
	from := make([]string, 0, len(rewrite))
	for k := range rewrite {
		from = append(from, k)
	}
	sort.Slice(from, func(i, j int) bool {
		if len(from[i]) != len(from[j]) {
			return len(from[i]) > len(from[j])
		}
		return from[i] < from[j]
	})
	pairs := make([]string, 0, 2*len(from))
	for _, k := range from {
		pairs = append(pairs, k, rewrite[k])
	}
	var out bytes.Buffer
	out.Grow(len(events))
	_, _ = strings.NewReplacer(pairs...).WriteString(&out, string(events))
	return out.Bytes()
}

// videoSeconds measures a video's length with ffprobe; it returns 0 when it cannot (then control reports no length for the replay).
func videoSeconds(path string) float64 {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", path).Output()
	if err != nil {
		return 0
	}
	seconds, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil || seconds < 0 {
		return 0
	}
	return math.Round(seconds*1000) / 1000
}

func (b *Box) handleReplayStatus(w http.ResponseWriter, r *http.Request) {
	job, ok := b.replays.get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, errors.New("no such replay render"))
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (b *Box) handleReplayUpload(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID       string `json:"id"`
		VideoURL string `json:"videoUrl"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	job, ok := b.replays.take(req.ID)
	if !ok {
		writeErr(w, http.StatusNotFound, errors.New("no finished replay render with this id"))
		return
	}
	defer os.RemoveAll(job.dir)
	n, err := PutPresignedFile(r.Context(), req.VideoURL, "video/mp4", job.path)
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Errorf("upload: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"bytes": n})
}
