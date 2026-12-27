package box

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func au(n byte, payload ...byte) []byte {
	// One access unit: an AUD NAL plus one content NAL.
	out := append([]byte{0, 0, 0, 1, 9, n}, 0, 0, 0, 1)
	return append(out, payload...)
}

// H.264 frames are access units; split them wrong and the client cannot decode.
func TestSplitAccessUnitsCutsOnTheDelimiter(t *testing.T) {
	stream := bytes.Join([][]byte{au(0x10, 0x65, 1, 2), au(0x30, 0x41, 3), au(0x30, 0x41, 4)}, nil)
	frames := make(chan []byte, 8)
	splitAccessUnits(context.Background(), bytes.NewReader(stream), frames)
	var got [][]byte
	for f := range frames {
		got = append(got, f)
	}
	if len(got) != 3 {
		t.Fatalf("split into %d access units, want 3", len(got))
	}
	for i, f := range got {
		if !bytes.HasPrefix(f, audStart) {
			t.Fatalf("unit %d does not start with an AUD: %x", i, f)
		}
		if bytes.Count(f, audStart) != 1 {
			t.Fatalf("unit %d contains more than one AUD: %x", i, f)
		}
	}
}

func TestSplitAccessUnitsDropsWhatComesBeforeTheFirstDelimiter(t *testing.T) {
	stream := append([]byte{0xde, 0xad, 0xbe, 0xef}, bytes.Join([][]byte{au(0x10, 0x65), au(0x30, 0x41)}, nil)...)
	frames := make(chan []byte, 8)
	splitAccessUnits(context.Background(), bytes.NewReader(stream), frames)
	first, ok := <-frames
	if !ok {
		t.Fatal("no access units were split out")
	}
	if !bytes.HasPrefix(first, audStart) {
		t.Fatalf("the first must start with an AUD, got %x", first)
	}
}

// Keys to low latency: no waiting for future frames (no B-frames), a keyframe every two seconds, and SPS/PPS for viewers who join midway.
func TestH264ArgsAreLowLatencyAndJoinable(t *testing.T) {
	args := strings.Join(h264Args(10, 1), " ")
	for _, want := range []string{"-tune zerolatency", "-bf 0", "-g 20", "repeat-headers=1:aud=1", "-f h264", "-preset veryfast", "-maxrate 3M"} {
		if !strings.Contains(args, want) {
			t.Fatalf("args missing %q:\n%s", want, args)
		}
	}
}

func TestH264ArgsScaleKeepsEvenDimensions(t *testing.T) {
	args := strings.Join(h264Args(10, 4), " ")
	if !strings.Contains(args, "scale=iw/4:-2") {
		t.Fatalf("scaling must round to an even width and height (required by H.264):\n%s", args)
	}
}

func TestScreencastCodecDefaultsToMjpeg(t *testing.T) {
	if screencastCodec("") != "mjpeg" || screencastCodec("webp") != "mjpeg" || screencastCodec("h264") != "h264" {
		t.Fatal("codec accepts only h264; anything else is mjpeg")
	}
}

// The device already emits hardware-encoded H.264; the other path is decode -> draw into Xvfb -> grab again -> re-encode.
// It cannot go through ffmpeg either: ffmpeg buffers several seconds of frames before emitting anything, which never arrives while the phone screen is still.
func TestDeviceH264CommandDoesNotReencode(t *testing.T) {
	cmd := deviceH264Cmd("emulator-5554", 1)
	for _, want := range []string{"screenrecord --output-format=h264", "while adb"} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("command missing %q:\n%s", want, cmd)
		}
	}
	for _, forbidden := range []string{"libx264", "x11grab", "scrcpy", "ffmpeg"} {
		if strings.Contains(cmd, forbidden) {
			t.Fatalf("%q must not appear (that would mean decoding and re-encoding):\n%s", forbidden, cmd)
		}
	}
}

func TestDeviceH264CommandQuotesTheSerial(t *testing.T) {
	if !strings.Contains(deviceH264Cmd("a b'c", 1), `'a b'\''c'`) {
		t.Fatalf("the serial must be quoted: %s", deviceH264Cmd("a b'c", 1))
	}
}

// screencastSource only reads what the caller named: empty when not given, and pickScreencastSource decides what is
// actually shown (when not given and a phone is attached, the phone; see TestPickScreencastSource).
func TestScreencastSourceReadsOnlyWhatWasAsked(t *testing.T) {
	if screencastSource("device") != "device" || screencastSource("") != "" || screencastSource("phone") != "screen" {
		t.Fatal("source accepts only device and the empty string; anything else is the box's virtual screen")
	}
}

// A phone's native resolution is too high for the emulator's encoder: measured 1080x2424 gives only 10 fps, half size gives 26 fps.
func TestDeviceStreamShrinksTallPhoneScreens(t *testing.T) {
	deviceSizeMu.Lock()
	deviceSizes["fake"] = struct{ w, h int }{1080, 2424}
	deviceSizeMu.Unlock()
	cmd := deviceH264Cmd("fake", 1)
	if !strings.Contains(cmd, "--size 540x1212") {
		t.Fatalf("the long side must be brought within 1280:\n%s", cmd)
	}
	if !strings.Contains(cmd, "--bit-rate 1500000") && !strings.Contains(cmd, "--bit-rate 2") {
		t.Fatalf("bitrate must drop with the pixel count:\n%s", cmd)
	}
	half := deviceH264Cmd("fake", 2)
	if !strings.Contains(half, "--size 540x1212") {
		t.Fatalf("after scale=2 the long side is already within the limit and must not be shrunk again:\n%s", half)
	}
}

// The boot warm-up must run the same programs and encoders as the live view (warm ones are the pages read when a person
// connects), grab one frame and stop, and "what is running now" must not list it as something the agent is doing.
func TestScreencastWarmupsMatchTheLiveStream(t *testing.T) {
	warm := screencastWarmups()
	live := [][]string{h264Args(grabMinFPS, 1), screencastArgs(grabMinFPS, 1)}
	if len(warm) != len(live) {
		t.Fatalf("%d warm-up commands, but the live view has %d kinds", len(warm), len(live))
	}
	for i, argv := range warm {
		cmd := strings.Join(argv, " ")
		if !strings.HasPrefix(cmd, "-n 19 ffmpeg ") {
			t.Fatalf("warm-up must run ffmpeg at the lowest priority: %s", cmd)
		}
		want := strings.Join(live[i][:len(live[i])-1], " ") + " -frames:v 1 -"
		if !strings.HasSuffix(cmd, want) {
			t.Fatalf("warm-up must use the same args as the live view and grab one frame:\n got %s\nwant …%s", cmd, want)
		}
		if !platformCapture("nice " + cmd) {
			t.Fatalf("the warm-up ffmpeg must be recognized as the platform's own capture: %s", cmd)
		}
	}
}
