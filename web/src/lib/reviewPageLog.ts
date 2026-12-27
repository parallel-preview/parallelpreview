import type { ReviewPageEvent } from './nativeReview';

// The current state of the ParallelPreview page itself: foreground or background, how long since it last came to the
// foreground, and how many of its own audio captures (microphone) are open and how many are muted.
// Logged together with a product page closed by the system, to tell whether the app was reclaimed in the background or
// something went wrong in the foreground. Observe only: getUserMedia returns exactly what it did.
export interface ReviewAppState { visibility: string; visibleForMs: number; mic: number; micMuted: number }

let visibleSince = Date.now();
let streams: MediaStream[] = [];
if (typeof document !== 'undefined') {
  document.addEventListener('visibilitychange', () => { if (document.visibilityState === 'visible') visibleSince = Date.now(); });
}
// Patched on MediaDevices.prototype: WebKit discards and recreates the navigator.mediaDevices object, so anything
// attached to it disappears within seconds.
const media = typeof MediaDevices === 'undefined' ? undefined : MediaDevices.prototype;
if (media && typeof media.getUserMedia === 'function') {
  const getUserMedia = media.getUserMedia;
  media.getUserMedia = function (this: MediaDevices, constraints?: MediaStreamConstraints) {
    return getUserMedia.call(this, constraints).then((stream) => { streams.push(stream); return stream; });
  };
}

export function reviewAppState(now = Date.now()): ReviewAppState {
  streams = streams.filter((stream) => stream.getTracks().some((track) => track.readyState === 'live'));
  const mic = streams.flatMap((stream) => stream.getAudioTracks()).filter((track) => track.readyState === 'live');
  return { visibility: typeof document === 'undefined' ? '-' : document.visibilityState, visibleForMs: now - visibleSince, mic: mic.length, micMuted: mic.filter((track) => track.muted).length };
}

// Writes native product page lifecycle events to the log (the shell captures the console and sends it to the host
// app's log service), always prefixed [NativeReview] so they are easy to find.
// app: the ParallelPreview page's own state (ps = foreground visible / background hidden, psVisibleFor = how long since
// it came to the foreground, psMic = audio captures open / muted).
// event.pageStatus: the product page's latest report (pageAge = how long before the event, pageGap = longest
// main-thread stall in that span, pageMic = the product page's own audio captures open / muted).
export function pageEventLine(event: ReviewPageEvent, boxId: string, reviewId: string | undefined, recordingSeconds: number | undefined, app?: ReviewAppState): string {
  const fields = [`box=${boxId}`, `review=${reviewId || '-'}`, `recording=${recordingSeconds === undefined ? '-' : `${Math.round(recordingSeconds)}s`}`,
    `sinceOpen=${Math.round(event.sinceOpenMs / 1000)}s`, `availMB=${event.availableMemoryMB ?? '-'}`, `url=${event.url}`];
  if (event.count !== undefined) fields.push(`count=${event.count}`);
  if (event.type) fields.push(`type=${event.type}`);
  if (event.didCrash !== undefined) fields.push(`didCrash=${event.didCrash}`);
  if (event.reason) fields.push(`reason=${event.reason}`);
  if (app) fields.push(`ps=${app.visibility}`, `psVisibleFor=${Math.round(app.visibleForMs / 1000)}s`, `psMic=${app.mic}/${app.micMuted}`);
  const page = event.pageStatus;
  if (page) {
    fields.push(`pageAge=${((event.at - page.receivedAt) / 1000).toFixed(1)}s`, `pageGap=${page.gap}ms`, `pageVis=${page.vis}`,
      `pageMic=${page.mic}/${page.micMuted}`, `pageNodes=${page.nodes}`, `pagePath=${page.path}`);
  }
  return `[NativeReview] product page ${event.kind} ${fields.join(' ')}`;
}

// Being closed by the system is logged as an error, everything else as a warning; printing to the console is what
// sends it (the shell captures the console).
export function logPageEvent(event: ReviewPageEvent, boxId: string, reviewId: string | undefined, recordingSeconds: number | undefined): void {
  const line = pageEventLine(event, boxId, reviewId, recordingSeconds, reviewAppState());
  if (event.kind === 'terminated') console.error(line);
  else console.warn(line);
}
