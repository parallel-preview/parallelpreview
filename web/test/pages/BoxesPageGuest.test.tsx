// @vitest-environment jsdom
// A guest on the public page (no ParallelPreview account): home reads no list and never sits on loading; it shows two examples and the getting-started line.
// The examples look like handovers, tagged "Example", with no buttons and nothing to open. Pressing copy shows the platform's sign-in wall first
// (once pasted to an AI it opens boxes and spends credits); closing it copies nothing.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const h = vi.hoisted(() => ({ listBoxes: vi.fn(), listOpenDesigns: vi.fn(), wakeBoxAhead: vi.fn(), requireLogin: vi.fn(), copyText: vi.fn() }));
vi.mock('../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({ t: (key: string) => key, i18n: { language: 'en' } }) }));
vi.mock('../../src/shell', async (importOriginal) => ({ ...(await importOriginal<object>()), useIsSignedIn: () => false, requireLogin: h.requireLogin }));
vi.mock('../../src/api/client', async (importOriginal) => ({ ...(await importOriginal<object>()), api: { listBoxes: h.listBoxes, listOpenDesigns: h.listOpenDesigns, wakeBoxAhead: h.wakeBoxAhead } }));
vi.mock('../../src/stores/authStore', () => ({ useAuthStore: (select: (state: unknown) => unknown) => select({ session: null }) }));
vi.mock('../../src/stores/takeoverStore', () => ({
  useTakeoverStore: (select: (state: unknown) => unknown) => select({ takeovers: [], connect: () => {} }),
  takeOverPath: vi.fn(), takeoverTokenFromUrl: vi.fn(),
}));
vi.mock('../../src/lib/router', async (importOriginal) => ({ ...(await importOriginal<object>()), navigate: vi.fn(), useRoute: () => ({ name: 'home' }) }));
vi.mock('../../src/lib/reviewWarm', () => ({ syncWarmReviews: () => {}, closeWarmReview: () => {} }));
for (const icon of ['icon_box_24']) vi.doMock(`../../src/assets/${icon}.svg?react`, () => ({ default: () => null }));

let root: Root;
let container: HTMLDivElement;
beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
  Object.defineProperty(navigator, 'clipboard', { value: { writeText: h.copyText }, configurable: true });
});
afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
  for (const mock of Object.values(h)) mock.mockReset();
});

async function render() {
  const { BoxesPage } = await import('../../src/pages/BoxesPage');
  await act(async () => root.render(createElement(BoxesPage)));
  await act(async () => {});
}
const q = (testId: string) => container.querySelector<HTMLElement>(`[data-testid="${testId}"]`);
const copyButton = () => q('boxes-start')!.querySelector<HTMLButtonElement>('button[aria-label="copy"]')!;

const examples = () => [...container.querySelectorAll<HTMLElement>('[data-testid="boxes-examples"] [data-testid="box-item"]')];

describe('home page for a public-page visitor', () => {
  it('shows two example hand-overs and the start prompt instead of loading forever, without asking the API', async () => {
    await render();
    expect(container.textContent).not.toContain('loading');
    expect(q('boxes-empty')).toBeNull();
    expect(q('boxes-examples')?.querySelector('h2')?.textContent).toBe('boxesExampleTitle');
    expect(examples().map((card) => card.querySelector('[data-testid="box-name"]')?.textContent)).toEqual(['boxesExampleBookingName', 'boxesExampleReportName']);
    expect(q('boxes-start-prompt')?.textContent).toBe('boxesStartPrompt');
    expect(h.listBoxes).not.toHaveBeenCalled();
    expect(h.listOpenDesigns).not.toHaveBeenCalled();
  });

  it('draws each example like a hand-over that waits for review, marked as an example, with nothing to press', async () => {
    await render();
    for (const card of examples()) {
      expect(card.dataset.waiting).toBe('review');
      expect(card.querySelector('[data-testid="box-example-tag"]')?.textContent).toBe('boxesExampleTag');
      expect(card.querySelector('[data-testid="box-handed-over"]')?.textContent).toContain('boxesHandedOver');
      expect(card.querySelector<HTMLImageElement>('[data-testid="box-review-shot"] img')?.src).toMatch(/^data:image\/svg\+xml,/);
      expect(card.querySelector('button, a')).toBeNull();
    }
  });

  it('asks the visitor to sign in before copying the prompt, and copies nothing when they close it', async () => {
    h.requireLogin.mockResolvedValue(false);
    await render();
    await act(async () => copyButton().click());
    expect(h.requireLogin).toHaveBeenCalledWith({ reason: 'boxesStartLoginReason' });
    expect(h.copyText).not.toHaveBeenCalled();
  });

  it('copies once the visitor has signed in', async () => {
    h.requireLogin.mockResolvedValue(true);
    h.copyText.mockResolvedValue(undefined);
    await render();
    await act(async () => copyButton().click());
    expect(h.copyText).toHaveBeenCalledWith('boxesStartPrompt');
  });
});
