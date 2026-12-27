// @vitest-environment jsdom
// Home: lists only what is waiting for you (boxes with a handover or takeover request, drafts not yet final). The first level is product tabs (by the box's
// project, "Uncategorized" for none, the number is how many are waiting), and the selected tab is remembered on this device. Below, the "box / draft" tags
// show only what this tab has; tap to filter, tap again to clear; they stay pinned with the product tabs while scrolling.
// "Clear" at the right of the tag row asks once, then closes the boxes listed on this tab, leaving drafts. Boxes the AI is still working on and stopped boxes are not on home.
// "Wake all boxes" left of "Clear" appears only when frozen or archived boxes are waiting for you; pressing it shows progress and wakes what is waiting on every product tab.
import { act, createElement, type ReactNode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BoxSummary, Design } from '../../src/api/types';

const now = Date.now();
const ago = (minutes: number) => new Date(now - minutes * 60_000).toISOString();
const h = vi.hoisted(() => ({ listBoxes: vi.fn(), listOpenDesigns: vi.fn(), listAllBoxes: vi.fn(), wakeBoxAhead: vi.fn(), deleteDesign: vi.fn(), stopBox: vi.fn(), navigate: vi.fn(),
  startReviewWake: vi.fn(), reviewWakeStatus: vi.fn(), stopReviewWake: vi.fn() }));
// Strings with parameters get them appended, so tests can see whether the tab name and count were passed
vi.mock('../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({
  t: (key: string, options?: Record<string, unknown>) => options ? `${key}(${Object.values(options).join(',')})` : key, i18n: { language: 'en' },
}) }));
vi.mock('../../src/api/client', async (importOriginal) => ({ ...(await importOriginal<object>()), api: { listBoxes: h.listBoxes, listOpenDesigns: h.listOpenDesigns, listAllBoxes: h.listAllBoxes, wakeBoxAhead: h.wakeBoxAhead, deleteDesign: h.deleteDesign, stopBox: h.stopBox,
  startReviewWake: h.startReviewWake, reviewWakeStatus: h.reviewWakeStatus, stopReviewWake: h.stopReviewWake } }));
// Radix menus can't open in jsdom: flatten them into plain buttons where onSelect is the click
vi.mock('../../src/host/ui/dropdown-menu', () => ({
  DropdownMenu: ({ children }: { children: ReactNode }) => children,
  DropdownMenuTrigger: ({ children }: { children: ReactNode }) => children,
  DropdownMenuContent: ({ children }: { children: ReactNode }) => createElement('div', null, children),
  DropdownMenuItem: ({ children, onSelect, disabled, ...rest }: { children: ReactNode; onSelect: () => void; disabled?: boolean }) =>
    createElement('button', { ...rest, disabled, onClick: onSelect }, children),
}));
vi.mock('../../src/stores/authStore', () => ({ useAuthStore: (select: (state: unknown) => unknown) => select({ session: { token: 'member', user: { tenantId: 't1' } } }) }));
vi.mock('../../src/stores/takeoverStore', () => ({
  useTakeoverStore: (select: (state: unknown) => unknown) => select({ takeovers: [], connect: () => {} }),
  takeOverPath: vi.fn(), takeoverTokenFromUrl: vi.fn(),
}));
vi.mock('../../src/lib/router', async (importOriginal) => ({ ...(await importOriginal<object>()), navigate: h.navigate, useRoute: () => ({ name: 'home' }) }));
vi.mock('../../src/lib/reviewWarm', () => ({ syncWarmReviews: () => {}, closeWarmReview: () => {} }));
vi.mock('../../src/components/boxes/BoxLiveScreen', () => ({ BoxLiveScreen: () => null }));
for (const icon of ['icon_box_24']) vi.doMock(`../../src/assets/${icon}.svg?react`, () => ({ default: () => null }));

const box = (id: string, extra: Partial<BoxSummary> = {}) => ({ id, name: id, status: 'ready', ...extra }) as BoxSummary;
// control's waiting flag goes with the handover (only boxes waiting for you have it)
const review = (id: string, minutes: number) =>
  ({ review: { id, what: '', url: `https://${id}.test`, createdAt: ago(minutes) }, waiting: { kind: 'review' as const, at: ago(minutes) } });
const design = (id: string, createdAt: string, extra: Partial<Design> = {}): Design =>
  ({ id: `dsn_${id}`, designId: `dsg_${id}`, topic: id, version: 1, note: '', createdAt, images: [], ...extra });

// Three products: acme with two (a draft follows its box), lumen with one, two without a project; a box the AI is still working on does not count
function products() {
  h.listBoxes.mockResolvedValue({ boxes: [
    box('acme-review', { project: 'acme', ...review('r1', 10) }),
    box('lumen-review', { project: 'lumen', ...review('r2', 20) }),
    box('loose-review', review('r3', 5)),
    box('acme-live', { project: 'acme', screenInUse: true }),
  ] });
  h.listOpenDesigns.mockResolvedValue({ designs: [
    design('acme-draft', ago(1), { boxId: 'acme-review', project: 'acme' }),
    design('loose-draft', ago(30)),
  ] });
}

let root: Root;
let container: HTMLDivElement;
beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  localStorage.clear();
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
  h.listBoxes.mockResolvedValue({ boxes: [
    box('handed-over', review('r1', 10)),
    box('with-screen', { screenInUse: true }),
    box('no-screen'),
  ] });
  h.listOpenDesigns.mockResolvedValue({ designs: [design('draft-new', ago(1)), design('draft-old', ago(60)), design('draft-mid', ago(30))] });
  // Device cleanup (lib/deviceCleanup.ts) reads the list that includes stopped boxes
  h.listAllBoxes.mockResolvedValue({ boxes: [] });
  // Wake all boxes was never pressed
  h.reviewWakeStatus.mockResolvedValue({ round: null });
});
afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  for (const mock of Object.values(h)) mock.mockReset();
  const { useDesignLocal } = await import('../../src/lib/designLocal');
  useDesignLocal.setState({ final: {}, deleted: {} });
});

async function render() {
  const { BoxesPage } = await import('../../src/pages/BoxesPage');
  await act(async () => root.render(createElement(BoxesPage)));
  await act(async () => {});
}
async function rerender() {
  await act(async () => root.unmount());
  root = createRoot(container);
  await render();
}
const q = (testId: string) => container.querySelector<HTMLElement>(`[data-testid="${testId}"]`);
const all = (testId: string) => [...container.querySelectorAll<HTMLElement>(`[data-testid="${testId}"]`)];
// The confirm dialog is in a portal, not under container
const dq = (testId: string) => document.querySelector<HTMLElement>(`[data-testid="${testId}"]`);
const click = (element: HTMLElement) => act(async () => {
  element.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, button: 0 }));
  element.click();
});
const pick = (testId: string) => click(q(testId)!);
const tabs = () => all('product-tab').map((tab) => [tab.dataset.project, tab.querySelector('[data-testid="product-tab-name"]')?.textContent, tab.querySelector('[data-testid="product-tab-count"]')?.textContent]);
const current = () => all('product-tab').filter((tab) => tab.getAttribute('aria-current') === 'page').map((tab) => tab.dataset.project);
const pickProduct = (project: string) => click(all('product-tab').find((tab) => tab.dataset.project === project)!);
const order = () => [...container.querySelectorAll<HTMLElement>('[data-testid="box-list"] > li')].map((item) =>
  item.dataset.boxId || item.querySelector<HTMLElement>('[data-testid="design-row"]')?.dataset.designId);

describe('home page', () => {
  it('has a tab per product as the first level, sorted by name with uncategorized last, and lists only what waits for you', async () => {
    products();
    await render();
    expect(q('product-tabs')?.tagName).toBe('NAV');
    expect(tabs()).toEqual([['acme', 'acme', '2'], ['lumen', 'lumen', '1'], ['', 'boxesProjectNone', '2']]);
    expect(current()).toEqual(['acme']);
    expect(order()).toEqual(['dsg_acme-draft', 'acme-review']);
    for (const old of ['box-tabs', 'box-tab-ready', 'box-tab-live', 'box-tab-stopped', 'boxes-select']) expect(q(old)).toBeNull();
    // Boxes the AI is still working on are on no tab
    await pickProduct('');
    expect(order()).toEqual(['loose-review', 'dsg_loose-draft']);
    expect(container.querySelector('[data-box-id="acme-live"]')).toBeNull();
  });

  it('remembers the product picked on this device, and shows the first one when that product has nothing waiting', async () => {
    products();
    await render();
    await pickProduct('lumen');
    expect(current()).toEqual(['lumen']);
    expect(order()).toEqual(['lumen-review']);
    expect(localStorage.getItem('psbx.homeProduct:t1')).toBe('lumen');
    await rerender();
    expect(current()).toEqual(['lumen']);
    localStorage.setItem('psbx.homeProduct:t1', '');
    await rerender();
    expect(current()).toEqual(['']);
    localStorage.setItem('psbx.homeProduct:t1', 'orbit');
    await rerender();
    expect(current()).toEqual(['acme']);
  });

  it('still works when this device keeps nothing', async () => {
    products();
    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => { throw new Error('blocked'); });
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new Error('blocked'); });
    await render();
    expect(current()).toEqual(['acme']);
    await pickProduct('lumen');
    expect(current()).toEqual(['lumen']);
  });

  it('lists open drafts with handed over sandboxes, newest first, with tags only for what there is', async () => {
    await render();
    expect(tabs()).toEqual([['', 'boxesProjectNone', '4']]);
    expect(order()).toEqual(['dsg_draft-new', 'handed-over', 'dsg_draft-mid', 'dsg_draft-old']);
    expect(all('design-row-kind').map((tag) => tag.textContent)).toEqual(['boxUnit_draft', 'boxUnit_draft', 'boxUnit_draft']);
    expect([...container.querySelectorAll<HTMLElement>('[data-testid="ready-tags"] > button')].map((tag) => tag.dataset.testid))
      .toEqual(['ready-tag-sandbox', 'ready-tag-draft']);
    expect(q('ready-tag-all')).toBeNull();
    expect(q('ready-tag-count-sandbox')?.textContent).toBe('1');
    expect(q('ready-tag-count-draft')?.textContent).toBe('3');

    await pick('ready-tag-draft');
    expect(order()).toEqual(['dsg_draft-new', 'dsg_draft-mid', 'dsg_draft-old']);
    await pick('ready-tag-sandbox');
    expect(order()).toEqual(['handed-over']);
    // Tapping the same tag again clears the filter and everything returns
    await pick('ready-tag-sandbox');
    expect(q('ready-tag-sandbox')?.getAttribute('aria-pressed')).toBe('false');
    expect(order()).toEqual(['dsg_draft-new', 'handed-over', 'dsg_draft-mid', 'dsg_draft-old']);
  });

  it('counts the tags of the product shown only', async () => {
    products();
    await render();
    expect(q('ready-tag-count-sandbox')?.textContent).toBe('1');
    expect(q('ready-tag-count-draft')?.textContent).toBe('1');
    await pickProduct('lumen');
    expect([...container.querySelectorAll<HTMLElement>('[data-testid="ready-tags"] > button')].map((tag) => tag.dataset.testid)).toEqual(['ready-tag-sandbox']);
  });

  it('drops a draft as soon as it is final here, and the draft tag with the last one', async () => {
    const { useDesignLocal } = await import('../../src/lib/designLocal');
    const finalHere = (...ids: string[]) => Object.fromEntries(ids.map((id) => [id, { final: true, version: 1 }]));
    await render();
    await pick('ready-tag-draft');
    await act(async () => useDesignLocal.setState({ final: finalHere('dsg_draft-mid') }));
    expect(order()).toEqual(['dsg_draft-new', 'dsg_draft-old']);
    expect(q('ready-tag-count-draft')?.textContent).toBe('2');
    expect(q('product-tab-count')?.textContent).toBe('3');
    // The last draft goes final too: the draft tag disappears and the filter clears
    await act(async () => useDesignLocal.setState({ final: finalHere('dsg_draft-new', 'dsg_draft-mid', 'dsg_draft-old') }));
    expect(q('ready-tag-draft')).toBeNull();
    expect(order()).toEqual(['handed-over']);
    expect(q('product-tab-count')?.textContent).toBe('1');
  });

  it('drops a draft deleted from its row right away, with the counts', async () => {
    h.deleteDesign.mockResolvedValue({ ok: true });
    vi.stubGlobal('confirm', vi.fn(() => true));
    await render();
    const row = all('design-row').find((item) => item.dataset.designId === 'dsg_draft-mid')!.closest('li')!;
    await act(async () => row.querySelector<HTMLButtonElement>('[data-testid="design-row-delete"]')!.click());
    expect(h.deleteDesign).toHaveBeenCalledWith('member', 'dsg_draft-mid');
    expect(order()).toEqual(['dsg_draft-new', 'handed-over', 'dsg_draft-old']);
    expect(q('ready-tag-count-draft')?.textContent).toBe('2');
    expect(q('product-tab-count')?.textContent).toBe('3');
    expect(h.navigate).not.toHaveBeenCalled();
  });

  // Outside the scroll area: scrolling the list does not carry it away
  it('keeps the product tabs, the tags and clear with the first level, outside the scrolling list', async () => {
    await render();
    for (const part of ['product-tabs', 'ready-tags', 'boxes-clear']) {
      expect(q('boxes-tab-bar')?.contains(q(part))).toBe(true);
      expect(q('boxes-scroll')?.contains(q(part))).toBe(false);
    }
  });

  it('shows only sandbox with only sandboxes waiting, and the empty page with nothing waiting', async () => {
    h.listOpenDesigns.mockResolvedValue({ designs: [] });
    await render();
    expect([...container.querySelectorAll<HTMLElement>('[data-testid="ready-tags"] > button')].map((tag) => tag.dataset.testid)).toEqual(['ready-tag-sandbox']);
    expect(order()).toEqual(['handed-over']);
    // Only boxes the AI is still working on: no tabs, no tags, the empty page (without the getting-started line, since there are boxes)
    h.listBoxes.mockResolvedValue({ boxes: [box('no-screen'), box('with-screen', { screenInUse: true })] });
    await rerender();
    expect(q('boxes-tab-bar')).toBeNull();
    expect(q('ready-tags')).toBeNull();
    expect(q('boxes-empty')?.textContent).toContain('boxesEmpty');
    expect(q('boxes-start')).toBeNull();
  });

  it('gives the start prompt when there is no sandbox at all, not while it is still loading', async () => {
    h.listBoxes.mockResolvedValue({ boxes: [] });
    h.listOpenDesigns.mockReturnValue(new Promise(() => {}));
    await render();
    expect(q('boxes-empty')).toBeNull();
    expect(container.textContent).toContain('loading');
    h.listOpenDesigns.mockResolvedValue({ designs: [] });
    await rerender();
    expect(q('boxes-empty')).not.toBeNull();
    expect(q('boxes-start-prompt')?.textContent).toBe('boxesStartPrompt');
    // Examples are only for signed-out visitors of the public page (BoxesPageGuest.test.tsx)
    expect(q('boxes-examples')).toBeNull();
  });

  // Opening the app wakes frozen handovers among the first two on this tab (lib/wakeAhead.ts), not awake ones, ones without a handover or other products';
  // switching to that product wakes its own
  it('wakes ahead the frozen boxes among the first two reviews of the product shown', async () => {
    h.wakeBoxAhead.mockResolvedValue({ status: 'ready' });
    h.listBoxes.mockResolvedValue({ boxes: [
      box('frozen-review', { project: 'acme', status: 'frozen', ...review('r2', 5) }),
      box('handed-over', { project: 'acme', ...review('r1', 10) }),
      box('frozen-no-review', { project: 'acme', status: 'frozen' }),
      box('frozen-lumen', { project: 'lumen', status: 'frozen', ...review('r3', 1) }),
    ] });
    h.listOpenDesigns.mockResolvedValue({ designs: [] });
    await render();
    expect(h.wakeBoxAhead.mock.calls).toEqual([['member', 'frozen-review']]);
    await pickProduct('lumen');
    expect(h.wakeBoxAhead.mock.calls).toEqual([['member', 'frozen-review'], ['member', 'frozen-lumen']]);
  });

  // Wake all boxes: appears only when frozen or archived boxes are waiting for you (on any product tab); pressing asks first (how many wake, how many
  // restored from archive count as usage), and cancel wakes nothing. Once started, the button becomes the progress control computes, and boxes reviewed
  // or closed meanwhile leave the total; pressing during wake asks whether to stop, and stopping returns to the button. A failed start (network,
  // control error) says so and can be retried; nothing waiting anymore (409) says nothing
  it('asks before waking every box waiting for you, shows the progress, and stops when asked', async () => {
    h.listBoxes.mockResolvedValue({ boxes: [
      box('acme-awake', { project: 'acme', ...review('r1', 10) }),
      box('acme-frozen-no-review', { project: 'acme', status: 'frozen' }),
    ] });
    h.listOpenDesigns.mockResolvedValue({ designs: [] });
    await render();
    // Everything waiting is awake: no button
    expect(q('boxes-wake-all')).toBeNull();

    h.listBoxes.mockResolvedValue({ boxes: [
      box('acme-awake', { project: 'acme', ...review('r1', 10) }),
      box('lumen-archived', { project: 'lumen', status: 'archived', ...review('r2', 900) }),
    ] });
    await rerender();
    // Everything on this tab (acme) is awake, the lumen one is archived: it still appears
    expect(current()).toEqual(['acme']);
    expect(q('boxes-wake-all')?.textContent).toBe('boxesWakeAll');

    // Pressing asks first: 2 waiting across product tabs, 1 restored from archive counts as usage; cancel wakes nothing
    await pick('boxes-wake-all');
    expect(dq('boxes-wake-dialog')?.textContent).toContain('boxesWakeAllTitle(2)');
    expect(dq('boxes-wake-dialog')?.textContent).toContain('boxesWakeAllBody(2)');
    expect(dq('boxes-wake-archived')?.textContent).toBe('boxesWakeAllArchived(1)');
    await click(dq('boxes-wake-cancel')!);
    expect(dq('boxes-wake-dialog')).toBeNull();
    expect(h.startReviewWake).not.toHaveBeenCalled();

    const round = { id: 'rw1', boxes: ['acme-awake', 'lumen-archived'], ready: ['acme-awake'], failed: {}, done: 1, total: 2, startedAt: ago(0), holdUntil: ago(-50) };
    h.startReviewWake.mockResolvedValue({ round });
    await pick('boxes-wake-all');
    await click(dq('boxes-wake-confirm')!);
    expect(h.startReviewWake.mock.calls).toEqual([['member']]);
    expect(dq('boxes-wake-dialog')).toBeNull();
    expect(q('boxes-wake-all')?.textContent).toBe('boxesWakingAll(1,2)');

    // Opening the app again resumes the running round; the lumen one was reviewed meanwhile, so the total from control is one less
    h.reviewWakeStatus.mockResolvedValue({ round: { ...round, failed: { 'lumen-archived': 'closed' }, total: 1 } });
    await rerender();
    expect(q('boxes-wake-all')?.textContent).toBe('boxesWakingAll(1,1)');

    // Pressing during wake asks whether to stop: keep waking continues, stop ends the round and returns to the button
    await pick('boxes-wake-all');
    expect(dq('boxes-wake-stop-dialog')?.textContent).toContain('boxesWakeStopBody');
    await click(dq('boxes-wake-stop-cancel')!);
    expect(dq('boxes-wake-stop-dialog')).toBeNull();
    expect(h.stopReviewWake).not.toHaveBeenCalled();
    h.stopReviewWake.mockResolvedValue({ round: { ...round, failed: { 'lumen-archived': 'closed' }, total: 1, doneAt: ago(0) } });
    await pick('boxes-wake-all');
    await click(dq('boxes-wake-stop-confirm')!);
    expect(h.stopReviewWake.mock.calls).toEqual([['member']]);
    expect(dq('boxes-wake-stop-dialog')).toBeNull();
    expect(q('boxes-wake-all')?.textContent).toBe('boxesWakeAll');
    expect((q('boxes-wake-all') as HTMLButtonElement).disabled).toBe(false);

    const { ApiError } = await import('../../src/api/client');
    h.startReviewWake.mockRejectedValue(new ApiError(409, 'conflict', 'no boxes are waiting for you'));
    await pick('boxes-wake-all');
    await click(dq('boxes-wake-confirm')!);
    expect(q('boxes-wake-all-failed')).toBeNull();
    h.startReviewWake.mockRejectedValue(new TypeError('Failed to fetch'));
    await pick('boxes-wake-all');
    await click(dq('boxes-wake-confirm')!);
    expect(q('boxes-wake-all-failed')?.textContent).toContain('boxesWakeAllFailed');
  });

  // Close: stopping an archived box again deletes it for good, so the dialog says it cannot be recovered; others are archived for 7 days. Cancel stops nothing.
  it('asks before deleting an archived box for good, and before archiving any other', async () => {
    h.listBoxes.mockResolvedValue({ boxes: [
      box('archived-review', { status: 'archived', ...review('r3', 5) }),
      box('handed-over', review('r1', 10)),
    ] });
    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false);
    await render();
    for (const id of ['archived-review', 'handed-over']) {
      await act(async () => container.querySelector<HTMLElement>(`[data-box-id="${id}"] [data-testid="box-close"]`)!.click());
    }
    expect(confirm.mock.calls.map(([message]) => message)).toEqual(['boxesDeleteArchivedConfirm', 'boxesStopConfirm']);
    expect(order()).toContain('archived-review');
    expect(h.stopBox).not.toHaveBeenCalled();
  });

  // Clear: asks once, closes the boxes listed on this tab and leaves drafts and other products alone; the dialog closes when done
  it('clears the sandboxes listed on the product shown after one confirm, keeping drafts and other products', async () => {
    products();
    h.listBoxes.mockResolvedValue({ boxes: [
      box('acme-review', { project: 'acme', ...review('r1', 10) }),
      box('acme-asked', { project: 'acme', status: 'archived', ...review('r4', 40) }),
      box('lumen-review', { project: 'lumen', ...review('r2', 20) }),
    ] });
    h.stopBox.mockImplementation(async () => {
      h.listBoxes.mockResolvedValue({ boxes: [box('lumen-review', { project: 'lumen', ...review('r2', 20) })] });
      return { ok: true };
    });
    await render();
    expect(order()).toEqual(['dsg_acme-draft', 'acme-review', 'acme-asked']);
    await pick('boxes-clear');
    expect(dq('boxes-clear-dialog')?.textContent).toContain('boxesClearTitle(acme)');
    expect(dq('boxes-clear-dialog')?.textContent).toContain('boxesClearBody(2)');
    // Closing the archived one again deletes it for good: called out separately
    expect(dq('boxes-clear-purge')?.textContent).toBe('boxesClearPurge(1)');
    // Cancel: closes nothing
    await click(dq('boxes-clear-cancel')!);
    expect(dq('boxes-clear-dialog')).toBeNull();
    expect(h.stopBox).not.toHaveBeenCalled();

    await pick('boxes-clear');
    await click(dq('boxes-clear-confirm')!);
    await act(async () => {});
    expect(h.stopBox.mock.calls.map(([token, id]) => `${token}:${id}`).sort()).toEqual(['member:acme-asked', 'member:acme-review']);
    expect(h.deleteDesign).not.toHaveBeenCalled();
    expect(dq('boxes-clear-dialog')).toBeNull();
    // Only drafts left on this tab, no boxes to clear
    expect(order()).toEqual(['dsg_acme-draft']);
    expect(tabs()).toEqual([['acme', 'acme', '1'], ['lumen', 'lumen', '1'], ['', 'boxesProjectNone', '1']]);
    expect(q('boxes-clear')).toBeNull();
  });

  it('keeps the confirm open saying how many could not be closed, and clears only what is listed', async () => {
    h.stopBox.mockImplementation(async (_token: string, id: string) => {
      if (id === 'second') throw new Error('409');
      return { ok: true };
    });
    h.listBoxes.mockResolvedValue({ boxes: [box('handed-over', review('r1', 10)), box('second', review('r2', 20)), box('no-screen')] });
    await render();
    // Showing only drafts lists no boxes: no Clear
    await pick('ready-tag-draft');
    expect(q('boxes-clear')).toBeNull();
    await pick('ready-tag-draft');
    await pick('boxes-clear');
    await click(dq('boxes-clear-confirm')!);
    await act(async () => {});
    expect(h.stopBox.mock.calls.map(([, id]) => id).sort()).toEqual(['handed-over', 'second']);
    expect(dq('boxes-clear-failed')?.textContent).toBe('boxesClearFailed(1)');
    expect(dq('boxes-clear-dialog')).not.toBeNull();
  });
});
