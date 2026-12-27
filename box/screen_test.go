package box

import (
	"net/http"
	"strings"
	"testing"
)

// Read-only viewing (?watch=1) must not put the box in takeover state, or the app's row of live box previews would freeze every box.
func TestWatchDoesNotTakeOver(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	b := env.box
	if b.State() != StateReady {
		t.Fatalf("after claim the state should be ready, got %s", b.State())
	}
	b.incWatcher()
	if got := b.State(); got != StateReady {
		t.Fatalf("with a read-only viewer the state should stay ready, got %s", got)
	}
	if b.Watchers() != 1 {
		t.Fatalf("watchers should be 1, got %d", b.Watchers())
	}
	// Contrast: only a real takeover blocks exec
	b.incViewer()
	if got := b.State(); got != StateTakeover {
		t.Fatalf("during takeover the state should be takeover, got %s", got)
	}
	b.decViewer()
	b.decWatcher()
	if got := b.State(); got != StateReady {
		t.Fatalf("after everyone leaves the state should return to ready, got %s", got)
	}
	if b.Watchers() != 0 {
		t.Fatalf("watchers should drop to zero, got %d", b.Watchers())
	}
}

func TestScreencastParamsAreClamped(t *testing.T) {
	for _, c := range []struct {
		in   string
		want float64
	}{{"", 5}, {"0.5", 0.5}, {"0.1", 5}, {"99", 5}, {"abc", 5}} {
		if got := screencastFPS(c.in); got != c.want {
			t.Errorf("fps %q -> %v, want %v", c.in, got, c.want)
		}
	}
	for _, c := range []struct {
		in   string
		want int
	}{{"", 1}, {"4", 4}, {"0", 1}, {"9", 1}, {"x", 1}} {
		if got := screencastScale(c.in); got != c.want {
			t.Errorf("scale %q -> %d, want %d", c.in, got, c.want)
		}
	}
}

// The first frame of a thumbnail, a read-only full page or a takeover must appear immediately: capture at least 10 frames
// per second, keep one in N to hold the requested fps, and use a single-threaded encoder.
func TestScreencastArgsGrabFastAndKeepEveryNth(t *testing.T) {
	for _, c := range []struct {
		fps   float64
		scale int
		want  string
	}{
		{0.5, 4, "-framerate 10 -video_size 1280x800 -i :99 -vf select='not(mod(n\\,20))',scale=iw/4:-1 -threads 1 -fps_mode passthrough"},
		{3, 1, "-framerate 12 -video_size 1280x800 -i :99 -vf select='not(mod(n\\,4))' -threads 1 -fps_mode passthrough"},
		{5, 1, "-framerate 10 -video_size 1280x800 -i :99 -vf select='not(mod(n\\,2))' -threads 1 -fps_mode passthrough"},
		{10, 1, "-framerate 10 -video_size 1280x800 -i :99 -threads 1 -fps_mode passthrough"},
	} {
		got := strings.Join(screencastArgs(c.fps, c.scale), " ")
		if !strings.Contains(got, c.want) {
			t.Errorf("fps %v scale %d:\ngot %s\nwant it to contain %s", c.fps, c.scale, got, c.want)
		}
		if !strings.HasSuffix(got, "-f image2pipe -c:v mjpeg -q:v 8 -") {
			t.Errorf("fps %v: output should be mjpeg image2pipe, got %s", c.fps, got)
		}
	}
}

// On a slow link only the newest frame is sent: queued old frames are dropped, or the person taking over sees a screen several seconds old.
func TestNewestFrameDropsBacklog(t *testing.T) {
	frames := make(chan []byte, 4)
	frames <- []byte("second")
	frames <- []byte("third")
	got, ok := newestFrame([]byte("first"), frames)
	if !ok || string(got) != "third" {
		t.Fatalf("should take the newest frame: %q ok=%v", got, ok)
	}

	empty := make(chan []byte, 1)
	if got, ok := newestFrame([]byte("only"), empty); !ok || string(got) != "only" {
		t.Fatalf("with nothing newer, the current frame should be used: %q ok=%v", got, ok)
	}

	closed := make(chan []byte, 1)
	close(closed)
	if _, ok := newestFrame([]byte("last"), closed); ok {
		t.Fatal("a closed channel should return false")
	}
}

// The person taking over types CJK text: under the C locale (a container without LANG, a minimal image)
// xdotool drops the whole string, so boxd always runs xdotool in UTF-8 regardless of its own environment.
func TestXdotoolAlwaysRunsInUTF8(t *testing.T) {
	t.Setenv("LANG", "C")
	t.Setenv("LC_ALL", "C")
	env := map[string]string{}
	for _, kv := range xdotoolCmd("type", "--", "中文").Env {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v // the last duplicate wins, which is also what exec picks
	}
	if env["LC_ALL"] != "C.UTF-8" {
		t.Fatalf("LC_ALL = %q, want C.UTF-8", env["LC_ALL"])
	}
	if env["DISPLAY"] != displayNum {
		t.Fatalf("DISPLAY = %q, want %s", env["DISPLAY"], displayNum)
	}
}
