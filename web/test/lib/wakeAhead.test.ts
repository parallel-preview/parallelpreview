// @vitest-environment jsdom
// When the person opens the app, frozen handovers among the first two on the visible tab are woken ahead, without updating last-used time:
// only frozen ones among the first two, never awake ones, and no third one to fill in; the same box is not woken again within a minute; failed wakes
// are not shown, only unexpected errors are logged. It wakes when the list is read, and again on return to foreground, tab change, or coming back from a box page.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BoxSummary } from '../../src/api/types';

const h = vi.hoisted(() => ({ wakeBoxAhead: vi.fn(), reportError: vi.fn() }));
vi.mock('../../src/api/client', () => ({
  api: { wakeBoxAhead: h.wakeBoxAhead },
  ApiError: class ApiError extends Error { constructor(public status: number, public code: string, message: string) { super(message); } },
}));
vi.mock('../../src/lib/clientLog', () => ({ reportError: h.reportError }));

const { ApiError } = await import('../../src/api/client');
const { WAKE_AHEAD_AGAIN_MS, resetWakeAhead, useWakeAhead, wakeAhead, wakeAheadTargets } = await import('../../src/lib/wakeAhead');

const now = Date.parse('2026-11-18T09:00:00Z');
const ago = (minutes: number) => new Date(now - minutes * 60_000).toISOString();
// control's waiting flag: only boxes with a handover that are not stopped have it
const box = (id: string, status: string, reviewedMinutesAgo?: number) => ({
  id, status,
  ...(reviewedMinutesAgo === undefined ? {} : { review: { id: `r-${id}`, what: '', createdAt: ago(reviewedMinutesAgo) } }),
  ...(reviewedMinutesAgo === undefined || status === 'terminated' ? {} : { waiting: { kind: 'review', at: ago(reviewedMinutesAgo) } }),
}) as BoxSummary;
const ids = (list: BoxSummary[]) => list.map((b) => b.id);

let visibility: DocumentVisibilityState = 'visible';
beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  vi.spyOn(document, 'visibilityState', 'get').mockImplementation(() => visibility);
  visibility = 'visible';
  h.wakeBoxAhead.mockReset().mockResolvedValue({ status: 'ready' });
  h.reportError.mockReset();
  resetWakeAhead();
});
afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe('wakeAheadTargets', () => {
  it('takes the two newest reviews and only the frozen ones among them', () => {
    const list = [
      box('old-frozen', 'frozen', 90),
      box('newest-frozen', 'frozen', 1),
      box('no-review-frozen', 'frozen'),
      box('second-awake', 'ready', 5),
      box('ended', 'terminated', 0),
    ];
    // The first two are newest-frozen and second-awake; the awake one is not woken, and the third one, old-frozen, is not filled in
    expect(ids(wakeAheadTargets(list))).toEqual(['newest-frozen']);
    expect(ids(wakeAheadTargets([box('a', 'frozen', 3), box('b', 'frozen', 2), box('c', 'frozen', 1)]))).toEqual(['c', 'b']);
    // An archived box needs a cold start and is restored only when the person actually opens it: not woken ahead
    expect(ids(wakeAheadTargets([box('arch', 'archived', 1), box('fz', 'frozen', 2)]))).toEqual(['fz']);
  });
});

describe('wakeAhead', () => {
  it('asks control to wake ahead once a minute at most per box', () => {
    const list = [box('a', 'frozen', 2), box('b', 'frozen', 1)];
    expect(wakeAhead('tok', list, now)).toEqual(['b', 'a']);
    expect(h.wakeBoxAhead).toHaveBeenCalledWith('tok', 'b');
    expect(h.wakeBoxAhead).toHaveBeenCalledWith('tok', 'a');
    expect(wakeAhead('tok', list, now + 10_000)).toEqual([]);
    expect(wakeAhead('tok', list, now + WAKE_AHEAD_AGAIN_MS)).toEqual(['b', 'a']);
    expect(h.wakeBoxAhead).toHaveBeenCalledTimes(4);
  });

  it('keeps boxes that cannot wake quiet and logs only what was not expected', async () => {
    for (const status of [409, 402, 429, 503, 404, 0]) {
      h.wakeBoxAhead.mockRejectedValueOnce(new ApiError(status, 'x', 'no'));
      wakeAhead('tok', [box(`b${status}`, 'frozen', 1)], now);
    }
    await Promise.resolve();
    await Promise.resolve();
    expect(h.reportError).not.toHaveBeenCalled();
    h.wakeBoxAhead.mockRejectedValueOnce(new ApiError(500, 'x', 'boom'));
    wakeAhead('tok', [box('b500', 'frozen', 1)], now);
    await vi.waitFor(() => expect(h.reportError).toHaveBeenCalledWith(expect.stringContaining('[wake-ahead] box=b500: 500')));
  });
});

describe('useWakeAhead', () => {
  let root: Root;
  let container: HTMLDivElement;
  beforeEach(() => {
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
  });
  afterEach(async () => {
    await act(async () => root.unmount());
    container.remove();
  });
  const Probe = (props: { boxes: BoxSummary[] | null; list: string | null }) => {
    useWakeAhead('tok', props.boxes, props.list);
    return null;
  };
  const show = (boxes: BoxSummary[] | null, list: string | null = 'acme') => act(async () => root.render(createElement(Probe, { boxes, list })));

  it('wakes ahead when the list first loads, when the app comes back, when another product is shown and back from a box', async () => {
    vi.useFakeTimers();
    vi.setSystemTime(now);
    try {
      await show(null);
      expect(h.wakeBoxAhead).not.toHaveBeenCalled();
      const list = [box('a', 'frozen', 1)];
      await show(list);
      expect(h.wakeBoxAhead).toHaveBeenCalledTimes(1);
      // The list rereads every 5 seconds: it does not wake each time
      await show([box('a', 'frozen', 1)]);
      expect(h.wakeBoxAhead).toHaveBeenCalledTimes(1);

      // Back to foreground (a minute later): wakes again
      vi.setSystemTime(now + WAKE_AHEAD_AGAIN_MS);
      visibility = 'hidden';
      await act(async () => { document.dispatchEvent(new Event('visibilitychange')); });
      expect(h.wakeBoxAhead).toHaveBeenCalledTimes(1);
      visibility = 'visible';
      await act(async () => { document.dispatchEvent(new Event('visibilitychange')); });
      expect(h.wakeBoxAhead).toHaveBeenCalledTimes(2);

      // Open a box, then return to the list
      vi.setSystemTime(now + 2 * WAKE_AHEAD_AGAIN_MS);
      await show(list, null);
      expect(h.wakeBoxAhead).toHaveBeenCalledTimes(2);
      await show(list, 'acme');
      expect(h.wakeBoxAhead).toHaveBeenCalledTimes(3);

      // Switch to another product tab: wakes that tab's boxes
      await show([box('m', 'frozen', 2)], 'lumen');
      expect(h.wakeBoxAhead).toHaveBeenCalledTimes(4);
      expect(h.wakeBoxAhead).toHaveBeenLastCalledWith('tok', 'm');
      // That tab rereads every 5 seconds: it does not wake each time
      await show([box('m', 'frozen', 2)], 'lumen');
      expect(h.wakeBoxAhead).toHaveBeenCalledTimes(4);
    } finally {
      vi.useRealTimers();
    }
  });
});
