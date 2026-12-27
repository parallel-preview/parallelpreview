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
  // The longest main-thread stall in this span, how many audio captures (microphone) the page still has open, since
  // when it has been listening, and how large the page is.
  let beat = Date.now(), gap = 0;
  setInterval(() => { const now = Date.now(); gap = Math.max(gap, now - beat); beat = now; }, 250);
  // The product's open microphones (including copies it made) -> whether the product itself wants each on (track.enabled).
  // While hears is false (the reviewer is telling the AI what to change) these microphones receive silence: the product
  // doesn't stop or change anything, the enabled it reads is still what it set, and it listens again once switched back.
  const mics = new Map(), trackProto = window.MediaStreamTrack && window.MediaStreamTrack.prototype;
  const enabled = trackProto && Object.getOwnPropertyDescriptor(trackProto, 'enabled');
  let hears = true, micSince = 0;
  const micLive = () => { mics.forEach((_, track) => { if (track.readyState !== 'live') mics.delete(track); }); return [...mics.keys()]; };
  // When the product started listening (0 when it isn't); starting and stopping tell review-capture.js on the same page
  // to hand it over at once instead of waiting for the next second
  const listening = () => {
    const now = micLive().some((track) => mics.get(track));
    if (now === !!micSince) return;
    micSince = now ? Date.now() : 0;
    window.dispatchEvent(new Event('psbx-mic'));
  };
  const hold = (track, on) => { mics.set(track, on); if (enabled) enabled.set.call(track, on && hears); listening(); };
  if (enabled) {
    Object.defineProperty(trackProto, 'enabled', { configurable: true, enumerable: true,
      get() { return mics.has(this) ? mics.get(this) : enabled.get.call(this); },
      set(on) { if (mics.has(this)) hold(this, !!on); else enabled.set.call(this, on); } });
    const stop = trackProto.stop, cloneTrack = trackProto.clone, cloneStream = window.MediaStream.prototype.clone;
    trackProto.stop = function () { stop.call(this); listening(); };
    trackProto.clone = function () { const copy = cloneTrack.call(this); if (mics.has(this)) hold(copy, mics.get(this)); return copy; };
    window.MediaStream.prototype.clone = function () {
      const copy = cloneStream.call(this), from = this.getAudioTracks();
      copy.getAudioTracks().forEach((track, index) => { if (mics.has(from[index])) hold(track, mics.get(from[index])); });
      return copy;
    };
    window.__psbxReviewHear = (on) => { hears = !!on; micLive().forEach((track) => enabled.set.call(track, mics.get(track) && hears)); };
  }
  // Patched on MediaDevices.prototype: WebKit discards and recreates the navigator.mediaDevices object, so anything
  // attached to it disappears within seconds.
  const media = window.MediaDevices && window.MediaDevices.prototype;
  if (media && typeof media.getUserMedia === 'function') {
    const getUserMedia = media.getUserMedia;
    media.getUserMedia = function (constraints) { return getUserMedia.call(this, constraints).then((stream) => { stream.getAudioTracks().forEach((track) => hold(track, true)); return stream; }); };
  }
  const status = () => {
    listening();
    const mic = micLive();
    const value = {kind:'psbx-status', at: Date.now(), gap, vis: document.visibilityState, mic: mic.length, micMuted: mic.filter((track) => track.muted).length,
      ...(enabled ? { micSince, hears } : {}), nodes: document.getElementsByTagName('*').length, path: location.pathname.slice(0, 80)};
    gap = 0;
    return value;
  };
  window.__psbxReviewDrain = () => { const events = queue.splice(0); if (dropped) { events.unshift({kind:'dropped',count:dropped}); dropped=0; } events.push(status()); return events; };
})();`;
