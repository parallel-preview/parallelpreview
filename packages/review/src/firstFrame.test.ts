import { describe, expect, it } from 'vitest';
import { waitForFirstFrame } from './firstFrame';

function clock() {
  let time = 0;
  return { now: () => time, sleep: async (ms: number) => { time += ms; } };
}

describe('first recording frame', () => {
  it('keeps trying while the product page has not drawn yet', async () => {
    const { now, sleep } = clock();
    let attempts = 0;
    const frame = await waitForFirstFrame(async () => {
      attempts++;
      if (attempts < 4) throw new Error('Could not capture the review page');
      return 'frame';
    }, { now, sleep });
    expect(frame).toBe('frame');
    expect(attempts).toBe(4);
  });

  it('gives up with the last reason after the wait runs out', async () => {
    const { now, sleep } = clock();
    let attempts = 0;
    await expect(waitForFirstFrame(async () => { attempts++; throw new Error('Could not capture the review page'); }, { now, sleep, timeoutMs: 1_000, intervalMs: 300 }))
      .rejects.toThrow('Could not capture the review page');
    expect(attempts).toBe(5);
  });

  it('stops at once when the review view is hidden or closed', async () => {
    const { now, sleep } = clock();
    let attempts = 0;
    await expect(waitForFirstFrame(async () => { attempts++; throw new Error('Review view is closed'); }, { now, sleep })).rejects.toThrow('closed');
    expect(attempts).toBe(1);
  });
});
