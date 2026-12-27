package box

import (
	"io"
	"net/http"
	"regexp"
	"strings"
)

// review.go — using a version in an ordinary browser (feature review-hello).
//
// The ParallelPreview app's /use page opens the scene URL (the product) in an iframe at the top, with record, screenshot
// and done buttons below it, the same page as in the native app. Each time the iframe loads a page, the app page greets
// it (postMessage {psbx: 'review-app', type: 'hello'}). A small loader, injected here into every HTML page alongside the
// bridge, receives the greeting and loads review-capture.js from the greeting app's origin: it reports the actions taken,
// draws the current screen when the app page asks for a screenshot, and records the page structure with rrweb while
// recording.
//
// - Every page waits for the app page to greet it, so a new page still connects when the product moves from one of the
//   box's web services to another (a different origin) or changes its own URL while loading.
// - Only the window framing this page (window.parent) is trusted, and only from the app's own origins
//   (https://app.parallelpreview.com for the hosted app; self-hosted servers set SBX_APP_ORIGINS): another site that
//   embeds the product and sends the same message gets no action log.
// - Nothing loads for someone not inside the app page: opening the product URL directly costs no extra request. The
//   greeting carries no token, so the product page never sees any of the app's credentials.
// - The loader is deferred, so it always runs before the page's load event; the app page greets on the iframe's load,
//   so there is no window in which the greeting is missed.
// - The real code lives on the app's origin and deploys with the web app; boxd only carries this short loader, so
//   changing it does not require a new box image.
// - When the product forbids being embedded (X-Frame-Options, CSP frame-ancestors; Django and Rails do by default), the
//   iframe would show an error page: the scene URL instead allows embedding only by itself and the app's origins
//   (allowReviewFraming), so other sites still cannot embed it.

const reviewPath = "/_sbx/review.js"

// reviewTag is injected into HTML together with bridgeTag. It uses src rather than inline code so it still loads when the page's CSP allows only self.
const reviewTag = `<script src="` + reviewPath + `" defer></script>`

// defaultAppOrigins is the hosted app's origin. Self-hosted servers replace it with their own through SetAppOrigins.
var defaultAppOrigins = []string{"https://app.parallelpreview.com"}

// reviewScript and reviewFrameAncestors are computed from the app origins (SetAppOrigins).
var reviewScript, reviewFrameAncestors string

func init() { SetAppOrigins(nil) }

// SetAppOrigins sets the app origins (like http://localhost:8080) that may embed the scene and load the review toolbar;
// with none, the hosted app's origin is used. boxd calls it once at startup from SBX_APP_ORIGINS and never again.
func SetAppOrigins(origins []string) {
	var clean []string
	for _, o := range origins {
		if o = strings.TrimRight(strings.TrimSpace(o), "/"); appOriginRe.MatchString(o) {
			clean = append(clean, o)
		}
	}
	if len(clean) == 0 {
		clean = defaultAppOrigins
	}
	quoted := make([]string, len(clean))
	for i, o := range clean {
		quoted[i] = "'" + o + "'"
	}
	reviewScript = reviewScriptHead + "  var APPS = [" + strings.Join(quoted, ", ") + "];\n" + reviewScriptTail
	reviewFrameAncestors = "frame-ancestors 'self' " + strings.Join(clean, " ")
}

// appOriginRe accepts only a plain scheme://host[:port]: no wildcards, paths or quotes.
var appOriginRe = regexp.MustCompile(`^https?://[A-Za-z0-9.-]+(:[0-9]{1,5})?$`)

const reviewScriptHead = `(function () {
  if (window.__psbxReviewLoader || window.parent === window) return;
  window.__psbxReviewLoader = true;
`

const reviewScriptTail = `  window.addEventListener('message', function hello(event) {
    var data = event.data;
    if (event.source !== window.parent || APPS.indexOf(event.origin) < 0 || !data || data.psbx !== 'review-app' || data.type !== 'hello') return;
    window.removeEventListener('message', hello);
    var script = document.createElement('script');
    script.src = event.origin + '/review-capture.js';
    script.async = true;
    (document.head || document.documentElement).appendChild(script);
  });
})();`

func (b *Box) handleReviewScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, reviewScript)
}

// reviewFrameAncestors (computed above) lists the sources allowed to embed the scene URL: the product itself, plus the
// app's /use page (the same origins the loader trusts).

var frameAncestorsRe = regexp.MustCompile(`(?i)(^|;)\s*frame-ancestors[^;]*`)

// allowReviewFraming rewrites the headers in a product response that forbid embedding. A product that does not forbid
// it is left alone (no restrictions are added). X-Frame-Options is removed in favor of a frame-ancestors allowing only
// the product and the app; a frame-ancestors in the CSP is replaced with the same list.
func allowReviewFraming(h http.Header) {
	policies := h.Values("Content-Security-Policy")
	xfo := h.Get("X-Frame-Options") != ""
	rewrote := false
	for i, policy := range policies {
		if frameAncestorsRe.MatchString(policy) {
			policies[i] = frameAncestorsRe.ReplaceAllString(policy, "${1} "+reviewFrameAncestors)
			rewrote = true
		}
	}
	if !xfo && !rewrote {
		return
	}
	h.Del("X-Frame-Options")
	h.Del("Content-Security-Policy")
	for _, policy := range policies {
		h.Add("Content-Security-Policy", strings.TrimSpace(policy))
	}
	if !rewrote {
		h.Add("Content-Security-Policy", reviewFrameAncestors)
	}
}
