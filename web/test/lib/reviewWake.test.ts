// @vitest-environment jsdom
// Wake all boxes (lib/reviewWake.ts): only frozen or archived boxes waiting for you count; the confirm dialog says how many will wake and how many are archived.
// Opening the app resumes a run in progress and polls every few seconds until it finishes; pressing again while running sends nothing; after stopping it no
// longer polls, and a failed stop gets one line of explanation.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BoxSummary, ReviewWakeRound } from '../../src/api/types';

const h = vi.hoisted(() => ({ startReviewWake: vi.fn(), reviewWakeStatus: vi.fn(), stopReviewWake: vi.fn(), reportError: vi.fn() }));
vi.mock('../../src/api/client', () => ({
  api: { startReviewWake: h.startReviewWake, reviewWakeStatus: h.reviewWakeStatus, stopReviewWake: h.stopReviewWake },
  ApiError: class ApiError extends Error { constructor(public status: number, public code: string, message: string) { super(message); } },
}));
vi.mock('../../src/lib/clientLog', () => ({ reportError: h.reportError }));

const { REVIEW_WAKE_POLL_MS, sleepingBoxes, useReviewWake, wakeAllCounts } = await import('../../src/lib/reviewWake');

const box = (id: string, status: string) => ({ id, status }) as BoxSummary;
const round = (extra: Partial<ReviewWakeRound> = {}): ReviewWakeRound =>
  ({ id: 'rw1', boxes: ['a', 'b', 'c'], ready: [], failed: {}, done: 0, total: 3, startedAt: '2026-12-10T01:00:00Z', holdUntil: '2026-12-10T01:50:00Z', ...extra });

describe('sleepingBoxes and wakeAllCounts', () => {
  it('counts the frozen and archived boxes to wake, and every box waiting with the archived ones among them', () => {
    const waiting = [box('a', 'frozen'), box('b', 'archived'), box('c', 'ready'), box('d', 'takeover'), box('e', 'starting')];
    expect(sleepingBoxes(waiting).map((b) => b.id)).toEqual(['a', 'b']);
    expect(wakeAllCounts(waiting)).toEqual({ total: 5, archived: 1 });
  });
});

describe('useReviewWake', () => {
  let root: Root;
  let container: HTMLDivElement;
  let seen: ReturnType<typeof useReviewWake>;
  function Probe({ token }: { token: string }) {
    seen = useReviewWake(token);
    return null;
  }
  const show = (token = 'member') => act(async () => root.render(createElement(Probe, { token })));

  beforeEach(() => {
    vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
    vi.useFakeTimers();
    container = document.createElement('div');
    root = createRoot(container);
    h.reviewWakeStatus.mockReset().mockResolvedValue({ round: null });
    h.startReviewWake.mockReset();
    h.stopReviewWake.mockReset();
    h.reportError.mockReset();
  });
  afterEach(async () => {
    await act(async () => root.unmount());
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it('picks up the round still running, asks every few seconds until it is done, then stops asking', async () => {
    h.reviewWakeStatus.mockResolvedValue({ round: round({ ready: ['a'] }) });
    await show();
    expect(seen.running).toBe(true);
    expect(seen.round?.ready).toEqual(['a']);
    h.reviewWakeStatus.mockResolvedValue({ round: round({ ready: ['a', 'b'], failed: { c: 'credits' }, doneAt: '2026-12-10T01:03:00Z' }) });
    await act(async () => { await vi.advanceTimersByTimeAsync(REVIEW_WAKE_POLL_MS); });
    expect(seen.running).toBe(false);
    const asked = h.reviewWakeStatus.mock.calls.length;
    await act(async () => { await vi.advanceTimersByTimeAsync(REVIEW_WAKE_POLL_MS * 5); });
    expect(h.reviewWakeStatus.mock.calls.length).toBe(asked);
  });

  it('starts a round once while it runs, and says so when it could not start', async () => {
    await show();
    expect(seen.round).toBeNull();
    h.startReviewWake.mockResolvedValue({ round: round() });
    await act(async () => { seen.start(); });
    expect(seen.running).toBe(true);
    await act(async () => { seen.start(); });
    expect(h.startReviewWake).toHaveBeenCalledTimes(1);

    h.reviewWakeStatus.mockResolvedValue({ round: round({ ready: ['a', 'b', 'c'], doneAt: '2026-12-10T01:03:00Z' }) });
    await act(async () => { await vi.advanceTimersByTimeAsync(REVIEW_WAKE_POLL_MS); });
    expect(seen.running).toBe(false);
    h.startReviewWake.mockRejectedValue(new TypeError('Failed to fetch'));
    await act(async () => { seen.start(); });
    expect(seen.failed).toBe('start');
    expect(h.reportError).toHaveBeenCalledTimes(1);
  });

  it('stops the round, stops asking, and says so when it could not stop', async () => {
    h.reviewWakeStatus.mockResolvedValue({ round: round({ ready: ['a'], done: 1 }) });
    await show();
    expect(seen.running).toBe(true);
    h.stopReviewWake.mockRejectedValue(new TypeError('Failed to fetch'));
    await act(async () => { seen.stop(); });
    expect(seen.failed).toBe('stop');
    expect(seen.running).toBe(true);

    h.stopReviewWake.mockResolvedValue({ round: round({ ready: ['a'], done: 1, doneAt: '2026-12-10T01:02:00Z' }) });
    await act(async () => { seen.stop(); });
    expect(h.stopReviewWake).toHaveBeenCalledTimes(2);
    expect(seen.failed).toBeNull();
    expect(seen.running).toBe(false);
    const asked = h.reviewWakeStatus.mock.calls.length;
    await act(async () => { await vi.advanceTimersByTimeAsync(REVIEW_WAKE_POLL_MS * 3); });
    expect(h.reviewWakeStatus.mock.calls.length).toBe(asked);
    // Nothing running, nothing to stop
    await act(async () => { seen.stop(); });
    expect(h.stopReviewWake).toHaveBeenCalledTimes(2);
  });

  it('asks nothing without an account (the public page)', async () => {
    await show('');
    expect(h.reviewWakeStatus).not.toHaveBeenCalled();
  });
});
