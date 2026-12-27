// @vitest-environment jsdom
// A local AI tool's connection request can be used only once: even if the sign-in token is refreshed mid-request, the same request must take the person
// back to the AI tool rather than being sent again and used up.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const h = vi.hoisted(() => ({ oauthRequest: vi.fn(), oauthConnect: vi.fn(), oauthDecide: vi.fn() }));
// The SDK (host) initializes the platform's i18n on load and needs react-i18next's other exports: replace only useTranslation
vi.mock('../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({ t: (key: string) => key }) }));
vi.mock('../../src/shell', async (importOriginal) => ({ ...(await importOriginal<object>()), Button: (props: Record<string, unknown>) => createElement('button', props) }));
vi.mock('../../src/api/client', () => ({
  api: { oauthRequest: h.oauthRequest, oauthConnect: h.oauthConnect, oauthDecide: h.oauthDecide },
  ApiError: class extends Error { status = 0; },
}));

type Info = { clientName: string; redirectHost: string; autoConnect?: boolean };
const local: Info = { clientName: 'Claude Code', redirectHost: '127.0.0.1', autoConnect: true };
function deferred() {
  let resolve!: (value: Info) => void, reject!: (error: unknown) => void;
  const promise = new Promise<Info>((ok, fail) => { resolve = ok; reject = fail; });
  return { promise, resolve, reject };
}

let root: Root | null;
let container: HTMLDivElement;
const show = async (props: { requestId: string; token: string }) => {
  const { OAuthConsentPage } = await import('../../src/pages/OAuthConsentPage');
  await act(async () => root!.render(createElement(OAuthConsentPage, props)));
};

beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  history.replaceState(null, '', '/oauth/consent');
  h.oauthConnect.mockResolvedValue({ redirect: '#connected' });
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(async () => {
  if (root) await act(async () => root!.unmount());
  container.remove();
  vi.clearAllMocks();
  vi.unstubAllGlobals();
});

describe('oauth consent page', () => {
  it('a token refreshed mid-request still redirects, with the request sent once', async () => {
    const request = deferred();
    // Sending the same connection request again fails (the server accepts only the first)
    h.oauthRequest.mockReturnValueOnce(request.promise).mockRejectedValue(new Error('request already used'));
    await show({ requestId: 'Req_1234567890', token: 'old' });
    await show({ requestId: 'Req_1234567890', token: 'new' });
    await act(async () => { request.resolve(local); });
    expect(h.oauthRequest).toHaveBeenCalledOnce();
    expect(h.oauthConnect).toHaveBeenCalledOnce();
    expect(location.hash).toBe('#connected');
  });

  it('a request that already failed stays failed after a token refresh (Retry reloads the page)', async () => {
    const request = deferred();
    h.oauthRequest.mockReturnValue(request.promise);
    await show({ requestId: 'Req_1234567890', token: 'old' });
    await act(async () => { request.reject(new Error('offline')); });
    await show({ requestId: 'Req_1234567890', token: 'new' });
    expect(h.oauthRequest).toHaveBeenCalledOnce();
    expect(container.querySelector('[role="alert"]')?.textContent).toContain('authErrorNetwork');
  });

  it('a different request id sends its own request', async () => {
    h.oauthRequest.mockReturnValue(new Promise(() => {}));
    await show({ requestId: 'Req_1234567890', token: 't' });
    await show({ requestId: 'Req_0987654321', token: 't' });
    expect(h.oauthRequest.mock.calls.map((call) => call[1])).toEqual(['Req_1234567890', 'Req_0987654321']);
  });

  it('leaving the page mid-request does not redirect afterwards', async () => {
    const request = deferred();
    h.oauthRequest.mockReturnValue(request.promise);
    await show({ requestId: 'Req_1234567890', token: 't' });
    await act(async () => root!.unmount());
    root = null;
    await act(async () => { request.resolve(local); });
    expect(location.hash).toBe('');
  });

  it('Allow: opens a new tab on the Connected page (with the AI tool name) and sends the original tab to the AI callback', async () => {
    const tab = { location: { href: '' }, close: vi.fn() };
    const open = vi.fn(() => tab);
    vi.stubGlobal('open', open);
    h.oauthRequest.mockResolvedValue({ clientName: 'Cursor', redirectHost: 'cursor://' });
    h.oauthDecide.mockResolvedValue({ redirect: '#allowed' });
    await show({ requestId: 'Req_1234567890', token: 't' });
    await act(async () => { (container.querySelector('[data-testid="oauth-allow"]') as HTMLButtonElement).click(); });
    expect(open).toHaveBeenCalledWith('', '_blank');
    expect(h.oauthDecide).toHaveBeenCalledWith('t', 'Req_1234567890', true);
    expect(tab.location.href).toBe(`${location.origin}/connected?client=Cursor`);
    expect(location.hash).toBe('#allowed');
  });

  it('Deny opens no new tab; a failed connection closes the tab already opened', async () => {
    const tab = { location: { href: '' }, close: vi.fn() };
    const open = vi.fn(() => tab);
    vi.stubGlobal('open', open);
    h.oauthRequest.mockResolvedValue({ clientName: 'Cursor', redirectHost: 'cursor://' });
    h.oauthDecide.mockResolvedValueOnce({ redirect: '#denied' }).mockRejectedValueOnce(new Error('offline'));
    await show({ requestId: 'Req_1234567890', token: 't' });
    await act(async () => { (container.querySelector('[data-testid="oauth-deny"]') as HTMLButtonElement).click(); });
    expect(open).not.toHaveBeenCalled();
    expect(location.hash).toBe('#denied');
    history.replaceState(null, '', '/oauth/consent');
    await show({ requestId: 'Req_2234567890', token: 't' });
    await act(async () => { (container.querySelector('[data-testid="oauth-allow"]') as HTMLButtonElement).click(); });
    expect(tab.close).toHaveBeenCalledOnce();
    expect(tab.location.href).toBe('');
  });
});
