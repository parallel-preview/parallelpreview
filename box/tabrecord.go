package box

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
)

// tabrecord.go — sandbox_shot record with target=tab: records one browser page only, rendered at its viewport and deviceScaleFactor.
//
// Recording :99 captures the whole virtual display: a portrait box's screen is only 390x844, so a phone view has to be
// scaled up several times to reach 1080x1920 and text gets blurry; Chromium's window is at least 500 wide, so fitting it
// into a 390-wide screen means shrinking the browser and also capturing the address bar and the blank area around it.
// Instead this records the tab's own screencast: each frame is the page drawn at viewport times deviceScaleFactor
// (360x640 at 3x is 1080x1920), independent of screen size and window width, and with no address bar.
//
// The screencast emits a frame only when the page changes: each frame is acked on arrival and only the newest is kept;
// recordTabFPS times per second the newest frame is written to ffmpeg, repeating it when nothing changed, so the video
// length matches the real elapsed time and seconds spent on an unchanged screen are still recorded.

const recordTabFPS = 30

var errAlreadyRecordingTab = errors.New("a tab is already being recorded; stop that recording first")

// screencastSink receives a page's Page.screencastFrame events: it keeps only the newest frame (base64 JPEG) and decodes it when written.
type screencastSink struct {
	mu     sync.Mutex
	latest string
	seq    int
}

func (s *screencastSink) put(data string) {
	s.mu.Lock()
	s.latest, s.seq = data, s.seq+1
	s.mu.Unlock()
}

// get returns the newest frame and its sequence number; seq is 0 before any frame has arrived.
func (s *screencastSink) get() (string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.latest, s.seq
}

// onScreencastFrame is called by readLoop for each frame: it stores it and acks right away (Chromium sends no next frame until acked).
// This runs on the reading goroutine, which cannot wait for a call's response, so the ack goes out with notify.
func (c *cdp) onScreencastFrame(s *screencastSink, params json.RawMessage) {
	var p struct {
		Data      string `json:"data"`
		SessionID int    `json:"sessionId"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	_ = c.notify("Page.screencastFrameAck", map[string]any{"sessionId": p.SessionID})
	if p.Data != "" {
		s.put(p.Data)
	}
}

// notify sends a command without waiting for the response: when it arrives readLoop finds no waiter and drops it. Safe to use from the reading goroutine.
func (c *cdp) notify(method string, params map[string]any) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errCDPClosed
	}
	c.id++
	id := c.id
	c.mu.Unlock()
	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.conn.WriteJSON(msg)
}

// tabRecording is the page being recorded.
type tabRecording struct {
	k    *tabKeeper
	c    *cdp
	own  bool // the recording opened this connection itself (the page was not being held): close it when done
	sink *screencastSink
	stop chan struct{}
	done chan struct{}
	// written is the number of frames written to ffmpeg: the video runs at recordTabFPS, so the frame count gives the position in the video.
	written atomic.Int64
	// Width and Height are the video size: viewport times deviceScaleFactor, rounded to even (yuv420p needs even sizes).
	Width, Height int
	Viewport      *Viewport
	Tab           *TabInfo
}

// startTabRecording starts recording one page to an mp4 at outPath. r is the box's single recorder, shared with screen
// recording: one recording at a time. req works like a target=tab screenshot: a viewport is applied and held, and stays
// held after the recording, so later screenshots match the video size.
func startTabRecording(k *tabKeeper, r *Recorder, outPath string, req TabShotRequest) (*tabRecording, error) {
	rec, err := k.startRecording(req)
	if err != nil {
		return nil, err
	}
	// Every frame is scaled and padded to the same size. The viewport cannot change while recording; this is a safeguard so ffmpeg does not abort if one frame differs in size.
	vf := fmt.Sprintf("scale=%[1]d:%[2]d:force_original_aspect_ratio=decrease,pad=%[1]d:%[2]d:(ow-iw)/2:(oh-ih)/2:color=white", rec.Width, rec.Height)
	cmd := exec.Command("ffmpeg", "-loglevel", "error", "-y",
		"-f", "mjpeg", "-framerate", fmt.Sprint(recordTabFPS), "-i", "-",
		"-vf", vf, "-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv420p",
		"-movflags", "+faststart", outPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		rec.end()
		return nil, err
	}
	if err := r.startWith(outPath, cmd, rec.finish, rec.position); err != nil {
		_ = stdin.Close()
		rec.end()
		return nil, err
	}
	go rec.pump(stdin)
	return rec, nil
}

// startRecording finds the page, applies and holds the viewport if needed, and starts the screencast.
func (k *tabKeeper) startRecording(req TabShotRequest) (*tabRecording, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.recording != nil {
		return nil, errAlreadyRecordingTab
	}
	t, port, heldID, err := k.page(req)
	if err != nil {
		return nil, err
	}
	c, keep, err := k.conn(t, port, heldID, req)
	if err != nil {
		return nil, err
	}
	c.bringToFront()
	c.settle() // the new viewport needs a relayout before measuring gives the new size
	vp := c.viewport()
	if vp == nil {
		if !keep {
			c.close()
		}
		return nil, errors.New("could not read the tab's viewport, so the recording has no size")
	}
	dpr := vp.DevicePixelRatio
	if dpr <= 0 {
		dpr = 1
	}
	rec := &tabRecording{k: k, c: c, own: !keep, sink: &screencastSink{}, stop: make(chan struct{}), done: make(chan struct{}),
		Width: evenPx(vp.Width, dpr), Height: evenPx(vp.Height, dpr), Viewport: vp,
		Tab: &TabInfo{ID: t.ID, URL: t.URL, Title: t.Title, Port: port, Emulated: keep}}
	c.frames.Store(rec.sink)
	if _, err := c.call("Page.startScreencast", map[string]any{"format": "jpeg", "quality": 90, "everyNthFrame": 1}); err != nil {
		c.frames.Store(nil)
		if !keep {
			c.close()
		}
		return nil, err
	}
	k.recording = rec
	return rec, nil
}

// evenPx is a CSS length times the scale factor in pixels, rounded up to even when odd.
func evenPx(css int, dpr float64) int {
	px := int(math.Round(float64(css) * dpr))
	return px + px%2
}

// pump writes the newest frame to ffmpeg recordTabFPS times per second until stop; then it closes ffmpeg's input so ffmpeg finishes the mp4 and exits.
func (rec *tabRecording) pump(w io.WriteCloser) {
	defer close(rec.done)
	defer w.Close()
	t := time.NewTicker(time.Second / recordTabFPS)
	defer t.Stop()
	var jpg []byte
	seen := 0
	for {
		select {
		case <-rec.stop:
			return
		case <-t.C:
			data, seq := rec.sink.get()
			if seq != seen {
				seen = seq
				if b, err := base64.StdEncoding.DecodeString(data); err == nil && len(b) > 0 {
					jpg = b
				}
			}
			if jpg == nil {
				continue // no first frame yet
			}
			if _, err := w.Write(jpg); err != nil {
				log.Printf("[record-tab] write a frame to ffmpeg: %v", err)
				return
			}
			rec.written.Add(1)
		}
	}
}

// position is the current point in the video: frames written divided by frames per second. When the CPU is busy or ffmpeg
// reads slowly, fewer frames get written and the video is shorter, so counting frames is what matches the video.
func (rec *tabRecording) position() time.Duration {
	return time.Duration(rec.written.Load()) * time.Second / recordTabFPS
}

// finish is called first by the recorder's Stop: it stops writing, closes ffmpeg's input, then releases the page.
func (rec *tabRecording) finish() {
	close(rec.stop)
	<-rec.done
	rec.end()
}

// end stops the screencast and releases the recording: a connection opened for the recording is closed; one holding the viewport stays.
func (rec *tabRecording) end() {
	_, _ = rec.c.callTimeout("Page.stopScreencast", nil, 3*time.Second)
	rec.c.frames.Store(nil)
	if rec.own {
		rec.c.close()
	}
	rec.k.mu.Lock()
	if rec.k.recording == rec {
		rec.k.recording = nil
	}
	rec.k.mu.Unlock()
}
