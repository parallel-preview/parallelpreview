// @vitest-environment jsdom
// "Use it" in the mobile app going to the background and back: the current recording is saved, the product page stays open, recording resumes on return,
// the timer carries on, and the parts are joined into one on finish. The native shell and recording are stand-ins; the device flow is run separately on a simulator.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BoxSummary } from '../../src/api/types';

const h = vi.hoisted(() => {
  const recorders: { id: string; stop: ReturnType<typeof vi.fn> }[] = [];
  const surface = {
    preload: vi.fn(),
    preloaded: vi.fn(() => false),
    open: vi.fn(async () => {}),
    park: vi.fn(),
    close: vi.fn(async () => {}),
    source: vi.fn(() => ({ snapshot: async () => new Blob() })),
    beforeStop: vi.fn(),
    // Like the native shell: a hidden product page cannot be captured (the first frame of startReviewRecording)
    visible: vi.fn(async (visible: boolean) => { state.hidden = !visible; }),
    watchLaser: vi.fn((listener: (available: boolean) => void) => { listener(true); return () => {}; }),
    laser: vi.fn(),
    // state.mic(time) is the product starting to listen on the microphone, 0 is stopped
    watchMic: vi.fn((listener: (since: number) => void) => { state.mic = listener; listener(0); return () => {}; }),
    hear: vi.fn(),
    // Only for the browser iframe product page: state.page(true) means the product page never said hello (an external site that refuses embedding)
    watchPage: vi.fn((listener: (missing: boolean) => void) => { state.page = listener; listener(false); return () => {}; }),
  };
  const state = { hidden: false, page: (_missing: boolean) => {}, mic: (_since: number) => {}, source: {} as { events?: () => Promise<unknown[]> } };
  return { recorders, surface, state, split: vi.fn(), release: vi.fn(), navigate: vi.fn(), updateDraft: vi.fn(async (_key: string, _change: (draft: unknown) => unknown) => {}), join: vi.fn(async (_key: string, _ids: string[]) => true), app: undefined as undefined | ((state: { isActive: boolean }) => void), target: { kind: 'web', url: 'https://box.example/' } as { kind: 'web' | 'screen'; url?: string } };
});

// The SDK (host) initializes the platform's i18n on load and needs react-i18next's other exports: replace only useTranslation
vi.mock('../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({ t: (key: string) => key }) }));
// The review package's own strings (ReviewControls, ReportEditor) come through react-i18next directly
vi.mock('react-i18next', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({ t: (key: string) => key }) }));
vi.mock('../../src/lib/reviewTranscription', () => ({ reviewRecordingOptions: () => ({}) }));
vi.mock('../../src/api/client', () => ({ api: { wakeBox: vi.fn(async () => ({})) }, ApiError: class extends Error { constructor(public status: number, public code: string, message: string, public reason = '') { super(message); } } }));
vi.mock('../../src/stores/authStore', () => ({ useAuthStore: (select: (state: unknown) => unknown) => select({ session: { user: { tenantId: 'tenant' } } }) }));
vi.mock('../../src/stores/takeoverStore', () => ({ useTakeoverStore: () => [], takeOverPath: vi.fn(), takeoverTokenFromUrl: vi.fn() }));
vi.mock('../../src/lib/router', () => ({ boxPath: (id: string) => `/box/${id}`, navigate: h.navigate }));
vi.mock('../../src/lib/reviewWarm', () => ({ claimReviewSurface: () => h.surface, holdReviewSurface: vi.fn(), releaseReviewSurface: h.release }));
vi.mock('../../src/lib/reviewTarget', () => ({ reviewTarget: () => h.target }));
// The review package's recording, draft writes, joining and editor (the screens get them through the shell,
// configured again in beforeEach with these mocks in place)
vi.mock('../../../packages/review/src/reviewRecording', () => ({
  recordingTime: (ms: number) => `${ms}ms`,
  startReviewRecording: vi.fn(async (source: { events?: () => Promise<unknown[]> }) => {
    h.state.source = source;
    if (h.state.hidden) throw new Error('Review view is hidden');
    const recorder = { id: `rec${h.recorders.length + 1}`, stop: vi.fn(async () => {}), elapsed: () => 23, snapshot: async () => new Blob(), audioAvailable: true, audioOnly: false, beginDictation: vi.fn(() => ({ cancel: h.split, finish: vi.fn() })) };
    h.recorders.push(recorder);
    return recorder;
  }),
}));
vi.mock('../../../packages/review/src/reportDrafts', async (original) => ({ ...(await original<object>()), updateReportDraft: h.updateDraft }));
vi.mock('../../../packages/review/src/reviewTake', () => ({ joinRecordings: h.join }));
vi.mock('../../../packages/review/src/ReportEditor', () => ({ ReportEditor: ({ onClose }: { onClose: () => void }) => createElement('button', { onClick: onClose }, 'close-report') }));
vi.mock('../../src/lib/clientLog', () => ({ reportError: vi.fn() }));
vi.mock('../../src/lib/reviewPageLog', () => ({ logPageEvent: vi.fn() }));
vi.mock('../../src/components/boxes/BoxPageBar', () => ({ BoxPageBar: ({ onBack }: { onBack: () => void }) => createElement('button', { onClick: onBack }, 'back') }));
vi.mock('../../src/components/takeover/TakeoverParts', () => ({ TakeoverBody: () => null, ScreenInputButtons: () => null }));
vi.mock('../../src/components/takeover/useTakeoverControls', () => ({ useTakeoverControls: vi.fn() }));

let root: Root;
let container: HTMLDivElement;
let visibilityState: DocumentVisibilityState = 'visible';
const visibility = async (value: DocumentVisibilityState) => {
  visibilityState = value;
  await act(async () => { document.dispatchEvent(new Event('visibilitychange')); });
  await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
};
const text = () => container.textContent || '';
const button = (label: string) => [...container.querySelectorAll('button')].find((item) => item.textContent?.includes(label))!;

beforeEach(async () => {
  vi.resetModules();
  await import('../testShell');
  // The phone app: going to the background and back comes from the review package's platform host
  const { configureReviewHost } = await import('@parallelpreview/review');
  configureReviewHost({ platform: { isNativeApp: true, onAppStateChange: async (listener: (active: boolean) => void) => { h.app = ({ isActive }) => listener(isActive); return () => {}; } } });
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} });
  vi.spyOn(document, 'visibilityState', 'get').mockImplementation(() => visibilityState);
  h.recorders.length = 0;
  h.surface.preloaded.mockReturnValue(false);
  h.state.hidden = false;
  h.target = { kind: 'web', url: 'https://box.example/' };
  visibilityState = 'visible';
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.clearAllMocks();
  vi.unstubAllGlobals();
});

describe('review use page in the mobile app', () => {
  it('saves the recording in the background, keeps the product open, keeps counting when the app is back and joins the parts on finish', async () => {
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.surface.open).toHaveBeenCalledOnce();
    expect(h.recorders).toHaveLength(1);

    // Pressing Home on iOS: appStateChange(false) comes first while the page is still visible, then visibilitychange(hidden).
    await act(async () => { h.app?.({ isActive: false }); });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.recorders).toHaveLength(1);
    await visibility('hidden');
    expect(h.recorders[0].stop).toHaveBeenCalledOnce();
    expect(h.recorders[0].stop).toHaveBeenCalledWith({ background: true });
    expect(h.surface.park).not.toHaveBeenCalled();
    expect(h.release).not.toHaveBeenCalled();
    expect(h.recorders).toHaveLength(1);
    expect(text()).not.toContain('reviewBackToBox');

    await visibility('visible');
    h.app?.({ isActive: true });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.recorders).toHaveLength(2);
    expect(h.surface.open).toHaveBeenCalledOnce();
    expect(h.surface.park).not.toHaveBeenCalled();
    // No separate "new part" notice: the timer continues from the 23 seconds before leaving
    expect(text()).not.toContain('reviewBackgroundSaved');
    expect(container.querySelector('[data-testid="review-recording-time"]')?.textContent).toBe('23000ms');

    await act(async () => { button('reviewFinishRecording').click(); });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.recorders[1].stop).toHaveBeenCalledOnce();
    expect(h.recorders[0].stop).toHaveBeenCalledOnce();
    // rec1 saved before leaving and rec2 recorded after returning are joined into one
    expect(h.join).toHaveBeenCalledWith('tenant:bx1', ['rec1', 'rec2']);
    // The product page stays open: hidden but kept, so going back into the same review finds it where it was
    expect(h.surface.park).toHaveBeenCalled();
    expect(h.surface.close).not.toHaveBeenCalled();
    expect(h.navigate).toHaveBeenCalledWith('/box/bx1');
    // Handed back only when leaving the "use it" page (the list keeps looking after that page afterwards)
    expect(h.release).not.toHaveBeenCalled();
    await act(async () => root.render(createElement('div')));
    expect(h.release).toHaveBeenCalledWith(h.surface);
  });

  it('discarding after a background switch also drops the part saved before it, with its screenshots', async () => {
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.recorders).toHaveLength(1);

    // Record a part, leave (that part is saved into the report), come back and record a new part
    await act(async () => { h.app?.({ isActive: false }); });
    await visibility('hidden');
    expect(h.recorders[0].stop).toHaveBeenCalledWith({ background: true });
    await visibility('visible');
    await act(async () => { h.app?.({ isActive: true }); });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.recorders).toHaveLength(2);

    // Give up recording: the part after returning is discarded, and rec1 saved before leaving is removed from the report too, not just the later part
    await act(async () => { button('reviewDiscardRecording').click(); });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.recorders[1].stop).toHaveBeenCalledWith({ discard: true });
    expect(h.updateDraft).toHaveBeenCalledOnce();
    expect(h.join).not.toHaveBeenCalled();
    const [key, change] = h.updateDraft.mock.calls[0];
    expect(key).toBe('tenant:bx1');
    const before = {
      id: 'd', text: '',
      recordings: [{ id: 'earlier', durationMs: 1, transcript: [], events: [] }, { id: 'rec1', durationMs: 23000, transcript: [], events: [] }],
      notes: [{ id: 'n1', text: '', source: { kind: 'session', label: '', recordingId: 'rec1' } }, { id: 'n2', text: '', source: { kind: 'step', label: '' } }],
    };
    const after = change(before) as typeof before;
    // Recordings from an earlier "use it" session and screenshots unrelated to recording are still there
    expect(after.recordings.map((item) => item.id)).toEqual(['earlier']);
    expect(after.notes.map((item) => item.id)).toEqual(['n2']);
    expect(h.navigate).toHaveBeenCalledWith('/box/bx1');
  });

  it('discarding without a background switch leaves the saved reports alone', async () => {
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    await act(async () => { button('reviewDiscardRecording').click(); });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.recorders[0].stop).toHaveBeenCalledWith({ discard: true });
    expect(h.updateDraft).not.toHaveBeenCalled();
    expect(h.navigate).toHaveBeenCalledWith('/box/bx1');
  });

  it('switching away while drawing on a screenshot records the next part once the drawing closes, instead of failing', async () => {
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.recorders).toHaveLength(1);

    // Pressing "Screenshot": the product page hides and circling opens
    await act(async () => { button('reviewScreenshot').click(); });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.surface.visible).toHaveBeenLastCalledWith(false);
    expect(button('close-report')).toBeTruthy();

    // Going to the background and back while circling must not leave the page stuck
    await act(async () => { h.app?.({ isActive: false }); });
    await visibility('hidden');
    expect(h.recorders[0].stop).toHaveBeenCalledWith({ background: true });
    await visibility('visible');
    await act(async () => { h.app?.({ isActive: true }); });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    // The product page is still hidden: no new part yet, and no "cannot open this product" error
    expect(h.recorders).toHaveLength(1);
    expect(container.querySelector('[role="alert"]')).toBeNull();

    // Closing circling: a new part starts only once the product page is back, and all three buttons work
    await act(async () => { button('close-report').click(); });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.surface.visible).toHaveBeenLastCalledWith(true);
    expect(h.recorders).toHaveLength(2);
    expect(container.querySelector('[role="alert"]')).toBeNull();
    expect(button('reviewFinishRecording').disabled).toBe(false);
    expect(button('reviewDiscardRecording').disabled).toBe(false);
  });

  it('asks who the person is talking to once the product listens, and only gives AI what is meant for it', async () => {
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    const option = (to: string) => container.querySelector<HTMLButtonElement>(`[data-testid="review-talk-${to}"]`)!;
    const chosen = () => ['product', 'ai'].filter((to) => option(to).getAttribute('data-state') === 'on');
    const said = async () => (await h.state.source.events!()) as { kind: string; to: string; at: number }[];
    // The product has no microphone open: as usual, no choice
    expect(option('product')).toBeNull();
    expect(await said()).toEqual([]);

    await act(async () => { h.state.mic(5_000); });
    expect(chosen()).toEqual(['product']);
    expect(await said()).toEqual([{ kind: 'talk', to: 'product', at: 5_000 }]);
    expect(h.split).toHaveBeenCalledTimes(1);

    await act(async () => { option('ai').click(); });
    expect(chosen()).toEqual(['ai']);
    expect(h.surface.hear).toHaveBeenLastCalledWith(false);
    expect((await said()).map((event) => event.to)).toEqual(['ai']);
    // Pressing the same one again never leaves both unpicked
    await act(async () => { option('ai').click(); });
    expect(chosen()).toEqual(['ai']);
    await act(async () => { option('product').click(); });
    expect(h.surface.hear).toHaveBeenLastCalledWith(true);

    // With the laser pointer on, speech is about a change; pressing "Talk to the product" puts the laser pointer away
    const laser = () => container.querySelector<HTMLButtonElement>('[data-testid="review-laser"]')!;
    await act(async () => { laser().click(); });
    expect(chosen()).toEqual(['ai']);
    expect(h.surface.hear).toHaveBeenLastCalledWith(false);
    await act(async () => { option('product').click(); });
    expect(h.surface.laser).toHaveBeenLastCalledWith(false);
    expect(chosen()).toEqual(['product']);

    // Same while circling a screenshot; closing it goes back to what was picked
    await act(async () => { button('reviewScreenshot').click(); });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(chosen()).toEqual(['ai']);
    await act(async () => { button('close-report').click(); });
    expect(chosen()).toEqual(['product']);

    // The product stops: the choice stays (the area doesn't jump), and only telling the AI remains
    await act(async () => { h.state.mic(0); });
    expect(chosen()).toEqual(['ai']);
    expect(option('product').disabled).toBe(true);
    await act(async () => { h.state.mic(9_000); });
    expect(chosen()).toEqual(['product']);

    // Coming back from the background is a new piece: it starts with who is being talked to now
    await said();
    await act(async () => { h.app?.({ isActive: false }); });
    await visibility('hidden');
    await visibility('visible');
    await act(async () => { h.app?.({ isActive: true }); });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.recorders).toHaveLength(2);
    expect((await said()).map((event) => event.to)).toEqual(['product']);
  });

  it('the highlighter switches drawing on in the product page and off again, separate from the screenshot', async () => {
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    const laser = () => container.querySelector<HTMLButtonElement>('[data-testid="review-laser"]')!;
    expect(laser().getAttribute('aria-pressed')).toBe('false');
    await act(async () => { laser().click(); });
    expect(h.surface.laser).toHaveBeenLastCalledWith(true);
    expect(laser().getAttribute('aria-pressed')).toBe('true');
    // With the laser pointer on, recording continues and Screenshot still works
    expect(h.recorders[0].stop).not.toHaveBeenCalled();
    expect(button('reviewScreenshot').disabled).toBe(false);
    await act(async () => { laser().click(); });
    expect(h.surface.laser).toHaveBeenLastCalledWith(false);
  });

  it('a product page that cannot draw (old review-capture or old app) shows only three buttons', async () => {
    h.surface.watchLaser.mockImplementationOnce((listener: (available: boolean) => void) => { listener(false); return () => {}; });
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(container.querySelector('[data-testid="review-laser"]')).toBeNull();
    expect(button('reviewScreenshot')).toBeTruthy();
  });

  it('opens the product and starts recording at once, with the hint above the buttons instead of asking first', async () => {
    localStorage.clear();
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', status: 'ready', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(container.querySelector('[data-testid="review-consent"]')).toBeNull();
    expect(h.surface.open).toHaveBeenCalledOnce();
    expect(h.recorders).toHaveLength(1);
    expect(text()).toContain('reviewUseIdleHint');
  });

  it('leaving before the product opened still hands the page back', async () => {
    const { api } = await import('../../src/api/client');
    vi.mocked(api.wakeBox).mockImplementationOnce(() => new Promise(() => {}));
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', status: 'frozen', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    expect(h.surface.open).not.toHaveBeenCalled();
    await act(async () => root.render(createElement('div')));
    expect(h.release).toHaveBeenCalledWith(h.surface);
  });

  it('a product page opened ahead of time is shown at once, without waiting for the wake call', async () => {
    const { api } = await import('../../src/api/client');
    let woke = () => {};
    vi.mocked(api.wakeBox).mockImplementationOnce(() => new Promise((resolve) => { woke = () => resolve({ status: 'ready' }); }));
    h.surface.preloaded.mockReturnValue(true);
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', status: 'ready', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    // The wake has not returned yet, but the product page is already up and recording
    expect(api.wakeBox).toHaveBeenCalledOnce();
    expect(h.surface.open).toHaveBeenCalledOnce();
    expect(h.recorders).toHaveLength(1);
    expect(container.querySelector('[data-testid="review-waking"]')).toBeNull();
    woke();
  });

  it('a frozen box is woken first even when its product page was opened ahead of time', async () => {
    const { api } = await import('../../src/api/client');
    let woke = () => {};
    vi.mocked(api.wakeBox).mockImplementationOnce(() => new Promise((resolve) => { woke = () => resolve({ status: 'ready' }); }));
    h.surface.preloaded.mockReturnValue(true);
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', status: 'frozen', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.surface.open).not.toHaveBeenCalled();
    await act(async () => { woke(); await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.surface.open).toHaveBeenCalledOnce();
  });

  // A wake answered with 503 (no room) must not open the product or start recording; otherwise the edge's English "Waking this box" page would show and be recorded.
  it('no host has room yet: stays on the app waiting screen without opening the product or recording, and wakes again until the box is up', async () => {
    vi.useFakeTimers();
    const { api, ApiError } = await import('../../src/api/client');
    const noRoom = 'box bx1 is frozen and no host has room to resume it right now; more capacity is being started. Try again in 2m0s.';
    vi.mocked(api.wakeBox)
      .mockRejectedValueOnce(new ApiError(503, noRoom, noRoom, 'no_room'))
      .mockRejectedValueOnce(new ApiError(0, 'network', 'authErrorNetwork'))
      .mockResolvedValueOnce({ status: 'ready' } as never);
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', status: 'frozen', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    const waking = () => container.querySelector('[data-testid="review-waking"]')?.textContent || '';
    expect(waking()).toContain('reviewWakingHostAdding');
    expect(waking()).not.toContain('box bx1');
    expect(h.surface.open).not.toHaveBeenCalled();
    expect(h.recorders).toHaveLength(0);
    // Not recording yet: the line below says recording starts once awake, and the left button leaves
    expect(text()).toContain('reviewWakeNotRecording');
    expect(button('reviewLeave').disabled).toBe(false);
    expect(button('reviewFinishRecording').disabled).toBe(true);

    // Wakes again by itself after 15 seconds: this time the connection fails, so it keeps waiting without opening
    await act(async () => { await vi.advanceTimersByTimeAsync(15_000); });
    expect(api.wakeBox).toHaveBeenCalledTimes(2);
    expect(waking()).toContain('reviewWakingBox');
    expect(h.surface.open).not.toHaveBeenCalled();
    expect(h.recorders).toHaveLength(0);

    // Awake now: only then does the product open and recording start, and the waiting card goes away
    await act(async () => { await vi.advanceTimersByTimeAsync(5_000); });
    expect(api.wakeBox).toHaveBeenCalledTimes(3);
    expect(h.surface.open).toHaveBeenCalledOnce();
    expect(h.recorders).toHaveLength(1);
    expect(container.querySelector('[data-testid="review-waking"]')).toBeNull();
    expect(button('reviewDiscardRecording')).toBeTruthy();
  });

  it('a web review opens the product once the box is up, without waiting for the phone the box has to come back', async () => {
    vi.useFakeTimers();
    const { api } = await import('../../src/api/client');
    vi.mocked(api.wakeBox)
      .mockResolvedValueOnce({ status: 'frozen', phase: 'box' } as never)
      .mockResolvedValueOnce({ status: 'ready', phase: 'phone', phone: 'ios' } as never);
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', status: 'frozen', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(container.querySelector('[data-testid="review-waking"]')?.textContent).toContain('reviewWakingBox');
    expect(h.surface.open).not.toHaveBeenCalled();
    await act(async () => { await vi.advanceTimersByTimeAsync(3_000); });
    expect(api.wakeBox).toHaveBeenCalledTimes(2);
    expect(h.surface.open).toHaveBeenCalledOnce();
    expect(h.recorders).toHaveLength(1);
    expect(container.querySelector('[data-testid="review-waking"]')).toBeNull();
    expect(text()).not.toContain('boxWakingPhoneIos');
  });

  it('a wake refused for good says the product cannot be opened, with Try again, and opens nothing until it works', async () => {
    const { api, ApiError } = await import('../../src/api/client');
    vi.mocked(api.wakeBox).mockRejectedValueOnce(new ApiError(404, 'http_error', 'box bx1 not found'));
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', status: 'frozen', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    const waking = container.querySelector('[data-testid="review-waking"]')?.textContent || '';
    expect(waking).toContain('reviewOpenFailed');
    expect(waking).not.toContain('not found');
    expect(h.surface.open).not.toHaveBeenCalled();
    expect(h.recorders).toHaveLength(0);
    await act(async () => { button('reviewWakeRetry').click(); });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(api.wakeBox).toHaveBeenCalledTimes(2);
    expect(h.surface.open).toHaveBeenCalledOnce();
    expect(h.recorders).toHaveLength(1);
  });

  it('discard works while the box is still waking: back to the box page, the product never opens, nothing is recorded', async () => {
    const { api } = await import('../../src/api/client');
    let woke = () => {};
    vi.mocked(api.wakeBox).mockImplementationOnce(() => new Promise((resolve) => { woke = () => resolve({ status: 'ready' }); }));
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', status: 'frozen', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    // While waking: Finish recording and Screenshot are disabled, but Give up works, so the page always has a way out
    expect(button('reviewFinishRecording').disabled).toBe(true);
    expect(button('reviewScreenshot').disabled).toBe(true);
    expect(button('reviewDiscardRecording').disabled).toBe(false);
    await act(async () => { button('reviewDiscardRecording').click(); });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.navigate).toHaveBeenCalledWith('/box/bx1');
    expect(h.updateDraft).not.toHaveBeenCalled();
    expect(h.join).not.toHaveBeenCalled();
    // The wake returns after navigating away: the product is not opened and nothing is recorded
    await act(async () => root.render(createElement('div')));
    await act(async () => { woke(); await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.surface.open).not.toHaveBeenCalled();
    expect(h.recorders).toHaveLength(0);
  });

  it('discarding while the recording is still starting drops that part instead of saving it', async () => {
    const recording = await import('../../../packages/review/src/reviewRecording');
    let started = () => {};
    const late = { id: 'rec-late', stop: vi.fn(async () => {}), elapsed: () => 0, snapshot: async () => new Blob(), audioAvailable: true, audioOnly: false, beginDictation: vi.fn() };
    vi.mocked(recording.startReviewRecording).mockImplementationOnce(() => new Promise((resolve) => { started = () => resolve(late as never); }));
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', status: 'ready', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.surface.open).toHaveBeenCalledOnce();
    await act(async () => { button('reviewDiscardRecording').click(); });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(h.navigate).toHaveBeenCalledWith('/box/bx1');
    await act(async () => root.render(createElement('div')));
    await act(async () => { started(); await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(late.stop).toHaveBeenCalledOnce();
    expect(late.stop).toHaveBeenCalledWith({ discard: true });
    expect(h.join).not.toHaveBeenCalled();
  });
});

describe('review use page in a browser', () => {
  it('a product page that never answers (an external site) shows nothing until the screenshot is pressed, then one line under the product', async () => {
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'tok' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    const notice = () => container.querySelector('[data-testid="review-page-missing"]');
    await act(async () => { h.state.page(true); });
    // No notice by default: no extra line even when the product page cannot connect
    expect(notice()).toBeNull();
    await act(async () => { button('reviewScreenshot').click(); });
    // Only pressing Screenshot says capture is unavailable, without opening circling; it sits after the product area, not inside it (the browser's product iframe covers the product area)
    expect(notice()!.textContent).toContain('reviewPageNotConnected');
    expect(button('close-report')).toBeUndefined();
    const stage = container.querySelector('[data-testid="review-native-stage"]')!;
    expect(stage.contains(notice())).toBe(false);
    expect(stage.compareDocumentPosition(notice()!) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    const open = vi.spyOn(window, 'open').mockReturnValue(null);
    await act(async () => { button('reviewOpenInNewTab').click(); });
    expect(open).toHaveBeenCalledWith('https://box.example/', '_blank', 'noopener');
    // Recording continues
    expect(h.recorders[0].stop).not.toHaveBeenCalled();
    // Goes away once the product page reconnects
    await act(async () => { h.state.page(false); });
    expect(notice()).toBeNull();
  });
});

describe('review use page on a box screen', () => {
  it('cannot connect: says so with Retry and a way back; Retry brings the screen up; finishing offline says so too', async () => {
    h.target = { kind: 'screen' };
    const store = await import('../../src/stores/takeoverStore');
    const controls = await import('../../src/components/takeover/useTakeoverControls');
    const { ApiError } = await import('../../src/api/client');
    // What client.ts throws when offline: status 0, with the app's own "connection failed" message
    const offline = () => new ApiError(0, 'network', 'authErrorNetwork');
    const returnToAi = vi.fn(async () => { throw offline(); });
    // Recording starts only once the screen is live, and only then can "Finish recording" be pressed
    vi.mocked(controls.useTakeoverControls).mockReturnValue({ session: { status: 'live', frameCount: 1, returnToAi } } as never);
    vi.mocked(store.takeoverTokenFromUrl).mockReturnValue({ token: 'tk' } as never);
    vi.mocked(store.takeOverPath).mockRejectedValueOnce(offline()).mockResolvedValueOnce('/box/bx1/takeover#tk');
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'member-token' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    const alert = container.querySelector('[role="alert"]');
    expect(alert?.textContent).toContain('authErrorNetwork');
    expect(alert?.textContent).not.toContain('Error:');
    expect(button('back')).toBeTruthy();

    await act(async () => { button('retry').click(); });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(store.takeOverPath).toHaveBeenCalledTimes(2);
    expect(container.querySelector('[role="alert"]')).toBeNull();
    expect(container.querySelector('[data-testid="review-screen-stage"]')).not.toBeNull();
    expect(h.recorders).toHaveLength(1);

    await act(async () => { button('reviewFinishRecording').click(); });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(returnToAi).toHaveBeenCalledOnce();
    expect(text()).toContain('authErrorNetwork');
    expect(text()).not.toContain('Error:');
  });

  it('waits until the phone the box has is back before taking over its screen', async () => {
    vi.useFakeTimers();
    h.target = { kind: 'screen' };
    const { api } = await import('../../src/api/client');
    const store = await import('../../src/stores/takeoverStore');
    vi.mocked(api.wakeBox)
      .mockResolvedValueOnce({ status: 'ready', phase: 'phone', phone: 'ios' } as never)
      .mockResolvedValueOnce({ status: 'ready' } as never);
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'member-token' })));
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(container.querySelector('[data-testid="review-waking"]')?.textContent).toContain('boxWakingPhoneIos');
    expect(store.takeOverPath).not.toHaveBeenCalled();
    await act(async () => { await vi.advanceTimersByTimeAsync(3_000); });
    expect(api.wakeBox).toHaveBeenCalledTimes(2);
    expect(store.takeOverPath).toHaveBeenCalledOnce();
  });

  it('a takeover refused for another reason says the product cannot be opened, not the server text', async () => {
    h.target = { kind: 'screen' };
    const store = await import('../../src/stores/takeoverStore');
    vi.mocked(store.takeOverPath).mockRejectedValueOnce(new Error('not found'));
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'member-token' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(container.querySelector('[role="alert"]')?.textContent).toContain('reviewOpenFailed');
    expect(text()).not.toContain('not found');
  });

  it('discard works while the takeover is still being requested: straight back to the box page', async () => {
    h.target = { kind: 'screen' };
    const store = await import('../../src/stores/takeoverStore');
    vi.mocked(store.takeOverPath).mockImplementationOnce(() => new Promise(() => {}));
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'member-token' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(button('reviewFinishRecording').disabled).toBe(true);
    expect(button('reviewDiscardRecording').disabled).toBe(false);
    await act(async () => { button('reviewDiscardRecording').click(); });
    expect(h.navigate).toHaveBeenCalledWith('/box/bx1');
  });

  it('discard works while the screen is still connecting: hands the screen back and leaves without recording', async () => {
    h.target = { kind: 'screen' };
    const store = await import('../../src/stores/takeoverStore');
    const controls = await import('../../src/components/takeover/useTakeoverControls');
    const returnToAi = vi.fn(async () => {});
    vi.mocked(controls.useTakeoverControls).mockReturnValue({ session: { status: 'connecting', frameCount: 0, returnToAi } } as never);
    vi.mocked(store.takeoverTokenFromUrl).mockReturnValue({ token: 'tk' } as never);
    vi.mocked(store.takeOverPath).mockResolvedValueOnce('/box/bx1/takeover#tk');
    const { ReviewUsePage } = await import('../../src/pages/ReviewUsePage');
    const box = { id: 'bx1', review: { id: 'rv1' } } as unknown as BoxSummary;
    await act(async () => root.render(createElement(ReviewUsePage, { box, token: 'member-token' })));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(container.querySelector('[data-testid="review-screen-stage"]')).not.toBeNull();
    expect(h.recorders).toHaveLength(0);
    expect(button('reviewDiscardRecording').disabled).toBe(false);
    await act(async () => { button('reviewDiscardRecording').click(); });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(returnToAi).toHaveBeenCalledOnce();
    expect(h.navigate).toHaveBeenCalledWith('/box/bx1');
    expect(h.recorders).toHaveLength(0);
  });
});
