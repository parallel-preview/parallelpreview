package box

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/box/replayrender"
)

// replay_api_test.go — options the public API (control's /v1/replay-renders, feature replay-render-api) passes
// to boxd: joining chunks in order, asset URL rewriting, blurring, text overlays, skipping inactivity.

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestReplayChunksJoinInOrder(t *testing.T) {
	joined, err := joinReplayChunks([][]byte{
		[]byte(`[{"type":4,"timestamp":1},{"type":2,"timestamp":2}]`),
		[]byte(" [ ] \n"),
		[]byte("\n[ {\"type\":3,\"timestamp\":3} ]\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(joined) != `[{"type":4,"timestamp":1},{"type":2,"timestamp":2},{"type":3,"timestamp":3}]` || !json.Valid(joined) {
		t.Fatalf("chunks should join into one array in order, skipping empty ones: %s", joined)
	}
	if _, err := joinReplayChunks([][]byte{[]byte(`[{"type":4}]`), []byte(`{"type":3}`)}); err == nil || !strings.Contains(err.Error(), "chunk 2") {
		t.Fatalf("a chunk that is not an array should be identified by index: %v", err)
	}
	if _, err := joinReplayChunks([][]byte{[]byte(`[{"type":4},`)}); err == nil {
		t.Fatal("a truncated chunk should return an error")
	}
	if got, _ := joinReplayChunks(nil); string(got) != "[]" {
		t.Fatalf("no chunks should give an empty array: %s", got)
	}
}

// Prefixes are rewritten to playable URLs: longer prefixes match first, rewritten text is not rewritten again, CSS url() is
// rewritten too, and the result is still valid JSON.
func TestReplayAssetRewrite(t *testing.T) {
	events := []byte(`[{"src":"capacitor://localhost/assets/a.png"},{"href":"https://localhost/b.css"},` +
		`{"css":"body{background:url(\"http://localhost:47137/c.png\")}"},{"src":"http://localhost/d.png"},{"src":"https://cdn.example/e.png"}]`)
	got := rewriteReplayAssets(events, map[string]string{
		"capacitor://localhost/":  "https://assets.example/app/",
		"https://localhost/":      "https://assets.example/app/",
		"http://localhost:47137/": "https://assets.example/app/",
		"http://localhost/":       "https://assets.example/http/",
		// rewritten text must not be rewritten a second time
		"https://assets.example/": "https://wrong.example/",
	})
	want := `[{"src":"https://assets.example/app/assets/a.png"},{"href":"https://assets.example/app/b.css"},` +
		`{"css":"body{background:url(\"https://assets.example/app/c.png\")}"},{"src":"https://assets.example/http/d.png"},{"src":"https://cdn.example/e.png"}]`
	if string(got) != want || !json.Valid(got) {
		t.Fatalf("rewrite:\n got %s\nwant %s", got, want)
	}
	if string(rewriteReplayAssets(events, nil)) != string(events) {
		t.Fatal("without assetRewrite the events should be unchanged")
	}
}

func TestReplayRequestChecks(t *testing.T) {
	ok := replayRenderRequest{ID: "api-aaaaaaaa", ReplayURLs: []string{"https://s3.example/0.json.gz", "https://s3.example/1.json.gz"},
		AssetRewrite:  map[string]string{"capacitor://localhost/": "https://assets.example/", "http://localhost:47137/": "https://assets.example/"},
		BlurSelectors: []string{"input", "textarea", "[contenteditable]", `[data-name="x\"y"]`},
		Overlays:      []replayrender.Overlay{{FromMs: 12000, ToMs: 18000, Text: "此時在系統視窗：Apple 登入（結果：成功）"}}, SkipInactive: true, MaxDurationSec: 3600}
	if err := checkReplayRequest(ok); err != nil {
		t.Fatalf("public API request: %v", err)
	}
	if err := checkReplayRequest(replayRenderRequest{ID: "m12-rec-1", ReplayURL: "https://s3.example/r.json.gz"}); err != nil {
		t.Fatalf("the review report path should still work: %v", err)
	}
	bad := func(name string, change func(r *replayRenderRequest), want string) {
		t.Helper()
		r := ok
		r.AssetRewrite = map[string]string{"capacitor://localhost/": "https://assets.example/"}
		r.Overlays = append([]replayrender.Overlay(nil), ok.Overlays...)
		change(&r)
		if err := checkReplayRequest(r); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: want an error containing %q, got %v", name, want, err)
		}
	}
	bad("both URL kinds given", func(r *replayRenderRequest) { r.ReplayURL = "https://s3.example/r.json.gz" }, "either replayUrl or replayUrls")
	bad("neither given", func(r *replayRenderRequest) { r.ReplayURLs = nil }, "either replayUrl or replayUrls")
	bad("invalid id", func(r *replayRenderRequest) { r.ID = "a/b" }, "either replayUrl or replayUrls")
	bad("too many chunks", func(r *replayRenderRequest) { r.ReplayURLs = make([]string, replayMaxChunks+1) }, "at most 1000")
	bad("rewrite value has a quote", func(r *replayRenderRequest) { r.AssetRewrite["https://localhost/"] = `https://x/"` }, "assetRewrite")
	bad("empty rewrite prefix", func(r *replayRenderRequest) { r.AssetRewrite[""] = "https://x/" }, "assetRewrite")
	bad("selector with a brace", func(r *replayRenderRequest) { r.BlurSelectors = []string{"a} body {display:none"} }, "blurSelectors")
	bad("empty selector", func(r *replayRenderRequest) { r.BlurSelectors = []string{" "} }, "blurSelectors")
	bad("overlay time reversed", func(r *replayRenderRequest) { r.Overlays[0].ToMs = r.Overlays[0].FromMs }, "overlays[0]")
	bad("overlay without text", func(r *replayRenderRequest) { r.Overlays[0].Text = "  " }, "overlays[0]")
	bad("overlay starts negative", func(r *replayRenderRequest) { r.Overlays[0].FromMs = -1 }, "overlays[0]")
	bad("negative maxDurationSec", func(r *replayRenderRequest) { r.MaxDurationSec = -1 }, "maxDurationSec")
}

// Chunks download concurrently and come back in URL order; if one fails, the whole download fails and names the chunk index.
func TestReplayChunksDownloadInOrder(t *testing.T) {
	chunks := map[string][]byte{
		"/0.json.gz": gzipBytes(t, []byte(`[{"type":4,"timestamp":1}]`)),
		"/1.json.gz": gzipBytes(t, []byte(`[{"type":2,"timestamp":2}]`)),
		"/2.json.gz": gzipBytes(t, []byte(`[{"type":3,"timestamp":3}]`)),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// the first chunk answers later, to show order doesn't follow completion
		if r.URL.Path == "/0.json.gz" {
			time.Sleep(150 * time.Millisecond)
		}
		data, ok := chunks[r.URL.Path]
		if !ok {
			http.Error(w, "NoSuchKey", http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	dir := t.TempDir()
	got, err := downloadReplayChunks(context.Background(), []string{srv.URL + "/0.json.gz", srv.URL + "/1.json.gz", srv.URL + "/2.json.gz"}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || string(got[0]) != `[{"type":4,"timestamp":1}]` || string(got[2]) != `[{"type":3,"timestamp":3}]` {
		t.Fatalf("order: %q", got)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("decompressed gzip files should be deleted: %v", left)
	}
	_, err = downloadReplayChunks(context.Background(), []string{srv.URL + "/0.json.gz", srv.URL + "/missing.json.gz"}, dir)
	if err == nil || !strings.Contains(err.Error(), "chunk 2") || !strings.Contains(err.Error(), "404") {
		t.Fatalf("a failed download should name the chunk index and the cause: %v", err)
	}
	chunks["/bad.json.gz"] = []byte("not gzip")
	if _, err = downloadReplayChunks(context.Background(), []string{srv.URL + "/bad.json.gz"}, dir); err == nil || !strings.Contains(err.Error(), "chunk 1") {
		t.Fatalf("non-gzip data should return an error: %v", err)
	}
}

func TestReplayAPIEndpointChecksItsInput(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	api.json(http.MethodPost, "/replay/render", testBoxToken, map[string]any{"id": "api-aaaaaaaa", "replayUrl": "https://s3.example/r.json.gz",
		"replayUrls": []string{"https://s3.example/0.json.gz"}}, http.StatusBadRequest)
	api.json(http.MethodPost, "/replay/render", testBoxToken, map[string]any{"id": "api-aaaaaaaa", "replayUrls": []string{"https://s3.example/0.json.gz"},
		"overlays": []map[string]any{{"fromMs": 5, "toMs": 1, "text": "x"}}}, http.StatusBadRequest)
	env.box.Shutdown("end")
}

// ---- Real rendering to video (needs Xvfb, chromium, ffmpeg): run in a box with PSBX_REPLAY_E2E=1 ----

// syntheticReplay is a hand-made phone-size (400x700) replay in four chunks (the third is empty):
//   - an image at the top left with URL capacitor://localhost/assets/logo.png (loads only via assetRewrite)
//   - two inputs with the same font size; .secret must be blurred, .plain must not
//   - activity at 0.5-1.5 seconds, then 40 seconds without activity (the on-screen text changes once), then activity again at 42-44 seconds
func syntheticReplay(t *testing.T, t0 int64) [][]byte {
	t.Helper()
	el := func(id int, tag string, attrs map[string]any, children ...map[string]any) map[string]any {
		if children == nil {
			children = []map[string]any{}
		}
		return map[string]any{"type": 2, "tagName": tag, "attributes": attrs, "childNodes": children, "id": id}
	}
	text := func(id int, s string) map[string]any { return map[string]any{"type": 3, "textContent": s, "id": id} }
	field := "position:absolute;left:20px;width:300px;height:60px;font-size:40px;border:0;padding:0;margin:0;color:#000;background:#fff;outline:none"
	doc := map[string]any{"type": 0, "id": 1, "childNodes": []map[string]any{
		{"type": 1, "name": "html", "publicId": "", "systemId": "", "id": 2},
		el(3, "html", map[string]any{},
			el(4, "head", map[string]any{}, el(5, "style", map[string]any{}, text(6, "body{margin:0;background:#fff;font-family:sans-serif}"))),
			el(7, "body", map[string]any{},
				el(8, "img", map[string]any{"src": "capacitor://localhost/assets/logo.png", "style": "position:absolute;left:20px;top:20px;width:40px;height:40px"}),
				el(9, "input", map[string]any{"type": "text", "class": "secret", "value": "SECRET 1234", "style": field + ";top:100px"}),
				el(10, "input", map[string]any{"type": "text", "class": "plain", "value": "PLAIN 1234", "style": field + ";top:200px"}),
				el(11, "div", map[string]any{"id": "status", "style": "position:absolute;left:20px;top:300px;font-size:30px"}, text(12, "step 1")),
			)),
	}}
	mutation := func(at int64, value string) map[string]any {
		return map[string]any{"type": 3, "timestamp": t0 + at, "data": map[string]any{"source": 0, "texts": []map[string]any{{"id": 12, "value": value}},
			"attributes": []any{}, "removes": []any{}, "adds": []any{}}}
	}
	move := func(at int64, x, y int) map[string]any {
		return map[string]any{"type": 3, "timestamp": t0 + at, "data": map[string]any{"source": 1, "positions": []map[string]any{{"x": x, "y": y, "id": 7, "timeOffset": 0}}}}
	}
	input := func(at int64, id int, value string) map[string]any {
		return map[string]any{"type": 3, "timestamp": t0 + at, "data": map[string]any{"source": 5, "text": value, "isChecked": false, "id": id}}
	}
	parts := [][]map[string]any{
		{
			{"type": 4, "timestamp": t0, "data": map[string]any{"href": "capacitor://localhost/onboarding", "width": 400, "height": 700}},
			{"type": 2, "timestamp": t0 + 10, "data": map[string]any{"node": doc, "initialOffset": map[string]any{"left": 0, "top": 0}}},
			// mouse moves and clicks stay at the bottom right, away from the inputs and overlay (the cursor is recorded)
			move(500, 350, 450),
			input(1000, 10, "PLAIN 5678"),
			input(1200, 9, "SECRET 5678"),
			{"type": 3, "timestamp": t0 + 1500, "data": map[string]any{"source": 2, "type": 2, "id": 7, "x": 350, "y": 450}},
		},
		{mutation(2000, "step 2"), mutation(20000, "waiting")},
		{},
		{move(42000, 360, 460), input(43000, 10, "PLAIN 9999"), mutation(44000, "step 3")},
	}
	out := make([][]byte, len(parts))
	for i, p := range parts {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if len(p) == 0 {
			raw = []byte("[]")
		}
		out[i] = gzipBytes(t, raw)
	}
	return out
}

// renderThroughBoxd drives this boxd the way control does: POST /replay/render, poll GET /replay/render/{id}, POST /replay/upload.
func renderThroughBoxd(t *testing.T, api *apiClient, req replayRenderRequest, putURL string, limit time.Duration) replayJob {
	t.Helper()
	api.json(http.MethodPost, "/replay/render", testBoxToken, req, http.StatusAccepted)
	deadline := time.Now().Add(limit)
	var job replayJob
	for {
		raw, _ := json.Marshal(api.json(http.MethodGet, "/replay/render/"+req.ID, testBoxToken, nil, http.StatusOK))
		job = replayJob{}
		_ = json.Unmarshal(raw, &job)
		if job.State != "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("render not done after %s", limit)
		}
		time.Sleep(time.Second)
	}
	if job.State != "done" {
		t.Fatalf("render failed: %+v", job)
	}
	api.json(http.MethodPost, "/replay/upload", testBoxToken, map[string]string{"id": req.ID, "videoUrl": putURL}, http.StatusOK)
	return job
}

// frameRGB uses ffmpeg to extract the frame at second at (rgb24).
func frameRGB(t *testing.T, video string, at float64, w, h int) []byte {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-v", "error", "-ss", strconv.FormatFloat(at, 'f', 2, 64), "-i", video, "-frames:v", "1",
		"-f", "rawvideo", "-pix_fmt", "rgb24", "-").Output()
	if err != nil || len(out) != w*h*3 {
		t.Fatalf("extract frame at %.2fs: %v (%d bytes)", at, err, len(out))
	}
	return out
}

// regionStats returns a region's (canvas pixels) mean brightness and mean horizontal change (larger for sharper text).
func regionStats(frame []byte, w, x0, y0, x1, y1 int) (mean, sharp float64) {
	var sum, diff float64
	var n, m int
	gray := func(x, y int) float64 {
		i := (y*w + x) * 3
		return 0.299*float64(frame[i]) + 0.587*float64(frame[i+1]) + 0.114*float64(frame[i+2])
	}
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			g := gray(x, y)
			sum += g
			n++
			if x > x0 {
				d := g - gray(x-1, y)
				if d < 0 {
					d = -d
				}
				diff += d
				m++
			}
		}
	}
	return sum / float64(n), diff / float64(m)
}

func probeVideo(t *testing.T, path string) (seconds float64, width, height int) {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration:stream=codec_type,width,height", "-of", "json", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	var info struct {
		Format  struct{ Duration string } `json:"format"`
		Streams []struct {
			CodecType string `json:"codec_type"`
			Width     int    `json:"width"`
			Height    int    `json:"height"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		t.Fatal(err)
	}
	seconds, _ = strconv.ParseFloat(info.Format.Duration, 64)
	for _, s := range info.Streams {
		if s.CodecType == "video" {
			width, height = s.Width, s.Height
		}
	}
	return seconds, width, height
}

// The full public API path: four replay chunks (one URL each) -> rewrite asset URLs -> blur .secret -> two text
// overlays (the second within the skipped inactive span) -> skip inactivity -> PUT to the upload URL
// (Content-Type: video/mp4). Local httptest servers stand in for presigned URLs.
func TestRenderReplayAPIEndToEnd(t *testing.T) {
	if os.Getenv("PSBX_REPLAY_E2E") != "1" {
		t.Skip("runs only with PSBX_REPLAY_E2E=1 (needs Xvfb, chromium, ffmpeg)")
	}
	t0 := time.Now().Add(-time.Hour).UnixMilli()
	chunks := syntheticReplay(t, t0)
	var mu sync.Mutex
	var assetHits []string
	var putType string
	var putBody []byte
	logo := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			logo.Set(x, y, color.RGBA{R: 230, A: 255})
		}
	}
	var logoPNG bytes.Buffer
	if err := png.Encode(&logoPNG, logo); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/chunks/"):
			i, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/chunks/"), ".json.gz"))
			if err != nil || i < 0 || i >= len(chunks) {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(chunks[i])
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/app/"):
			mu.Lock()
			assetHits = append(assetHits, r.URL.Path)
			mu.Unlock()
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(logoPNG.Bytes())
		case r.Method == http.MethodPut && r.URL.Path == "/put/out.mp4":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			putType, putBody = r.Header.Get("Content-Type"), body
			mu.Unlock()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	defer env.box.Shutdown("end")
	req := replayRenderRequest{ID: "api-e2e-" + strconv.FormatInt(time.Now().Unix(), 36), SkipInactive: true, MaxDurationSec: 300,
		AssetRewrite:  map[string]string{"capacitor://localhost/": srv.URL + "/app/"},
		BlurSelectors: []string{".secret"},
		Overlays: []replayrender.Overlay{
			{FromMs: 500, ToMs: 1400, Text: "OVERLAY ONE"},
			// Falls within the 40 inactive, fast-forwarded seconds: shown by replay time, not video time.
			{FromMs: 10000, ToMs: 30000, Text: "此時在系統視窗：Apple 登入（結果：成功）"},
		}}
	for i := range chunks {
		req.ReplayURLs = append(req.ReplayURLs, fmt.Sprintf("%s/chunks/%d.json.gz", srv.URL, i))
	}
	started := time.Now()
	job := renderThroughBoxd(t, api, req, srv.URL+"/put/out.mp4", 5*time.Minute)
	t.Logf("render took %s, output %d bytes, %.2f s", time.Since(started).Round(time.Millisecond), job.Bytes, job.DurationSec)

	mu.Lock()
	gotType, gotBody, hits := putType, putBody, append([]string(nil), assetHits...)
	mu.Unlock()
	if gotType != "video/mp4" || int64(len(gotBody)) != job.Bytes || job.Bytes == 0 {
		t.Fatalf("the whole output should be PUT as video/mp4: %q %d bytes (job %d)", gotType, len(gotBody), job.Bytes)
	}
	if len(hits) == 0 || hits[0] != "/app/assets/logo.png" {
		t.Fatalf("capacitor://localhost/ should be rewritten to a playable URL: %v", hits)
	}
	video := t.TempDir() + "/out.mp4"
	if err := os.WriteFile(video, gotBody, 0o644); err != nil {
		t.Fatal(err)
	}
	if keep := os.Getenv("PSBX_REPLAY_KEEP"); keep != "" {
		_ = os.WriteFile(keep, gotBody, 0o644)
	}
	seconds, w, h := probeVideo(t, video)
	// the replay is 44 seconds; with inactivity skipped, the 40 idle seconds shrink to a few
	if w != 800 || h != 1400 || seconds < 5 || seconds > 25 || job.DurationSec < seconds-0.1 || job.DurationSec > seconds+0.1 {
		t.Fatalf("output %dx%d, %.2f s (job reports %.2f s)", w, h, seconds, job.DurationSec)
	}

	// The canvas is 2x: CSS (x, y) is at (2x, 2y) in the video.
	early := frameRGB(t, video, 1.0, w, h)
	if i := (80*w + 80) * 3; early[i] < 180 || early[i+1] > 80 || early[i+2] > 80 {
		t.Fatalf("the rewritten image should load (red at top left): rgb(%d,%d,%d)", early[i], early[i+1], early[i+2])
	}
	_, secretSharp := regionStats(early, w, 40, 200, 640, 320)
	_, plainSharp := regionStats(early, w, 40, 400, 640, 520)
	if !(secretSharp < plainSharp*0.5) {
		t.Fatalf(".secret should be blurred: sharpness secret %.2f, plain %.2f", secretSharp, plainSharp)
	}
	overlayAt := func(frame []byte) float64 {
		mean, _ := regionStats(frame, w, 300, 1270, 500, 1320)
		return mean
	}
	skipped := frameRGB(t, video, 3.8, w, h) // about 20s into the replay, while fast-forwarding
	late := frameRGB(t, video, seconds-0.6, w, h)
	if overlayAt(early) > 170 || overlayAt(skipped) > 170 || overlayAt(late) < 230 {
		t.Fatalf("overlays should follow replay time: 1.0s %.0f, 3.8s %.0f, end %.0f (dark means text present)", overlayAt(early), overlayAt(skipped), overlayAt(late))
	}
	// The long overlay is centered in the video and stays in bounds (Chromium's minimum window width is 500, wider than this
	// 400-wide replay, so laying it out by the window would push it right and clip it).
	first, last := -1, -1
	for x := 0; x < w; x++ {
		i := (1296*w + x) * 3
		if 0.299*float64(skipped[i])+0.587*float64(skipped[i+1])+0.114*float64(skipped[i+2]) < 128 {
			if first < 0 {
				first = x
			}
			last = x
		}
	}
	if first <= 0 || last >= w-1 || (first+last)/2 < w/2-20 || (first+last)/2 > w/2+20 {
		t.Fatalf("the overlay should be centered: x %d-%d (width %d)", first, last, w)
	}
}

// PSBX_REPLAY_E2E_REQUEST=<file>: takes a public API request body (replayUrls, assetRewrite, blurSelectors, overlays,
// skipInactive, maxDurationSec, putUrl; the URLs are real presigned URLs), drives this boxd the way control does, and
// PUTs the result to putUrl. Used to verify against real S3 from inside a box.
func TestRenderReplayAPIRequestFile(t *testing.T) {
	path := os.Getenv("PSBX_REPLAY_E2E_REQUEST")
	if path == "" {
		t.Skip("runs only with PSBX_REPLAY_E2E_REQUEST=<public API request body>")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		replayRenderRequest
		PutURL string `json:"putUrl"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	req := body.replayRenderRequest
	req.ID = "api-file-" + strconv.FormatInt(time.Now().Unix(), 36)
	if err := checkReplayRequest(req); err != nil {
		t.Fatal(err)
	}
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	defer env.box.Shutdown("end")
	started := time.Now()
	job := renderThroughBoxd(t, api, req, body.PutURL, 30*time.Minute)
	t.Logf("rendered and uploaded in %s, output %d bytes, %.2f s", time.Since(started).Round(time.Millisecond), job.Bytes, job.DurationSec)
}
