// The live record of this ParallelPreview page (the app's WebView, or one browser tab), stored on this device
// (localStorage): a heartbeat every 2 seconds records the route, foreground or background, which handed-over version
// is in use and how long it has been recording; a normal teardown (pagehide) is recorded too.
// The next time the app starts (or another tab on the same device starts), it reads the records other pages left and
// writes a [page-end] line to the log for each page that is gone:
//   how=died      disappeared without teardown: WebView killed by the system, app closed or crashed, tab discarded
//                 by the browser
//   how=unloaded  torn down, but a version was in use at the time, or this launch is a reload (the app refreshing
//                 itself, sign-out, update)
// app=same-process means the app process is the same and only the web layer reloaded (the native shell reloaded after
// the main WebView was killed); new-process means the whole app restarted.
// Logs that older plugins stored on this device for that page and never sent are written to the log and cleared;
// events the native shell recorded (main WebView killed, iOS's app exit reasons) are written to the log as well.
// Together these cover the main WebView, the whole app and the app reopening product pages, not only product pages
// closed by the system, so a restarted recording can be traced.
import { APP_VERSION } from '../config/api';
import { drainPendingLogs, pendingLogKeys, reportError } from './clientLog';
import { nativeShellStatus, takeNativeShellEvents, type NativeShellEvent } from './nativeReview';
import { PAGE_ID, PAGE_STARTED_AT } from './pageId';

export const PAGE_RECORD_PREFIX = 'psbx.page.';
const BEAT_MS = 2000;
const CHANNEL = 'psbx-page';
const PING_WAIT_MS = 400;
// Without BroadcastChannel we cannot ask whether another page is alive: a heartbeat this stale counts as gone
const STALE_MS = 15_000;
// The plugin was just unloaded (update, disabled): a version in use closing within this window is attributed to
// plugin-unload
const UNLOAD_WINDOW_MS = 3000;

/**
 * The handed-over version in use: kind web is a product web page, screen is the box's screen (phone or desktop app);
 * recordingSince is when the current recording started, null when not recording.
 */
export interface ReviewActivity { box: string; review?: string; kind: 'web' | 'screen'; since: number; recordingSince: number | null }

export interface PageRecord {
  id: string;
  startedAt: number;
  release: string;
  // How this page was opened (navigate, reload, back_forward)
  nav: string;
  processStartedAt?: number;
  lastBeat: number;
  route: string;
  vis: string;
  visibleSince: number;
  hiddenAt: number | null;
  review: ReviewActivity | null;
  ended: { at: number; persisted: boolean } | null;
}

interface SessionState { record: PageRecord; started: boolean; pluginUnloadedAt: number }

function storage(): Storage | null {
  try { return typeof localStorage === 'undefined' ? null : localStorage; } catch { return null; }
}

function navigationType(): string {
  try {
    const entry = performance.getEntriesByType?.('navigation')?.[0] as PerformanceNavigationTiming | undefined;
    return entry?.type || '-';
  } catch { return '-'; }
}

function visibility(): string { return typeof document === 'undefined' ? '-' : document.visibilityState; }
function route(): string { return typeof location === 'undefined' ? '-' : location.pathname; }

// Kept on window: when the plugin is updated this file runs again, and the same page keeps the same record and heartbeat
const holder = (typeof window !== 'undefined' ? window : globalThis) as unknown as { __psbxPageSession?: SessionState };
const state: SessionState = holder.__psbxPageSession ??= {
  record: {
    id: PAGE_ID, startedAt: PAGE_STARTED_AT, release: APP_VERSION, nav: navigationType(),
    lastBeat: Date.now(), route: route(), vis: visibility(), visibleSince: Date.now(), hiddenAt: null, review: null, ended: null,
  },
  started: false,
  pluginUnloadedAt: 0,
};

function write(): void {
  const store = storage();
  if (!store) return;
  try { store.setItem(PAGE_RECORD_PREFIX + state.record.id, JSON.stringify(state.record)); } catch { /* out of space; skip */ }
}

function beat(): void {
  const record = state.record;
  record.lastBeat = Date.now();
  record.route = route();
  record.release = APP_VERSION || record.release;
  write();
}

const seconds = (ms: number) => `${Math.max(0, Math.round(ms / 1000))}s`;

/** The line to write for a page that is gone; null when there is nothing to write (closed normally, nothing in use). */
export function pageEndLine(prev: PageRecord, current: Pick<PageRecord, 'nav' | 'release' | 'processStartedAt'>, now: number): string | null {
  const how = prev.ended ? 'unloaded' : 'died';
  if (how === 'unloaded' && !prev.review && current.nav !== 'reload') return null;
  const app = prev.processStartedAt && current.processStartedAt
    ? (Math.abs(prev.processStartedAt - current.processStartedAt) < 2000 ? 'same-process' : 'new-process')
    : 'unknown';
  const lastSeen = prev.ended?.at ?? prev.lastBeat;
  const fields = [
    `how=${how}`, `app=${app}`, `prev=${prev.id}`, `lived=${seconds(lastSeen - prev.startedAt)}`, `silentFor=${seconds(now - lastSeen)}`,
    `lastBeat=${new Date(prev.lastBeat).toISOString()}`, `vis=${prev.vis}`,
    `hiddenFor=${prev.vis === 'hidden' && prev.hiddenAt ? seconds(lastSeen - prev.hiddenAt) : '-'}`, `route=${prev.route}`,
  ];
  if (prev.ended?.persisted) fields.push('bfcache=1');
  const review = prev.review;
  if (review) {
    fields.push(`review=${review.box}/${review.review || '-'}`, `kind=${review.kind}`, `inUseFor=${seconds(lastSeen - review.since)}`,
      `recording=${review.recordingSince ? seconds(lastSeen - review.recordingSince) : '-'}`);
  }
  fields.push(`release=${prev.release || '-'}`, `nowRelease=${current.release || '-'}`, `nav=${current.nav}`);
  return `[page-end] ${fields.join(' ')}`;
}

/** Writes an event recorded by the native shell as one line. */
export function nativeShellLine(event: NativeShellEvent): string {
  const { kind, at, ...rest } = event;
  const fields = Object.entries(rest).filter(([, value]) => value !== undefined && value !== null && value !== '')
    .map(([key, value]) => `${key}=${typeof value === 'object' ? JSON.stringify(value) : String(value)}`);
  return `[NativeShell] ${kind} at=${new Date(Number(at) || 0).toISOString()}${fields.length ? ` ${fields.join(' ')}` : ''}`;
}

function readRecords(): PageRecord[] {
  const store = storage();
  if (!store) return [];
  const records: PageRecord[] = [];
  for (let index = 0; index < store.length; index += 1) {
    const key = store.key(index);
    if (!key?.startsWith(PAGE_RECORD_PREFIX) || key === PAGE_RECORD_PREFIX + state.record.id) continue;
    try {
      const record = JSON.parse(store.getItem(key) || 'null') as PageRecord | null;
      if (record?.id) records.push(record);
      else store.removeItem(key);
    } catch { try { store.removeItem(key); } catch { /* ignore */ } }
  }
  return records;
}

// Asks whether other tabs on the same device are alive: live ones answer. Without BroadcastChannel, check how fresh
// the heartbeat is.
function alivePages(records: PageRecord[], extraIds: string[]): Promise<Set<string>> {
  const ids = new Set([...records.map((record) => record.id), ...extraIds]);
  if (ids.size === 0) return Promise.resolve(new Set());
  if (typeof BroadcastChannel === 'undefined') {
    const now = Date.now();
    return Promise.resolve(new Set(records.filter((record) => !record.ended && now - record.lastBeat < STALE_MS).map((record) => record.id)));
  }
  return new Promise((resolve) => {
    const alive = new Set<string>();
    const channel = new BroadcastChannel(CHANNEL);
    channel.onmessage = (event) => { if (event.data?.type === 'pong' && ids.has(event.data.id)) alive.add(event.data.id); };
    channel.postMessage({ type: 'ping', from: state.record.id });
    setTimeout(() => { channel.close(); resolve(alive); }, PING_WAIT_MS);
  });
}

async function inspectOtherPages(): Promise<void> {
  const status = await nativeShellStatus();
  if (status?.processStartedAt) { state.record.processStartedAt = status.processStartedAt; write(); }
  for (const event of await takeNativeShellEvents()) reportError(nativeShellLine(event), undefined, true);

  const records = readRecords();
  const logKeys = pendingLogKeys();
  const alive = await alivePages(records, logKeys.map((entry) => entry.pageId));
  const store = storage();
  const now = Date.now();
  const routes = new Map<string, string>();
  for (const prev of records) {
    if (alive.has(prev.id)) continue;
    routes.set(prev.id, prev.route);
    const line = pageEndLine(prev, state.record, now);
    if (line) reportError(line);
    try { store?.removeItem(PAGE_RECORD_PREFIX + prev.id); } catch { /* ignore */ }
  }
  for (const { key, pageId } of logKeys) {
    if (alive.has(pageId)) continue;
    drainPendingLogs(key, pageId, routes.get(pageId));
  }
}

/** Starts recording this page (called when the plugin loads or the public review page opens; safe to call twice). */
export function startPageSession(): void {
  if (state.started || typeof window === 'undefined') return;
  state.started = true;
  beat();
  window.setInterval(beat, BEAT_MS);
  document.addEventListener('visibilitychange', () => {
    const record = state.record;
    record.vis = visibility();
    if (record.vis === 'visible') { record.visibleSince = Date.now(); record.hiddenAt = null; }
    else record.hiddenAt = Date.now();
    beat();
  });
  window.addEventListener('pagehide', (event) => {
    state.record.ended = { at: Date.now(), persisted: !!(event as PageTransitionEvent).persisted };
    beat();
  });
  // Back from the browser's back/forward cache: alive again
  window.addEventListener('pageshow', (event) => {
    if (!(event as PageTransitionEvent).persisted) return;
    state.record.ended = null;
    beat();
  });
  if (typeof BroadcastChannel !== 'undefined') {
    const channel = new BroadcastChannel(CHANNEL);
    channel.onmessage = (event) => {
      if (event.data?.type === 'ping' && event.data.from !== state.record.id) channel.postMessage({ type: 'pong', id: state.record.id });
    };
  }
  void inspectOtherPages().catch((error) => console.warn('[page-session] failed to check previous pages', error));
}

/** Updated when use starts, recording starts or stops, and on leaving (null = nothing in use). */
export function setReviewActivity(activity: ReviewActivity | null): void {
  state.record.review = activity;
  beat();
}

export function reviewActivity(): ReviewActivity | null {
  return state.record.review;
}

/** The plugin was unloaded (update, disabled): a version in use closing in the next few seconds is attributed to it. */
export function markPluginUnloaded(): void {
  state.pluginUnloadedAt = Date.now();
}

export function pluginJustUnloaded(now = Date.now()): boolean {
  return now - state.pluginUnloadedAt < UNLOAD_WINDOW_MS;
}
