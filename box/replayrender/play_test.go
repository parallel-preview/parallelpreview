package replayrender_test

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/box/replayrender"
	"github.com/parallel-preview/parallelpreview/box/replayrender/replayrendertest"
)

// Real playback (needs Xvfb, chromium, ffmpeg): run in a box with PSBX_REPLAY_E2E=1.
func needPlayer(t *testing.T) {
	t.Helper()
	if os.Getenv("PSBX_REPLAY_E2E") != "1" {
		t.Skip("runs only with PSBX_REPLAY_E2E=1 (needs Xvfb, chromium, ffmpeg)")
	}
}

// workDir avoids t.TempDir: Chromium's child processes still write config files after it exits, and a failed cleanup at test end counts as a failure.
func workDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "replayrender-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func decode(t *testing.T, path string) image.Image {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// videoFrame extracts the frame at seconds from video.
func videoFrame(t *testing.T, video, seconds string) image.Image {
	t.Helper()
	png := filepath.Join(filepath.Dir(video), "frame-"+seconds+".png")
	if output, err := exec.Command("ffmpeg", "-y", "-loglevel", "error", "-ss", seconds, "-i", video, "-frames:v", "1", png).CombinedOutput(); err != nil {
		t.Fatalf("extract frame at %s s: %v %s", seconds, err, output)
	}
	return decode(t, png)
}

func TestReadMetaComesFromTheRecordedPage(t *testing.T) {
	meta, err := replayrender.ReadMeta(replayrendertest.Sample(t))
	if err != nil {
		t.Fatal(err)
	}
	if meta.Width != 1279 || meta.Height != 799 || meta.Last-meta.First < 4000 {
		t.Fatalf("recorded viewport size or length is wrong: %+v", meta)
	}
}

// Render to video and mux in the audio. PSBX_REPLAY_KEEP=<path> keeps the result for inspection.
func TestRenderEndToEnd(t *testing.T) {
	needPlayer(t)
	dir := workDir(t)
	audio := filepath.Join(dir, "voice.m4a")
	if out, err := exec.Command("ffmpeg", "-y", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=6", "-c:a", "aac", audio).CombinedOutput(); err != nil {
		t.Fatalf("make test audio: %v %s", err, out)
	}
	events := replayrendertest.Sample(t)
	meta, _ := replayrender.ReadMeta(events)
	started := time.Now()
	out, err := replayrender.Render(context.Background(), replayrender.Input{Events: events, Audio: audio, AudioOffset: 70 * time.Millisecond, WorkDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("render took %s", time.Since(started).Round(time.Millisecond))
	if keep := os.Getenv("PSBX_REPLAY_KEEP"); keep != "" {
		if data, err := os.ReadFile(out); err == nil {
			_ = os.WriteFile(keep, data, 0o644)
		}
	}
	probe, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration:stream=codec_type,width,height", "-of", "json", out).Output()
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		Format  struct{ Duration string } `json:"format"`
		Streams []struct {
			CodecType string `json:"codec_type"`
			Width     int    `json:"width"`
			Height    int    `json:"height"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(probe, &info); err != nil {
		t.Fatal(err)
	}
	duration, _ := strconv.ParseFloat(info.Format.Duration, 64)
	want := float64(meta.Last-meta.First) / 1000
	var video, sound bool
	for _, s := range info.Streams {
		if s.CodecType == "video" && s.Width == 1280 && s.Height == 800 {
			video = true
		}
		if s.CodecType == "audio" {
			sound = true
		}
	}
	if !video || !sound || duration < want-0.5 || duration > want+7 {
		t.Fatalf("video %s: duration %.2fs (replay %.2fs) streams=%+v", out, duration, want, info.Streams)
	}
}

// narrowingReplay: a white 1000×600 page, the mouse sweeps left to right (0.5–1.5 s), and at 2 s the viewport becomes 500×600 (a panel opened beside the product).
func narrowingReplay() []byte {
	body := map[string]any{"type": 2, "id": 6, "tagName": "body", "attributes": map[string]any{"style": "margin:0;background:#ffffff"}, "childNodes": []any{}}
	head := map[string]any{"type": 2, "id": 4, "tagName": "head", "attributes": map[string]any{}, "childNodes": []any{}}
	html := map[string]any{"type": 2, "id": 3, "tagName": "html", "attributes": map[string]any{}, "childNodes": []any{head, body}}
	doctype := map[string]any{"type": 1, "id": 2, "name": "html", "publicId": "", "systemId": ""}
	events := []map[string]any{
		{"type": 4, "timestamp": 10000, "data": map[string]any{"href": "https://example.test/", "width": 1000, "height": 600}},
		{"type": 2, "timestamp": 10010, "data": map[string]any{"node": map[string]any{"type": 0, "id": 1, "childNodes": []any{doctype, html}}, "initialOffset": map[string]any{"left": 0, "top": 0}}},
	}
	for i := 0; i <= 20; i++ {
		events = append(events, map[string]any{"type": 3, "timestamp": 10500 + i*50,
			"data": map[string]any{"source": 1, "positions": []any{map[string]any{"x": 100 + i*40, "y": 300, "id": 6, "timeOffset": 0}}}})
	}
	events = append(events,
		map[string]any{"type": 3, "timestamp": 12000, "data": map[string]any{"source": 4, "width": 500, "height": 600}},
		map[string]any{"type": 3, "timestamp": 13000, "data": map[string]any{"source": 1, "positions": []any{map[string]any{"x": 250, "y": 300, "id": 6, "timeOffset": 0}}}})
	raw, _ := json.Marshal(events)
	return raw
}

// The rendered video shows no red trail where the mouse moved (it would look like a laser-pointer stroke); after the viewport narrows, the page at that size sits centered in the video on a dark gray background, not white.
func TestRenderFollowsTheViewport(t *testing.T) {
	needPlayer(t)
	out, err := replayrender.Render(context.Background(), replayrender.Input{Events: narrowingReplay(), WorkDir: workDir(t)})
	if err != nil {
		t.Fatal(err)
	}
	luma := func(img image.Image, x, y int) uint32 {
		r, g, b, _ := img.At(x, y).RGBA()
		return (r + g + b) / 3 >> 8
	}
	moving := videoFrame(t, out, "1.2")
	if got := moving.Bounds(); got.Dx() != 1000 || got.Dy() != 600 {
		t.Fatalf("the video must be the largest viewport, 1000×600: %v", got)
	}
	for x := 0; x < 1000; x += 4 {
		for y := 280; y < 320; y += 2 {
			if r, g, b, _ := moving.At(x, y).RGBA(); r>>8 > 180 && g>>8 < 120 && b>>8 < 120 {
				t.Fatalf("no red trail where the mouse moved: (%d,%d)", x, y)
			}
		}
	}
	narrow := videoFrame(t, out, "2.6")
	if luma(narrow, 500, 300) < 200 || luma(narrow, 260, 300) < 200 || luma(narrow, 740, 300) < 200 {
		t.Fatal("after narrowing, the 500-wide page must be centered")
	}
	if luma(narrow, 100, 300) > 60 || luma(narrow, 900, 300) > 60 {
		t.Fatal("both sides of the page must be dark gray, not white")
	}
}

// anchorReplay: a 600×400 page with a scroller of 40 rows, each 50px tall, row k colored green k*6. At 1 s it scrolls
// to 500 (on the recording machine), then records an anchor: row 20 is 100px below the scroller's top. When fonts here
// differ from the recording, scrollTop 500 lands on other content; playback must follow the anchor and scroll to 900.
func anchorReplay() []byte {
	rows := make([]any, 0, 40)
	for k := 0; k < 40; k++ {
		rows = append(rows, map[string]any{"type": 2, "id": 100 + k, "tagName": "div", "childNodes": []any{},
			"attributes": map[string]any{"style": fmt.Sprintf("height:50px;background:rgb(0,%d,0)", k*6)}})
	}
	scroller := map[string]any{"type": 2, "id": 10, "tagName": "div", "childNodes": rows, "attributes": map[string]any{"style": "position:absolute;left:0;top:0;width:600px;height:400px;overflow:auto"}}
	body := map[string]any{"type": 2, "id": 7, "tagName": "body", "attributes": map[string]any{"style": "margin:0"}, "childNodes": []any{scroller}}
	head := map[string]any{"type": 2, "id": 4, "tagName": "head", "attributes": map[string]any{}, "childNodes": []any{}}
	html := map[string]any{"type": 2, "id": 3, "tagName": "html", "attributes": map[string]any{}, "childNodes": []any{head, body}}
	doctype := map[string]any{"type": 1, "id": 2, "name": "html", "publicId": "", "systemId": ""}
	events := []map[string]any{
		{"type": 4, "timestamp": 10000, "data": map[string]any{"href": "https://example.test/", "width": 600, "height": 400}},
		{"type": 2, "timestamp": 10010, "data": map[string]any{"node": map[string]any{"type": 0, "id": 1, "childNodes": []any{doctype, html}}, "initialOffset": map[string]any{"left": 0, "top": 0}}},
		{"type": 3, "timestamp": 11000, "data": map[string]any{"source": 3, "id": 10, "x": 0, "y": 500}},
		{"type": 5, "timestamp": 11001, "data": map[string]any{"tag": "psbx-scroll-anchor", "payload": map[string]any{"id": 10, "anchor": 120, "offset": 100}}},
		{"type": 3, "timestamp": 12500, "data": map[string]any{"source": 1, "positions": []any{map[string]any{"x": 10, "y": 10, "id": 7, "timeOffset": 0}}}},
	}
	raw, _ := json.Marshal(events)
	return raw
}

// rowAt returns the row at frame (x, y) (green / 6).
func rowAt(img image.Image, x, y int) int {
	_, g, _, _ := img.At(x, y).RGBA()
	return int((float64(g>>8) + 3) / 6)
}

// After the anchor, the scroll position follows it: row 20 is 100px from the top, not row 12 as with scrollTop 500.
func TestRenderFollowsScrollAnchors(t *testing.T) {
	needPlayer(t)
	out, err := replayrender.Render(context.Background(), replayrender.Input{Events: anchorReplay(), WorkDir: workDir(t)})
	if err != nil {
		t.Fatal(err)
	}
	// A 600×400 phone width is scaled 2x: CSS y 120 is video y 240
	if got := rowAt(videoFrame(t, out, "1.8"), 600, 240); got != 20 {
		t.Fatalf("120px from the top must be row 20, rendered row %d", got)
	}
}

// panelReplay: a 600×400 page; at 1 s a red panel slides up from the bottom (a 0.25 s entrance animation, the usual
// mobile bottom sheet), and at 2.5 s the viewport becomes 300×400.
func panelReplay() []byte {
	css := `body{margin:0;background:#ffffff}.panel{position:fixed;left:0;bottom:0;width:100%;height:160px;background:#ff0000;` +
		`animation:slide-up .25s ease}@keyframes slide-up{from{transform:translateY(100%);opacity:0}to{transform:translateY(0);opacity:1}}`
	node := func(id int, tag string, attrs map[string]any, children ...any) map[string]any {
		return map[string]any{"type": 2, "id": id, "tagName": tag, "attributes": attrs, "childNodes": append([]any{}, children...)}
	}
	style := node(5, "style", map[string]any{}, map[string]any{"type": 3, "id": 6, "textContent": css, "isStyle": true})
	doctype := map[string]any{"type": 1, "id": 2, "name": "html", "publicId": "", "systemId": ""}
	doc := map[string]any{"type": 0, "id": 1, "childNodes": []any{doctype, node(3, "html", map[string]any{}, node(4, "head", map[string]any{}, style), node(7, "body", map[string]any{}))}}
	mutation := map[string]any{"source": 0, "texts": []any{}, "attributes": []any{}, "removes": []any{},
		"adds": []any{map[string]any{"parentId": 7, "nextId": nil, "node": node(8, "div", map[string]any{"class": "panel"})}}}
	events := []map[string]any{
		{"type": 4, "timestamp": 10000, "data": map[string]any{"href": "https://example.test/", "width": 600, "height": 400}},
		{"type": 2, "timestamp": 10010, "data": map[string]any{"node": doc, "initialOffset": map[string]any{"left": 0, "top": 0}}},
		{"type": 3, "timestamp": 11000, "data": mutation},
		{"type": 3, "timestamp": 12500, "data": map[string]any{"source": 4, "width": 300, "height": 400}},
		{"type": 3, "timestamp": 13000, "data": map[string]any{"source": 1, "positions": []any{map[string]any{"x": 10, "y": 10, "id": 7, "timeOffset": 0}}}},
	}
	raw, _ := json.Marshal(events)
	return raw
}

// frames seeks to each time in at and returns the frame captured there.
func frames(t *testing.T, events []byte, at []int64) map[int]image.Image {
	t.Helper()
	got := map[int]image.Image{}
	err := replayrender.Frames(context.Background(), replayrender.Input{Events: events, WorkDir: workDir(t)}, at, func(i int, path string) error {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		got[i], err = jpeg.Decode(f)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(at) {
		t.Fatalf("want %d frames, got %d", len(at), len(got))
	}
	return got
}

// A frame after the panel slid up shows it at the bottom (rrweb seeking freezes animations on their first frame, which would leave the panel off screen); frames after the viewport narrows have that viewport's size.
func TestFramesShowWhatWasOnScreen(t *testing.T) {
	needPlayer(t)
	shots := frames(t, panelReplay(), []int64{1500, 2800})
	red := func(img image.Image, x, y int) bool {
		r, g, b, _ := img.At(x, y).RGBA()
		return r>>8 > 200 && g>>8 < 80 && b>>8 < 80
	}
	// A 600×400 phone width captured at 2x
	if got := shots[0].Bounds(); got.Dx() != 1200 || got.Dy() != 800 {
		t.Fatalf("the first frame must be 600×400 at 2x: %v", got)
	}
	if !red(shots[0], 600, 760) || red(shots[0], 600, 300) {
		t.Fatal("after sliding up the panel must be at the bottom with the page above it")
	}
	if got := shots[1].Bounds(); got.Dx() != 600 || got.Dy() != 800 {
		t.Fatalf("frames after the viewport becomes 300×400 must have that size: %v", got)
	}
	if !red(shots[1], 300, 760) {
		t.Fatal("after narrowing the panel must still be at the bottom")
	}
}

// Captured frames follow the scroll anchor: row 20 is 100px from the top, not row 12 as with scrollTop 500.
func TestFramesFollowScrollAnchors(t *testing.T) {
	needPlayer(t)
	// A 600×400 phone width captured at 2x: CSS y 120 is frame y 240
	if got := rowAt(frames(t, anchorReplay(), []int64{1800})[0], 600, 240); got != 20 {
		t.Fatalf("120px from the top must be row 20, captured row %d", got)
	}
}
