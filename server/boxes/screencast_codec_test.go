package boxes

import "testing"

// The box sends H.264 only when the client says it can decode it: older apps do not send this parameter and must still get JPEG.
func TestScreencastCodecOnlyTakesH264(t *testing.T) {
	if got := screencastCodecFromQuery("h264"); got != "h264" {
		t.Fatalf("h264 = %q", got)
	}
	for _, raw := range []string{"", "mjpeg", "vp9", "H264", "h264 "} {
		if got := screencastCodecFromQuery(raw); got != "" {
			t.Fatalf("%q should give an empty string (box uses its default), got %q", raw, got)
		}
	}
}

func TestScreencastOptionsCarryTheCodecToTheBox(t *testing.T) {
	if q := (ScreencastOptions{Codec: "h264"}).query(); q != "?codec=h264" {
		t.Fatalf("query = %q", q)
	}
	if q := (ScreencastOptions{}).query(); q != "" {
		t.Fatalf("no codec means no parameter, got %q", q)
	}
}

func TestCodecNameTellsTheAppWhatItIsGetting(t *testing.T) {
	if codecName("h264") != "h264" || codecName("") != "mjpeg" {
		t.Fatal("the codec in hello must be accurate")
	}
}

// For a box with a phone attached, the person wants to see that phone; the device already emits hardware-encoded H.264, so there is no need to draw it on the virtual screen and capture and encode again.
func TestScreencastOptionsCarryTheDeviceSource(t *testing.T) {
	if q := (ScreencastOptions{Codec: "h264", Source: "device"}).query(); q != "?codec=h264&source=device" {
		t.Fatalf("query = %q", q)
	}
}

func TestSourceNameTellsTheAppWhatItIsLookingAt(t *testing.T) {
	if sourceName("device") != "device" || sourceName("") != "screen" {
		t.Fatal("the source in hello must be accurate")
	}
}

func TestScreencastOptionsAskTheBoxForIMEState(t *testing.T) {
	if q := (ScreencastOptions{IME: true}).query(); q != "?ime=1" {
		t.Fatalf("query = %q", q)
	}
}
