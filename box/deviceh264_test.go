package box

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"
)

var (
	nalSPSBytes = []byte{0, 0, 0, 1, 0x67, 0x42, 0xc0, 0x1f}
	nalPPSBytes = []byte{0, 0, 0, 1, 0x68, 0xce, 0x3c, 0x80}
)

// idr/pslice are single-slice frames (first_mb_in_slice is 0, so the slice header's first bit is 1).
func idr(fill byte) []byte    { return []byte{0, 0, 0, 1, 0x65, 0x88, fill, fill, fill} }
func pslice(fill byte) []byte { return []byte{0, 0, 0, 1, 0x41, 0x9a, fill, fill} }

func collect(frames <-chan []byte) [][]byte {
	var got [][]byte
	for f := range frames {
		got = append(got, f)
	}
	return got
}

// screenrecord sends SPS/PPS before the keyframe: they must be merged into one frame so the client gets a keyframe it can start from.
func TestDeviceSplitterKeepsParameterSetsWithTheKeyFrame(t *testing.T) {
	stream := bytes.Join([][]byte{nalSPSBytes, nalPPSBytes, idr(1), pslice(2), pslice(3)}, nil)
	frames := make(chan []byte, 8)
	splitDeviceAccessUnits(context.Background(), bytes.NewReader(stream), frames, time.Hour)
	got := collect(frames)
	if len(got) != 3 {
		t.Fatalf("split into %d frames, want 3: %x", len(got), got)
	}
	if want := bytes.Join([][]byte{nalSPSBytes, nalPPSBytes, idr(1)}, nil); !bytes.Equal(got[0], want) {
		t.Fatalf("the first frame must be SPS+PPS+IDR:\n got %x\nwant %x", got[0], want)
	}
	if !bytes.Equal(got[1], pslice(2)) || !bytes.Equal(got[2], pslice(3)) {
		t.Fatalf("the next two frames were split wrong: %x", got[1:])
	}
}

// The second slice of a frame (first_mb_in_slice not 0) must not be split into another frame.
func TestDeviceSplitterKeepsSlicesOfOneFrameTogether(t *testing.T) {
	second := []byte{0, 0, 0, 1, 0x41, 0x40, 7, 7} // first_mb_in_slice != 0: leading bit is 0
	stream := bytes.Join([][]byte{pslice(1), second, pslice(2)}, nil)
	frames := make(chan []byte, 8)
	splitDeviceAccessUnits(context.Background(), bytes.NewReader(stream), frames, time.Hour)
	got := collect(frames)
	if len(got) != 2 || !bytes.Equal(got[0], append(pslice(1), second...)) {
		t.Fatalf("both slices must be in the same frame: %x", got)
	}
}

// Noise at the start of the stream is dropped; a start code split across two reads must still be recognized.
func TestDeviceSplitterSurvivesGarbageAndSplitReads(t *testing.T) {
	stream := append([]byte{0xde, 0xad}, bytes.Join([][]byte{nalSPSBytes, nalPPSBytes, idr(1), pslice(2)}, nil)...)
	pr, pw := io.Pipe()
	go func() {
		for _, b := range stream {
			_, _ = pw.Write([]byte{b})
		}
		pw.Close()
	}()
	frames := make(chan []byte, 8)
	splitDeviceAccessUnits(context.Background(), pr, frames, time.Hour)
	got := collect(frames)
	if len(got) != 2 || !bytes.HasPrefix(got[0], nalSPSBytes) || !bytes.Equal(got[1], pslice(2)) {
		t.Fatalf("must split correctly even fed one byte at a time: %x", got)
	}
}

// Once the phone screen stops, screenrecord sends nothing more: the last frame must not wait for the next screen change,
// or after a press the person always sees the previous frame.
func TestDeviceSplitterSendsTheLastFrameWhenTheScreenGoesStill(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	frames := make(chan []byte, 8)
	go splitDeviceAccessUnits(context.Background(), pr, frames, 30*time.Millisecond)
	go func() {
		_, _ = pw.Write(bytes.Join([][]byte{nalSPSBytes, nalPPSBytes, idr(1)}, nil))
	}()
	select {
	case first := <-frames:
		if !bytes.HasSuffix(first, idr(1)) {
			t.Fatalf("first frame split wrong: %x", first)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("with the screen still, the first frame was never sent")
	}
	go func() { _, _ = pw.Write(pslice(2)) }()
	select {
	case next := <-frames:
		if !bytes.Equal(next, pslice(2)) {
			t.Fatalf("second frame split wrong: %x", next)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("after the screen stopped, the last frame was never sent")
	}
}

// SPS/PPS with no picture content yet must not be sent as a frame on their own: the client would treat it as a keyframe and fail to decode.
func TestDeviceSplitterHoldsParameterSetsUntilTheFrameArrives(t *testing.T) {
	pr, pw := io.Pipe()
	frames := make(chan []byte, 8)
	done := make(chan struct{})
	go func() {
		splitDeviceAccessUnits(context.Background(), pr, frames, 10*time.Millisecond)
		close(done)
	}()
	_, _ = pw.Write(bytes.Join([][]byte{nalSPSBytes, nalPPSBytes}, nil))
	time.Sleep(60 * time.Millisecond)
	select {
	case f := <-frames:
		t.Fatalf("sent without picture content: %x", f)
	default:
	}
	_, _ = pw.Write(idr(1))
	pw.Close()
	<-done
	got := collect(frames)
	if len(got) != 1 || !bytes.HasPrefix(got[0], nalSPSBytes) || !bytes.HasSuffix(got[0], idr(1)) {
		t.Fatalf("SPS/PPS must be in the same frame as the keyframe: %x", got)
	}
}

// The person closes the screen: when ctx ends it stops, and must not hang on sending a frame.
func TestDeviceSplitterStopsWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	defer pw.Close()
	frames := make(chan []byte) // nobody receives
	done := make(chan struct{})
	go func() {
		splitDeviceAccessUnits(ctx, pr, frames, 10*time.Millisecond)
		close(done)
	}()
	go func() { _, _ = pw.Write(append(idr(1), pslice(2)...)) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ctx ended but it has not stopped")
	}
}
