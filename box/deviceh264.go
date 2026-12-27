package box

import (
	"bytes"
	"context"
	"io"
	"time"
)

// deviceh264.go: splits the H.264 that Android screenrecord emits directly into individual frames.
//
// screenrecord's output has no AUD, and it sends nothing while the screen is still: after a button press the screen
// changes for two frames and stops, and nothing follows the last one. Splitting on "a frame is complete once the next
// one starts" would always show the previous frame after a press, until the screen changes again. So time is used too:
// the encoder writes a frame in one go, so once input has been quiet for deviceFrameIdle, the frame in hand is complete and is sent.

// deviceFrameIdle is how long input must be quiet before the frame in hand is sent. While the screen moves, frames come
// thirty a second, closer together than this, and are split by NAL; when the screen stops (a countdown changing once a
// second) this takes over, and it is the delay the person sees.
const deviceFrameIdle = 60 * time.Millisecond

// splitDeviceAccessUnits reads the Annex-B byte stream from stdout, sends split access units to frames, and closes the channel when done.
func splitDeviceAccessUnits(ctx context.Context, stdout io.Reader, frames chan<- []byte, idle time.Duration) {
	defer close(frames)
	chunks := make(chan []byte, 16)
	go func() {
		defer close(chunks)
		buf := make([]byte, 64<<10)
		for {
			n, err := stdout.Read(buf)
			if n > 0 {
				one := make([]byte, n)
				copy(one, buf[:n])
				select {
				case chunks <- one:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	send := func(aus [][]byte) bool {
		for _, one := range aus {
			select {
			case frames <- one:
			case <-ctx.Done():
				return false
			}
		}
		return true
	}
	var s auSplitter
	var quiet <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case one, ok := <-chunks:
			if !ok {
				send(s.flush())
				return
			}
			if !send(s.write(one)) {
				return
			}
			quiet = time.After(idle)
		case <-quiet:
			quiet = nil
			if !send(s.flush()) {
				return
			}
		}
	}
}

// auSplitter decides where a frame starts by H.264 rules: when an AUD/SPS/PPS/SEI, or a slice with first_mb_in_slice
// of 0, arrives and the frame in hand already has picture content (a VCL NAL), the frame in hand is complete.
// SPS/PPS are merged into the keyframe that follows, so the client gets a keyframe it can start from.
type auSplitter struct {
	pending []byte // the last NAL: the next start code has not arrived, so it may be incomplete
	au      []byte // the complete NALs of the current frame
	hasVCL  bool
}

// write takes some bytes and returns the frames they complete.
func (s *auSplitter) write(p []byte) [][]byte {
	s.pending = append(s.pending, p...)
	// pending always starts at a start code: noise at the start of the stream, or the tail of a frame sent early, is dropped up to the next start code.
	start, _ := findStartCode(s.pending, 0)
	if start < 0 {
		// A start code may be split across two chunks, so keep the last three bytes.
		if len(s.pending) > 3 {
			s.pending = append([]byte(nil), s.pending[len(s.pending)-3:]...)
		}
		return nil
	}
	s.pending = s.pending[start:]
	var out [][]byte
	for {
		_, header := findStartCode(s.pending, 0)
		next, _ := findStartCode(s.pending, header+1)
		if next < 0 {
			break
		}
		out = append(out, s.nal(s.pending[:next])...)
		s.pending = s.pending[next:]
	}
	if len(s.pending) == 0 {
		s.pending = nil
	} else if cap(s.pending) > 4*len(s.pending)+(1<<20) {
		// Do not keep holding the backing array of a large frame sent long ago.
		s.pending = append([]byte(nil), s.pending...)
	}
	return out
}

// flush treats what is in hand as complete: the last NAL is merged into the current frame, which is sent if it has picture content.
func (s *auSplitter) flush() [][]byte {
	var out [][]byte
	// If only half a start code remains (the next frame just began), keep it and wait for more bytes.
	if _, header := findStartCode(s.pending, 0); header >= 0 && header < len(s.pending) {
		out = append(out, s.nal(s.pending)...)
		s.pending = nil
	}
	if s.hasVCL {
		out = append(out, s.au)
		s.au, s.hasVCL = nil, false
	}
	return out
}

// nal takes one complete NAL (including its start code) and returns the previous frame it completes.
func (s *auSplitter) nal(b []byte) [][]byte {
	typ, firstSlice := nalInfo(b)
	var out [][]byte
	if s.hasVCL && startsAccessUnit(typ, firstSlice) {
		out = append(out, s.au)
		s.au, s.hasVCL = nil, false
	}
	s.au = append(s.au, b...)
	if typ == nalSlice || typ == nalIDR {
		s.hasVCL = true
	}
	return out
}

const (
	nalSlice = 1
	nalIDR   = 5
	nalSEI   = 6
	nalSPS   = 7
	nalPPS   = 8
	nalAUD   = 9
)

// startsAccessUnit: when this NAL appears, the previous frame must have ended (H.264 spec 7.4.1.2.3).
func startsAccessUnit(typ byte, firstSlice bool) bool {
	switch {
	case typ == nalSEI, typ == nalSPS, typ == nalPPS, typ == nalAUD:
		return true
	case typ >= 14 && typ <= 18:
		return true
	case typ == nalSlice || typ == nalIDR:
		return firstSlice
	}
	return false
}

// nalInfo reads the NAL type, and whether a slice's first_mb_in_slice is 0 (ue(v) 0 is a leading 1 bit).
func nalInfo(b []byte) (typ byte, firstSlice bool) {
	_, header := findStartCode(b, 0)
	if header < 0 || header >= len(b) {
		return 0, false
	}
	typ = b[header] & 0x1f
	firstSlice = header+1 < len(b) && b[header+1]&0x80 != 0
	return typ, firstSlice
}

// findStartCode finds the next start code from `from`, returning its start (for the four-byte form, from the leading 0)
// and the position of the NAL header after it; returns -1, -1 if none is found.
func findStartCode(b []byte, from int) (start, header int) {
	if from < 0 {
		from = 0
	}
	if from >= len(b) {
		return -1, -1
	}
	i := bytes.Index(b[from:], []byte{0, 0, 1})
	if i < 0 {
		return -1, -1
	}
	i += from
	start = i
	if i > from && b[i-1] == 0 {
		start = i - 1
	}
	return start, i + 3
}
