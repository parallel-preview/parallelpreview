import { describe, expect, it, vi } from 'vitest';
import { createScreenTextReader, type ScreenTextItem } from '../../../src/lib/voice/screenText';

const items = (...lines: string[]): ScreenTextItem[] => lines.map((text, i) => ({ text, x: 0.1, y: 0.1 + i * 0.1, w: 0.5, h: 0.04 }));

describe('createScreenTextReader', () => {
  it('recognizes the current frame when the mic is pressed, and reuses that result on stop if the screen has not changed', async () => {
    const recognize = vi.fn(async () => items('驗收清單', '送出'));
    const reader = createScreenTextReader({ frame: () => 'frame-1', recognize });
    reader.start();
    expect(recognize).toHaveBeenCalledTimes(1);
    expect(await reader.read()).toBe('驗收清單\n送出');
    expect(recognize).toHaveBeenCalledTimes(1);
  });

  it('screen changed by the time it stops: recognizes again and uses the new result', async () => {
    let frame = 'frame-1';
    const recognize = vi.fn(async (image: string) => items(image === 'frame-1' ? '舊畫面' : '新畫面'));
    const reader = createScreenTextReader({ frame: () => frame, recognize });
    reader.start();
    frame = 'frame-2';
    expect(await reader.read()).toBe('新畫面');
    expect(recognize).toHaveBeenCalledTimes(2);
  });

  it('stopped without a press (or no frame at press time): recognizes only on stop', async () => {
    let frame: string | null = null;
    const recognize = vi.fn(async () => items('箱子畫面'));
    const reader = createScreenTextReader({ frame: () => frame, recognize });
    reader.start();
    expect(recognize).not.toHaveBeenCalled();
    frame = 'frame-1';
    expect(await reader.read()).toBe('箱子畫面');
  });

  it('recognition too slow: after timeoutMs it goes without the screen text', async () => {
    const reader = createScreenTextReader({ frame: () => 'frame-1', recognize: () => new Promise(() => {}), timeoutMs: 20 });
    reader.start();
    expect(await reader.read()).toBe('');
  });

  it('device cannot recognize (web), recognition fails, no frame, or frame capture errors: all return an empty string without throwing', async () => {
    expect(await createScreenTextReader({ frame: () => 'frame-1', recognize: null }).read()).toBe('');
    expect(await createScreenTextReader({ frame: () => 'frame-1', recognize: async () => { throw new Error('boom'); } }).read()).toBe('');
    expect(await createScreenTextReader({ frame: () => 'frame-1', recognize: async () => null }).read()).toBe('');
    expect(await createScreenTextReader({ frame: () => null, recognize: async () => items('x') }).read()).toBe('');
    const broken = createScreenTextReader({ frame: () => { throw new Error('tainted'); }, recognize: async () => items('x') });
    broken.start();
    expect(await broken.read()).toBe('');
  });

  it('joins recognized text in reading order (like ocrText): spaces within a line, newlines between lines', async () => {
    const recognize = async () => [
      { text: '送出', x: 0.7, y: 0.502, w: 0.1, h: 0.04 },
      { text: '箱子目標', x: 0.1, y: 0.1, w: 0.2, h: 0.04 },
      { text: '名稱', x: 0.1, y: 0.5, w: 0.1, h: 0.04 },
    ];
    expect(await createScreenTextReader({ frame: () => 'f', recognize }).read()).toBe('箱子目標\n名稱 送出');
  });
});
