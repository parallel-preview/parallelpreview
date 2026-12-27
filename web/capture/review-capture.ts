import { record } from '@rrweb/record';
import { installReviewLaser, pageLaser, recordScrollAnchors, replayInputMasking, shootViewport } from '@parallelpreview/review/capture';
import { REVIEW_TELEMETRY } from '../src/lib/reviewTelemetry';
import { isAppToPage, type PageToApp } from '../src/lib/reviewFrameProtocol';

// review-capture.js runs on the product page (the box URL). The plugin host doesn't load it: it is declared in the plugin's
// webBuilds, built as an IIFE when the app is bundled and served from the root of the app's domain (uploaded with a short cache);
// its imports resolve to the shell the same way as the public pages. ParallelPreview's "use it" page opens the product in an iframe
// and greets it on every page load; /_sbx/review.js, which boxd injects into every HTML page, receives the greeting (older box
// images instead look for psbx-review in the URL fragment) and only then loads this script from the ParallelPreview domain.
// It does just three things, all for the ParallelPreview page wrapping it: the event log, drawing the current screen as an image
// when that page asks for a screenshot, and recording the page structure with rrweb while audio is recording
// (replay, played into a video by Chromium inside the box after sending). Audio recording, speech-to-text, circling and sending
// all happen on the ParallelPreview page; the review token never enters the product page.

type Win = Window & { __psbxReviewCapture?: boolean; __psbxReviewDrain?: () => unknown[] };

function start() {
  const win = window as Win;
  if (win.__psbxReviewCapture) return;
  // Only talk to pages on the ParallelPreview domain this script was loaded from
  const script = document.currentScript as HTMLScriptElement | null;
  const appOrigin = script?.src ? new URL(script.src).origin : '';
  // Only run inside ParallelPreview's "use it" page: do nothing when opened as a full page (e.g. a new tab opened from the iframe).
  if (!appOrigin || window.parent === window) return;
  const ancestor = window.location.ancestorOrigins?.[0];
  if (ancestor && ancestor !== appOrigin) return;
  win.__psbxReviewCapture = true;

  // Send only to the page wrapping this one, and only if it is on the ParallelPreview domain; when another site embeds it these
  // messages can't be delivered.
  const send = (message: PageToApp) => window.parent.postMessage(message, appOrigin);

  // The same event log as the app's native WebView; if the page's CSP forbids eval, only audio and screenshots are recorded.
  try { new Function(REVIEW_TELEMETRY)(); } catch { /* telemetry is optional */ }

  let connected = false;
  // Scroll attributes stored temporarily while copying must not be cleared early by another screenshot.
  let shotQueue: Promise<void> = Promise.resolve();
  // features: what this version of the product page can do (laser: laser pointer). Older review-capture.js versions don't send it,
  // so the ParallelPreview page hides that button.
  const hello = () => send({ psbx: 'review-page', type: 'hello', features: ['laser'] });
  hello();
  // The ParallelPreview page starts listening for the greeting after the iframe's load event; this script often runs before load,
  // so greet again on load.
  if (document.readyState !== 'complete') window.addEventListener('load', hello, { once: true });
  const greeting = window.setInterval(() => { if (connected) window.clearInterval(greeting); else hello(); }, 500);

  // replay: starts when the ParallelPreview page starts recording audio, and on finish stops and hands over the last batch.
  // Scroll anchors (recordScrollAnchors) start and stop with it.
  let stopReplay: (() => void) | undefined;
  let replayQueue: unknown[] = [];
  const flushReplay = () => {
    if (!replayQueue.length) return;
    send({ psbx: 'review-page', type: 'replay', events: replayQueue });
    replayQueue = [];
  };
  const startReplay = () => {
    if (stopReplay) return;
    try {
      stopReplay = record({
        emit: (event) => { replayQueue.push(event); },
        ...replayInputMasking,
        sampling: { mousemove: 50, scroll: 150, input: 'last' },
        inlineStylesheet: true,
        recordCanvas: false,
      }) || undefined;
      if (stopReplay) {
        const stopRecord = stopReplay, anchors = recordScrollAnchors(record);
        stopReplay = () => { anchors.stop(); stopRecord(); };
      }
    } catch { stopReplay = undefined; /* replay is optional; voice, screenshots and telemetry still work */ }
  };
  const endReplay = () => {
    stopReplay?.();
    stopReplay = undefined;
    flushReplay();
  };

  const flushEvents = () => {
    if (!connected || !win.__psbxReviewDrain) return;
    const events = win.__psbxReviewDrain();
    if (events.length) send({ psbx: 'review-page', type: 'events', events });
  };
  window.setInterval(() => {
    if (connected) flushReplay();
    flushEvents();
  }, 1000);
  // Navigation inside the product: hand over this page's last events and changes first; the next page continues from a full snapshot.
  window.addEventListener('pagehide', () => { flushEvents(); if (connected) flushReplay(); });
  // The product starts or stops listening: hand it over at once, since the review page goes on to ask who the speech is for (lib/reviewTalk.ts).
  window.addEventListener('psbx-mic', flushEvents);

  window.addEventListener('message', (event) => {
    if (event.source !== window.parent || event.origin !== appOrigin || !isAppToPage(event.data)) return;
    connected = true;
    const data = event.data;
    if (data.type === 'replay') {
      if (data.on) startReplay(); else endReplay();
    } else if (data.type === 'laser') {
      // The laser pointer draws on the product page's own SVG, so rrweb records it and screenshots capture it (laser.ts in the review package)
      pageLaser(window, installReviewLaser);
      (window as Window & { __psbxReviewLaser?: (on: boolean) => void }).__psbxReviewLaser?.(data.on);
    } else if (data.type === 'hear') {
      (window as Window & { __psbxReviewHear?: (on: boolean) => void }).__psbxReviewHear?.(data.on);
    } else if (data.type === 'shot') {
      shotQueue = shotQueue.then(shootViewport).then((image) => send({ psbx: 'review-page', type: 'shot', id: data.id, image }),
        (error) => send({ psbx: 'review-page', type: 'shot', id: data.id, error: String(error && error.message || error) }));
    }
  });
}

start();
