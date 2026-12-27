// Copy button (the quick-start line on the empty list, the report receipt): the mobile shell uses the native clipboard, the desktop shell the main process,
// the browser navigator.clipboard; when writing fails it returns false so the person can press again.
import { afterEach, describe, expect, it, vi } from 'vitest';

const env = vi.hoisted(() => ({
  native: false,
  bridge: null as null | { writeClipboardText: (text: string) => Promise<boolean> },
  nativeWrite: vi.fn(async (_value: { string: string }) => {}),
}));
vi.mock('../../../src/lib/platform', () => ({ get isCapacitor() { return env.native; }, bridge: () => env.bridge }));
vi.mock('../../../src/host/native', () => ({ loadNative: async () => ({ Clipboard: { write: env.nativeWrite } }) }));

const { copyText } = await import('../../../src/components/common/CopyBlock');

function browserClipboard(writeText: (text: string) => Promise<void>) {
  vi.stubGlobal('navigator', { clipboard: { writeText } });
}

describe('copyText', () => {
  afterEach(() => {
    env.native = false; env.bridge = null; env.nativeWrite.mockReset();
    vi.unstubAllGlobals();
  });

  it('Capacitor copies through its system clipboard without invoking the browser API', async () => {
    env.native = true;
    const browserWrite = vi.fn(async () => { throw new Error('WebView clipboard unavailable'); });
    browserClipboard(browserWrite);
    expect(await copyText('review receipt')).toBe(true);
    expect(env.nativeWrite).toHaveBeenCalledWith({ string: 'review receipt' });
    expect(browserWrite).not.toHaveBeenCalled();
  });

  it('Electron bridge rejection is not reported as copied', async () => {
    env.bridge = { writeClipboardText: async () => false };
    expect(await copyText('feedback')).toBe(false);
  });

  it('browser and native write failures remain retryable', async () => {
    const fail = async () => { throw new Error('denied'); };
    for (const native of [false, true]) {
      env.native = native;
      env.nativeWrite.mockImplementation(fail);
      browserClipboard(fail);
      expect(await copyText('feedback')).toBe(false);
    }
  });
});
