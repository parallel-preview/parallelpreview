package boxes

import (
	"context"
	"strings"
	"testing"
)

const (
	uaIPhoneSafari  = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.6 Mobile/15E148 Safari/604.1"
	uaIPhoneChrome  = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/141.0 Mobile/15E148 Safari/604.1"
	uaMacSafari     = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.6 Safari/605.1.15"
	uaMacChrome     = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36"
	uaAndroidChrome = "Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Mobile Safari/537.36"
	uaWinFirefox    = "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:144.0) Gecko/20100101 Firefox/144.0"
	uaWinEdge       = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36 Edg/141.0.0.0"
)

func TestReviewerEngine(t *testing.T) {
	cases := []struct {
		name   string
		device ReviewerDevice
		engine string
		label  string
	}{
		{"iOS app", ReviewerDevice{Platform: "ios", UserAgent: uaIPhoneSafari}, "webkit", "iPhone app"},
		{"iOS app without UA", ReviewerDevice{Platform: "ios"}, "webkit", "iPhone app"},
		{"Android app", ReviewerDevice{Platform: "android", UserAgent: uaAndroidChrome}, "chromium", "Android app"},
		{"Mac desktop app", ReviewerDevice{Platform: "mac"}, "chromium", "Mac desktop app"},
		{"iPhone Safari", ReviewerDevice{Platform: "web", UserAgent: uaIPhoneSafari}, "webkit", "iPhone Safari"},
		{"Chrome on iPhone is WebKit", ReviewerDevice{Platform: "web", UserAgent: uaIPhoneChrome}, "webkit", "iPhone Chrome"},
		{"Mac Safari", ReviewerDevice{UserAgent: uaMacSafari}, "webkit", "Mac Safari"},
		{"Mac Chrome", ReviewerDevice{UserAgent: uaMacChrome}, "chromium", "Mac Chrome"},
		{"Android browser", ReviewerDevice{Platform: "web", UserAgent: uaAndroidChrome}, "chromium", "Android Chrome"},
		{"Windows Firefox", ReviewerDevice{UserAgent: uaWinFirefox}, "gecko", "Windows Firefox"},
		{"Windows Edge", ReviewerDevice{UserAgent: uaWinEdge}, "chromium", "Windows Edge"},
		{"nothing known", ReviewerDevice{Platform: "web"}, "", ""},
	}
	for _, c := range cases {
		if got := ReviewerEngine(c.device); got != c.engine {
			t.Errorf("%s: engine %q, want %q", c.name, got, c.engine)
		}
		if c.engine == "" {
			continue
		}
		if got := reviewerDeviceLabel(c.device); got != c.label {
			t.Errorf("%s: label %q, want %q", c.name, got, c.label)
		}
	}
}

func TestReviewerFromClient(t *testing.T) {
	svc := &Service{}
	rv := svc.Reviewer(context.Background(), "t1", ReviewerDevice{Platform: "ios", UserAgent: uaIPhoneSafari})
	if rv == nil || rv.Engine != "webkit" || rv.Source != ReviewerFromClient || rv.Device != "iPhone app" {
		t.Fatalf("iOS client: %+v", rv)
	}
	if !strings.Contains(rv.Note, "WebKit") || !strings.Contains(rv.Note, "--browser webkit") {
		t.Fatalf("WebKit note should say how to check in WebKit: %q", rv.Note)
	}
	// Boxes use Chromium by default: no extra note
	rv = svc.Reviewer(context.Background(), "t1", ReviewerDevice{Platform: "android"})
	if rv == nil || rv.Engine != "chromium" || rv.Note != "" {
		t.Fatalf("Android client: %+v", rv)
	}
	// Nothing sent and no store to look up: no note
	if rv := svc.Reviewer(context.Background(), "t1", ReviewerDevice{}); rv != nil {
		t.Fatalf("no device: %+v", rv)
	}
}

func TestCleanReviewerInput(t *testing.T) {
	if got := CleanReviewerPlatform(" iOS "); got != "ios" {
		t.Errorf("platform %q", got)
	}
	if got := CleanReviewerPlatform("playstation"); got != "" {
		t.Errorf("unknown platform kept: %q", got)
	}
	if got := CleanReviewerUserAgent("a\nb\x00c"); got != "abc" {
		t.Errorf("control chars kept: %q", got)
	}
	if got := CleanReviewerUserAgent(strings.Repeat("x", 600)); len(got) != 512 {
		t.Errorf("length %d", len(got))
	}
}
