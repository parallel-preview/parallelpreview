// @vitest-environment jsdom
// Home lists only what is waiting for you: boxes with a handover or a takeover request, together with drafts not yet final, newest first.
// The first level is one tab per product, sorted by name with "Uncategorized" last; a draft follows the product of its linked box.
// The selected tab is remembered on this device; when it empties, the first tab is shown.
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { BoxSummary, Design } from '../../src/api/types';
import { entryProject, productTabs, readProductChoice, readyEntries, saveProductChoice, shownProduct, waitingBoxes } from '../../src/lib/boxTabs';

const reviewBox = (id: string, createdAt: string, project?: string) => ({
  id,
  status: 'ready',
  project,
  review: { id: `review-${id}`, what: '', url: '', createdAt },
  waiting: { kind: 'review', at: createdAt },
}) as BoxSummary;
const askedBox = (id: string, at: string) => ({ id, status: 'ready', waiting: { kind: 'takeover', at } }) as BoxSummary;

const openDesign = (id: string, createdAt: string, project?: string): Design =>
  ({ id: `dsn_${id}`, designId: `dsg_${id}`, topic: id, version: 1, note: '', createdAt, images: [], project });

const ids = (entries: ReturnType<typeof readyEntries>) => entries.map((entry) => entry.type === 'box' ? entry.box.id : entry.design.designId);

afterEach(() => {
  vi.restoreAllMocks();
  localStorage.clear();
});

describe('waitingBoxes', () => {
  // Whether it waits for you is control's waiting flag: a stopping box still carries its last handover, but control does not mark it waiting
  it('keeps the sandboxes control says are waiting for you, nothing else', () => {
    const boxes = [
      { id: 'screen', status: 'ready', screenInUse: true, agent: { state: 'working' } },
      { id: 'frozen', status: 'frozen' },
      askedBox('asked', '2026-09-29T15:00:00.000Z'),
      reviewBox('handed-over', '2026-09-29T16:00:00.000Z'),
      { id: 'stopping', status: 'stopping', review: { id: 'r', what: '', url: '', createdAt: '2026-09-29T16:00:00.000Z' } },
    ] as BoxSummary[];
    expect(waitingBoxes(boxes).map((box) => box.id)).toEqual(['asked', 'handed-over']);
  });
});

describe('readyEntries', () => {
  it('merges sandboxes and designs, newest first', () => {
    const entries = readyEntries(
      [reviewBox('handed-over', '2026-11-04T02:00:00Z'), askedBox('asked', '2026-11-04T00:30:00Z'), { id: 'no-time', status: 'ready' } as BoxSummary],
      [openDesign('new', '2026-11-04T03:00:00Z'), openDesign('old', '2026-11-04T01:00:00Z')],
    );
    expect(ids(entries)).toEqual(['dsg_new', 'handed-over', 'dsg_old', 'asked', 'no-time']);
  });
});

describe('productTabs', () => {
  it('has a tab per product with what is waiting, sorted by name, uncategorized last, drafts with the product of their box', () => {
    const entries = readyEntries(
      [reviewBox('s1', '2026-12-06T01:00:00Z', 'orbit'), reviewBox('m1', '2026-12-06T02:00:00Z', 'lumen'), reviewBox('loose', '2026-12-06T03:00:00Z'),
        reviewBox('c1', '2026-12-06T00:30:00Z', 'acme'), reviewBox('c2', '2026-12-06T00:10:00Z', 'acme')],
      [openDesign('c-draft', '2026-12-06T04:00:00Z', 'acme'), openDesign('loose-draft', '2026-12-06T05:00:00Z')],
    );
    expect(productTabs(entries)).toEqual([
      { project: 'acme', count: 3 }, { project: 'lumen', count: 1 }, { project: 'orbit', count: 1 }, { project: '', count: 2 },
    ]);
    expect(ids(entries.filter((entry) => entryProject(entry) === 'acme'))).toEqual(['dsg_c-draft', 'c1', 'c2']);
    expect(ids(entries.filter((entry) => entryProject(entry) === ''))).toEqual(['dsg_loose-draft', 'loose']);
    expect(productTabs([])).toEqual([]);
  });

  it('is one uncategorized tab when nothing has a product', () => {
    expect(productTabs(readyEntries([reviewBox('a', '2026-12-06T01:00:00Z')], [openDesign('d', '2026-12-06T02:00:00Z')])))
      .toEqual([{ project: '', count: 2 }]);
  });
});

describe('shownProduct', () => {
  const tabs = [{ project: 'acme', count: 1 }, { project: 'lumen', count: 2 }, { project: '', count: 1 }];
  it('is the product picked while it has something waiting, else the first tab', () => {
    expect(shownProduct(tabs, 'lumen')).toBe('lumen');
    expect(shownProduct(tabs, '')).toBe('');
    expect(shownProduct(tabs, 'orbit')).toBe('acme');
    expect(shownProduct(tabs, null)).toBe('acme');
    expect(shownProduct([], 'lumen')).toBeNull();
  });
});

describe('product choice on this device', () => {
  it('is kept per account', () => {
    expect(readProductChoice('t1')).toBeNull();
    saveProductChoice('t1', 'lumen');
    saveProductChoice('t2', '');
    expect(readProductChoice('t1')).toBe('lumen');
    expect(readProductChoice('t2')).toBe('');
  });

  it('is nothing when the device keeps nothing', () => {
    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => { throw new Error('blocked'); });
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new Error('blocked'); });
    expect(() => saveProductChoice('t1', 'lumen')).not.toThrow();
    expect(readProductChoice('t1')).toBeNull();
  });
});
