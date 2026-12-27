// @vitest-environment jsdom
// The Connected page: on a computer, three QR codes (Android with a one-time sign-in code, two TestFlight steps for iPhone); an Android phone takes the code and
// opens the app or Google Play, an iPhone gets only the two TestFlight steps; signed out goes to sign-in first, and inside the app it goes back to the version list.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const CODE = 'AbCdEfGhIjKlMnOpQrStUvWxYz012-_9';
const h = vi.hoisted(() => ({ request: vi.fn(), loggedIn: true, replace: vi.fn() }));
vi.mock('../../src/i18n/react', async (importOriginal) => ({
  ...(await importOriginal<object>()),
  useTranslation: () => ({ t: (key: string, vars?: { name?: string }) => (vars?.name ? `${key}:${vars.name}` : key) }),
}));
vi.mock('../../src/shell', async (original) => ({
  ...(await original<typeof import('../../src/shell')>()),
  applyPreferredThemeToRoot: () => {},
  APP_BASE: '/',
  loginUrl: (next?: string) => `/login?next=${next}`,
  publicSitePageReturnPath: () => '/connected?client=Codex',
}));
vi.mock('../../src/host/api', () => ({ apiRequest: h.request, isLoggedIn: () => h.loggedIn }));

let root: Root;
let container: HTMLDivElement;
function setUserAgent(value: string) { Object.defineProperty(window.navigator, 'userAgent', { value, configurable: true }); }
const desktopAgent = window.navigator.userAgent;
const show = async () => {
  const { ConnectedPage } = await import('../../src/pages/ConnectedPage');
  await act(async () => root.render(createElement(ConnectedPage)));
  await act(async () => {});
};

beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  window.history.replaceState(null, '', '/connected?client=Codex');
  Object.defineProperty(window, 'location', { value: { ...window.location, replace: h.replace, origin: 'https://app.example.org', host: 'app.example.org', search: '?client=Codex', pathname: '/connected' }, configurable: true });
  h.loggedIn = true;
  h.request.mockResolvedValue({ ok: true, status: 200, data: { code: CODE } });
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(async () => {
  setUserAgent(desktopAgent);
  delete (window as { Capacitor?: unknown }).Capacitor;
  await act(async () => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
  h.request.mockReset(); h.replace.mockReset();
});

const qr = (id: string) => container.querySelector(`[data-testid="${id}"]`)?.getAttribute('data-value');

describe('connected page', () => {
  it('computer: title has the AI tool name, Android QR is /m/<code>, two TestFlight QRs for iPhone', async () => {
    await show();
    expect(container.querySelector('[data-testid="connected-title"]')?.textContent).toContain('connectedTitle:Codex');
    expect(h.request).toHaveBeenCalledWith({ url: '/membercenter/api/auth/login-handoff', method: 'POST', body: {} });
    expect(qr('connected-qr-android')).toBe(`https://app.example.org/m/${CODE}`);
    expect(qr('connected-qr-testflight')).toBe('https://apps.apple.com/app/testflight/id899247664');
    expect(qr('connected-qr-install')).toBe('https://testflight.apple.com/join/Uv3YTHRv');
    expect(container.querySelector('[data-testid="connected-open"]')?.getAttribute('href')).toBe('/');
    expect(h.replace).not.toHaveBeenCalled();
  });

  it('Android phone: takes the code and opens the app with an intent, no QR', async () => {
    setUserAgent('Mozilla/5.0 (Linux; Android 15; Pixel 9) Chrome/131');
    await show();
    expect(container.querySelector('[data-testid="connected-qr"]')).toBeNull();
    expect(h.replace).toHaveBeenCalledWith(expect.stringMatching(new RegExp(`^intent://app\\.example\\.org/m/${CODE}#Intent;`)));
  });

  it('iPhone: two TestFlight steps, no code, no QR', async () => {
    setUserAgent('Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X)');
    await show();
    expect(container.querySelector('[data-testid="connected-iphone-steps"]')).not.toBeNull();
    expect(container.querySelector('[data-testid="connected-qr"]')).toBeNull();
    expect(h.request).not.toHaveBeenCalled();
  });

  it('signed out: goes to sign-in first and returns to this page', async () => {
    h.loggedIn = false;
    await show();
    expect(h.replace).toHaveBeenCalledWith('/login?next=/connected?client=Codex');
    expect(h.request).not.toHaveBeenCalled();
  });

  it('inside the app: back to the version list', async () => {
    (window as { Capacitor?: unknown }).Capacitor = { isNativePlatform: () => true };
    await show();
    expect(h.replace).toHaveBeenCalledWith('/');
  });
});
