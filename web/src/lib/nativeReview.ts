import { registerPlugin, type PluginListenerHandle } from '../host/native';
import { bridge, currentPlatform, isCapacitor, isElectron } from './platform';
import { REVIEW_TELEMETRY } from './reviewTelemetry';
import { REVIEW_PAGE_START } from './reviewPageStart';

export interface ReviewRect { x: number; y: number; width: number; height: number; viewportWidth: number }
// Lifecycle of a native product page: the process was ended by the system (terminated), the main frame reloaded or
// navigated (navigation), or the app got a memory warning (memoryWarning).
// url is just the origin and path; availableMemoryMB is the memory the app can still use (iOS) or the system's
// available memory (Android).
// id says which page (the id given at open): several may be open at once (up to three pre-opened pages plus the one
// in use, see reviewWarm).
export interface ReviewPageEvent {
  id?: string;
  kind: 'terminated' | 'navigation' | 'memoryWarning';
  at: number;
  url: string;
  sinceOpenMs: number;
  availableMemoryMB?: number;
  count?: number;
  type?: string;
  didCrash?: boolean;
  reason?: string;
  // The product page's most recently reported status (attached by reviewSurface, only for watchPageEvents and not
  // recorded); see ReviewPageStatus.
  pageStatus?: ReviewPageStatus;
}
// The psbx-status that REVIEW_TELEMETRY in the product page attaches each time it hands over its activity log: gap is
// the longest main-thread stall in that span (ms), mic / micMuted are how many audio captures the page still has open
// and how many of them are muted, nodes is the page's element count; receivedAt is when ParallelPreview received it.
// micSince is when the product started listening (epoch ms, 0 when it isn't), hears is whether it can hear right now
// (reviewSurface's hear); both are absent when the page's microphone can't be reached.
export interface ReviewPageStatus { at: number; gap: number; vis: string; mic: number; micMuted: number; micSince?: number; hears?: boolean; nodes: number; path: string; receivedAt: number }
export interface PushPreload { backgroundLoads: number; loaded: boolean; sinceOpenMs: number; loadedAfterMs?: number }
// The native shell's state for this launch (pageSession writes it into the live record): processStartedAt is when the
// app process started (ms). The next time the web layer starts it compares: the same value means only the web layer
// reloaded (WebView killed by the system, or refreshed); a different one means the whole app restarted.
export interface NativeShellStatus { processStartedAt?: number; pages?: number; availableMemoryMB?: number }
// Things the native shell records for the web layer to collect next time it starts: the main WebView's process was
// ended by the system (mainTerminated), and iOS's daily app exit reason statistics (exitMetrics).
export interface NativeShellEvent { kind: string; at: number; [key: string]: unknown }
// Every page is addressed by id: the native shell keeps several pages at once, and opening a new one does not close
// the others.
interface ReviewPlugin {
  // startScript runs before the product page's own code (reviewPageStart); older native shells ignore it and open
  // anyway.
  // parked: opened ahead of time, not yet in use (reviewWarm): loads normally but is invisible, not clickable, and
  // does not block auto-lock.
  // push: this page was opened in the background by native code when a handover push arrived (iOS): how many times the
  // main frame loaded in the background, and whether it had finished loading when JS took it over
  open(options: { id: string; url: string; rect: ReviewRect; script: string; startScript: string; parked?: boolean }): Promise<{ ok: boolean; push?: PushPreload }>;
  rect(options: { id: string; rect: ReviewRect; parked?: boolean }): Promise<void>;
  snapshot(options: { id: string }): Promise<{ data: string }>;
  events(options: { id: string }): Promise<{ events: unknown[] }>;
  visible(options: { id: string; visible: boolean }): Promise<void>;
  // Runs a script in that page (installing the laser pointer into the product page, toggling it). Older native
  // shells lack it and the call is rejected (UNIMPLEMENTED).
  evaluate?(options: { id: string; script: string }): Promise<void>;
  // all: close every page (after the web layer reloads, the pages left open by the previous run)
  close(options: { id: string; all?: boolean }): Promise<void>;
  // iOS: when a handover push arrives while the app is in the background, native code opens the product page itself
  // (AppDelegate) with the script and position given here; JS takes it over when it opens the same URL.
  configure?(options: { script: string; startScript: string; rect: ReviewRect }): Promise<void>;
  addListener?(eventName: 'pageEvent', listener: (event: ReviewPageEvent) => void): Promise<PluginListenerHandle>;
  // Older native shells lack these two; calls are rejected (UNIMPLEMENTED)
  status?(): Promise<NativeShellStatus>;
  takeShellEvents?(): Promise<{ events: NativeShellEvent[] }>;
  // Deletes product page data left on the phone by closed boxes; keep is the ids of boxes still on the list. Older
  // native shells lack it and the call is rejected.
  prune?(options: { keep: string[] }): Promise<{ removed?: number }>;
}
const capacitorPlugin = registerPlugin<ReviewPlugin>('NativeReview');

export { REVIEW_TELEMETRY };

function plugin(): ReviewPlugin {
  if (isCapacitor) return capacitorPlugin;
  if (isElectron) {
    const b = bridge();
    if (b?.nativeReview) return b.nativeReview;
  }
  throw new Error('App-owned web view is unavailable');
}

export function nativeReviewAvailable(): boolean { return isCapacitor || (isElectron && !!bridge()?.nativeReview); }

/** The native shell's state for this launch; null when not the mobile shell or the native shell is too old. */
export async function nativeShellStatus(): Promise<NativeShellStatus | null> {
  if (!isCapacitor || !capacitorPlugin.status) return null;
  try { return await capacitorPlugin.status(); } catch { return null; }
}

/**
 * Deletes product page data left on the phone by closed boxes (keep is the ids of boxes still on the list) and returns
 * how many were removed; null when not the mobile shell or the native shell is too old.
 */
export async function pruneNativeReviewData(keep: string[]): Promise<number | null> {
  if (!isCapacitor || !capacitorPlugin.prune) return null;
  try { return (await capacitorPlugin.prune({ keep })).removed ?? 0; } catch { return null; }
}

/**
 * Takes the events the native shell recorded but has not yet handed to the web layer (native clears them once taken);
 * empty when not the mobile shell or the native shell is too old.
 */
export async function takeNativeShellEvents(): Promise<NativeShellEvent[]> {
  if (!isCapacitor || !capacitorPlugin.takeShellEvents) return [];
  try { return (await capacitorPlugin.takeShellEvents()).events ?? []; } catch { return []; }
}

// When the web layer reloads (sign-out, app update, refresh after an error), product pages the native side opened in
// the previous run are not closed with it. Orphaned pages would hide in the background eating memory and keep their
// boxes awake (and after sign-out would still show the previous account's product).
// So everything is closed as soon as this run loads, and opening a new page waits for that to finish.
let leftoversClosed: Promise<void> | null = null;
function closeLeftovers(): Promise<void> {
  if (!leftoversClosed) leftoversClosed = plugin().close({ id: '', all: true }).then(() => {}, () => {});
  return leftoversClosed;
}
if (nativeReviewAvailable()) void closeLeftovers();
let snapshotQueue: Promise<void> = Promise.resolve();

async function captureReviewSnapshot(id: string, attempts: number): Promise<Blob> {
  for (let attempt = 0; attempt < attempts; attempt += 1) {
    try {
      const { data } = await plugin().snapshot({ id });
      const match = /^data:(image\/(?:jpeg|png));base64,(.+)$/s.exec(data);
      if (!match) throw new Error('Invalid review snapshot');
      const bytes = Uint8Array.from(atob(match[2]), (character) => character.charCodeAt(0));
      return new Blob([bytes], { type: match[1] });
    } catch (error) {
      if (attempt + 1 >= attempts || /hidden|closed/i.test(String(error))) throw error;
      await new Promise((resolve) => setTimeout(resolve, 120));
    }
  }
  throw new Error('Could not capture the review page');
}

export const nativeReview = {
  open: async (id: string, url: string, rect: ReviewRect, parked = false) => {
    await closeLeftovers();
    return plugin().open({ id, url, rect, script: REVIEW_TELEMETRY, startScript: REVIEW_PAGE_START, parked });
  },
  rect: (id: string, rect: ReviewRect, parked = false) => plugin().rect({ id, rect, parked }),
  // Recording and "Report here" both request snapshots. WKWebView cannot
  // reliably take two at once, so the manual capture waits for the frame in flight.
  snapshot: (id: string, attempts = 2) => {
    const next = snapshotQueue.then(() => captureReviewSnapshot(id, attempts));
    snapshotQueue = next.then(() => {}, () => {});
    return next;
  },
  // Recording tries each frame only once: if it fails, the recorder repeats the previous frame and tries the next.
  recordingSnapshot: (id: string) => nativeReview.snapshot(id, 1),
  events: async (id: string) => (await plugin().events({ id })).events,
  visible: (id: string, visible: boolean) => plugin().visible({ id, visible }),
  evaluate: async (id: string, script: string) => {
    const target = plugin();
    if (!target.evaluate) throw new Error('evaluate is unavailable');
    await target.evaluate({ id, script });
  },
  // Whether this native shell can evaluate: Capacitor rejects an unimplemented plugin method only when it is called,
  // so actually try once (with an empty script).
  canEvaluate: async (id: string): Promise<boolean> => {
    try {
      const target = plugin();
      if (!target.evaluate) return false;
      await target.evaluate({ id, script: 'true' });
      return true;
    } catch (error) {
      return !/unimplemented|not implemented|unavailable/i.test(String((error as { code?: string })?.code || '') + ' ' + String(error));
    }
  },
  close: (id: string) => plugin().close({ id }),
  configure: async (rect: ReviewRect) => {
    const target = plugin();
    if (!target.configure) throw new Error('configure is unavailable');
    await target.configure({ script: REVIEW_TELEMETRY, startScript: REVIEW_PAGE_START, rect });
  },
  // Older native shells lack this event: open anyway, just without receiving it.
  onPageEvent: (listener: (event: ReviewPageEvent) => void): (() => void) => {
    if (isCapacitor) {
      let handle: PluginListenerHandle | undefined, removed = false;
      void capacitorPlugin.addListener?.('pageEvent', listener).then((value) => { if (removed) void value.remove(); else handle = value; }).catch(() => {});
      return () => { removed = true; void handle?.remove(); };
    }
    return bridge()?.nativeReview?.onPageEvent?.(listener) ?? (() => {});
  },
};

export function rectOf(element: HTMLElement): ReviewRect {
  const rect = element.getBoundingClientRect();
  return { x: rect.x, y: rect.y, width: rect.width, height: rect.height, viewportWidth: window.innerWidth };
}
