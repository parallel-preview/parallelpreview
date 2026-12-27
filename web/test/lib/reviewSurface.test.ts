import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BoxSummary } from '../../src/api/types';
import type { ReviewPageEvent } from '../../src/lib/nativeReview';
import { configureNativePreload, reviewSurface } from '../../src/lib/reviewSurface';

const native = vi.hoisted(() => ({
  pageEvents: [] as unknown[],
  failEvents: false,
  emit: null as ((event: ReviewPageEvent) => void) | null,
  stopped: 0,
}));
const platform = vi.hoisted(() => ({ value: 'ios' }));
vi.mock('../../src/lib/platform', () => ({ get currentPlatform() { return platform.value; } }));

vi.mock('../../src/lib/nativeReview', () => ({
  nativeReviewAvailable: () => true,
  rectOf: () => ({ x: 0, y: 0, width: 390, height: 600, viewportWidth: 390 }),
  nativeReview: {
    open: vi.fn(async () => ({ ok: true })),
    rect: vi.fn(async () => {}),
    close: vi.fn(async () => {}),
    visible: vi.fn(async () => {}),
    configure: vi.fn(async () => {}),
    snapshot: vi.fn(),
    recordingSnapshot: vi.fn(),
    events: vi.fn(async () => {
      if (native.failEvents) throw new Error('Review view is closed');
      return native.pageEvents.splice(0);
    }),
    onPageEvent: (listener: (event: ReviewPageEvent) => void) => {
      native.emit = listener;
      return () => { native.stopped++; native.emit = null; };
    },
  },
}));

const stage = { getBoundingClientRect: () => ({ left: 0, top: 0, width: 390, height: 600 }) } as unknown as HTMLElement;
const terminated: ReviewPageEvent = { kind: 'terminated', at: 1_000, url: 'https://box.example/', sinceOpenMs: 77_000, availableMemoryMB: 120, count: 1 };

describe('native review surface page lifecycle', () => {
  beforeEach(() => {
    native.pageEvents = [];
    native.failEvents = false;
    native.stopped = 0;
    vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} });
    vi.stubGlobal('window', { addEventListener: () => {}, removeEventListener: () => {}, innerWidth: 390, innerHeight: 844 });
  });
  afterEach(() => { vi.unstubAllGlobals(); });

  const open = async () => {
    const surface = reviewSurface({ id: 'box-1' } as BoxSummary);
    await surface.open(stage, 'https://box.example/');
    return surface;
  };

  it('tells the review page when the system closes the product page', async () => {
    const surface = await open();
    const seen: ReviewPageEvent[] = [];
    surface.watchPageEvents?.((event) => seen.push(event));
    native.emit?.(terminated);
    expect(seen).toEqual([terminated]);
  });

  it('records the closed page in the recording events before the reloaded page events', async () => {
    const surface = await open();
    native.emit?.(terminated);
    native.pageEvents = [{ kind: 'tap', at: 2_000, url: 'https://box.example/', target: 'button' }];
    const events = await surface.source().events?.();
    expect(events).toEqual([
      { kind: 'page-terminated', at: 1_000, url: 'https://box.example/', sinceOpenMs: 77_000, availableMemoryMB: 120, count: 1 },
      { kind: 'tap', at: 2_000, url: 'https://box.example/', target: 'button' },
    ]);
    expect(await surface.source().events?.()).toEqual([]);
  });

  it('keeps the page status out of the recording and hands the latest one with a closed page', async () => {
    const surface = await open();
    const seen: ReviewPageEvent[] = [];
    surface.watchPageEvents?.((event) => seen.push(event));
    const tap = { kind: 'tap', at: 1_400, url: 'https://box.example/', target: 'button' };
    native.pageEvents = [tap, { kind: 'psbx-status', at: 1_500, gap: 300, vis: 'visible', mic: 1, micMuted: 0, nodes: 2000, path: '/flow' }];
    expect(await surface.source().events?.()).toEqual([tap]);
    native.emit?.({ ...terminated, at: 2_000 });
    expect(seen[0].pageStatus).toMatchObject({ at: 1_500, gap: 300, mic: 1, micMuted: 0, nodes: 2000, path: '/flow' });
    expect(typeof seen[0].pageStatus?.receivedAt).toBe('number');
    // The reloaded page has not reported yet: being closed again does not carry the previous page's state
    native.emit?.({ ...terminated, at: 3_000, count: 2 });
    expect(seen[1].pageStatus).toBeUndefined();
    // Lifecycle events in the recording carry no page state
    const events = await surface.source().events?.() ?? [];
    expect(events).toHaveLength(2);
    expect(events.some((item) => 'pageStatus' in (item as object))).toBe(false);
  });

  it('keeps the lifecycle record when the product page cannot be read', async () => {
    const surface = await open();
    native.emit?.({ kind: 'navigation', at: 3_000, url: 'https://box.example/', sinceOpenMs: 5_000, type: 'reload' });
    native.failEvents = true;
    expect(await surface.source().events?.()).toEqual([{ kind: 'page-load', at: 3_000, url: 'https://box.example/', sinceOpenMs: 5_000, type: 'reload' }]);
  });

  it('stops listening when the review closes', async () => {
    const surface = await open();
    await surface.close();
    expect(native.stopped).toBe(1);
  });

  it('only takes the events of its own page when several pages are open', async () => {
    const { nativeReview } = await import('../../src/lib/nativeReview');
    const surface = await open();
    const id = vi.mocked(nativeReview.open).mock.lastCall?.[0];
    const seen: ReviewPageEvent[] = [];
    surface.watchPageEvents?.((event) => seen.push(event));
    native.emit?.({ ...terminated, id: 'some-other-page' });
    native.emit?.({ ...terminated, id });
    expect(seen).toEqual([{ ...terminated, id }]);
  });
});

describe('native product page opened ahead of time', () => {
  beforeEach(async () => {
    native.pageEvents = [];
    native.failEvents = false;
    native.stopped = 0;
    vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} });
    vi.stubGlobal('window', { addEventListener: () => {}, removeEventListener: () => {}, innerWidth: 390, innerHeight: 844 });
    const { nativeReview } = await import('../../src/lib/nativeReview');
    vi.mocked(nativeReview.open).mockClear();
    vi.mocked(nativeReview.open).mockImplementation(async () => ({ ok: true }));
    vi.mocked(nativeReview.rect).mockClear();
    vi.mocked(nativeReview.close).mockClear();
    vi.mocked(nativeReview.events).mockClear();
  });
  afterEach(() => { vi.unstubAllGlobals(); });

  it('loads hidden in place, then shows that same page when the review opens and drops what it logged before', async () => {
    const { nativeReview } = await import('../../src/lib/nativeReview');
    const surface = reviewSurface({ id: 'box-1' } as BoxSummary);
    surface.preload('https://box.example/');
    expect(nativeReview.open).toHaveBeenCalledOnce();
    // Placed over the product area at its size, and handed to the native shell transparent and not clickable (parked)
    const [, , waiting, parked] = vi.mocked(nativeReview.open).mock.calls[0];
    expect(parked).toBe(true);
    expect(waiting).toMatchObject({ x: 0, width: 390 });
    expect(waiting.height).toBeGreaterThan(0);
    expect(surface.preloaded('https://box.example/')).toBe(true);
    expect(surface.preloaded('https://other.example/')).toBe(false);

    // Navigation while parked and actions the product page records on its own are not part of the recording
    native.emit?.({ kind: 'navigation', at: 1_000, url: 'https://box.example/app/', sinceOpenMs: 900, type: 'other' });
    native.pageEvents = [{ kind: 'tap', at: 1_100, url: 'https://box.example/app/', target: 'auto-open' }];
    await surface.open(stage, 'https://box.example/');
    expect(nativeReview.open).toHaveBeenCalledOnce();
    const id = vi.mocked(nativeReview.open).mock.calls[0][0];
    expect(nativeReview.rect).toHaveBeenCalledWith(id, { x: 0, y: 0, width: 390, height: 600, viewportWidth: 390 });
    expect(await surface.source().events?.()).toEqual([]);

    // Only what happens after the person comes in is recorded
    native.emit?.(terminated);
    expect(await surface.source().events?.()).toEqual([{ kind: 'page-terminated', at: 1_000, url: 'https://box.example/', sinceOpenMs: 77_000, availableMemoryMB: 120, count: 1 }]);
  });

  it('hides the page again when leaving the review instead of closing it', async () => {
    const { nativeReview } = await import('../../src/lib/nativeReview');
    const surface = reviewSurface({ id: 'box-1' } as BoxSummary);
    await surface.open(stage, 'https://box.example/');
    vi.mocked(nativeReview.rect).mockClear();
    surface.park();
    // Stays in place and turns transparent and unclickable again
    expect(nativeReview.rect).toHaveBeenCalledWith(vi.mocked(nativeReview.open).mock.calls[0][0], { x: 0, y: 0, width: 390, height: 600, viewportWidth: 390 }, true);
    expect(nativeReview.close).not.toHaveBeenCalled();
    // Going in again shows the same page; it is not reopened
    await surface.open(stage, 'https://box.example/');
    expect(nativeReview.open).toHaveBeenCalledOnce();
  });

  it('opens again on screen when loading ahead of time failed', async () => {
    const { nativeReview } = await import('../../src/lib/nativeReview');
    vi.mocked(nativeReview.open).mockImplementationOnce(async () => { throw new Error('offline'); });
    const surface = reviewSurface({ id: 'box-1' } as BoxSummary);
    surface.preload('https://box.example/');
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(surface.preloaded('https://box.example/')).toBe(false);
    await surface.open(stage, 'https://box.example/');
    expect(nativeReview.open).toHaveBeenCalledTimes(2);
    expect(vi.mocked(nativeReview.open).mock.calls[1][3]).toBe(false);
  });

  it('each review has its own page: opening one keeps the others, closing one closes only its own', async () => {
    const { nativeReview } = await import('../../src/lib/nativeReview');
    const older = reviewSurface({ id: 'box-1' } as BoxSummary);
    older.preload('https://box.example/');
    const newer = reviewSurface({ id: 'box-2' } as BoxSummary);
    await newer.open(stage, 'https://box2.example/');
    const [olderId, newerId] = vi.mocked(nativeReview.open).mock.calls.map((call) => call[0]);
    expect(olderId).not.toBe(newerId);
    expect(older.preloaded('https://box.example/')).toBe(true);
    await older.close();
    expect(nativeReview.close).toHaveBeenCalledWith(olderId);
    vi.mocked(nativeReview.rect).mockClear();
    older.park();
    expect(nativeReview.rect).not.toHaveBeenCalled();
    await newer.close();
    expect(nativeReview.close).toHaveBeenLastCalledWith(newerId);
    expect(nativeReview.close).toHaveBeenCalledTimes(2);
  });
});

describe('iOS: settings for the page the native shell opens when a review push arrives', () => {
  afterEach(() => { vi.unstubAllGlobals(); platform.value = 'ios'; });

  it('sends where the hidden page goes once, and again only when that spot changes', async () => {
    const { nativeReview } = await import('../../src/lib/nativeReview');
    vi.mocked(nativeReview.configure).mockClear();
    vi.stubGlobal('window', { innerWidth: 390, innerHeight: 844 });
    configureNativePreload();
    configureNativePreload();
    expect(nativeReview.configure).toHaveBeenCalledOnce();
    const [first] = vi.mocked(nativeReview.configure).mock.calls[0];
    expect(first).toMatchObject({ x: 0, width: 390, viewportWidth: 390 });
    expect(first.height).toBeGreaterThan(0);
    // Rotating or resizing the window: send again only when the parked position changed
    vi.stubGlobal('window', { innerWidth: 844, innerHeight: 390 });
    configureNativePreload();
    expect(nativeReview.configure).toHaveBeenCalledTimes(2);
    expect(vi.mocked(nativeReview.configure).mock.calls[1][0]).toMatchObject({ width: 844, viewportWidth: 844 });
  });

  it('does nothing outside iOS (Android, desktop and the web open it when the app is in front)', async () => {
    const { nativeReview } = await import('../../src/lib/nativeReview');
    vi.mocked(nativeReview.configure).mockClear();
    platform.value = 'android';
    vi.stubGlobal('window', { innerWidth: 400, innerHeight: 900 });
    configureNativePreload();
    expect(nativeReview.configure).not.toHaveBeenCalled();
  });
});
