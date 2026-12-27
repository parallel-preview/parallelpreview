import { afterEach, describe, expect, it, vi } from 'vitest';

// openExternal pulls in a chain of stores (which read localStorage on load); this only tests shell detection.
vi.mock('../../src/shell', () => ({ openExternalUrl: vi.fn() }));

// platform.ts detects the shell on load, so each case swaps window and reloads the module.
// The shared renderer installs a window.electronAPI shim on both web and Capacitor, so that alone must not count as desktop.
async function load(win: Record<string, unknown>) {
  vi.resetModules();
  const w = { ...win } as Record<string, unknown>;
  w.self = w;
  w.top = w;
  vi.stubGlobal('window', w);
  return import('../../src/lib/platform');
}

afterEach(() => { vi.unstubAllGlobals(); });

describe('platform shell', () => {
  it('iPhone: Capacitor plus the electronAPI shim is still the mobile shell, with no billing', async () => {
    const p = await load({ electronAPI: {}, Capacitor: { isNativePlatform: () => true, getPlatform: () => 'ios' } });
    expect(p.currentShell).toBe('capacitor');
    expect(p.currentPlatform).toBe('ios');
    expect(p.isElectron).toBe(false);
    expect(p.shellHas.billing).toBe(false);
  });

  it('web: only the electronAPI shim means web', async () => {
    const p = await load({ electronAPI: {} });
    expect(p.currentShell).toBe('web');
    expect(p.shellHas.billing).toBe(true);
    expect(p.shellHas.openInDesktopApp).toBe(true);
  });

  it('desktop: only the app preload (window.psbx) means Electron', async () => {
    const p = await load({ electronAPI: {}, psbx: {} });
    expect(p.currentShell).toBe('electron');
    expect(p.isElectron).toBe(true);
    expect(p.shellHas.billing).toBe(true);
  });
});

// "Back to the conversation" opens another app's link: desktop hands it to the app's main process, the mobile shell to the system (AppLauncher), web navigates directly.
describe('openAppLink', () => {
  afterEach(() => { vi.doUnmock('../../src/host/native'); });

  const url = 'cubelv://session/sess-1?agent=agent-1';

  it('desktop: hands it to openExternal in the main process', async () => {
    const openExternal = vi.fn().mockResolvedValue(true);
    const p = await load({ electronAPI: {}, psbx: { openExternal } });
    p.openAppLink(url);
    expect(openExternal).toHaveBeenCalledWith(url);
  });

  it('mobile shell: hands it to AppLauncher, not the in-app browser', async () => {
    const openUrl = vi.fn().mockResolvedValue({ completed: true });
    vi.doMock('../../src/host/native', () => ({ loadNative: async () => ({ AppLauncher: { openUrl } }) }));
    const p = await load({ electronAPI: {}, Capacitor: { isNativePlatform: () => true, getPlatform: () => 'ios' } });
    p.openAppLink(url);
    await vi.waitFor(() => expect(openUrl).toHaveBeenCalledWith({ url }));
  });

  it('web: navigates directly without opening an extra blank tab', async () => {
    const assign = vi.fn();
    const open = vi.fn();
    const p = await load({ electronAPI: {}, location: { assign }, open });
    p.openAppLink(url);
    expect(assign).toHaveBeenCalledWith(url);
    expect(open).not.toHaveBeenCalled();
  });
});
