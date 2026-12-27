// @vitest-environment jsdom
// Cards waiting for you (handovers or takeover requests): the status line says what is waiting for you, in the primary color; the AI stopping after a handover is normal and must not read as a yellow "AI stopped".
// Boxes not waiting for you (box page status) say what the AI is doing. No "Ready to review" / "Needs reply" badge beside the name: it would repeat the status line.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BoxSummary } from '../../../src/api/types';
import zhHant from '../../../src/locales/zh-Hant.json';
import en from '../../../src/locales/en.json';
import ja from '../../../src/locales/ja.json';

vi.mock('../../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({ t: (key: string) => key, i18n: { language: 'en' } }) }));
vi.mock('../../../src/components/boxes/BoxLiveScreen', () => ({ BoxLiveScreen: () => null }));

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
});

const dot = () => container.querySelector<HTMLElement>('[data-testid="box-status-dot"]')!;
const color = () => dot().firstElementChild!.className;

describe('BoxStatusDot', () => {
  it('waiting for review: says waiting for your review, in the primary color, not AI stopped', async () => {
    const { BoxStatusDot } = await import('../../../src/components/boxes/BoxStatusDot');
    await act(async () => root.render(createElement(BoxStatusDot, { status: 'ready', agent: 'left', waiting: 'review' })));
    expect(dot().textContent).toBe('boxesWaitingReview');
    expect(dot().dataset.waiting).toBe('review');
    expect(color()).toContain('bg-primary');
    expect(color()).not.toContain('bg-warning');
    expect(dot().querySelector('.text-primary-text')?.textContent).toBe('boxesWaitingReview');
  });

  it('AI asked for a takeover: says the AI is waiting for you, frozen boxes too', async () => {
    const { BoxStatusDot } = await import('../../../src/components/boxes/BoxStatusDot');
    await act(async () => root.render(createElement(BoxStatusDot, { status: 'frozen', agent: 'idle', waiting: 'takeover' })));
    expect(dot().textContent).toBe('boxesWaitingTakeover');
    expect(color()).toContain('bg-primary');
  });

  it('boxes not waiting for you still say what the AI is doing: stopped needs your decision and is yellow', async () => {
    const { BoxStatusDot } = await import('../../../src/components/boxes/BoxStatusDot');
    await act(async () => root.render(createElement(BoxStatusDot, { status: 'ready', agent: 'left' })));
    expect(dot().textContent).toBe('boxesAgent_left');
    expect(dot().dataset.waiting).toBeUndefined();
    expect(color()).toContain('bg-warning');
    expect(dot().querySelector('.text-primary-text')).toBeNull();
  });
});

describe('BoxCard status line', () => {
  const card = (extra: Partial<BoxSummary>) => ({ id: 'b1', name: '訂單管理', status: 'ready', clientName: 'claude-code/2.1.309', agent: { state: 'left' }, ...extra }) as BoxSummary;
  const render = async (box: BoxSummary) => {
    const { BoxCard } = await import('../../../src/components/boxes/BoxCard');
    const noop = () => {};
    await act(async () => root.render(createElement(BoxCard, { box, token: 'tk', now: Date.now(), busy: false, onOpen: noop, onUse: noop, onTakeOver: noop, onStop: noop })));
  };

  it('handed-over card: the line says waiting for your review, not AI stopped, and no ready badge beside the name', async () => {
    const at = new Date(Date.now() - 11 * 60_000).toISOString();
    await render(card({ review: { id: 'r1', what: '訂單頁可以用了', url: 'https://x.test', createdAt: at }, waiting: { kind: 'review', at } }));
    expect(container.querySelector('[data-testid="box-ready-tag"]')).toBeNull();
    expect(container.textContent).not.toContain('boxesTagReady');
    expect(dot().textContent).toBe('boxesWaitingReview');
    expect(container.querySelector('[data-testid="box-meta"]')?.textContent).not.toContain('boxesAgent_left');
  });

  it('takeover-request card: the line says the AI is waiting for you, and no needs-reply badge beside the name', async () => {
    await render(card({ status: 'frozen', agent: { state: 'idle' }, waiting: { kind: 'takeover', at: new Date().toISOString() } }));
    expect(dot().textContent).toBe('boxesWaitingTakeover');
    expect(container.querySelector('[data-testid="box-waiting"]')).toBeNull();
    expect(container.textContent).not.toContain('boxesWaitingForYou');
  });

  // Close and the main button sit to the right of the thumbnail under the text; the card has no separate button row
  it('puts close and the main action right of the picture, under the text', async () => {
    const at = new Date().toISOString();
    await render(card({ orientation: 'portrait', review: { id: 'r1', what: '', url: 'https://x.test', shotUrl: 'https://x.test/shot.png', createdAt: at }, waiting: { kind: 'review', at } }));
    const item = container.querySelector<HTMLElement>('[data-testid="box-item"]')!;
    const shot = container.querySelector<HTMLElement>('[data-testid="box-review-shot"]')!;
    const actions = container.querySelector<HTMLElement>('[data-testid="box-actions"]')!;
    expect(shot.parentElement).toBe(item);
    expect(actions.parentElement).toBe(container.querySelector('[data-testid="box-name"]')!.parentElement);
    expect(actions.parentElement?.parentElement).toBe(item);
    expect(shot.nextElementSibling).toBe(actions.parentElement);
    expect([...actions.querySelectorAll('button')].map((button) => button.dataset.testid)).toEqual(['box-close', 'box-primary']);
    expect(container.querySelector('[data-testid="box-primary"]')?.textContent).toBe('boxesUseAsUser');
    await render(card({ status: 'frozen', agent: { state: 'idle' }, waiting: { kind: 'takeover', at: new Date().toISOString() } }));
    expect(container.querySelector('[data-testid="box-primary"]')?.textContent).toBe('boxesTakeover');
  });
});

it('all three languages have "waiting for your review" and "AI is waiting for you"', () => {
  for (const locale of [zhHant, en, ja] as Record<string, string>[]) {
    expect(locale.boxesWaitingReview).toBeTruthy();
    expect(locale.boxesWaitingTakeover).toBeTruthy();
  }
});
