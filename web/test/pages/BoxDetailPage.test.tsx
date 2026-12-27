// @vitest-environment jsdom
// The row under the box page title bar: "draft / box" appears only when the box has drafts, and starts on box; without drafts, or for a guest who came
// through a shared URL, the row is absent and the page is just the box card. Coming from the box line on a design page (?unit=draft&topic=) opens that draft.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BoxSummary } from '../../src/api/types';
import type { ReviewRound } from '../../src/lib/reviewRounds';

type ThreadProps = { rounds: ReviewRound[]; renderAiRound: (round: ReviewRound) => unknown; secondaryAction?: unknown; passedHint?: string };
const h = vi.hoisted(() => ({ unit: vi.fn(), readDesigns: vi.fn(), round: null as ReviewRound | null, composer: null as { onSent?: () => void } | null, finishReview: vi.fn(), viewer: vi.fn(),
  thread: null as ThreadProps | null, status: '' }));
vi.mock('../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({ t: (key: string) => key, i18n: { language: 'en' } }) }));
vi.mock('../../src/stores/authStore', () => ({ useAuthStore: (select: (state: unknown) => unknown) => select({ session: { token: 'member', user: { tenantId: 't1' } } }) }));
vi.mock('../../src/stores/takeoverStore', () => ({ useTakeoverStore: (select: (state: unknown) => unknown) => select({ takeovers: [] }), takeOverPath: vi.fn() }));
vi.mock('../../src/lib/useBoxTimeline', () => ({ useBoxTimeline: () => ({ items: [], messages: [], mediaSteps: [], reload: async () => {} }) }));
vi.mock('../../src/lib/boxRunning', () => ({ useBoxRunning: () => null }));
vi.mock('../../src/lib/useReportComposer', () => ({ useReportComposer: (options: { onSent?: () => void }) => {
  h.composer = options;
  return { receipt: null, hasReports: false };
} }));
vi.mock('../../src/api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../src/api/client')>();
  return { ...actual, api: { ...actual.api, finishReview: h.finishReview } };
});
vi.mock('../../src/lib/useDesigns', () => ({ useBoxDesigns: (_token: string, _boxId: string, enabled: boolean) => {
  h.readDesigns(enabled);
  return { designs: null, failed: false, reload: async () => {} };
} }));
vi.mock('../../src/components/boxes/BoxPageBar', () => ({ BoxPageBar: (props: { status: string }) => { h.status = props.status; return createElement('div', { 'data-testid': 'bar' }); } }));
vi.mock('../../src/components/boxes/BoxLiveScreen', () => ({ BoxLiveScreen: () => null }));
vi.mock('../../src/components/boxes/MediaViewer', () => ({ MediaViewer: (props: unknown) => { h.viewer(props); return null; } }));
vi.mock('../../src/components/boxes/ReviewThread', () => ({ ReviewThread: (props: ThreadProps) => {
  h.thread = props;
  return createElement('div', { 'data-testid': 'sandbox-thread' }, h.round ? props.renderAiRound(h.round) as never : null, props.secondaryAction as never);
} }));
vi.mock('../../src/components/boxes/DesignUnitView', () => ({ DesignUnitView: (props: { topic: string; box?: BoxSummary }) => {
  h.unit(props);
  return createElement('div', { 'data-testid': 'draft-unit' });
} }));

let root: Root;
let container: HTMLDivElement;
beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
  h.unit.mockReset(); h.readDesigns.mockReset(); h.viewer.mockReset(); h.round = null; h.thread = null; h.status = '';
  window.history.replaceState(null, '', '/');
});

const box = (extra: Partial<BoxSummary> = {}) => ({ id: 'b1', name: 'b1', status: 'ready', ...extra }) as BoxSummary;
async function render(item: BoxSummary, token = 'member', onReload = async () => {}) {
  const { BoxDetailPage } = await import('../../src/pages/BoxDetailPage');
  await act(async () => root.render(createElement(BoxDetailPage, { box: item, token, onReload })));
}
const q = (testId: string) => container.querySelector<HTMLElement>(`[data-testid="${testId}"]`);
const units = () => [...container.querySelectorAll<HTMLElement>('[data-testid^="box-unit-"]')];

describe('box page units', () => {
  it('has draft and sandbox when the box has drafts, starting on the sandbox', async () => {
    await render(box({ designs: { draft: 2 } }));
    expect(units().map((item) => [item.dataset.testid, item.textContent])).toEqual([['box-unit-draft', 'boxUnit_draft'], ['box-unit-sandbox', 'boxUnit_sandbox']]);
    expect(q('sandbox-thread')).not.toBeNull();
    expect(q('draft-unit')).toBeNull();
    // Drafts are not read while on the box card
    expect(h.readDesigns).toHaveBeenLastCalledWith(false);

    await act(async () => q('box-unit-draft')!.click());
    expect(q('draft-unit')).not.toBeNull();
    expect(q('sandbox-thread')).toBeNull();
    expect(h.readDesigns).toHaveBeenLastCalledWith(true);
    expect(h.unit).toHaveBeenLastCalledWith(expect.objectContaining({ topic: '', box: expect.objectContaining({ id: 'b1' }) }));
  });

  it('has no row without drafts, and the page is the sandbox', async () => {
    for (const item of [box(), box({ designs: {} }), box({ designs: { draft: 0 } })]) {
      await render(item);
      expect(q('box-units')).toBeNull();
      expect(q('sandbox-thread')).not.toBeNull();
      expect(q('draft-unit')).toBeNull();
    }
  });

  it('has no row for someone who opened a shared review link, even with drafts', async () => {
    await render(box({ designs: { draft: 1 } }), 'rv1.b1.r1.1800000000.sig');
    expect(q('box-units')).toBeNull();
    expect(q('sandbox-thread')).not.toBeNull();
  });

  it('opens on the draft picked on the design page, and on the sandbox when the box has no drafts', async () => {
    window.history.replaceState(null, '', `/box/b1?unit=draft&topic=${encodeURIComponent('登入頁')}`);
    await render(box({ designs: { draft: 1 } }));
    expect(q('draft-unit')).not.toBeNull();
    expect(h.unit).toHaveBeenLastCalledWith(expect.objectContaining({ topic: '登入頁' }));
    await act(async () => root.unmount());
    root = createRoot(container);
    await render(box());
    expect(q('draft-unit')).toBeNull();
    expect(q('sandbox-thread')).not.toBeNull();
  });
});

// The AI section shows only the AI's self-tests before handover (newest first), not the commands, uploads or builds it ran; without a recorded self-test
// it says so in one line, and shows in progress while the AI is still working. Tapping a step's screenshot enlarges that set, starting from the tapped image.
describe('box page AI round', () => {
  const at = '2026-12-10T08:00:00Z';
  const exec = { kind: 'event' as const, key: 'e-exec', at, text: '上傳 electron', command: 'tar …', raw: false, ok: true, eventKind: 'sync' };
  const recording = (key: string, note: string) => ({ kind: 'event' as const, key, at, text: note, command: '', raw: false, ok: true, eventKind: 'shot', detail: 'record', note,
    media: [{ kind: 'video' as const, url: `https://s3.test/${key}.mp4`, durationSec: 60 }, { kind: 'image' as const, url: `https://s3.test/${key}.jpg`, atMs: 1200, note: '打開購物車' }] });
  const round = (items: ReviewRound['items'], working = false): ReviewRound => ({ id: 'ai-first', kind: 'ai', number: 1, items, receipts: [], working });

  it('shows the recorded tests, newest first, and none of the commands', async () => {
    h.round = round([exec, recording('e-old', '第一次自測'), recording('e-new', '改完再測一次')]);
    await render(box());
    expect([...container.querySelectorAll('[data-testid="self-test"] h3')].map((title) => title.textContent)).toEqual(['改完再測一次', '第一次自測']);
    expect(container.textContent).not.toContain('上傳 electron');
    expect(q('self-test-none')).toBeNull();
  });

  it('opens the tapped picture with the rest of that test as one set', async () => {
    h.round = round([recording('e-new', '改完再測一次')]);
    await render(box());
    await act(async () => q('self-test-shot')!.click());
    expect(h.viewer).toHaveBeenLastCalledWith(expect.objectContaining({ start: 'e-new#1', testSet: true }));
  });

  it('says the round has no test, or that the AI is still at it', async () => {
    h.round = round([exec]);
    await render(box());
    expect(q('self-test')).toBeNull();
    expect(q('self-test-none')?.textContent).toBe('selfTestNone');
    expect(container.textContent).not.toContain('上傳 electron');

    h.round = round([exec], true);
    await render(box());
    expect(container.querySelector('[role="status"]')?.textContent).toBe('reviewAIWorking');
    expect(q('self-test-none')?.textContent).toBe('selfTestPending');
  });
});

describe('after sending feedback or marking the version reviewed', () => {
  it('stays on the box page and reads the box again, for the account and for someone with the shared link', async () => {
    for (const token of ['member', 'rv1.b1.r1.1800000000.sig']) {
      const onReload = vi.fn(async () => {});
      h.finishReview.mockReset().mockResolvedValue(undefined);
      await render(box({ review: { id: 'r1' } as BoxSummary['review'] }), token, onReload);
      await act(async () => { h.composer?.onSent?.(); });
      expect(onReload).toHaveBeenCalledTimes(1);
      const done = [...container.querySelectorAll('button')].find((button) => button.textContent === 'boxesReviewDone')!;
      await act(async () => done.click());
      expect(h.finishReview).toHaveBeenCalledWith(token, 'b1', 'r1');
      expect(onReload).toHaveBeenCalledTimes(2);
      expect(q('sandbox-thread')).not.toBeNull();
    }
  });
});

// A handover link carries its own handover: it still opens after being closed, drawn from that handover's state
describe('a review link whose version is no longer waiting', () => {
  const link = 'rv1.b1.r1.1800000000.sig';
  const doneButton = () => [...container.querySelectorAll('button')].find((button) => button.textContent === 'boxesReviewDone');
  it('shows the pass in the person\'s round instead of the report box and the pass button', async () => {
    await render(box({ review: { id: 'r1', status: 'done', passed: true } as BoxSummary['review'] }), link);
    expect(doneButton()).toBeUndefined();
    expect(h.status).toBe('boxesTagPassed');
    expect(h.thread?.rounds[0]).toMatchObject({ kind: 'human', turn: 'passed' });
    expect(h.thread?.passedHint).toBe('reviewPassedFollow');
  });
  it('keeps the report box for follow-ups after feedback closed it, without the pass button', async () => {
    await render(box({ review: { id: 'r1', status: 'done' } as BoxSummary['review'] }), link);
    expect(doneButton()).toBeUndefined();
    expect(h.status).toBe('boxesAiTesting');
    expect(h.thread?.rounds[0]).toMatchObject({ kind: 'human', turn: 'write' });
  });
  it('keeps the pass button while the version waits, also from an older control without a status', async () => {
    for (const review of [{ id: 'r1', status: 'waiting' }, { id: 'r1' }]) {
      await render(box({ review: review as BoxSummary['review'] }), link);
      expect(doneButton()).toBeDefined();
      expect(h.status).toBe('boxesTagReady');
    }
  });
  it('does not say the page switches to the next version on the account\'s own box page', async () => {
    await render(box({ review: { id: 'r1', status: 'done', passed: true } as BoxSummary['review'] }));
    expect(h.thread?.rounds[0]).toMatchObject({ turn: 'passed' });
    expect(h.thread?.passedHint).toBeUndefined();
  });
});
