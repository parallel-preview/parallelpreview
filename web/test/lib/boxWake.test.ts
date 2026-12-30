// @vitest-environment jsdom
// Opening a frozen box wakes it by itself: keep asking until it is awake (box thawed, phone back on); when there is no room, say which host it is waiting for
// from the reason control returns and ask again a bit later; stop and tell the person when credits run out. A page with a box open checks in once a minute,
// and stops checking in when the page is hidden or untouched for 30 minutes.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { WakeTarget } from '../../src/lib/boxWake';

const h = vi.hoisted(() => ({ wakeBox: vi.fn(), reportError: vi.fn() }));
vi.mock('../../src/api/client', () => ({
  api: { wakeBox: h.wakeBox },
  ApiError: class ApiError extends Error { constructor(public status: number, public code: string, message: string, public reason = '') { super(message); } },
}));
vi.mock('../../src/lib/clientLog', () => ({ reportError: h.reportError }));

const { ApiError } = await import('../../src/api/client');
const { PRESENCE_IDLE_MS, PRESENCE_MS, WAKE_POLL_MS, WAKE_RETRY_ADDING_MS, WAKE_RETRY_MS, WAKE_RETRY_NO_HOST_MS, useBoxAwake, wakeUntilAwake } = await import('../../src/lib/boxWake');
type BoxAwake = ReturnType<typeof useBoxAwake>;

let visibility: DocumentVisibilityState = 'visible';
beforeEach(() => {
  vi.useFakeTimers();
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  vi.spyOn(document, 'visibilityState', 'get').mockImplementation(() => visibility);
  visibility = 'visible';
  h.wakeBox.mockReset();
  h.reportError.mockReset();
});
afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe('wakeUntilAwake', () => {
  it('keeps asking while the box thaws and its phone comes back, then resolves', async () => {
    h.wakeBox
      .mockResolvedValueOnce({ status: 'frozen', phase: 'box' })
      .mockResolvedValueOnce({ status: 'ready', phase: 'phone', phone: 'ios' })
      .mockResolvedValueOnce({ status: 'ready' });
    const waits: { phase: string; phone: string; since: number; host: string }[] = [];
    let done = false;
    void wakeUntilAwake('tok', 'bx1', 'screen', (wait) => waits.push(wait), () => false).then(() => { done = true; });
    await vi.advanceTimersByTimeAsync(WAKE_POLL_MS * 3);
    expect(done).toBe(true);
    expect(h.wakeBox).toHaveBeenCalledTimes(3);
    expect(h.wakeBox).toHaveBeenCalledWith('tok', 'bx1', true);
    expect(waits.map((wait) => wait.phase)).toEqual(['box', 'phone']);
    expect(waits[1].phone).toBe('ios');
    // Seconds waited count from the first attempt and do not restart when the phase changes
    expect(waits[1].since).toBe(waits[0].since);
  });

  it('a web page waits for the box only: it opens once the box is up while the box\'s phone is still coming back', async () => {
    h.wakeBox
      .mockResolvedValueOnce({ status: 'frozen', phase: 'box' })
      .mockResolvedValueOnce({ status: 'ready', phase: 'phone', phone: 'ios' });
    const waits: { phase: string }[] = [];
    let done = false;
    void wakeUntilAwake('tok', 'bx1', 'web', (wait) => waits.push(wait), () => false).then(() => { done = true; });
    await vi.advanceTimersByTimeAsync(WAKE_POLL_MS * 2);
    expect(done).toBe(true);
    expect(h.wakeBox).toHaveBeenCalledTimes(2);
    expect(waits.map((wait) => wait.phase)).toEqual(['box']);
  });

  it('says what the server is doing with the box at that moment', async () => {
    h.wakeBox
      .mockResolvedValueOnce({ status: 'frozen', phase: 'box', doing: 'freezing' })
      .mockResolvedValueOnce({ status: 'frozen', phase: 'box', doing: 'thawing' })
      .mockResolvedValueOnce({ status: 'frozen', phase: 'box', doing: 'moving' })
      .mockResolvedValueOnce({ status: 'ready', phase: 'phone', phone: 'android' })
      .mockResolvedValueOnce({ status: 'ready' });
    const waits: { phase: string; doing?: string }[] = [];
    let done = false;
    void wakeUntilAwake('tok', 'bx1', 'screen', (wait) => waits.push(wait), () => false).then(() => { done = true; });
    await vi.advanceTimersByTimeAsync(WAKE_POLL_MS * 5);
    expect(done).toBe(true);
    expect(waits.map((wait) => [wait.phase, wait.doing])).toEqual([['box', 'freezing'], ['box', 'thawing'], ['box', 'moving'], ['phone', undefined]]);
  });

  it('keeps saying an archived box is being restored when one answer is lost', async () => {
    h.wakeBox
      .mockResolvedValueOnce({ status: 'archived', phase: 'box', doing: 'restoring' })
      .mockRejectedValueOnce(new ApiError(503, 'invalid_response', 'HTTP 503'))
      .mockResolvedValueOnce({ status: 'ready' });
    const waits: { doing?: string }[] = [];
    let done = false;
    void wakeUntilAwake('tok', 'bx1', 'screen', (wait) => waits.push(wait), () => false).then(() => { done = true; });
    await vi.advanceTimersByTimeAsync(WAKE_POLL_MS + WAKE_RETRY_MS);
    expect(done).toBe(true);
    expect(waits.map((wait) => wait.doing)).toEqual(['restoring', 'restoring']);
  });

  // When control has no room it returns 503 {error, reason}: error is English for the AI, the screen speaks from reason
  const noRoom = (reason: string) => new ApiError(503, `box bx1 is frozen and no host has room to resume it right now (${reason})`, 'no room', reason);

  it('says another host is starting and asks again a bit later while hosts are being added', async () => {
    for (const reason of ['no_room', 'host_starting']) {
      h.wakeBox.mockReset();
      h.wakeBox.mockRejectedValueOnce(noRoom(reason)).mockResolvedValueOnce({ status: 'ready' });
      const waits: { host: string }[] = [];
      let done = false;
      void wakeUntilAwake('tok', 'bx1', 'screen', (wait) => waits.push(wait), () => false).then(() => { done = true; });
      await vi.advanceTimersByTimeAsync(WAKE_RETRY_ADDING_MS - 1);
      expect(done).toBe(false);
      expect(h.wakeBox).toHaveBeenCalledTimes(1);
      expect(waits).toEqual([expect.objectContaining({ host: 'adding' })]);
      await vi.advanceTimersByTimeAsync(1);
      expect(done).toBe(true);
    }
  });

  it('says no host can run the box and keeps asking once a minute until one can', async () => {
    h.wakeBox.mockRejectedValueOnce(noRoom('no_capable_host')).mockRejectedValueOnce(noRoom('no_capable_host')).mockResolvedValueOnce({ status: 'ready' });
    const waits: { host: string }[] = [];
    let done = false;
    void wakeUntilAwake('tok', 'bx1', 'screen', (wait) => waits.push(wait), () => false).then(() => { done = true; });
    await vi.advanceTimersByTimeAsync(WAKE_RETRY_NO_HOST_MS - 1);
    expect(h.wakeBox).toHaveBeenCalledTimes(1);
    expect(waits).toEqual([expect.objectContaining({ host: 'none' })]);
    await vi.advanceTimersByTimeAsync(WAKE_RETRY_NO_HOST_MS + 1);
    expect(h.wakeBox).toHaveBeenCalledTimes(3);
    expect(done).toBe(true);
    expect(waits.map((wait) => wait.host)).toEqual(['none', 'none']);
  });

  it('a 503 without a reason is not about hosts: plain waking text, asked again like other server errors', async () => {
    h.wakeBox.mockRejectedValueOnce(new ApiError(503, 'invalid_response', 'HTTP 503')).mockResolvedValueOnce({ status: 'ready' });
    const waits: { host: string }[] = [];
    let done = false;
    void wakeUntilAwake('tok', 'bx1', 'screen', (wait) => waits.push(wait), () => false).then(() => { done = true; });
    await vi.advanceTimersByTimeAsync(WAKE_RETRY_MS);
    expect(done).toBe(true);
    expect(waits).toEqual([expect.objectContaining({ host: '' })]);
  });

  it('stops on errors asking again cannot fix', async () => {
    h.wakeBox.mockRejectedValueOnce(new ApiError(402, 'INSUFFICIENT_CREDITS', 'no credits'));
    await expect(wakeUntilAwake('tok', 'bx1', 'screen', () => {}, () => false)).rejects.toMatchObject({ status: 402 });
  });
});

describe('useBoxAwake', () => {
  let root: Root;
  let container: HTMLDivElement;
  let state: BoxAwake | null = null;
  const Probe = ({ frozen, onAwake, target = 'screen' }: { frozen: boolean; onAwake: () => void; target?: WakeTarget }) => {
    state = useBoxAwake('bx1', 'tok', target, frozen, onAwake);
    return null;
  };
  beforeEach(() => {
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
  });
  afterEach(async () => {
    await act(async () => root.unmount());
    container.remove();
  });

  it('counts the wait from when the page started waiting, not from the first wake answer', async () => {
    let answer: (value: unknown) => void = () => undefined;
    h.wakeBox
      .mockImplementationOnce(() => new Promise((resolve) => { answer = resolve; }))
      .mockResolvedValue({ status: 'ready' });
    await act(async () => root.render(createElement(Probe, { frozen: true, onAwake: vi.fn() })));
    const since = state?.wait?.since;
    expect(since).toBeTypeOf('number');
    await act(async () => { await vi.advanceTimersByTimeAsync(8_000); });
    await act(async () => { answer({ status: 'frozen', phase: 'box', doing: 'thawing' }); });
    expect(state?.wait?.since).toBe(since);
  });

  it('reports presence when the page opens and every minute while the person is there', async () => {
    h.wakeBox.mockResolvedValue({ status: 'ready' });
    const onAwake = vi.fn();
    await act(async () => root.render(createElement(Probe, { frozen: false, onAwake })));
    expect(h.wakeBox).toHaveBeenCalledTimes(1);
    expect(h.wakeBox).toHaveBeenCalledWith('tok', 'bx1', true);
    await act(async () => { await vi.advanceTimersByTimeAsync(PRESENCE_MS); });
    expect(h.wakeBox).toHaveBeenCalledTimes(2);
    expect(onAwake).not.toHaveBeenCalled();
    expect(state?.wait).toBeNull();

    // Page hidden (switched to another app, screen locked): no check-in
    visibility = 'hidden';
    await act(async () => { document.dispatchEvent(new Event('visibilitychange')); });
    await act(async () => { await vi.advanceTimersByTimeAsync(PRESENCE_MS * 3); });
    expect(h.wakeBox).toHaveBeenCalledTimes(2);
    // Back again: check in right away
    visibility = 'visible';
    await act(async () => { document.dispatchEvent(new Event('visibilitychange')); });
    expect(h.wakeBox).toHaveBeenCalledTimes(3);

    // 30 minutes without touching anything: a forgotten window does not keep the box alive
    await act(async () => { await vi.advanceTimersByTimeAsync(PRESENCE_IDLE_MS + PRESENCE_MS); });
    const calls = h.wakeBox.mock.calls.length;
    await act(async () => { await vi.advanceTimersByTimeAsync(PRESENCE_MS * 3); });
    expect(h.wakeBox).toHaveBeenCalledTimes(calls);
    // One touch and it checks in again
    await act(async () => { window.dispatchEvent(new Event('pointerdown')); });
    expect(h.wakeBox).toHaveBeenCalledTimes(calls + 1);
  });

  it('shows the wait at once for a frozen box and reloads it once it is awake with its phone', async () => {
    h.wakeBox
      .mockResolvedValueOnce({ status: 'frozen', phase: 'box' })
      .mockResolvedValueOnce({ status: 'ready', phase: 'phone', phone: 'android' })
      .mockResolvedValue({ status: 'ready' });
    const onAwake = vi.fn();
    await act(async () => root.render(createElement(Probe, { frozen: true, onAwake })));
    expect(state?.wait).toMatchObject({ phase: 'box' });
    await act(async () => { await vi.advanceTimersByTimeAsync(WAKE_POLL_MS); });
    expect(state?.wait).toMatchObject({ phase: 'phone', phone: 'android' });
    expect(onAwake).not.toHaveBeenCalled();
    await act(async () => { await vi.advanceTimersByTimeAsync(WAKE_POLL_MS); });
    expect(state?.wait).toBeNull();
    expect(onAwake).toHaveBeenCalledOnce();
  });

  it('a page that opens a web page stops waiting and reloads the box once it is up, while its phone is still coming back', async () => {
    h.wakeBox
      .mockResolvedValueOnce({ status: 'frozen', phase: 'box' })
      .mockResolvedValue({ status: 'ready', phase: 'phone', phone: 'ios' });
    const onAwake = vi.fn();
    await act(async () => root.render(createElement(Probe, { frozen: true, onAwake, target: 'web' })));
    expect(state?.wait).toMatchObject({ phase: 'box' });
    await act(async () => { await vi.advanceTimersByTimeAsync(WAKE_POLL_MS); });
    expect(state?.wait).toBeNull();
    expect(onAwake).toHaveBeenCalledOnce();
    // Same box, switched to a page that shows the screen (watch, takeover): the screen is the phone, so wait for it to reconnect
    await act(async () => root.render(createElement(Probe, { frozen: false, onAwake, target: 'screen' })));
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(state?.wait).toMatchObject({ phase: 'phone', phone: 'ios' });
  });

  // When the handover link is refused (version withdrawn) the page stops waking (empty boxId) and starts again once the AI hands over a new version
  // and the link opens: the previous failed wake is not kept
  it('forgets a failed wake once the page stops waking, and wakes afresh when it starts again', async () => {
    let id = 'bx1';
    const Page = () => { state = useBoxAwake(id, 'tok', 'web', false, () => {}); return null; };
    h.wakeBox.mockRejectedValueOnce(new ApiError(401, 'http_error', 'review access expired or unavailable')).mockResolvedValue({ status: 'ready' });
    await act(async () => root.render(createElement(Page)));
    expect(state?.error).toBe('reviewOpenFailed');
    id = '';
    await act(async () => root.render(createElement(Page)));
    expect(state?.error).toBe('');
    expect(h.wakeBox).toHaveBeenCalledTimes(1);
    id = 'bx1';
    await act(async () => root.render(createElement(Page)));
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(h.wakeBox).toHaveBeenCalledTimes(2);
    expect(state?.error).toBe('');
    expect(state?.answered).toBe(true);
  });

  it('stops and says why when the owner is out of credits, until the person tries again', async () => {
    h.wakeBox.mockRejectedValueOnce(new ApiError(402, 'INSUFFICIENT_CREDITS', 'no credits')).mockResolvedValue({ status: 'ready' });
    await act(async () => root.render(createElement(Probe, { frozen: true, onAwake: () => {} })));
    expect(state?.error).toBe('reviewWakeNoCredits');
    expect(h.reportError).not.toHaveBeenCalled();
    await act(async () => { await vi.advanceTimersByTimeAsync(PRESENCE_MS * 2); });
    expect(h.wakeBox).toHaveBeenCalledTimes(1);
    await act(async () => state?.retry());
    expect(state?.error).toBe('');
    expect(h.wakeBox).toHaveBeenCalledTimes(2);
  });
});
