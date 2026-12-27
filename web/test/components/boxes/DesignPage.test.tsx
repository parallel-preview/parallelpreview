// @vitest-environment jsdom
// Design page: reads /v1/designs/<designId> and hands the content to the same block as the box page's tab (DesignUnitView); the "⋯" menu holds the linked box,
// tapping it opens that box page on this design; a stopped box can't be tapped; a missing design (404) says not found.
// The title bar's "⋯" deletes this design: confirms first, then returns to the list, which immediately has one fewer; on failure it says so and stays on the page.
// Another signed-in account: still gets the same block and can report (recorded as that account), just without the linked box, final button and delete.
import { act, createElement, type ReactNode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Design } from '../../../src/api/types';

const h = vi.hoisted(() => ({ navigate: vi.fn(), design: vi.fn(), unit: vi.fn(), deleteDesign: vi.fn(), user: { tenantId: 't1' } }));
vi.mock('../../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({ t: (key: string, values?: { name?: string }) => values?.name ? `${key}:${values.name}` : key, i18n: { language: 'en' } }) }));
vi.mock('../../../src/lib/router', async (importOriginal) => ({ ...(await importOriginal<object>()), navigate: h.navigate }));
vi.mock('../../../src/stores/authStore', () => ({ useAuthStore: (select: (state: unknown) => unknown) => select({ session: { token: 'member', user: h.user } }) }));
vi.mock('../../../src/api/client', async () => {
  class ApiError extends Error { constructor(readonly status: number, readonly code: string, message: string) { super(message); } }
  return { ApiError, api: { design: h.design, deleteDesign: h.deleteDesign } };
});
vi.mock('../../../src/components/boxes/BoxPageBar', () => ({ BoxPageBar: ({ title, status, actions }: { title: string; status: string; actions?: ReactNode }) =>
  createElement('div', null, createElement('div', { 'data-testid': 'bar' }, `${title}|${status}`), actions) }));
// Radix menus don't open in jsdom: flatten them into plain buttons, where onSelect is the click
vi.mock('../../../src/host/ui/dropdown-menu', () => ({
  DropdownMenu: ({ children }: { children: ReactNode }) => children,
  DropdownMenuTrigger: ({ children }: { children: ReactNode }) => children,
  DropdownMenuContent: ({ children }: { children: ReactNode }) => createElement('div', null, children),
  DropdownMenuItem: ({ children, onSelect, disabled, ...rest }: { children: ReactNode; onSelect: () => void; disabled?: boolean }) =>
    createElement('button', { ...rest, disabled, onClick: onSelect }, children),
}));
vi.mock('../../../src/components/boxes/DesignUnitView', () => ({ DesignUnitView: (props: { bar: (parts: object) => ReactNode; banner?: ReactNode; designs: Design[] | null; owner: string; manage?: boolean }) => {
  h.unit(props);
  return createElement('div', { 'data-testid': 'unit' }, props.bar({ controls: null, final: null, state: props.manage ? 'open' : '' }), props.banner);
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
  h.navigate.mockReset(); h.design.mockReset(); h.unit.mockReset(); h.deleteDesign.mockReset();
  const { useDesignLocal } = await import('../../../src/lib/designLocal');
  useDesignLocal.setState({ final: {}, deleted: {} });
});

const version = (v: number, box?: Partial<Design>): Design =>
  ({ id: `dsn_${v}`, designId: 'dsg_abc', topic: '設計不綁箱子', version: v, note: '', createdAt: `2026-10-25T0${v}:00:00Z`, images: [], ...box });

async function open(designs: Design[] | Error, owner?: boolean) {
  if (designs instanceof Error) h.design.mockRejectedValue(designs); else h.design.mockResolvedValue({ designs, ...(owner === undefined ? {} : { owner }) });
  const { DesignPage } = await import('../../../src/pages/DesignPage');
  await act(async () => root.render(createElement(DesignPage, { designId: 'dsg_abc' })));
  await act(async () => {});
}
const boxLine = () => container.querySelector<HTMLElement>('[data-testid="design-page-box"]');

describe('design page', () => {
  it('reads the design by its id and shows it titled by topic, draft and whether it is final', async () => {
    await open([version(2, { boxId: 'b1', boxName: 'demo box', boxStatus: 'ready' }), version(1, { boxId: 'b1', boxName: 'demo box', boxStatus: 'ready' })]);
    expect(h.design).toHaveBeenCalledWith('member', 'dsg_abc');
    expect(container.querySelector('[data-testid="bar"]')?.textContent).toBe('設計不綁箱子|boxUnit_draft · open');
    expect(h.unit).toHaveBeenLastCalledWith(expect.objectContaining({ owner: 't1', designs: expect.arrayContaining([expect.objectContaining({ id: 'dsn_2' })]) }));
    expect(boxLine()?.tagName).toBe('BUTTON');
    expect(boxLine()?.textContent).toBe('designInBox:demo box');
    await act(async () => boxLine()!.click());
    expect(h.navigate).toHaveBeenCalledWith(`/box/b1?unit=draft&topic=${encodeURIComponent('設計不綁箱子')}`);
  });

  it('only names a stopped box, and has no box in the menu without one', async () => {
    await open([version(1, { boxId: 'b1', boxName: 'demo box', boxStatus: 'terminated' })]);
    expect(boxLine()?.hasAttribute('disabled')).toBe(true);
    expect(boxLine()?.textContent).toBe('designInBox:demo box');
    await act(async () => root.render(createElement('div')));
    await open([version(1)]);
    expect(boxLine()).toBeNull();
  });

  // Anyone with the link can view and give feedback on a design page: another signed-in account can report too, but doesn't see the linked box, final button or delete
  it('lets another account report too, and keeps the box, final and delete for the account that drew it', async () => {
    await open([version(1, { boxId: 'b1', boxName: 'demo box', boxStatus: 'ready' })], false);
    expect(h.unit).toHaveBeenLastCalledWith(expect.objectContaining({ manage: false, owner: 't1' }));
    expect(boxLine()).toBeNull();
    expect(container.querySelector('[data-testid="design-delete"]')).toBeNull();
    expect(container.querySelector('[data-testid="design-access-notice"]')).toBeNull();
    await act(async () => root.render(createElement('div')));
    await open([version(1, { boxId: 'b1', boxName: 'demo box', boxStatus: 'ready' })], true);
    expect(h.unit).toHaveBeenLastCalledWith(expect.objectContaining({ manage: true }));
    expect(boxLine()?.tagName).toBe('BUTTON');
    expect(container.querySelector('[data-testid="design-delete"]')).not.toBeNull();
  });

  it('says the design cannot be found when the server answers 404', async () => {
    const { ApiError } = await import('../../../src/api/client');
    await open(new ApiError(404, 'not_found', 'Not found'));
    expect(container.querySelector('[data-testid="design-page-missing"]')).not.toBeNull();
    expect(container.querySelector('[data-testid="unit"]')).toBeNull();
  });

  it('deletes the design from the ⋯ menu after asking, then goes back to the list', async () => {
    const { useDesignLocal } = await import('../../../src/lib/designLocal');
    await open([version(2), version(1)]);
    const remove = () => container.querySelector<HTMLButtonElement>('[data-testid="design-delete"]')!;
    vi.stubGlobal('confirm', vi.fn(() => false));
    await act(async () => remove().click());
    expect(window.confirm).toHaveBeenCalledWith('designDeleteConfirm');
    expect(h.deleteDesign).not.toHaveBeenCalled();

    vi.stubGlobal('confirm', vi.fn(() => true));
    h.deleteDesign.mockRejectedValueOnce(new Error('offline'));
    await act(async () => remove().click());
    expect(container.querySelector('[data-testid="design-delete-error"]')?.textContent).toBe('designDeleteFailed');
    expect(h.navigate).not.toHaveBeenCalled();
    expect(useDesignLocal.getState().deleted).toEqual({});

    h.deleteDesign.mockResolvedValueOnce({ ok: true });
    await act(async () => remove().click());
    expect(h.deleteDesign).toHaveBeenLastCalledWith('member', 'dsg_abc');
    expect(useDesignLocal.getState().deleted).toEqual({ dsg_abc: true });
    expect(h.navigate).toHaveBeenCalledWith('/');
  });
});
