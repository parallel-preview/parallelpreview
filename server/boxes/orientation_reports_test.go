package boxes

import (
	"bytes"
	"testing"
)

func TestPortraitRequiresANewBoxImage(t *testing.T) {
	need := requiredBoxFeatures(nil, "portrait")
	if missing := MissingFeatures(need, nil); len(missing) != 1 || missing[0] != featureScreenOrientation {
		t.Fatalf("portrait must require screen-orientation: %v", missing)
	}
	if missing := MissingFeatures(requiredBoxFeatures(nil, "landscape"), nil); len(missing) != 0 {
		t.Fatalf("landscape should work on existing images: %v", missing)
	}
}

func TestReportContentTypeChecksContainerBeforeUsingAudioHint(t *testing.T) {
	mp4 := append([]byte{0, 0, 0, 20}, []byte("ftypisom1234")...)
	if got := reportContentType(mp4, "audio/mp4"); got != "audio/mp4" {
		t.Fatalf("audio mp4: %s", got)
	}
	if got := reportContentType(mp4, "video/mp4"); got != "video/mp4" {
		t.Fatalf("video mp4: %s", got)
	}
	webm := append([]byte{0x1a, 0x45, 0xdf, 0xa3}, bytes.Repeat([]byte{0}, 16)...)
	if got := reportContentType(webm, "audio/webm;codecs=opus"); got != "audio/webm" {
		t.Fatalf("audio webm: %s", got)
	}
	if got := reportContentType([]byte("not media"), "audio/mp4"); got != "" {
		t.Fatalf("unverified type: %s", got)
	}
}
