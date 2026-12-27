// @vitest-environment jsdom
// The two design-related parts of Ready for you: a design row opens its own design page (/design/<dsg_…>), designs stay listed when their box stops, and those without a box don't say "in:";
// tags show only those given, with no "All"; tap to filter, tap again to clear, no wrapping; no read/unread distinction.
// Each row's "⋯" on the right deletes that design: confirms first, the list immediately has one fewer; on failure the row says so.
import { act, createElement, type ReactNode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Design } from '../../../src/api/types';

const h = vi.hoisted(() => ({ navigate: vi.fn(), deleteDesign: vi.fn() }));
vi.mock('../../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({ t: (key: string, values?: { name?: string }) => values?.name ? `${key}:${values.name}` : key, i18n: { language: 'en' } }) }));
vi.mock('../../../src/lib/router', async (importOriginal) => ({ ...(await importOriginal<object>()), navigate: h.navigate }));
vi.mock('../../../src/api/client', async (importOriginal) => ({ ...(await importOriginal<object>()), api: { deleteDesign: h.deleteDesign } }));
// Radix menus don't open in jsdom: flatten them into plain buttons, where onSelect is the click
vi.mock('../../../src/host/ui/dropdown-menu', () => ({
  DropdownMenu: ({ children }: { children: ReactNode }) => children,
  DropdownMenuTrigger: ({ children }: { children: ReactNode }) => children,
  DropdownMenuContent: ({ children }: { children: ReactNode }) => createElement('div', null, children),
  DropdownMenuItem: ({ children, onSelect, disabled, ...rest }: { children: ReactNode; onSelect: () => void; disabled?: boolean }) =>
    createElement('button', { ...rest, disabled, onClick: onSelect }, children),
}));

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
  h.navigate.mockReset(); h.deleteDesign.mockReset();
  const { useDesignLocal } = await import('../../../src/lib/designLocal');
  useDesignLocal.setState({ final: {}, deleted: {} });
});

const design = (id: string, createdAt: string, box?: { boxId: string; boxName: string; boxStatus: string }): Design =>
  ({ id: `dsn_${id}`, designId: `dsg_${id}`, topic: id, version: 1, note: '', createdAt, images: [], ...box });
const now = Date.parse('2026-10-25T04:00:00Z');

describe('design row', () => {
  it('opens the design page and names a box only when there is one, stopped or not', async () => {
    const { DesignRow } = await import('../../../src/components/boxes/DesignCells');
    const designs = [
      design('stopped', '2026-10-25T03:00:00Z', { boxId: 'b1', boxName: 'Old box', boxStatus: 'terminated' }),
      design('loose', '2026-10-25T02:00:00Z'),
    ];
    await act(async () => root.render(createElement('ul', null, designs.map((item) => createElement(DesignRow, { key: item.id, design: item, boxes: [], now, token: 'member' })))));
    const rows = [...container.querySelectorAll<HTMLButtonElement>('[data-testid="design-row"]')];
    expect(rows.map((row) => row.querySelector('[data-testid="design-row-box"]')?.textContent ?? null)).toEqual(['designInBox:Old box', null]);
    expect(rows.map((row) => row.querySelector('[data-testid="design-row-kind"]')?.textContent)).toEqual(['boxUnit_draft', 'boxUnit_draft']);
    // The kind label goes after the time, not before the topic
    const kind = rows[0].querySelector('[data-testid="design-row-kind"]')!;
    expect(kind.previousElementSibling?.getAttribute('data-testid')).toBe('design-row-version');
    await act(async () => rows[0].click());
    expect(h.navigate).toHaveBeenCalledWith('/design/dsg_stopped');
  });

  it('deletes the design from its ⋯ menu after asking, and says so in the row when it cannot', async () => {
    const { DesignRow } = await import('../../../src/components/boxes/DesignCells');
    const { useDesignLocal } = await import('../../../src/lib/designLocal');
    const item = design('loose', '2026-10-25T02:00:00Z');
    await act(async () => root.render(createElement('ul', null, createElement(DesignRow, { design: item, boxes: [], now, token: 'member' }))));
    expect(container.querySelector('[data-testid="design-row-more"]')?.getAttribute('aria-label')).toBe('reviewMore');
    const remove = () => container.querySelector<HTMLButtonElement>('[data-testid="design-row-delete"]')!;
    vi.stubGlobal('confirm', vi.fn(() => false));
    await act(async () => remove().click());
    expect(window.confirm).toHaveBeenCalledWith('designDeleteConfirm');
    expect(h.deleteDesign).not.toHaveBeenCalled();

    vi.stubGlobal('confirm', vi.fn(() => true));
    h.deleteDesign.mockRejectedValueOnce(new Error('offline'));
    await act(async () => remove().click());
    expect(container.querySelector('[data-testid="design-row-delete-error"]')?.textContent).toBe('designDeleteFailed');
    expect(useDesignLocal.getState().deleted).toEqual({});

    h.deleteDesign.mockResolvedValueOnce({ ok: true });
    await act(async () => remove().click());
    expect(h.deleteDesign).toHaveBeenLastCalledWith('member', 'dsg_loose');
    expect(useDesignLocal.getState().deleted).toEqual({ dsg_loose: true });
    expect(container.querySelector('[data-testid="design-row-delete-error"]')).toBeNull();
    // Delete stays on the list page and doesn't also open the design page
    expect(h.navigate).not.toHaveBeenCalled();
  });
});

describe('ready tags', () => {
  const counts = { sandbox: 2, draft: 1 };
  const renderTags = async (active: 'sandbox' | 'draft' | null, onChange = vi.fn()) => {
    const { ReadyTags } = await import('../../../src/components/boxes/DesignCells');
    await act(async () => root.render(createElement(ReadyTags, { tags: ['sandbox', 'draft'], active, counts, onChange })));
    return onChange;
  };
  const tags = () => [...container.querySelectorAll<HTMLButtonElement>('[data-testid="ready-tags"] > button')];

  it('shows the given tags with their counts, no all, on one line that never wraps', async () => {
    await renderTags(null);
    expect(tags().map((tag) => tag.dataset.testid)).toEqual(['ready-tag-sandbox', 'ready-tag-draft']);
    expect(container.querySelector('[data-testid="ready-tag-all"]')).toBeNull();
    expect(tags().every((tag) => tag.getAttribute('aria-pressed') === 'false')).toBe(true);
    expect(container.querySelector('[data-testid="ready-tag-count-sandbox"]')?.textContent).toBe('2');
    expect(container.querySelector('[data-testid="ready-tag-count-draft"]')?.textContent).toBe('1');
    expect(tags().map((tag) => tag.firstChild?.textContent)).toEqual(['boxUnit_sandbox', 'boxUnit_draft']);
    // Tags are outlined pills, not a segmented control; if they don't fit on one line they scroll sideways without wrapping
    expect(tags().every((tag) => tag.className.includes('rounded-full') && tag.className.includes('border') && tag.className.includes('whitespace-nowrap'))).toBe(true);
    const row = container.querySelector<HTMLElement>('[data-testid="ready-tags"]')!;
    expect(row.className).toContain('overflow-x-auto');
    expect(row.className).not.toContain('flex-wrap');
  });

  it('filters with one tap and takes the filter off with another', async () => {
    const onChange = await renderTags(null);
    await act(async () => tags()[0].click());
    expect(onChange).toHaveBeenLastCalledWith('sandbox');
    await renderTags('sandbox', onChange);
    expect(tags().filter((tag) => tag.getAttribute('aria-pressed') === 'true').map((tag) => tag.dataset.testid)).toEqual(['ready-tag-sandbox']);
    await act(async () => tags()[0].click());
    expect(onChange).toHaveBeenLastCalledWith(null);
    // One at a time: tapping another tag switches to it
    await act(async () => tags()[1].click());
    expect(onChange).toHaveBeenLastCalledWith('draft');
  });
});
