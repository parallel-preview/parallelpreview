// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest';

// closeLayer: a layer pushed by pushLayer goes back with the shell's pageHistoryBack (it counts only this page's own history,
// so hidden product pages changing their URL do not interfere); an older app shell without pageHistoryBack uses window.history.back()

const sdk = vi.hoisted(() => ({ pageHistoryBack: undefined as (() => void) | undefined }));
vi.mock('../../src/shell', async (importOriginal) => ({ ...(await importOriginal<object>()), get pageHistoryBack() { return sdk.pageHistoryBack; } }));

import { closeLayer, pushLayer } from '../../src/lib/router';

describe('closeLayer', () => {
  afterEach(() => {
    window.history.replaceState(null, '', '/');
    sdk.pageHistoryBack = undefined;
    vi.restoreAllMocks();
  });

  it('a layer pushed by pushLayer: goes back with pageHistoryBack from the shell', () => {
    sdk.pageHistoryBack = vi.fn();
    const historyBack = vi.spyOn(window.history, 'back').mockImplementation(() => {});
    pushLayer();
    expect(closeLayer()).toBe(true);
    expect(sdk.pageHistoryBack).toHaveBeenCalledTimes(1);
    expect(historyBack).not.toHaveBeenCalled();
  });

  it('an older app shell without pageHistoryBack: uses window.history.back()', () => {
    const historyBack = vi.spyOn(window.history, 'back').mockImplementation(() => {});
    pushLayer();
    expect(closeLayer()).toBe(true);
    expect(historyBack).toHaveBeenCalledTimes(1);
  });

  it('not pushed by pushLayer (opened directly by URL): does not go back and returns false so the caller navigates', () => {
    sdk.pageHistoryBack = vi.fn();
    const historyBack = vi.spyOn(window.history, 'back').mockImplementation(() => {});
    window.history.replaceState(null, '', '/design/dsg_abc');
    expect(closeLayer()).toBe(false);
    expect(sdk.pageHistoryBack).not.toHaveBeenCalled();
    expect(historyBack).not.toHaveBeenCalled();
  });
});
