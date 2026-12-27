package boxes

import (
	"bytes"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"
)

// When the phone screen is still, the box sends one frame and no next one: that frame must be passed on right away, not held until the next boundary.
func TestFrameReaderHandsOverAFrameWithoutWaitingForTheNextOne(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	go func() {
		_, _ = pw.Write([]byte("--sbxframe\r\nContent-Type: video/h264\r\nContent-Length: 5\r\n\r\nhello\r\n"))
		// Nothing more is sent, and the connection stays open.
	}()
	got := make(chan []byte, 1)
	go func() {
		frame, _, err := newFrameReader(pr, "sbxframe").next(1 << 20)
		if err != nil {
			t.Errorf("next: %v", err)
		}
		got <- frame
	}()
	select {
	case frame := <-got:
		if string(frame) != "hello" {
			t.Fatalf("frame = %q", frame)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the frame got stuck waiting for the next part instead of being handed over")
	}
}

// Frame bodies are read by length: bytes in H.264 or JPEG that happen to look like a boundary do not cause a wrong split.
func TestFrameReaderReadsByLengthNotByBoundary(t *testing.T) {
	tricky := []byte("ab\r\n--sbxframe\r\ncd")
	var s bytes.Buffer
	s.WriteString("preamble\r\n")
	for _, f := range [][]byte{tricky, []byte("x"), {}} {
		s.WriteString("--sbxframe\r\nContent-Type: image/jpeg\r\ncontent-length:  ")
		s.WriteString(strconv.Itoa(len(f)))
		s.WriteString("\r\n\r\n")
		s.Write(f)
		s.WriteString("\r\n")
	}
	s.WriteString("--sbxframe--\r\n")
	r := newFrameReader(&s, "sbxframe")
	for i, want := range [][]byte{tricky, []byte("x"), {}} {
		got, _, err := r.next(1 << 20)
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("frame %d = %q, want %q", i, got, want)
		}
	}
	if _, _, err := r.next(1 << 20); !errors.Is(err, io.EOF) {
		t.Fatalf("after the closing boundary want EOF, got %v", err)
	}
}

func TestFrameReaderRejectsWhatItCannotRead(t *testing.T) {
	if _, _, err := newFrameReader(strings.NewReader("--b\r\nContent-Type: image/jpeg\r\n\r\nzz\r\n"), "b").next(10); !errors.Is(err, errFrameNoLength) {
		t.Fatalf("no Content-Length: %v", err)
	}
	if _, _, err := newFrameReader(strings.NewReader("--b\r\nContent-Length: 11\r\n\r\n"), "b").next(10); err == nil {
		t.Fatal("over the limit must return an error")
	}
	if _, _, err := newFrameReader(strings.NewReader("--b\r\nContent-Length: 5\r\n\r\nab"), "b").next(10); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("disconnect midway: %v", err)
	}
	if _, _, err := newFrameReader(strings.NewReader(""), "b").next(10); !errors.Is(err, io.EOF) {
		t.Fatalf("empty stream: %v", err)
	}
}

// JSON parts between frames are handed over with their Content-Type, so the caller can tell screen frames from box state.
func TestFrameReaderHandsOverTheContentType(t *testing.T) {
	s := "--sbxframe\r\nContent-Type: application/json\r\nContent-Length: 30\r\n\r\n{\"type\":\"ime\",\"editable\":true}\r\n" +
		"--sbxframe\r\ncontent-type:  image/jpeg \r\nContent-Length: 2\r\n\r\nzz\r\n" +
		"--sbxframe\r\nContent-Length: 1\r\n\r\nz\r\n"
	r := newFrameReader(strings.NewReader(s), "sbxframe")
	for i, want := range []struct{ body, contentType string }{
		{`{"type":"ime","editable":true}`, "application/json"},
		{"zz", "image/jpeg"},
		{"z", ""},
	} {
		body, contentType, err := r.next(1 << 20)
		if err != nil {
			t.Fatalf("part %d: %v", i, err)
		}
		if string(body) != want.body || contentType != want.contentType {
			t.Fatalf("part %d = %q %q, want %q %q", i, body, contentType, want.body, want.contentType)
		}
	}
}
