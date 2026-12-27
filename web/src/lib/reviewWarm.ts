import type { BoxSummary } from '../api/types';
import { configureNativePreload, reviewSurface, type ReviewSurface } from './reviewSurface';
import { reviewTarget } from './reviewTarget';

// Handover preloading, so that when a box is opened it is already open there and using it takes no waiting:
// when a box is awake and the AI has handed over a web version, as soon as the app sees it (every list refresh,
// opening the box page, the sign-in-free review page) it opens the product page hidden. By "Use it" the product's
// loading, sign-in and navigation to the screen under test are already done in the background: the app just reveals
// that page; a browser swaps in a copy that may use the microphone (frameAllow in reviewSurface), with the scripts,
// images and sign-in the preload made ready.
// Up to three pages are kept hidden at once, not counting the one in use: when reviewing several in a row, the next
// ones are already loaded in the background while the current one is reviewed.
// Which to open first: the box the person opened comes first, then ones not yet visited, each group in home list order
// (latest handover on top); ones visited and left without sending a report go last, so they do not hold a slot and
// push out ones not yet seen. Beyond three pages, the last in line is closed first.
// Only one page loads at a time: when several product pages load at once the browser runs out of connection resources
// (iframes of the same site share one process, as do Android WebViews), and some product pages stay on their splash
// screen forever (ERR_INSUFFICIENT_RESOURCES). The next page starts loading only after the previous one has loaded and
// finished fetching its startup files; the page the person wants to use does not queue and loads at once.
// In the app, leaving "use it" does not close it either (it is hidden again), so going back into the same version finds
// it as left; a browser closes it on leaving, so that a hidden page can't hear anything.
// It closes when this version is done (report sent), the AI hands over a new version, or the box freezes or stops. It
// also closes after 10 minutes unused with the app in the foreground, since the product page's requests keep the box
// awake. A closed one is not reopened by the list on its own, only when the person opens that box.
// While the app is in the background JS is paused and this code cannot run: on iOS the native shell opens the page
// when the handover push arrives (configureNativePreload in reviewSurface), and after returning to the foreground
// opening the same URL here takes that page over.

const MAX_WAITING = 3;
const IDLE_CLOSE_MS = 10 * 60_000;
// The most time counted between two list refreshes: while the app is in the background JS and the product page are
// both paused, so the refresh on return does not count that as idle.
const MAX_SYNC_GAP_MS = 30_000;
// How long to wait after a page loads (load) before loading the next: most of what a product fetches at startup starts
// after load
const SETTLE_MS = 5_000;
// Give up on a load that never finishes (network stuck) and move on to the next page
const LOAD_LIMIT_MS = 30_000;

interface Warm {
  key: string;
  boxId: string;
  url: string;
  createdAt: number;
  surface: ReviewSurface;
  // The person is using this page right now
  inUse: boolean;
  // Loading has started (queued ones have not)
  started: boolean;
  // Accumulated time hidden and unused while the app is in the foreground
  idleMs: number;
}

// Open product pages, one per handed-over version
const pages = new Map<string, Warm>();
const retired = new Set<string>();
// The versions the person has used
const visited = new Set<string>();
let lastFocus = '';
let focusKey = '';
let lastSync = 0;
// The page currently loading (one at a time)
let loadingKey = '';

// The product URL a web handover opens; empty for box-screen handovers and boxes without a handover.
function webUrl(box: BoxSummary): string {
  const target = reviewTarget(box);
  return target?.kind === 'web' && box.review ? target.url : '';
}

// Only the same version with the same product URL is the same page; a new handover from the AI (new review id) is a
// new page.
function keyOf(box: BoxSummary): string {
  const url = webUrl(box);
  return url ? `${box.id} ${box.review?.id} ${url}` : '';
}

// Only awake boxes are opened ahead: frozen ones must be woken to be seen, and waking happens only when the person
// presses "Use it".
function awake(box: BoxSummary): boolean {
  return box.status === 'ready' || box.status === 'takeover';
}

function deliveredAt(box: BoxSummary): number {
  return Date.parse(box.review?.createdAt || '') || 0;
}

function close(warm: Warm): void {
  if (pages.get(warm.key) === warm) pages.delete(warm.key);
  if (loadingKey === warm.key) loadingKey = '';
  void warm.surface.close().catch(() => {});
}

// Ordering: keep (the box the person opened) first, then ones not yet visited; within a group the latest handover first.
function byPriority(keep: string) {
  return (a: { key: string; createdAt: number }, b: { key: string; createdAt: number }) => {
    if (a.key === keep || b.key === keep) return a.key === keep ? -1 : 1;
    return Number(visited.has(a.key)) - Number(visited.has(b.key)) || b.createdAt - a.createdAt;
  };
}

function add(box: BoxSummary, inUse: boolean): Warm {
  const warm: Warm = { key: keyOf(box), boxId: box.id, url: webUrl(box), createdAt: deliveredAt(box), surface: reviewSurface(box), inUse, started: false, idleMs: 0 };
  pages.set(warm.key, warm);
  return warm;
}

// Starts loading this page (hidden); once loaded, wait a little and move on to the next in the queue.
function start(warm: Warm): void {
  warm.started = true;
  loadingKey = warm.key;
  const limit = new Promise<void>((resolve) => setTimeout(resolve, LOAD_LIMIT_MS));
  void Promise.race([warm.surface.preload(warm.url), limit])
    .then(() => new Promise<void>((resolve) => setTimeout(resolve, SETTLE_MS)))
    .then(() => {
      if (loadingKey === warm.key) loadingKey = '';
      pump();
    });
}

// When no page is loading, start loading the next one in the queue by priority.
function pump(): void {
  if (loadingKey || typeof document === 'undefined' || document.visibilityState === 'hidden') return;
  const next = [...pages.values()].filter((warm) => !warm.inUse && !warm.started).sort(byPriority(focusKey))[0];
  if (next) start(next);
}

// More than three hidden pages: keep the keep page (the person is on that box page) and those ahead in line, close the
// last ones.
function trim(keep = ''): void {
  const waiting = [...pages.values()].filter((warm) => !warm.inUse);
  waiting.sort(byPriority(keep));
  waiting.slice(MAX_WAITING).forEach(close);
}

// Opens this box's product page waiting for review ahead of time (does nothing if already open or queued). focus: the
// person opened this box, so one closed for sitting too long is opened again.
export function warmReview(box: BoxSummary, focus = false): void {
  const key = keyOf(box);
  if (!key || !awake(box) || typeof document === 'undefined') return;
  const existing = pages.get(key);
  if (existing) {
    if (focus) existing.idleMs = 0;
    return;
  }
  if (retired.has(key) && !focus) return;
  if (document.visibilityState === 'hidden') return;
  retired.delete(key);
  add(box, false);
  trim(focus ? key : '');
  pump();
}

// On every list refresh (about 5 seconds): close pages whose version changed, was reviewed, or whose box froze or
// stopped; then pick the three to keep hidden by "the box the person opened, not yet seen, latest handover", queue the
// ones not open, and close the ones that do not make it.
export function syncWarmReviews(boxes: BoxSummary[], focusBoxId = ''): void {
  configureNativePreload();
  const now = Date.now();
  const counting = lastSync > 0 && document.visibilityState !== 'hidden';
  const gap = Math.min(Math.max(0, now - lastSync), MAX_SYNC_GAP_MS);
  lastSync = now;
  for (const warm of [...pages.values()]) {
    if (warm.inUse) continue;
    if (counting) warm.idleMs += gap;
    const box = boxes.find((item) => item.id === warm.boxId);
    if (!box || keyOf(box) !== warm.key || !awake(box)) close(warm);
    else if (warm.idleMs >= IDLE_CLOSE_MS) {
      retired.add(warm.key);
      close(warm);
    }
  }
  const live = new Set(boxes.map(keyOf));
  for (const key of visited) if (!live.has(key)) visited.delete(key);
  const focusChanged = focusBoxId !== lastFocus;
  lastFocus = focusBoxId;
  const focused = focusBoxId ? boxes.find((item) => item.id === focusBoxId) : undefined;
  focusKey = focused ? keyOf(focused) : '';
  const wanted = boxes
    .filter((box) => {
      const key = keyOf(box);
      if (!key || !awake(box) || pages.get(key)?.inUse) return false;
      return !retired.has(key) || (key === focusKey && focusChanged);
    })
    .map((box) => ({ box, key: keyOf(box), createdAt: deliveredAt(box) }))
    .sort(byPriority(focusKey))
    .slice(0, MAX_WAITING)
    .map(({ box }) => box);
  const keys = new Set(wanted.map(keyOf));
  for (const warm of [...pages.values()]) {
    if (!warm.inUse && !keys.has(warm.key)) close(warm);
  }
  for (const box of wanted) warmReview(box, keyOf(box) === focusKey && focusChanged);
  pump();
}

// "Use it" needs the product: if the pre-opened page is the same version, use it; if not yet opened (or still queued)
// and the box is awake, start loading right away without queueing. Other pre-opened pages stay, and queued ones resume
// after this page has loaded. For a frozen box, the "use it" page wakes it and then opens it itself.
export function claimReviewSurface(box: BoxSummary): ReviewSurface {
  const key = keyOf(box);
  // Box-screen handovers need no product page: leave the pre-opened pages alone
  if (!key) return reviewSurface(box);
  visited.add(key);
  retired.delete(key);
  const warm = pages.get(key) ?? add(box, true);
  warm.inUse = true;
  warm.idleMs = 0;
  if (!warm.started) {
    if (awake(box)) start(warm);
    else warm.started = true;
  }
  return warm.surface;
}

function pageOf(surface: ReviewSurface): Warm | undefined {
  return [...pages.values()].find((warm) => warm.surface === surface);
}

// The "use it" page is open: this page counts as in use (React dev mode unmounts and remounts once, so it is marked
// again on remount).
export function holdReviewSurface(surface: ReviewSurface): void {
  const warm = pageOf(surface);
  if (!warm) return;
  warm.inUse = true;
  warm.idleMs = 0;
}

// Leaving "use it": hand it back to surface.park (the app hides and keeps it, a browser closes it); this version still
// counts among the pages waiting for the person (the next list refresh closes it if the version changed, was reviewed,
// or the box froze).
// If that pushes hidden pages over three, the last in line among the others is closed: after leaving "use it" the
// person stays on this box page.
export function releaseReviewSurface(surface: ReviewSurface): void {
  const warm = pageOf(surface);
  if (warm) {
    warm.inUse = false;
    warm.idleMs = 0;
    surface.park();
    trim(warm.key);
    pump();
    return;
  }
  void surface.close().catch(() => {});
}

// Sign-out or account switch: close all pre-opened pages.
export function closeWarmReview(): void {
  [...pages.values()].forEach(close);
  retired.clear();
  visited.clear();
  lastFocus = '';
  focusKey = '';
  lastSync = 0;
  loadingKey = '';
}
