package boxes

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode"
)

// reviewer_device.go — which device the reviewer views screens on, turned into which browser engine to check
// with before handing over.
//
// The same page can render differently on iPhone (WebKit) and Chrome (Chromium), and the box's default browser is
// Chromium: checking only there lets WebKit-only rendering bugs (such as animation frame flicker) reach the
// reviewer. One engine is picked, not both. Sources, in order:
//  1. Headers from the caller: a client that knows what the person is using sends them, e.g. the hosted worker
//     client sends the device the user is talking to the AI on.
//  2. The device recorded on this account's latest review report (the app attaches device.userAgent): the one
//     the person actually reviews on.
//
// With neither, nothing is said and the box's default Chromium applies.

const (
	// ReviewerUserAgentHeader is the User-Agent of the reviewer's device.
	ReviewerUserAgentHeader = "X-Psbx-Reviewer-User-Agent"
	// ReviewerPlatformHeader is the platform as the client sees it: ios, android, mac, win, linux, web.
	ReviewerPlatformHeader = "X-Psbx-Reviewer-Platform"
)

const (
	ReviewerFromClient     = "client"
	ReviewerFromLastReview = "lastReview"
)

// ReviewerDevice is the raw data about the reviewer's device.
type ReviewerDevice struct {
	Platform  string
	UserAgent string
}

func (d ReviewerDevice) empty() bool { return d.Platform == "" && d.UserAgent == "" }

// ReviewerView tells the AI which device the reviewer views on and which engine to check with before handing over.
type ReviewerView struct {
	Device string `json:"device"`
	Engine string `json:"engine"`
	Source string `json:"source"`
	Note   string `json:"note,omitempty"`
}

var reviewerPlatforms = map[string]bool{"ios": true, "android": true, "mac": true, "win": true, "linux": true, "web": true}

// CleanReviewerPlatform keeps only known platforms; anything else counts as not sent.
func CleanReviewerPlatform(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if reviewerPlatforms[v] {
		return v
	}
	return ""
}

// CleanReviewerUserAgent strips control characters and caps the length; it is only used to pick the engine and label the device.
func CleanReviewerUserAgent(v string) string {
	v = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(v))
	if len(v) > 512 {
		v = v[:512]
	}
	return v
}

func uaHas(ua string, parts ...string) bool {
	for _, p := range parts {
		if strings.Contains(ua, p) {
			return true
		}
	}
	return false
}

// ReviewerEngine returns webkit, gecko or chromium, or "" when it cannot tell.
// Every browser on iOS (including Chrome and Firefox for iPhone) and the app's WKWebView is WebKit; the Android
// app's WebView and the desktop Electron app are Chromium.
func ReviewerEngine(d ReviewerDevice) string {
	switch d.Platform {
	case "ios":
		return "webkit"
	case "android", "mac", "win", "linux":
		return "chromium"
	}
	ua := d.UserAgent
	switch {
	case ua == "":
		return ""
	case uaHas(ua, "iPhone", "iPad", "iPod"):
		return "webkit"
	case uaHas(ua, "Firefox/"):
		return "gecko"
	case uaHas(ua, "Safari/") && !uaHas(ua, "Chrome/", "Chromium/", "Edg/", "OPR/", "Android"):
		return "webkit"
	}
	return "chromium"
}

// reviewerDeviceLabel is the human-readable device name, e.g. "iPhone app", "iPhone Safari", "Windows Chrome".
func reviewerDeviceLabel(d ReviewerDevice) string {
	ua := d.UserAgent
	var os string
	switch {
	case uaHas(ua, "iPad"):
		os = "iPad"
	case d.Platform == "ios" || uaHas(ua, "iPhone", "iPod"):
		os = "iPhone"
	case d.Platform == "android" || uaHas(ua, "Android"):
		os = "Android"
	case d.Platform == "mac" || uaHas(ua, "Macintosh"):
		os = "Mac"
	case d.Platform == "win" || uaHas(ua, "Windows"):
		os = "Windows"
	case d.Platform == "linux" || uaHas(ua, "Linux"):
		os = "Linux"
	default:
		os = "unknown device"
	}
	switch d.Platform {
	case "ios", "android":
		return os + " app"
	case "mac", "win", "linux":
		return os + " desktop app"
	}
	switch {
	case ua == "":
		return os
	case uaHas(ua, "CriOS/", "Chrome/") && !uaHas(ua, "Edg/", "EdgiOS/", "OPR/"):
		return os + " Chrome"
	case uaHas(ua, "Edg/", "EdgiOS/"):
		return os + " Edge"
	case uaHas(ua, "FxiOS/", "Firefox/"):
		return os + " Firefox"
	case uaHas(ua, "Safari/"):
		return os + " Safari"
	}
	return os + " browser"
}

// reviewerNote explains how to check only when the engine is not the box's default Chromium.
func reviewerNote(device, engine string) string {
	switch engine {
	case "webkit":
		return "The person reviews on " + device + ", which renders with WebKit. The box's default browser (Chromium, also behind sandbox_shot) misses WebKit-only rendering bugs such as animation glitches, so check screens and animations in WebKit before handing over, not in Chromium as well: " +
			"npx -y playwright@1.56.0 screenshot --browser webkit --device \"iPhone 15\" <url> shot.png, or a Playwright webkit script with recordVideo for motion (the box already has the browser)."
	case "gecko":
		return "The person reviews on " + device + ", which renders with Gecko. The box's default browser (Chromium, also behind sandbox_shot) misses Firefox-only rendering bugs, so check screens and animations in Firefox before handing over, not in Chromium as well: " +
			"npx -y playwright@1.56.0 screenshot --browser firefox <url> shot.png (the box already has the browser)."
	}
	return ""
}

// Reviewer returns which engine this account's reviewer views screens with; what the client sends wins, otherwise
// the latest review report is used. It returns nil when it cannot tell.
func (s *Service) Reviewer(ctx context.Context, tenantID string, fromClient ReviewerDevice) *ReviewerView {
	d, source := fromClient, ReviewerFromClient
	if d.empty() && s.store != nil && tenantID != "" {
		ua, err := s.store.lastReviewerUserAgent(ctx, tenantID)
		if err != nil || ua == "" {
			return nil
		}
		d, source = ReviewerDevice{UserAgent: CleanReviewerUserAgent(ua)}, ReviewerFromLastReview
	}
	engine := ReviewerEngine(d)
	if engine == "" {
		return nil
	}
	device := reviewerDeviceLabel(d)
	return &ReviewerView{Device: device, Engine: engine, Source: source, Note: reviewerNote(device, engine)}
}

// lastReviewerUserAgent is the User-Agent on the latest review report with a device sent by this account's own
// person (reports on boxes and on designs both count; reports from testers a version was sent to are other people's devices).
func (st *Store) lastReviewerUserAgent(ctx context.Context, tenantID string) (string, error) {
	var ua string
	err := st.db.QueryRowContext(ctx, `SELECT report->'device'->>'userAgent' FROM box_messages
		WHERE tenant_id=$1 AND sender='human' AND report_id IS NOT NULL AND COALESCE(report->'device'->>'userAgent', '') <> ''
		ORDER BY at DESC LIMIT 1`, tenantID).Scan(&ua)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return ua, err
}
