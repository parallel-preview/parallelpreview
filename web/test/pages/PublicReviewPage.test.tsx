// @vitest-environment jsdom
// The AI stops the box while its handover link is open (handover withdrawn): when control refuses any wake, check-in or box read, the whole page becomes
// "link has ended", without the "AI handover" and "use it" sections or the failed-wake card; when the same box hands over a new version, this link
// follows it and the page goes back to the box page.
import { act, createElement, type ReactNode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BoxSummary } from '../../src/api/types';

const EXP = 1_900_000_000;
const TOKEN = `rv1.bx1.rv1.${EXP}.sig`;

const h = vi.hoisted(() => ({ reviewBox: vi.fn() }));

// The SDK (host) initializes the platform's i18n on load and needs react-i18next's other exports: replace only the two this page uses
vi.mock('../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), I18nextProvider: ({ children }: { children: ReactNode }) => children, useTranslation: () => ({ t: (key: string) => key }) }));
vi.mock('../../src/shell', async (original) => ({ ...(await original<typeof import('../../src/shell')>()), applyPreferredThemeToRoot: vi.fn() }));
vi.mock('../../src/i18n/config', () => ({ i18n: { changeLanguage: vi.fn(async () => {}) }, publicPageLang: () => 'zh-Hant' }));
vi.mock('../../src/api/client', () => ({ api: { reviewBox: h.reviewBox } }));
vi.mock('../../src/pages/BoxDetailPage', () => ({ BoxDetailPage: ({ box }: { box: BoxSummary }) => createElement('div', { 'data-testid': 'box-detail' }, `box ${box.review?.id}`) }));
vi.mock('../../src/pages/ReviewUsePage', () => ({ ReviewUsePage: () => null }));
vi.mock('../../src/lib/router', () => ({ useRoute: () => ({ name: 'box' }) }));
vi.mock('../../src/lib/boxListCache', () => ({ BOX_REFRESH_MS: 5_000 }));
vi.mock('../../src/lib/reviewWarm', () => ({ warmReview: vi.fn() }));
vi.mock('../../src/lib/pageSession', () => ({ startPageSession: vi.fn() }));
vi.mock('../../src/lib/reviewTarget', () => ({ reviewWakeTarget: () => 'web' }));
vi.mock('../../src/lib/boxWake', () => ({ wakeRetryable: () => false, useBoxAwake: () => ({ wait: null, error: '', retry: () => {} }) }));

let root: Root;
let container: HTMLDivElement;
const settle = async () => { await act(async () => { await vi.advanceTimersByTimeAsync(0); }); };
const later = async (ms: number) => { await act(async () => { await vi.advanceTimersByTimeAsync(ms); }); };
const text = () => container.textContent || '';
const shown = () => container.querySelector('[data-testid="box-detail"]')?.textContent || '';
const ended = () => !!container.querySelector('[data-testid="public-review-unavailable"]');
const reviewBox = (id: string) => ({ id: 'bx1', name: 'box', status: 'ready', review: { id, what: '', url: '', createdAt: '' } }) as unknown as BoxSummary;
const refused = () => Object.assign(new Error('review access expired or unavailable'), { status: 401 });

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval', 'Date'] });
  vi.setSystemTime(new Date('2026-12-15T20:30:00Z'));
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  window.history.replaceState(null, '', `/review/bx1/rv1#${TOKEN}`);
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.useRealTimers();
  vi.clearAllMocks();
  vi.unstubAllGlobals();
});

describe('public review page when the link stops opening', () => {
  it('turns into the ended page as soon as any request is refused, then shows the version handed over in the same box', async () => {
    const { PublicReviewPage } = await import('../../src/pages/PublicReviewPage');
    const { reviewAccessRefused } = await import('../../src/lib/reviewAccess');
    h.reviewBox.mockResolvedValue(reviewBox('rv1'));
    await act(async () => root.render(createElement(PublicReviewPage)));
    await settle();
    expect(shown()).toBe('box rv1');

    // The AI stops the box and the handover is withdrawn: the next check-in (or any request) is refused
    h.reviewBox.mockRejectedValue(refused());
    await act(async () => { reviewAccessRefused(TOKEN); });
    expect(shown()).toBe('');
    expect(ended()).toBe(true);
    expect(text()).toContain('reviewPublicUnavailableFollow');
    expect(text()).not.toContain('reviewPublicUnavailableNext');

    // No new version yet: stays on "link has ended" and reads again every 5 seconds
    const asked = h.reviewBox.mock.calls.length;
    await later(5_000);
    expect(h.reviewBox.mock.calls.length).toBe(asked + 1);
    expect(ended()).toBe(true);

    // The AI brings the box back and hands over a new version: the same link follows it and the page goes back to the box page
    h.reviewBox.mockResolvedValue(reviewBox('rv2'));
    await later(5_000);
    expect(ended()).toBe(false);
    expect(shown()).toBe('box rv2');
  });

  it('a link past its signed expiry ends with asking for a new link and stops reading', async () => {
    vi.setSystemTime(new Date(EXP * 1000 + 60_000));
    const { PublicReviewPage } = await import('../../src/pages/PublicReviewPage');
    h.reviewBox.mockRejectedValue(refused());
    await act(async () => root.render(createElement(PublicReviewPage)));
    await settle();
    expect(ended()).toBe(true);
    expect(text()).toContain('reviewPublicUnavailableNext');
    expect(text()).not.toContain('reviewPublicUnavailableFollow');
    await later(15_000);
    expect(h.reviewBox).toHaveBeenCalledTimes(1);
  });
});
