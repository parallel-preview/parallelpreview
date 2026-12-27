import { PAPER_WHITE } from '../theme';
import type { BoxSummary } from '../api/types';
import { nativeReview, nativeReviewAvailable, rectOf, type ReviewPageEvent, type ReviewPageStatus, type ReviewRect } from './nativeReview';
import { currentPlatform } from './platform';
import { isPageToApp, reviewFrameUrl, type AppToPage } from './reviewFrameProtocol';
import type { RecordingSource } from '../shell';
import { reviewLaserScript } from '../shell';

// The part of the "use it" page that opens the product at the top: in the app a native WebView laid over the stage,
// in an ordinary browser an iframe laid over the stage.
// The /use page (WebReview in ReviewUsePage) only knows this interface: open, the recording source, wrap-up before
// stopping, getting out of the way for circling, close.
// A product page can be opened ahead of time and hidden (preload): when the list or box page shows a web handover
// waiting for review it is loaded in advance (reviewWarm.ts); in the app, opening the same URL for "use it" reveals that
// page, and leaving parks it hidden again, so it never has to load from scratch each time.
// Whether a browser iframe may use the microphone is fixed the moment it loads and can't be granted or taken back later:
// the hidden preloaded copy gets none, "use it" swaps in a copy that does (scripts, images and sign-in were all made
// ready by the preload), and leaving closes it.

export interface ReviewSurface {
  // Opens this URL ahead of time, hidden (invisible, not clickable, not recorded); does nothing if already open.
  // Resolves when it has loaded (or failed to load, or was closed); pre-opened pages load one at a time, and this is
  // what lets the next one start (reviewWarm).
  preload(url: string): Promise<void>;
  // The product page for this URL is already open (loaded or loading): the box is awake, so "use it" need not wait for a wake-up.
  preloaded(url: string): boolean;
  open(stage: HTMLElement, url: string): Promise<void>;
  // Leaving "use it" while this version is still waiting for the person: the app hides it without closing; a browser
  // hides it and closes it once the last batch of the activity log is in.
  park(): void;
  source(): RecordingSource;
  // Before recording stops: ask the product page to stop replay and hand over the last batch (recorder.stop waits a
  // little before collecting).
  beforeStop(): void;
  // The product page sits above the "use it" page, so it has to be hidden while circling.
  visible(visible: boolean): Promise<void>;
  close(): Promise<void>;
  // The product page never responded (refuses embedding, or navigated to another site): recording continues, but
  // screenshots and screen video are unavailable for now. Subscribing delivers the current state once first.
  watchPage?(listener: (missing: boolean) => void): () => void;
  // Lifecycle of the app's native product page (reloaded after the system ended its process, full reload, memory
  // warning). The same events are also written in time order into the recording's activity log.
  watchPageEvents?(listener: (event: ReviewPageEvent) => void): () => void;
  // Laser pointer (components/common/review/laser.ts, drawn inside the product page): whether this page can use it
  // now (delivered once on subscribe), and the switch. After the product page navigates or reloads it is turned on
  // again if it was on.
  watchLaser(listener: (available: boolean) => void): () => void;
  laser(on: boolean): void;
  // Since when the product has been listening on the microphone (epoch ms, 0 when it isn't; given once on subscribing). Always 0 for a product page that can't do hear.
  watchMic(listener: (since: number) => void): () => void;
  // Whether the product hears: when off, the product's microphone receives silence and the screen works as usual (lib/reviewTalk.ts).
  hear(on: boolean): void;
}

// The product page's microphone: product pages in the app and in a browser hand over their page status (psbx-status) every second, all through seen.
// After the product navigates or reloads it is a new page: when the hears it reports differs from what is wanted, say it again.
function productMic(apply: (on: boolean) => void) {
  let hears = true, since = 0;
  const listeners = new Set<(since: number) => void>();
  const setSince = (value: number) => {
    if (since === value) return;
    since = value;
    listeners.forEach((listener) => listener(value));
  };
  return {
    seen: (status: { micSince?: number; hears?: boolean }) => {
      if (status.micSince === undefined) return;
      setSince(status.micSince);
      if (status.hears !== hears) apply(hears);
    },
    // This page is gone (navigated, reloaded, closed)
    gone: () => setSince(0),
    hear: (on: boolean) => { if (hears !== on) { hears = on; apply(on); } },
    watch: (listener: (since: number) => void) => {
      listeners.add(listener);
      listener(since);
      return () => { listeners.delete(listener); };
    },
  };
}

// The format written into the recording's activity log, the same shape as the product page's review telemetry events
// (kind, at, url).
const RECORDING_KIND: Record<ReviewPageEvent['kind'], string> = { terminated: 'page-terminated', navigation: 'page-load', memoryWarning: 'memory-warning' };
export function recordingEventOf(event: ReviewPageEvent): Record<string, unknown> {
  const { kind, ...rest } = event;
  return { ...rest, kind: RECORDING_KIND[kind] ?? kind };
}

// The page status the product page appends last when handing over its activity log (REVIEW_TELEMETRY's psbx-status):
// not an action, so not recorded.
function isPageStatus(item: unknown): item is Omit<ReviewPageStatus, 'receivedAt'> {
  return !!item && typeof item === 'object' && (item as { kind?: unknown }).kind === 'psbx-status';
}

export function reviewSurface(box: BoxSummary): ReviewSurface {
  return nativeReviewAvailable() ? nativeSurface() : frameSurface(box);
}

// The size of the product area on the "use it" page. Pre-opened product pages are laid out at this size so nothing
// has to relayout when they are revealed.
// Remembered once measured during use (only reused for the same window size); before the first use it is estimated
// from the window minus the top safe area and the button row below.
const STAGE_SIZE_KEY = 'psbx.reviewStageSize.v1';
// UseControls: top border, one transcript line, one row of buttons (excluding the bottom safe area, measured separately)
const CONTROLS_HEIGHT = 69;
type StageSize = { width: number; height: number; viewportWidth: number; viewportHeight: number };

function insetPx(name: string): number {
  if (typeof document === 'undefined' || !document.body) return 0;
  const probe = document.createElement('div');
  probe.style.cssText = `position:absolute;visibility:hidden;pointer-events:none;width:0;height:var(${name}, 0px)`;
  document.body.appendChild(probe);
  const value = probe.getBoundingClientRect().height;
  probe.remove();
  return Number.isFinite(value) ? value : 0;
}

export function rememberStageSize(stage: HTMLElement): void {
  const rect = stage.getBoundingClientRect();
  if (rect.width <= 0 || rect.height <= 0) return;
  const size: StageSize = { width: Math.round(rect.width), height: Math.round(rect.height), viewportWidth: window.innerWidth, viewportHeight: window.innerHeight };
  try { localStorage.setItem(STAGE_SIZE_KEY, JSON.stringify(size)); } catch { /* estimate next time */ }
}

export function expectedStageSize(): { width: number; height: number } {
  try {
    const saved = JSON.parse(localStorage.getItem(STAGE_SIZE_KEY) || 'null') as StageSize | null;
    if (saved && saved.viewportWidth === window.innerWidth && saved.viewportHeight === window.innerHeight && saved.width > 0 && saved.height > 0) {
      return { width: saved.width, height: saved.height };
    }
  } catch { /* estimate */ }
  const height = window.innerHeight - insetPx('--app-inset-top') - CONTROLS_HEIGHT - Math.max(8, insetPx('--app-inset-bottom'));
  return { width: Math.max(1, window.innerWidth), height: Math.max(200, Math.round(height)) };
}

// The product layer is attached to body and must sit above the stage's page: the outermost ancestor of the stage with
// a z-index decides that page's level in the document (the box page on ParallelPreview's home has no such ancestor;
// the layer over the host app's conversation is --z-chrome). The product layer goes one level above it, at least
// --z-raised + 1.
function stageLayerZ(stage: Element): number {
  const raised = Number.parseInt(getComputedStyle(document.documentElement).getPropertyValue('--z-raised'), 10) || 10;
  let outer = raised;
  for (let e = stage.parentElement; e && e !== document.body; e = e.parentElement) {
    const z = Number.parseInt(getComputedStyle(e).zIndex, 10);
    if (Number.isFinite(z)) outer = z;
  }
  return Math.max(raised, outer) + 1;
}

// Where a native product page not yet in use sits: at the product area's position and size (so nothing relayouts when
// it moves up), passed to the native shell with parked: transparent, not clickable, skipped by screen readers, and not
// blocking auto-lock (NativeReviewPlugin; the desktop app has no transparency and moves it outside the window).
// Not moved off screen: WebKit does not render off-screen pages, so charts would only draw once moved up.
function parkedRect(): ReviewRect {
  const size = expectedStageSize();
  return { x: 0, y: insetPx('--app-inset-top'), width: size.width, height: size.height, viewportWidth: window.innerWidth };
}

// When a handover push arrives while the app is in the background (JS paused), the iOS native shell opens the product
// page hidden on its own (AppDelegate → NativeReviewPlugin.prewarm), and when JS in the foreground opens the same URL
// it takes over directly. The native shell needs to know which two scripts to inject and where to hide the page: it is
// told on every list refresh, and only resent when the position changes.
// Native shells without configure do not pre-open on push and load on returning to the foreground instead.
let preloadConfigured = '';
export function configureNativePreload(): void {
  if (currentPlatform !== 'ios') return;
  const rect = parkedRect();
  const key = JSON.stringify(rect);
  if (key === preloadConfigured) return;
  preloadConfigured = key;
  void nativeReview.configure(rect).catch(() => {});
}

// The native shell keeps several pages at once (up to three pre-opened pages plus the one in use, see reviewWarm):
// each surface opens, moves and closes its own page by its own id, and only receives lifecycle events for that page,
// so it never touches another version's page.
let nativePages = 0;

function nativeSurface(): ReviewSurface {
  nativePages += 1;
  const id = `review-${Date.now().toString(36)}-${nativePages}`;
  let opened = false;
  let detach = () => {};
  let stopEvents = () => {};
  let openedUrl = '';
  let loading: Promise<unknown> | null = null;
  let attached = false;
  let lastRect: ReviewRect | null = null;
  const listeners = new Set<(event: ReviewPageEvent) => void>();
  const lifecycle: Record<string, unknown>[] = [];
  // The product page's latest reported status: attached to the event when the system closes the product page and
  // handed to watchPageEvents for the log (reviewPageLog); not recorded.
  let pageStatus: ReviewPageStatus | undefined;
  const withoutStatus = (items: unknown[]) => items.filter((item) => {
    if (!isPageStatus(item)) return true;
    pageStatus = { ...item, receivedAt: Date.now() };
    if (laserAvailable) mic.seen(item);
    return false;
  });
  // Laser pointer and whether the product hears: only available when the native shell has evaluate (older ones do not, and the button is hidden).
  let laserOn = false;
  const laserListeners = new Set<(available: boolean) => void>();
  let laserAvailable: boolean | null = null;
  const probeLaser = () => {
    if (laserAvailable !== null) return;
    void nativeReview.canEvaluate(id).then((available) => {
      laserAvailable = available;
      laserListeners.forEach((listener) => listener(available));
    });
  };
  const applyLaser = () => { if (laserAvailable) void nativeReview.evaluate(id, reviewLaserScript(laserOn)).catch(() => {}); };
  const mic = productMic((on) => { if (laserAvailable) void nativeReview.evaluate(id, `window.__psbxReviewHear && window.__psbxReviewHear(${on})`).catch(() => {}); });
  const load = (url: string, rect: ReviewRect, parked = false) => {
    stopEvents();
    pageStatus = undefined;
    stopEvents = nativeReview.onPageEvent((event) => {
      // Ignore events for other pages (older native shells have only one page and send no id)
      if (event.id != null && event.id !== id) return;
      // Reloads and navigation before use are not recorded: the recording starts when the person comes in.
      if (attached && lifecycle.length < 200) lifecycle.push(recordingEventOf(event));
      // After navigation or reload the laser pointer inside the product page is gone: reinstall it if it is on
      if (laserOn && (event.kind === 'navigation' || event.kind === 'terminated')) window.setTimeout(applyLaser, 300);
      if (event.kind === 'navigation' || event.kind === 'terminated') mic.gone();
      const seen = pageStatus ? { ...event, pageStatus } : event;
      // After a reload it is a new page; wait for it to report on its own
      if (event.kind === 'terminated') pageStatus = undefined;
      listeners.forEach((listener) => listener(seen));
    });
    opened = true;
    openedUrl = url;
    const current = nativeReview.open(id, url, rect, parked);
    loading = current;
    // Took over a page that native code opened in the background when a push arrived: log how far the background load
    // got (on a real device this log line is the only way to see whether it helped)
    void current.then((result) => {
      if (result?.push) console.info(`[review-warm] push preloaded page taken over ${JSON.stringify(result.push)}`);
    }, () => {});
    return current;
  };
  return {
    preload: (url) => {
      if (loading) return loading.then(() => {}, () => {});
      // If preloading fails (e.g. briefly offline), never mind: it is opened again when used.
      const current = load(url, parkedRect(), true);
      void current.catch(() => { if (loading === current && !attached) loading = null; });
      return current.then(() => {}, () => {});
    },
    preloaded: (url) => !!loading && openedUrl === url,
    open: async (stage, url) => {
      attached = true;
      const update = () => {
        lastRect = rectOf(stage);
        if (opened) void nativeReview.rect(id, lastRect).catch(() => {});
      };
      const observer = new ResizeObserver(update);
      observer.observe(stage); window.addEventListener('resize', update);
      detach = () => { observer.disconnect(); window.removeEventListener('resize', update); };
      rememberStageSize(stage);
      if (loading && openedUrl === url) {
        update();
        void nativeReview.visible(id, true).catch(() => {});
        const ok = await loading.then(() => true, () => false);
        if (ok) {
          // Activity the product page logged on its own before use does not count.
          withoutStatus(await nativeReview.events(id).catch((): unknown[] => []));
          lifecycle.length = 0;
          return;
        }
      }
      lifecycle.length = 0;
      lastRect = rectOf(stage);
      await load(url, lastRect);
    },
    park: () => {
      attached = false;
      detach(); detach = () => {};
      if (laserOn) { laserOn = false; applyLaser(); }
      if (opened) void nativeReview.rect(id, lastRect || parkedRect(), true).catch(() => {});
    },
    source: () => ({
      snapshot: () => nativeReview.recordingSnapshot(id),
      captureReport: () => nativeReview.snapshot(id),
      // After the product page reloads, its in-page log starts over; lifecycle events seen by native code go in front
      // and can be sorted back by `at`.
      events: async () => {
        const page = withoutStatus(await nativeReview.events(id).catch((): unknown[] => []));
        return [...lifecycle.splice(0), ...page];
      },
      fps: 2,
    }),
    beforeStop: () => {},
    visible: async (visible) => { if (opened) await nativeReview.visible(id, visible); },
    close: async () => {
      attached = false;
      detach(); detach = () => {};
      stopEvents(); stopEvents = () => {};
      loading = null; openedUrl = '';
      if (!opened) return;
      opened = false;
      await nativeReview.close(id);
    },
    watchPageEvents: (listener) => {
      listeners.add(listener);
      return () => { listeners.delete(listener); };
    },
    watchLaser: (listener) => {
      laserListeners.add(listener);
      if (laserAvailable !== null) listener(laserAvailable); else probeLaser();
      return () => { laserListeners.delete(listener); };
    },
    laser: (on) => { laserOn = on; applyLaser(); },
    watchMic: mic.watch,
    hear: mic.hear,
  };
}

export function boxOrigins(box: BoxSummary): string[] {
  const urls = [box.sceneUrl, box.webUrl, box.review?.url, ...(box.services || []).map((service) => service.url)];
  return [...new Set(urls.flatMap((url) => {
    try { return url ? [new URL(url).origin] : []; } catch { return []; }
  }))];
}

// If the product page has not said hello this long after loading, treat it as absent (refuses embedding, went to an
// external sign-in page, or an old box without review.js).
const PAGE_HELLO_MS = 10_000;
// How long after leaving "use it" the product page closes: after replay stops, the page still sends its last batch.
const LAST_BATCH_MS = 400;

// The permissions the product page's iframe gets. Camera and location never: permissions this page already has must not be borrowed by the product's code.
// The microphone only for the copy the person is using, and only for the origin it opened (like the app's native product page): another origin gets none.
const frameAllow = (url: string, inUse: boolean) =>
  `clipboard-write; fullscreen${inUse ? `; microphone ${new URL(url).origin}` : ''}`;

function frameSurface(box: BoxSummary): ReviewSurface {
  const allowed = new Set(boxOrigins(box));
  // Record page structure only if the box can play replays (and control accepts replay files); older setups record
  // audio only, so the report is not rejected.
  const replayWanted = !!box.replayRender;
  let host: HTMLDivElement | null = null;
  let frame: HTMLIFrameElement | null = null;
  let openedUrl = '';
  let detach = () => {};
  // The copy that left "use it" and waits for its last batch
  let leaving: number | undefined;
  let pageOrigin = '';
  let replayOn = false;
  // Laser pointer: only available when the product page's review-capture.js says in its hello that it can (features
  // includes laser).
  let laserOn = false;
  let laserReady = false;
  const laserListeners = new Set<(available: boolean) => void>();
  const setLaserReady = (value: boolean) => {
    if (laserReady === value) return;
    laserReady = value;
    laserListeners.forEach((listener) => listener(value));
  };
  let missing = false;
  let missingTimer: number | undefined;
  // Resolves when this page's iframe first loads (load) or is closed
  let loaded: Promise<void> = Promise.resolve();
  let finishLoad = () => {};
  const pageEvents: unknown[] = [];
  const replayEvents: unknown[] = [];
  const shots = new Map<string, { resolve: (image: Blob) => void; reject: (error: Error) => void }>();
  const listeners = new Set<(missing: boolean) => void>();

  const setMissing = (value: boolean) => {
    if (missing === value) return;
    missing = value;
    listeners.forEach((listener) => listener(value));
  };
  const post = (message: AppToPage) => { if (frame?.contentWindow && pageOrigin) frame.contentWindow.postMessage(message, pageOrigin); };
  // Hello: sent each time the iframe loads a page, and only to this box's origins (a page on an external site does not
  // receive it). boxd's /_sbx/review.js in the product page loads review-capture.js from the ParallelPreview origin
  // only once it receives this, and that script says hello back once loaded (the hello below). It connects the same way
  // when the product moves to another service of the box or changes its URL while loading.
  const greet = (target: Window | null) => {
    const hello: AppToPage = { psbx: 'review-app', type: 'hello' };
    if (target) allowed.forEach((origin) => target.postMessage(hello, origin));
  };
  const onMessage = (event: MessageEvent) => {
    if (!frame || event.source !== frame.contentWindow || !allowed.has(event.origin) || !isPageToApp(event.data)) return;
    const data = event.data;
    if (data.type === 'hello') {
      // Navigation within the product, or to another service of the same box: recording continues on the new page,
      // and replay continues from that page's full snapshot.
      pageOrigin = event.origin;
      window.clearTimeout(missingTimer);
      setMissing(false);
      post({ psbx: 'review-app', type: 'hello' });
      if (replayOn) post({ psbx: 'review-app', type: 'replay', on: true });
      setLaserReady(Array.isArray(data.features) && data.features.includes('laser'));
      if (laserOn) post({ psbx: 'review-app', type: 'laser', on: true });
      return;
    }
    if (event.origin !== pageOrigin) return;
    if (data.type === 'events') {
      for (const item of Array.isArray(data.events) ? data.events : []) {
        if (isPageStatus(item)) { mic.seen(item); continue; }
        if (pageEvents.length >= 4000) pageEvents.shift();
        pageEvents.push(item);
      }
    } else if (data.type === 'replay') {
      // The product page hands over a last batch after stopping: accept it; recorder.stop waits a little before
      // collecting.
      if (replayWanted && Array.isArray(data.events)) replayEvents.push(...data.events);
    } else if (data.type === 'shot') {
      const waiter = shots.get(data.id);
      if (!waiter) return;
      shots.delete(data.id);
      if (data.image instanceof Blob && data.image.size) waiter.resolve(data.image);
      else waiter.reject(new Error(data.error || 'Screenshot failed'));
    }
  };
  const mic = productMic((on) => post({ psbx: 'review-app', type: 'hear', on }));
  const stopReplay = () => {
    if (!replayOn) return;
    post({ psbx: 'review-app', type: 'replay', on: false });
    replayOn = false;
  };
  // The product page renders the part currently visible as an image; a complex page can take seconds, and if it does
  // not arrive in time it counts as failed so the person can report in text instead.
  const shot = (timeoutMs = 20_000) => {
    if (!pageOrigin || missing) return Promise.reject(new Error('Product page not connected'));
    const id = crypto.randomUUID();
    return new Promise<Blob>((resolve, reject) => {
      const timer = window.setTimeout(() => { shots.delete(id); reject(new Error('Screenshot timed out')); }, timeoutMs);
      shots.set(id, {
        resolve: (image) => { window.clearTimeout(timer); resolve(image); },
        reject: (error) => { window.clearTimeout(timer); reject(error); },
      });
      post({ psbx: 'review-app', type: 'shot', id });
    });
  };
  // The iframe lives in its own layer under body, not inside the "use it" page: re-parenting an iframe makes the
  // browser reload it completely, so while preloading this layer is hidden, and on "use it" only the layer is moved
  // over the product area. The "use it" page is inside the z-raised layer and this layer is one step above it;
  // circling (ReportEditor) inside the "use it" page cannot cover it, so like the app's native page it is hidden first
  // with visible(false).
  // Before use it stays on screen, fully transparent and not clickable: browsers pause animations in off-screen
  // iframes, so the product's own splash fade-out would only finish once moved up; staying on screen (transparent)
  // lets it all finish in the background, and it is ready when moved up.
  const place = (rect: { left: number; top: number; width: number; height: number } | null) => {
    if (!host) return;
    const size = rect || expectedStageSize();
    host.style.width = `${size.width}px`;
    host.style.height = `${size.height}px`;
    host.style.top = `${rect ? rect.top : 0}px`;
    host.style.left = `${rect ? rect.left : 0}px`;
    host.style.opacity = rect ? '' : '0';
    host.style.pointerEvents = rect ? '' : 'none';
    // While waiting transparently it cannot be reached by Tab and screen readers skip it
    host.toggleAttribute('inert', !rect);
    if (rect) host.removeAttribute('aria-hidden'); else host.setAttribute('aria-hidden', 'true');
  };
  const load = (url: string, inUse: boolean) => {
    window.addEventListener('message', onMessage);
    const layer = document.createElement('div');
    layer.setAttribute('data-testid', 'review-product-layer');
    layer.style.cssText = 'position:fixed;overflow:hidden;z-index:calc(var(--z-raised) + 1);background:' + PAPER_WHITE + ';';
    const element = document.createElement('iframe');
    element.title = url;
    // On older box images (reviewBar), /_sbx/review.js only recognizes the URL fragment; otherwise the product URL is
    // opened as is and connected by the hello
    element.src = box.reviewBar ? reviewFrameUrl(url, window.location.origin) : url;
    element.allow = frameAllow(url, inUse);
    // No allow-top-navigation: the product's target=_top links or anti-framing code cannot replace this page (replacing
    // it would cut the recording).
    element.setAttribute('sandbox', 'allow-scripts allow-same-origin allow-forms allow-popups allow-popups-to-escape-sandbox allow-modals allow-downloads allow-pointer-lock allow-presentation allow-storage-access-by-user-activation');
    element.setAttribute('data-testid', 'review-product-frame');
    element.style.cssText = 'position:absolute;inset:0;display:block;width:100%;height:100%;border:0;background:' + PAPER_WHITE + ';';
    loaded = new Promise<void>((resolve) => { finishLoad = resolve; });
    // Every page load waits for a new hello; when it navigates to an external site (e.g. third-party sign-in) none
    // comes, and watchPage reports that this page cannot be reached.
    element.addEventListener('load', () => {
      finishLoad();
      // Until the new page says hello we do not know whether it supports the laser pointer
      setLaserReady(false);
      mic.gone();
      window.clearTimeout(missingTimer);
      missingTimer = window.setTimeout(() => setMissing(true), PAGE_HELLO_MS);
      greet(element.contentWindow);
    });
    layer.appendChild(element);
    document.body.appendChild(layer);
    host = layer;
    frame = element;
    openedUrl = url;
  };
  // Closes the product page. The activity log already received stays until the recording wraps up and takes it.
  const closeFrame = () => {
    detach(); detach = () => {};
    window.clearTimeout(leaving);
    window.clearTimeout(missingTimer);
    window.removeEventListener('message', onMessage);
    shots.forEach((waiter) => waiter.reject(new Error('Review closed')));
    shots.clear();
    host?.remove();
    host = null;
    frame = null;
    finishLoad();
    openedUrl = '';
    pageOrigin = '';
    replayOn = false;
    laserOn = false;
    setLaserReady(false);
    mic.gone();
    setMissing(false);
  };
  const forgetEvents = () => { pageEvents.length = 0; replayEvents.length = 0; };

  return {
    preload: (url) => {
      if (frame) return loaded;
      load(url, false);
      place(null);
      return loaded;
    },
    preloaded: (url) => !!frame && openedUrl === url,
    open: async (stage, url) => {
      // Came in before the preloaded copy finished loading: whoever queues the next page (reviewWarm) waits for the copy swapped in instead
      const waiting = finishLoad;
      finishLoad = () => {};
      closeFrame();
      load(url, true);
      const opened = finishLoad;
      finishLoad = () => { opened(); waiting(); };
      if (host) host.style.zIndex = String(stageLayerZ(stage));
      const update = () => {
        const rect = stage.getBoundingClientRect();
        place({ left: rect.left, top: rect.top, width: rect.width, height: rect.height });
      };
      const observer = new ResizeObserver(update);
      observer.observe(stage);
      window.addEventListener('resize', update);
      window.visualViewport?.addEventListener('resize', update);
      detach = () => {
        observer.disconnect();
        window.removeEventListener('resize', update);
        window.visualViewport?.removeEventListener('resize', update);
      };
      update();
      rememberStageSize(stage);
      // The time spent hidden does not count: the activity log and replay start when the person comes in (replay starts
      // when this page says hello).
      forgetEvents();
      replayOn = replayWanted;
    },
    park: () => {
      if (!frame) return;
      detach(); detach = () => {};
      stopReplay();
      place(null);
      window.clearTimeout(leaving);
      leaving = window.setTimeout(closeFrame, LAST_BATCH_MS);
    },
    source: () => ({
      audioOnly: true,
      snapshot: () => shot(),
      events: async () => pageEvents.splice(0),
      ...(replayWanted ? { replay: async () => replayEvents.splice(0) } : {}),
    }),
    beforeStop: stopReplay,
    visible: async (visible) => { if (host) host.style.visibility = visible ? '' : 'hidden'; },
    close: async () => { closeFrame(); forgetEvents(); },
    watchPage: (listener) => {
      listeners.add(listener);
      listener(missing);
      return () => { listeners.delete(listener); };
    },
    watchLaser: (listener) => {
      laserListeners.add(listener);
      listener(laserReady);
      return () => { laserListeners.delete(listener); };
    },
    laser: (on) => { laserOn = on; post({ psbx: 'review-app', type: 'laser', on }); },
    watchMic: mic.watch,
    hear: mic.hear,
  };
}
