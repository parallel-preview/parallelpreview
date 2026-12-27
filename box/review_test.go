package box

import (
	"encoding/json"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// reviewLoaderHarness runs the loader in node on a fake window: once for an unframed page, once for greetings from
// others, and once for a greeting from the app page.
const reviewLoaderHarness = `
const vm = require('node:vm');
const script = require('node:fs').readFileSync(0, 'utf8');
function page(framed) {
  const listeners = new Set();
  const loaded = [];
  const window = {
    addEventListener: (type, fn) => { if (type === 'message') listeners.add(fn); },
    removeEventListener: (type, fn) => { if (type === 'message') listeners.delete(fn); },
  };
  window.parent = framed ? {} : window;
  const document = { createElement: () => ({}), head: { appendChild: (el) => loaded.push(el.src) } };
  vm.runInNewContext(script, { window, document });
  const send = (source, origin, data) => [...listeners].forEach((fn) => fn({ source, origin, data }));
  return { parent: window.parent, send, loaded, listening: () => listeners.size };
}
const hello = { psbx: 'review-app', type: 'hello' };
const top = page(false);
const other = page(true);
other.send(other.parent, 'https://evil.example', hello);
other.send({}, 'https://app.example.com', hello);
other.send(other.parent, 'https://app.example.com', { psbx: 'review-app', type: 'shot' });
other.send(other.parent, 'https://app.example.com', null);
const greeted = page(true);
greeted.send(greeted.parent, 'https://app.example.org', hello);
greeted.send(greeted.parent, 'https://app.example.org', hello);
console.log(JSON.stringify({ topListens: top.listening(), ignored: other.loaded, loaded: greeted.loaded, listensAfter: greeted.listening() }));
`

// review-capture.js loads only when the product page is framed by the app's /use page and the app page greets it; it
// loads from the greeting app's origin, once per page. A page opened directly does not listen for messages, and
// messages from other sites, from windows other than the parent, or that are not greetings are ignored. Runs only
// where node is available (in the box).
func TestReviewLoaderLoadsCaptureWhenTheAppPageGreets(t *testing.T) {
	defer SetAppOrigins(nil)
	SetAppOrigins([]string{"https://app.example.com", "https://app.example.org"})
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node to run the loader")
	}
	cmd := exec.Command(node, "-e", reviewLoaderHarness)
	cmd.Stdin = strings.NewReader(reviewScript)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("node: %v %s", err, out)
	}
	var got struct {
		TopListens   int      `json:"topListens"`
		Ignored      []string `json:"ignored"`
		Loaded       []string `json:"loaded"`
		ListensAfter int      `json:"listensAfter"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got.TopListens != 0 {
		t.Fatal("a product page opened directly must not listen for messages")
	}
	if len(got.Ignored) != 0 {
		t.Fatalf("messages from others loaded %v", got.Ignored)
	}
	if !slices.Equal(got.Loaded, []string{"https://app.example.org/review-capture.js"}) || got.ListensAfter != 0 {
		t.Fatalf("a greeting from the app page loads review-capture.js once from its origin: %v (still listening: %d)", got.Loaded, got.ListensAfter)
	}
}

// Using a version in a browser opens the product in the app's iframe: headers in which the product forbids embedding
// are changed to allow only the product and the app; products that do not forbid it get no restrictions.
func TestAllowReviewFraming(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      http.Header
		wantXFO string
		wantCSP []string
	}{
		{"not forbidden is left alone", http.Header{"Content-Security-Policy": {"default-src 'self'"}}, "", []string{"default-src 'self'"}},
		{"X-Frame-Options becomes frame-ancestors", http.Header{"X-Frame-Options": {"DENY"}}, "", []string{reviewFrameAncestors}},
		{"CSP frame-ancestors replaced, the rest kept", http.Header{"Content-Security-Policy": {"default-src 'self'; frame-ancestors 'none'; img-src *"}},
			"", []string{"default-src 'self'; " + reviewFrameAncestors + "; img-src *"}},
		{"frame-ancestors first", http.Header{"X-Frame-Options": {"SAMEORIGIN"}, "Content-Security-Policy": {"frame-ancestors 'self'"}}, "", []string{reviewFrameAncestors}},
	} {
		h := tc.in.Clone()
		allowReviewFraming(h)
		if got := h.Get("X-Frame-Options"); got != tc.wantXFO {
			t.Fatalf("%s: X-Frame-Options=%q", tc.name, got)
		}
		if got := h.Values("Content-Security-Policy"); strings.Join(got, "|") != strings.Join(tc.wantCSP, "|") {
			t.Fatalf("%s: CSP=%q, want %q", tc.name, got, tc.wantCSP)
		}
	}
}

// A self-hosted server sets its own app origin: the loader and frame-ancestors trust only it. Malformed origins are
// dropped, and if none remain the hosted app's origin is used.
func TestSetAppOrigins(t *testing.T) {
	defer SetAppOrigins(nil)
	SetAppOrigins([]string{" http://localhost:8080/ ", "javascript:alert(1)", "https://*.evil.com"})
	if !strings.Contains(reviewScript, "var APPS = ['http://localhost:8080'];") || reviewFrameAncestors != "frame-ancestors 'self' http://localhost:8080" {
		t.Fatalf("script %q\nancestors %q", reviewScript, reviewFrameAncestors)
	}
	SetAppOrigins([]string{"nope"})
	if !strings.Contains(reviewFrameAncestors, "https://app.parallelpreview.com") || strings.Contains(reviewScript, "localhost") {
		t.Fatalf("empty list should fall back to the hosted app: %q", reviewFrameAncestors)
	}
}
