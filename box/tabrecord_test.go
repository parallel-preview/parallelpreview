package box

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// Recording accepts only screen and tab: a wrong target must not silently record the whole screen.
func TestRecordRejectsAnUnknownTarget(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest([]ServiceSpec{{Name: "api", Port: freePort(t)}}, ""), http.StatusOK)
	r := api.json(http.MethodPost, "/shot/record", testBoxToken, map[string]any{"action": "start", "target": "window"}, http.StatusBadRequest)
	if msg, _ := r["error"].(string); !strings.Contains(msg, "screen or tab") {
		t.Fatalf("error: %v", r)
	}
}

func TestEvenPx(t *testing.T) {
	for _, c := range []struct {
		css  int
		dpr  float64
		want int
	}{{360, 3, 1080}, {640, 3, 1920}, {390, 2.625, 1024}, {391, 1, 392}, {500, 0.78, 390}} {
		if got := evenPx(c.css, c.dpr); got != c.want {
			t.Fatalf("evenPx(%d, %v) = %d, want %d", c.css, c.dpr, got, c.want)
		}
	}
}

// pipeRecorder records which frames pump wrote.
type pipeRecorder struct {
	mu     sync.Mutex
	frames []string
	closed bool
}

func (p *pipeRecorder) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frames = append(p.frames, string(b))
	return len(b), nil
}

func (p *pipeRecorder) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	return nil
}

// The latest frame is rewritten at a fixed rate even when the screen does not change (so the video length is right);
// nothing is written before the first frame; stopping closes ffmpeg's input.
func TestTabRecordingPumpRepeatsTheLatestFrame(t *testing.T) {
	rec := &tabRecording{sink: &screencastSink{}, stop: make(chan struct{}), done: make(chan struct{})}
	out := &pipeRecorder{}
	go rec.pump(out)
	time.Sleep(150 * time.Millisecond)
	out.mu.Lock()
	early := len(out.frames)
	out.mu.Unlock()
	if early != 0 {
		t.Fatalf("nothing may be written before the first frame, got %d", early)
	}
	rec.sink.put(base64.StdEncoding.EncodeToString([]byte("one")))
	time.Sleep(200 * time.Millisecond)
	rec.sink.put(base64.StdEncoding.EncodeToString([]byte("two")))
	time.Sleep(200 * time.Millisecond)
	close(rec.stop)
	<-rec.done

	out.mu.Lock()
	defer out.mu.Unlock()
	count := map[string]int{}
	for _, f := range out.frames {
		count[f]++
	}
	// 30 frames per second: about 6 frames in 200ms, with some slack for a busy test machine.
	if count["one"] < 3 || count["two"] < 3 || len(count) != 2 {
		t.Fatalf("frames written: %v", count)
	}
	if !out.closed {
		t.Fatal("stopping must close ffmpeg's input so it writes out the mp4")
	}
	last := out.frames[len(out.frames)-1]
	if !bytes.Equal([]byte(last), []byte("two")) {
		t.Fatalf("the last frame written must be the newest one, got %q", last)
	}
}
