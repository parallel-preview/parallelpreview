// @vitest-environment jsdom
// Opening a design page signed out (public page): feedback works without signing in, the content is the same block as the design page (DesignUnitView),
// drafts are kept under the guest, and there is no final toggle. No sign-in card at the top; mobile browsers get "Open in app" at the right of the title bar,
// computers and the app do not.
import { act, createElement, type ReactNode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Design } from '../../src/api/types';

const h = vi.hoisted(() => ({ design: vi.fn(), unit: vi.fn() }));
vi.mock('../../src/shell', async (original) => ({ ...(await original<typeof import('../../src/shell')>()), applyPreferredThemeToRoot: () => {} }));
vi.mock('../../src/api/client', async () => {
  class ApiError extends Error { constructor(readonly status: number, readonly code: string, message: string) { super(message); } }
  return { ApiError, api: { design: h.design } };
});
vi.mock('../../src/components/boxes/DesignUnitView', () => ({ DesignUnitView: (props: { token: string; owner: string; manage?: boolean; bar: (parts: object) => ReactNode }) => {
  h.unit(props);
  return createElement('div', { 'data-testid': 'unit' }, props.bar({ controls: null, final: null, state: '' }));
} }));

let root: Root;
let container: HTMLDivElement;
beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  window.history.replaceState(null, '', '/design/dsg_abc');
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
function setUserAgent(value: string) { Object.defineProperty(window.navigator, 'userAgent', { value, configurable: true }); }
const desktopAgent = window.navigator.userAgent;
afterEach(async () => {
  setUserAgent(desktopAgent);
  delete (window as { Capacitor?: unknown }).Capacitor;
  await act(async () => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
  h.design.mockReset(); h.unit.mockReset();
});

const version: Design = { id: 'dsn_1', designId: 'dsg_abc', topic: '開發團隊總覽', version: 1, note: '', createdAt: '2026-11-29T09:22:58Z', images: [] };

describe('public design page', () => {
  it('lets someone who is not signed in give feedback, kept as a guest, with no sign-in card', async () => {
    h.design.mockResolvedValue({ designs: [version], owner: false });
    const { PublicDesignPage } = await import('../../src/pages/PublicDesignPage');
    await act(async () => root.render(createElement(PublicDesignPage)));
    await act(async () => {});
    expect(h.design).toHaveBeenCalledWith('', 'dsg_abc');
    expect(h.unit).toHaveBeenLastCalledWith(expect.objectContaining({ token: '', owner: 'guest', manage: false }));
    expect(container.querySelector('[data-testid="public-design-topic"]')?.textContent).toBe('開發團隊總覽');
    expect(container.querySelector('[data-testid="design-access-notice"]')).toBeNull();
  });

  it('offers open in app in a phone browser, not on a computer or inside the app', async () => {
    h.design.mockResolvedValue({ designs: [version], owner: false });
    const { PublicDesignPage } = await import('../../src/pages/PublicDesignPage');
    await act(async () => root.render(createElement(PublicDesignPage)));
    await act(async () => {});
    expect(container.querySelector('[data-testid="public-design-open-app"]')).toBeNull();
    await act(async () => root.unmount());
    root = createRoot(container);
    setUserAgent('Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 Chrome/131.0 Mobile Safari/537.36');
    await act(async () => root.render(createElement(PublicDesignPage)));
    await act(async () => {});
    expect(container.querySelector('[data-testid="public-design-open-app"]')?.getAttribute('href')).toMatch(/^intent:\/\/design\/dsg_abc#Intent;scheme=parallelsandbox;package=com\.parallelsandbox\.app;/);
    await act(async () => root.unmount());
    root = createRoot(container);
    (window as { Capacitor?: unknown }).Capacitor = { isNativePlatform: () => true };
    await act(async () => root.render(createElement(PublicDesignPage)));
    await act(async () => {});
    expect(container.querySelector('[data-testid="public-design-open-app"]')).toBeNull();
  });
});
