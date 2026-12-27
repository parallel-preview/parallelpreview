// @vitest-environment jsdom
// Lifecycle unit checks; these do not substitute for native microphone E2E.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { useStopInBackground } from './useStopInBackground';

const native = vi.hoisted(() => ({ enabled: false, callback: undefined as undefined | ((state: { isActive: boolean }) => void) }));
const listeners = vi.hoisted(() => ({ add: vi.fn(), remove: vi.fn(async () => {}) }));
vi.mock('./host/platform', () => ({
  isNativeApp: () => native.enabled,
  onAppStateChange: async (listener: (active: boolean) => void) => {
    const handle = await listeners.add('appStateChange', ({ isActive }: { isActive: boolean }) => listener(isActive));
    return () => { void handle.remove(); };
  },
}));

let root: Root;
let container: HTMLDivElement;
function Review({ stop, back }: { stop: () => void; back?: () => void }) { useStopInBackground(stop, back); return null; }
const render = async (stop: () => void, back?: () => void) => { await act(async () => root.render(createElement(Review, { stop, back }))); };
const visibility = (value: DocumentVisibilityState) => {
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue(value);
  document.dispatchEvent(new Event('visibilitychange'));
};

beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  native.enabled = false;
  native.callback = undefined;
  listeners.add.mockImplementation(async (_event: string, callback: typeof native.callback) => {
    native.callback = callback;
    return { remove: listeners.remove };
  });
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.restoreAllMocks();
  vi.clearAllMocks();
  vi.unstubAllGlobals();
});

describe('review background lifecycle', () => {
  it('keeps web and desktop reviews active while switching tabs or windows', async () => {
    const stop = vi.fn();
    await render(stop);
    visibility('hidden');
    visibility('visible');
    visibility('hidden');
    expect(stop).not.toHaveBeenCalled();
    expect(listeners.add).not.toHaveBeenCalled();
  });

  it('preserves native mobile saving when the document goes into the background', async () => {
    native.enabled = true;
    const stop = vi.fn();
    await render(stop);
    visibility('visible');
    expect(stop).not.toHaveBeenCalled();
    visibility('hidden');
    expect(stop).toHaveBeenCalledOnce();
  });

  it('preserves native app background events without stopping on foreground events', async () => {
    native.enabled = true;
    const stop = vi.fn();
    await render(stop);
    native.callback!({ isActive: true });
    expect(stop).not.toHaveBeenCalled();
    native.callback!({ isActive: false });
    expect(stop).toHaveBeenCalledOnce();
    expect(listeners.add).toHaveBeenCalledWith('appStateChange', expect.any(Function));
  });

  it('picks the review up again when the native app comes back to the foreground', async () => {
    native.enabled = true;
    const stop = vi.fn(), back = vi.fn();
    await render(stop, back);
    visibility('hidden');
    expect(stop).toHaveBeenCalledOnce();
    expect(back).not.toHaveBeenCalled();
    visibility('visible');
    native.callback!({ isActive: true });
    expect(back).toHaveBeenCalledTimes(2);
    expect(stop).toHaveBeenCalledOnce();
  });

  it('uses the latest stop handler and removes native listeners on unmount', async () => {
    native.enabled = true;
    const first = vi.fn(), latest = vi.fn();
    await render(first);
    await render(latest);
    visibility('hidden');
    native.callback!({ isActive: false });
    expect(first).not.toHaveBeenCalled();
    expect(latest).toHaveBeenCalledTimes(2);
    expect(listeners.add).toHaveBeenCalledOnce();
    await act(async () => root.unmount());
    visibility('hidden');
    expect(latest).toHaveBeenCalledTimes(2);
    expect(listeners.remove).toHaveBeenCalledOnce();
  });
});
