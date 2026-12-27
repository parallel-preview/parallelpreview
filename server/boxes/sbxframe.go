package boxes

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// sbxframe.go: reads the multipart/x-mixed-replace stream from a box and hands each frame over as soon as it is complete.
//
// mime/multipart only knows a part has ended when it sees the next boundary. With a moving screen that just delays each frame by one;
// but when an attached Android phone's screen is still, screenrecord sends nothing, so the first frame gets stuck here
// and the person taking over stays on "waiting for the first frame" (the box sends it within a second, yet it came out here 20 seconds later).
// Every part from the box carries Content-Length, so read by that instead of waiting for the next part.
//
// Between frames the box also sends Content-Type: application/json parts describing screen state (e.g. whether the focused field accepts typing),
// so next returns the Content-Type too, letting the caller tell them apart.

// errFrameNoLength: a part from the box has no Content-Length, so there is no way to know how much to read.
var errFrameNoLength = errors.New("box frame has no Content-Length")

type frameReader struct {
	br    *bufio.Reader
	delim string // "--" + boundary
}

func newFrameReader(r io.Reader, boundary string) *frameReader {
	return &frameReader{br: bufio.NewReaderSize(r, 64<<10), delim: "--" + boundary}
}

// next returns the next part's body and its Content-Type; a normal end of stream (closing boundary or EOF) returns io.EOF.
func (f *frameReader) next(max int) ([]byte, string, error) {
	// Find the boundary: preceded by the previous part's trailing \r\n, or by the stream's preamble.
	for {
		line, err := f.line()
		if err != nil {
			return nil, "", err
		}
		if line == f.delim+"--" {
			return nil, "", io.EOF
		}
		if line == f.delim {
			break
		}
	}
	length, contentType := -1, ""
	for {
		line, err := f.line()
		if err != nil {
			return nil, "", err
		}
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch k = strings.TrimSpace(k); {
		case strings.EqualFold(k, "Content-Length"):
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
				length = n
			}
		case strings.EqualFold(k, "Content-Type"):
			contentType = strings.TrimSpace(v)
		}
	}
	if length < 0 {
		return nil, "", errFrameNoLength
	}
	if length > max {
		return nil, "", fmt.Errorf("box frame is %d bytes, over the %d limit", length, max)
	}
	frame := make([]byte, length)
	if _, err := io.ReadFull(f.br, frame); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, "", err
	}
	return frame, contentType, nil
}

// line reads one line (without \r\n); a line longer than the buffer means the peer is not sending this format.
func (f *frameReader) line() (string, error) {
	b, err := f.br.ReadSlice('\n')
	if err != nil {
		if errors.Is(err, bufio.ErrBufferFull) {
			return "", errors.New("box frame header line is too long")
		}
		return "", err
	}
	return strings.TrimRight(string(b), "\r\n"), nil
}
