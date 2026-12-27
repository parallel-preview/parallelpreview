// Clear all on home: close at most 4 boxes at a time, report progress after each, and hand the ones that fail back to the screen (still on the list; pressing again retries).
import { afterEach, describe, expect, it, vi } from 'vitest';

const h = vi.hoisted(() => ({ stopBox: vi.fn() }));
vi.mock('../../src/api/client', () => ({ api: { stopBox: h.stopBox } }));

const { clearBoxes } = await import('../../src/lib/clearBoxes');

afterEach(() => h.stopBox.mockReset());

describe('clearBoxes', () => {
  it('closes at most four at once and gives back the ones that failed', async () => {
    let running = 0;
    let most = 0;
    h.stopBox.mockImplementation(async (_token: string, id: string) => {
      running += 1; most = Math.max(most, running);
      await new Promise((resolve) => setTimeout(resolve, 5));
      running -= 1;
      if (id === 'b3') throw new Error('409');
      return { ok: true };
    });
    const done = vi.fn();
    const failed = await clearBoxes('member', ['b1', 'b2', 'b3', 'b4', 'b5', 'b6'], done);
    expect(failed).toEqual(['b3']);
    expect(most).toBe(4);
    expect(done).toHaveBeenCalledTimes(6);
    expect(h.stopBox.mock.calls.map(([token, id]) => `${token}:${id}`).sort())
      .toEqual(['member:b1', 'member:b2', 'member:b3', 'member:b4', 'member:b5', 'member:b6']);
  });

  it('does nothing with nothing to close', async () => {
    expect(await clearBoxes('member', [])).toEqual([]);
    expect(h.stopBox).not.toHaveBeenCalled();
  });
});
