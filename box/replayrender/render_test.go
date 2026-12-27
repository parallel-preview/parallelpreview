package replayrender

import (
	"bytes"
	"image"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestReadMetaNeedsAPageSize(t *testing.T) {
	if _, err := ReadMeta([]byte(`[{"type":3,"timestamp":1}]`)); err == nil {
		t.Fatal("no meta event (window size unknown) must be an error")
	}
	if _, err := ReadMeta([]byte(`{"not":"a list"}`)); err == nil {
		t.Fatal("anything but an rrweb event array must be an error")
	}
}

// The window was resized during the recording (a panel opened beside the product, the window narrowed and widened):
// the virtual display is sized to the largest.
func TestReadMetaTakesTheLargestViewport(t *testing.T) {
	events := `[{"type":4,"timestamp":1000,"data":{"href":"https://x/","width":1512,"height":705}},
		{"type":3,"timestamp":2000,"data":{"source":4,"width":500,"height":705}},
		{"type":3,"timestamp":2500,"data":{"source":3,"id":5,"x":0,"y":900}},
		{"type":3,"timestamp":3000,"data":{"source":4,"width":1600,"height":640}}]`
	meta, err := ReadMeta([]byte(events))
	if err != nil {
		t.Fatal(err)
	}
	if meta.Width != 1600 || meta.Height != 705 || meta.First != 1000 || meta.Last != 3000 {
		t.Fatalf("must use the largest window during the recording: %+v", meta)
	}
}

// Phone widths are doubled to stay legible; ffmpeg needs even sides; anything too wide is scaled to 2560.
func TestCanvasIsEvenAndReadable(t *testing.T) {
	for _, tc := range []struct{ w, h, wantW, wantH, wantScale int }{
		{390, 844, 780, 1688, 2},
		{1279, 799, 1280, 800, 1},
		{3840, 2160, 2560, 1440, 1},
	} {
		w, h, s := canvas(tc.w, tc.h)
		if w != tc.wantW || h != tc.wantH || s != tc.wantScale {
			t.Fatalf("%dx%d → %dx%d@%d, want %dx%d@%d", tc.w, tc.h, w, h, s, tc.wantW, tc.wantH, tc.wantScale)
		}
	}
}

// Audio that started late is shifted later, audio that started early has its head cut; without audio no sound is added.
func TestAudioIsAlignedToTheReplay(t *testing.T) {
	if got := strings.Join(audioArgs("a.mp4", 71*time.Millisecond), " "); got != "-itsoffset 0.071 -i a.mp4" {
		t.Fatalf("started late: %s", got)
	}
	if got := strings.Join(audioArgs("a.mp4", -1500*time.Millisecond), " "); got != "-ss 1.500 -i a.mp4" {
		t.Fatalf("started early: %s", got)
	}
	if audioArgs("", time.Second) != nil {
		t.Fatal("no audio, no arguments")
	}
	final := strings.Join(finalArgs("raw.mp4", "", 0, 2*time.Second, "out.mp4"), " ")
	if !strings.Contains(final, "-ss 2.000 -i raw.mp4") || strings.Contains(final, "-c:a") || !strings.Contains(final, "+faststart") {
		t.Fatalf("final step without audio: %s", final)
	}
	final = strings.Join(finalArgs("raw.mp4", "a.mp4", 0, 0, "out.mp4"), " ")
	if !strings.Contains(final, "-map 1:a:0? -c:a aac") {
		t.Fatalf("audio must be mixed in: %s", final)
	}
}

// Renders running at the same time each get their own X display, returned when done.
func TestDisplaysAreNotShared(t *testing.T) {
	a, err := reserveDisplay()
	if err != nil {
		t.Skip(err)
	}
	b, err := reserveDisplay()
	if err != nil {
		releaseDisplay(a)
		t.Skip(err)
	}
	if a == b {
		t.Fatalf("two renders got the same display :%d", a)
	}
	releaseDisplay(a)
	c, err := reserveDisplay()
	if err != nil || c != a {
		t.Fatalf("a released display must be reusable: got %d %v, want %d", c, err, a)
	}
	releaseDisplay(b)
	releaseDisplay(c)
}

// An Xvfb killed with SIGKILL leaves its lock file and socket: when the process in the lock file is gone they are
// removed and the number reused; live ones are left alone.
func TestReserveDisplayReclaimsStaleLocks(t *testing.T) {
	dir := t.TempDir()
	old := xTmpDir
	xTmpDir = dir
	defer func() { xTmpDir = old }()
	if err := os.MkdirAll(filepath.Join(dir, ".X11-unix"), 0o755); err != nil {
		t.Fatal(err)
	}
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Skip(err)
	}
	lock := func(n, pid int) {
		if err := os.WriteFile(displayLockPath(n), []byte(strconv.Itoa(pid)+"\n"), 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(displaySocketPath(n), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lock(90, gone.Process.Pid)
	lock(91, os.Getpid())
	a, err := reserveDisplay()
	if err != nil || a != 90 {
		t.Fatalf("a number with a stale lock file must be reusable: got %d %v", a, err)
	}
	if _, err := os.Stat(displaySocketPath(90)); !os.IsNotExist(err) {
		t.Fatalf("the stale socket must be removed, or the next render will not wait for Xvfb: %v", err)
	}
	b, err := reserveDisplay()
	if err != nil || b != 92 {
		t.Fatalf("a number with a live X server must be left alone: got %d %v", b, err)
	}
	if _, err := os.Stat(displayLockPath(91)); err != nil {
		t.Fatalf("a live lock file must not be removed: %v", err)
	}
	releaseDisplay(a)
	releaseDisplay(b)
}

// A frame keeps only the replay's region; anything outside the virtual display is clipped, and with no size the
// whole screen is captured.
func TestFrameCropKeepsOnlyTheReplay(t *testing.T) {
	for _, tc := range []struct {
		area image.Rectangle
		want string
	}{
		{image.Rect(506, 0, 1006, 705), "crop=500:705:506:0"},
		{image.Rect(-4, -4, 1600, 800), "crop=1512:706:0:0"},
		{image.Rect(0, 0, 0, 0), "crop=1512:706:0:0"},
	} {
		if got := frameCrop(tc.area, 1512, 706); got != tc.want {
			t.Fatalf("%v → %s, want %s", tc.area, got, tc.want)
		}
	}
}

// Player page options: no options is {} (play as is); blur, overlays, skip-inactive and the Frames points reach the
// player page unchanged.
func TestOptionsReachThePage(t *testing.T) {
	for _, tc := range []struct {
		options playerOptions
		want    string
	}{
		{playerOptions{}, `{}`},
		{playerOptions{Options: Options{SkipInactive: true, BlurSelectors: []string{`[data-x="1"]`}, Overlays: []Overlay{{FromMs: 1, ToMs: 2, Text: "字"}}}},
			`{"skipInactive":true,"blurSelectors":["[data-x=\"1\"]"],"overlays":[{"fromMs":1,"toMs":2,"text":"字"}]}`},
		{playerOptions{Frames: []int64{0, 1500}}, `{"frames":[0,1500]}`},
	} {
		srv := httptest.NewServer(newServer([]byte(`[]`), tc.options).handler())
		resp, err := http.Get(srv.URL + "/options.json")
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		srv.Close()
		if string(raw) != tc.want {
			t.Fatalf("options.json = %s, want %s", raw, tc.want)
		}
	}
	page, err := assets.ReadFile("assets/player.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"options.json", "insertStyleRules: blurRules", "skipInactive: !!options.skipInactive", "getCurrentTime()", "options.frames", "/frame?i="} {
		if !bytes.Contains(page, []byte(want)) {
			t.Fatalf("the player page must use %q", want)
		}
	}
}
