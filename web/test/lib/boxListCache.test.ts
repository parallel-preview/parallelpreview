import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { BoxSummary } from '../../src/api/types';

const h = vi.hoisted(() => ({ listBoxes: vi.fn() }));
vi.mock('../../src/api/client', () => ({ api: { listBoxes: h.listBoxes } }));
vi.mock('../../src/lib/deviceCleanup', () => ({ cleanUpDevice: () => undefined }));

import { cachedBox, loadBoxes, subscribeBoxes } from '../../src/lib/boxListCache';

const box = (id: string, review = false) => ({ id, ...(review ? { review: { id: `review-${id}` } } : {}) }) as unknown as BoxSummary;

// The test decides when a list read returns
function pendingRead() {
  let resolve!: (list: BoxSummary[]) => void;
  const promise = new Promise<{ boxes: BoxSummary[] }>((done) => { resolve = (boxes) => done({ boxes }); });
  return { promise, resolve };
}

describe('boxListCache', () => {
  beforeEach(() => h.listBoxes.mockReset());

  it('a new list read by the box page also updates the list page', async () => {
    const shown: BoxSummary[][] = [];
    const off = subscribeBoxes('tenant', (list) => shown.push(list));
    h.listBoxes.mockResolvedValueOnce({ boxes: [box('a')] });
    await loadBoxes('token', 'tenant');
    off();
    expect(shown).toEqual([[box('a')]]);
    expect(cachedBox('tenant', 'a')).toEqual(box('a'));
  });

  it('a read sent before the review finished and returning late does not put the box back to waiting for review', async () => {
    const before = pendingRead(), after = pendingRead();
    h.listBoxes.mockReturnValueOnce(before.promise).mockReturnValueOnce(after.promise);
    const shown: BoxSummary[][] = [];
    const off = subscribeBoxes('tenant', (list) => shown.push(list));
    const stale = loadBoxes('token', 'tenant');
    const fresh = loadBoxes('token', 'tenant');
    after.resolve([box('a')]);
    await fresh;
    before.resolve([box('a', true)]);
    await expect(stale).resolves.toEqual([box('a')]);
    off();
    expect(shown).toEqual([[box('a')]]);
    expect(cachedBox('tenant', 'a')?.review).toBeUndefined();
  });

  it('a list read under a different account does not replace the screen of this account', async () => {
    const shown: BoxSummary[][] = [];
    const off = subscribeBoxes('tenant', (list) => shown.push(list));
    h.listBoxes.mockResolvedValueOnce({ boxes: [box('other')] });
    await loadBoxes('token', 'someone-else');
    off();
    expect(shown).toEqual([]);
  });

  it('stops receiving after unsubscribing', async () => {
    const shown: BoxSummary[][] = [];
    subscribeBoxes('tenant', (list) => shown.push(list))();
    h.listBoxes.mockResolvedValueOnce({ boxes: [box('a')] });
    await loadBoxes('token', 'tenant');
    expect(shown).toEqual([]);
  });
});
