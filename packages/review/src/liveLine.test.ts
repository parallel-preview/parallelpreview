import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createLiveLine, TEXT_MIN_MS, type LiveLine } from './liveLine';

let shown: LiveLine[];
const now = () => shown[shown.length - 1];

beforeEach(() => { vi.useFakeTimers(); shown = []; });
afterEach(() => { vi.useRealTimers(); });

describe('createLiveLine', () => {
  it('shows the earlier sentence when it arrives while the next one is being spoken', () => {
    const line = createLiveLine((next) => shown.push(next));
    line.activity('hearing');
    line.activity('recognizing');
    // Starts speaking again while the previous sentence is still being recognized
    line.activity('hearing');
    expect(now()).toEqual({ text: '', hint: 'hearing' });
    line.text('a', '0:01 第一句');
    expect(now()).toEqual({ text: '0:01 第一句', hint: 'idle' });
    // Once there is text, the hint does not replace it
    vi.advanceTimersByTime(TEXT_MIN_MS * 2);
    expect(now()).toEqual({ text: '0:01 第一句', hint: 'idle' });
    line.activity('recognizing');
    line.text('b', '0:05 第二句');
    line.activity('idle');
    expect(now()).toEqual({ text: '0:05 第二句', hint: 'idle' });
  });

  it('queues sentences that arrive together and shows each for its turn', () => {
    const line = createLiveLine((next) => shown.push(next));
    line.text('a', '第一句');
    line.text('b', '第二句');
    line.text('c', '第三句');
    expect(now().text).toBe('第一句');
    vi.advanceTimersByTime(TEXT_MIN_MS);
    expect(now().text).toBe('第二句');
    vi.advanceTimersByTime(TEXT_MIN_MS);
    expect(now().text).toBe('第三句');
    expect(shown.map((item) => item.text)).toEqual(['第一句', '第二句', '第三句']);
  });

  it('keeps the last sentence while the next one is spoken, and ignores repeats of the same sentence', () => {
    const line = createLiveLine((next) => shown.push(next));
    line.text('a', '第一句');
    vi.advanceTimersByTime(TEXT_MIN_MS);
    line.activity('hearing');
    line.text('a', '第一句');
    line.activity('idle');
    expect(shown.every((item) => item.text === '第一句' && item.hint === 'idle')).toBe(true);
  });
});
