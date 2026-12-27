// Shared by the app's native WebView and "use it" in a browser (review-capture.js in the product page): the small
// piece injected into the product page that only describes actions.
// Kept in its own file so the product page's review-capture.js does not bundle Capacitor along with it.
// The child page only describes actions. It cannot call App APIs or read the App's session.
// Passwords, payment fields, one-time codes and URL query strings never enter the log.
export const REVIEW_TELEMETRY = `(() => {
  if (window.__psbxReviewDrain) return;
  const queue = []; let dropped = 0;
  const add = (event) => {
    if (queue.length >= 3000) { queue.shift(); dropped++; }
    queue.push({ ...event, at: Date.now(), url: location.origin + location.pathname });
  };
  const label = (el) => {
    if (!el || !el.tagName) return '';
    const id = el.id && /^[a-zA-Z0-9_-]{1,64}$/.test(el.id) ? '#' + el.id : '';
    return el.tagName.toLowerCase() + id;
  };
  document.addEventListener('click', (event) => add({kind:'tap', target: label(event.target)}), true);
  document.addEventListener('change', (event) => {
    const el = event.target;
    if (!el || !el.tagName) return;
    const sensitive = el.type === 'password' || /^(?:cc-|one-time-code)/.test(el.autocomplete || '') || /pass|token|secret|card|otp|code/i.test(el.name || '');
    add({kind:'change', target:label(el), value: sensitive ? '[hidden]' : String(el.value || '').slice(0,500)});
  }, true);
  window.addEventListener('error', (event) => add({kind:'error', message:String(event.message || '').slice(0,300)}));
  window.addEventListener('popstate', () => add({kind:'navigation'}));
  // The laser pointer (pageLaser in components/common/review/laser.ts) writes each stroke into the same log
  window.__psbxReviewAdd = add;
  // Page status: each hand-over of the activity log ends with one psbx-status entry (ParallelPreview strips it and
  // does not record it); when the system closes the product page it goes into the log (reviewPageLog).
  // Observe only: the longest main-thread stall in this span, how many audio captures (microphone) the page still has
  // open, and how large the page is.
  let beat = Date.now(), gap = 0;
  setInterval(() => { const now = Date.now(); gap = Math.max(gap, now - beat); beat = now; }, 250);
  // Patched on MediaDevices.prototype: WebKit discards and recreates the navigator.mediaDevices object, so anything
  // attached to it disappears within seconds.
  let streams = [];
  const media = window.MediaDevices && window.MediaDevices.prototype;
  if (media && typeof media.getUserMedia === 'function') {
    const getUserMedia = media.getUserMedia;
    media.getUserMedia = function (constraints) { return getUserMedia.call(this, constraints).then((stream) => { streams.push(stream); return stream; }); };
  }
  const status = () => {
    streams = streams.filter((stream) => stream.getTracks().some((track) => track.readyState === 'live'));
    const mic = streams.flatMap((stream) => stream.getAudioTracks()).filter((track) => track.readyState === 'live');
    const value = {kind:'psbx-status', at: Date.now(), gap, vis: document.visibilityState, mic: mic.length, micMuted: mic.filter((track) => track.muted).length,
      nodes: document.getElementsByTagName('*').length, path: location.pathname.slice(0, 80)};
    gap = 0;
    return value;
  };
  window.__psbxReviewDrain = () => { const events = queue.splice(0); if (dropped) { events.unshift({kind:'dropped',count:dropped}); dropped=0; } events.push(status()); return events; };
})();`;
