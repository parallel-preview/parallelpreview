// @vitest-environment jsdom
// Preloading handovers: which ones open ahead (at most three pages, not counting the one in use, one load at a time), when they close, and whether
// "use it" gets the preloaded page. The product page itself is a stand-in.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BoxSummary } from '../../src/api/types';

type Fake = { url: string; preload: ReturnType<typeof vi.fn>; park: ReturnType<typeof vi.fn>; close: ReturnType<typeof vi.fn>; boxId: string; loaded: () => void };
const h = vi.hoisted(() => ({ surfaces: [] as Fake[] }));

vi.mock('../../src/lib/reviewSurface', () => ({
  configureNativePreload: vi.fn(),
  reviewSurface: (box: { id: string }) => {
    const fake = {
      boxId: box.id,
      url: '',
      loaded: () => {},
      // Stand-in product page: loaded only when the test calls loaded()
      preload: vi.fn((url: string) => { fake.url = url; return new Promise<void>((resolve) => { fake.loaded = resolve; }); }),
      preloaded: (url: string) => fake.url === url,
      park: vi.fn(),
      close: vi.fn(async () => {}),
    };
    h.surfaces.push(fake as unknown as Fake);
    return fake;
  },
}));

const box = (id: string, review: string, minutesAgo: number, status = 'ready', screen = false): BoxSummary => ({
  id, status, lifecycle: '', sceneUrl: '', takeoverUrl: '', size: 1, createdAt: '',
  review: { id: review, what: '', url: `https://${id}.box.example/`, screen, createdAt: new Date(Date.now() - minutesAgo * 60_000).toISOString() },
} as BoxSummary);

let visibility: DocumentVisibilityState = 'visible';
let warm: typeof import('../../src/lib/reviewWarm');

beforeEach(async () => {
  vi.resetModules();
  h.surfaces.length = 0;
  visibility = 'visible';
  vi.spyOn(document, 'visibilityState', 'get').mockImplementation(() => visibility);
  vi.useFakeTimers();
  vi.setSystemTime(new Date('2026-10-14T04:00:00Z'));
  warm = await import('../../src/lib/reviewWarm');
});
afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

const opened = () => h.surfaces.filter((surface) => !surface.close.mock.calls.length).map((surface) => surface.boxId).sort();
const loading = () => h.surfaces.filter((surface) => surface.preload.mock.calls.length && !surface.close.mock.calls.length).map((surface) => surface.boxId).sort();
// This page has loaded; then wait for it to finish its startup fetches (5 seconds)
const finishLoading = async (boxId: string) => {
  h.surfaces.find((surface) => surface.boxId === boxId && surface.preload.mock.calls.length)?.loaded();
  await vi.advanceTimersByTimeAsync(5_000);
};

describe('opening delivered web reviews ahead of time', () => {
  it('opens the three newest web reviews of boxes that are awake, not frozen boxes or screen reviews', () => {
    const list = [box('old', 'r1', 30), box('cold', 'r2', 1, 'frozen'), box('phone', 'r3', 0, 'ready', true), box('new', 'r4', 5), box('mid', 'r5', 10), box('older', 'r6', 20)];
    warm.syncWarmReviews(list);
    expect(h.surfaces.map((surface) => surface.boxId)).toEqual(['new', 'mid', 'older']);
    expect(h.surfaces[0].preload).toHaveBeenCalledWith('https://new.box.example/');
    // The same handover is not reopened
    warm.syncWarmReviews(list);
    expect(h.surfaces).toHaveLength(3);
  });

  it('loads one page at a time, newest first, each after the previous one has loaded and settled', async () => {
    warm.syncWarmReviews([box('a', 'r1', 3), box('b', 'r2', 2), box('c', 'r3', 1)]);
    expect(loading()).toEqual(['c']);
    await vi.advanceTimersByTimeAsync(4_000);
    expect(loading()).toEqual(['c']);
    await finishLoading('c');
    expect(loading()).toEqual(['b', 'c']);
    // Never finishes loading (network stuck): stop waiting after 30 seconds and move to the next page
    await vi.advanceTimersByTimeAsync(35_000);
    expect(loading()).toEqual(['a', 'b', 'c']);
  });

  it('opens the box the person is looking at first, and the oldest of the others gives way', () => {
    const list = [box('a', 'r1', 30), box('b', 'r2', 1), box('c', 'r3', 2), box('d', 'r4', 3)];
    warm.syncWarmReviews(list);
    expect(opened()).toEqual(['b', 'c', 'd']);
    warm.syncWarmReviews(list, 'a');
    expect(opened()).toEqual(['a', 'b', 'c']);
  });

  it('a newer delivery takes the place of the oldest page, and a page closes when its box freezes or its review is gone', () => {
    warm.syncWarmReviews([box('a', 'r1', 30), box('b', 'r2', 20), box('c', 'r3', 10)]);
    warm.syncWarmReviews([box('a', 'r1', 30), box('b', 'r2', 20), box('c', 'r3', 10), box('d', 'r4', 1)]);
    expect(opened()).toEqual(['b', 'c', 'd']);
    warm.syncWarmReviews([box('b', 'r2', 20, 'frozen'), box('c', 'r3', 10), box('d', 'r4', 1)]);
    expect(opened()).toEqual(['c', 'd']);
    // The AI hands over again: the old version's page closes and the new one opens; a reviewed one's page (report sent) closes too
    warm.syncWarmReviews([box('c', 'r9', 0), box('d', 'r4', 1)]);
    expect(opened()).toEqual(['c', 'd']);
    expect(h.surfaces.filter((surface) => surface.boxId === 'c')).toHaveLength(2);
    warm.syncWarmReviews([box('c', 'r9', 0), { ...box('d', 'r4', 1), review: undefined }]);
    expect(opened()).toEqual(['c']);
  });

  it('keeps loading the next deliveries while the person is using a review, so the next one opens at once', async () => {
    warm.syncWarmReviews([box('a', 'r1', 1)], 'a');
    const using = warm.claimReviewSurface(box('a', 'r1', 1));
    warm.holdReviewSurface(using);
    // Handovers arriving while the person uses a still open in the background, at most three pages, not counting the one in use; one page loads before the next
    const list = [box('a', 'r1', 1), box('b', 'r2', 0.5), box('c', 'r3', 0.4), box('d', 'r4', 0.3), box('e', 'r5', 0.2)];
    await finishLoading('a');
    warm.syncWarmReviews(list, 'a');
    expect(opened()).toEqual(['a', 'c', 'd', 'e']);
    expect(loading()).toEqual(['a', 'e']);
    await finishLoading('e');
    expect(loading()).toEqual(['a', 'd', 'e']);
    expect(using.close).not.toHaveBeenCalled();
    // Leaving a: it is hidden but kept (the person is still on a's box page), and the earliest of the others gives way
    warm.releaseReviewSurface(using);
    expect(using.park).toHaveBeenCalledOnce();
    expect(opened()).toEqual(['a', 'd', 'e']);
    // Back to the list: a, seen but without a report, goes behind the unseen ones and gives way to c
    warm.syncWarmReviews(list);
    expect(opened()).toEqual(['c', 'd', 'e']);
    expect(using.close).toHaveBeenCalledOnce();
    // Opening e gets the preloaded page directly
    const next = warm.claimReviewSurface(list[4]);
    expect(next).toBe(h.surfaces.find((surface) => surface.boxId === 'e'));
    expect(next.preload).toHaveBeenCalledOnce();
  });

  it('the review page takes the page opened ahead of time and leaving parks it for next time', () => {
    const list = [box('a', 'r1', 1)];
    warm.syncWarmReviews(list, 'a');
    const surface = warm.claimReviewSurface(list[0]);
    expect(surface).toBe(h.surfaces[0]);
    expect(h.surfaces).toHaveLength(1);
    warm.releaseReviewSurface(surface);
    expect(h.surfaces[0].park).toHaveBeenCalledOnce();
    expect(h.surfaces[0].close).not.toHaveBeenCalled();
    expect(warm.claimReviewSurface(list[0])).toBe(surface);
  });

  it('a page someone is using is never closed for sitting idle', () => {
    const list = [box('a', 'r1', 1)];
    warm.syncWarmReviews(list, 'a');
    const surface = warm.claimReviewSurface(list[0]);
    warm.holdReviewSurface(surface);
    for (let i = 0; i < 240; i += 1) {
      vi.advanceTimersByTime(5_000);
      warm.syncWarmReviews(list, 'a');
    }
    expect(h.surfaces[0].close).not.toHaveBeenCalled();
  });

  it('a review without a page opened ahead of time starts loading at once, and the pages opened ahead stay', () => {
    warm.syncWarmReviews([box('a', 'r1', 1)]);
    const surface = warm.claimReviewSurface(box('b', 'r2', 0));
    expect(h.surfaces[0].close).not.toHaveBeenCalled();
    expect(surface).toBe(h.surfaces[1]);
    // The page the person wants does not queue: it starts loading right away even while a is loading
    expect(h.surfaces[1].preload).toHaveBeenCalledWith('https://b.box.example/');
    // A handover whose box is frozen: the "use it" page opens it after waking the box, so it is not preloaded here
    expect(h.surfaces.length).toBe(2);
    const frozen = warm.claimReviewSurface(box('f', 'r9', 0, 'frozen'));
    expect(vi.mocked(frozen.preload)).not.toHaveBeenCalled();
    // Reviewing on the box screen leaves preloaded pages alone
    warm.releaseReviewSurface(surface);
    warm.claimReviewSurface(box('c', 'r3', 0, 'ready', true));
    expect(opened()).toEqual(['a', 'b', 'c', 'f']);
  });

  it('closes a page left unused for 10 minutes in the foreground and only reopens it when the person opens that box', () => {
    const list = [box('a', 'r1', 1)];
    warm.syncWarmReviews(list);
    for (let i = 0; i < 120; i += 1) {
      vi.advanceTimersByTime(5_000);
      warm.syncWarmReviews(list);
    }
    expect(h.surfaces[0].close).toHaveBeenCalledOnce();
    vi.advanceTimersByTime(5_000);
    warm.syncWarmReviews(list);
    expect(h.surfaces).toHaveLength(1);
    warm.syncWarmReviews(list, 'a');
    expect(h.surfaces).toHaveLength(2);
  });

  it('time in the background does not count toward closing the page', () => {
    const list = [box('a', 'r1', 1)];
    warm.syncWarmReviews(list);
    visibility = 'hidden';
    vi.advanceTimersByTime(60 * 60_000);
    warm.syncWarmReviews(list);
    visibility = 'visible';
    // App in the background for an hour: the round on return counts at most 30 seconds
    vi.advanceTimersByTime(60 * 60_000);
    warm.syncWarmReviews(list);
    expect(h.surfaces[0].close).not.toHaveBeenCalled();
  });

  it('the guest review page opens its box even when three pages are already waiting', () => {
    warm.syncWarmReviews([box('a', 'r1', 1), box('b', 'r2', 2), box('c', 'r3', 3)]);
    warm.warmReview(box('guest', 'r4', 30), true);
    expect(opened()).toEqual(['a', 'b', 'guest']);
  });

  it('does not open pages while the app is in the background, and closes them all on sign-out', () => {
    visibility = 'hidden';
    warm.syncWarmReviews([box('a', 'r1', 1)]);
    expect(h.surfaces).toHaveLength(0);
    visibility = 'visible';
    warm.syncWarmReviews([box('a', 'r1', 1), box('b', 'r2', 2)]);
    warm.closeWarmReview();
    expect(opened()).toEqual([]);
  });
});
