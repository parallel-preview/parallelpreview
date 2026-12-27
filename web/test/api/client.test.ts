import { afterEach, describe, expect, it, vi } from 'vitest';

// When the server can't be reached, the screen says the app's own "connection failed", not the browser's text (Failed to fetch); aborts behave as before, and errors with a server response don't count as offline.
const h = vi.hoisted(() => ({ apiRequest: vi.fn(), refused: vi.fn() }));
vi.mock('../../src/i18n/config', () => ({ i18n: { t: (key: string) => key } }));
vi.mock('../../src/stores/authStore', () => ({ updateMemberSession: vi.fn() }));
vi.mock('../../src/config/api', () => ({ endpoints: { design: (id: string) => `https://api.example/parallelsandbox/v1/designs/${id}` } }));
vi.mock('../../src/lib/reviewAccess', () => ({ isReviewAccessToken: (token?: string) => !!token?.startsWith('rv1.'), reviewAccess: () => null, reviewAccessRefused: h.refused }));
vi.mock('../../src/host/api', async (importOriginal) => ({ ...(await importOriginal<object>()), apiRequest: h.apiRequest }));

const { request, ApiError, api } = await import('../../src/api/client');
const fail = (promise: Promise<unknown>) => promise.then(() => { throw new Error('expected a failure'); }, (error: unknown) => error);

afterEach(() => { vi.unstubAllGlobals(); h.apiRequest.mockReset(); h.refused.mockReset(); });

describe('request when the server cannot be reached', () => {
  it('direct requests (review links, uploads) say the connection failed instead of the browser text', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => { throw new TypeError('Failed to fetch'); }));
    const error = await fail(request('https://api.example/x', { token: 'v1.capability' }));
    expect(error).toBeInstanceOf(ApiError);
    expect(error).toMatchObject({ status: 0, code: 'network', message: 'authErrorNetwork' });
  });

  it('member requests say the same', async () => {
    h.apiRequest.mockRejectedValue(new TypeError('Load failed'));
    expect(await fail(request('https://api.example/x', { token: 'member' }))).toMatchObject({ status: 0, code: 'network', message: 'authErrorNetwork' });
  });

  it('a cancelled request stays a cancellation on both paths', async () => {
    const abort = new DOMException('The operation was aborted.', 'AbortError');
    vi.stubGlobal('fetch', vi.fn(async () => { throw abort; }));
    expect(await fail(request('https://api.example/x', { token: 'v1.capability' }))).toBe(abort);
    h.apiRequest.mockRejectedValue(abort);
    expect(await fail(request('https://api.example/x', { token: 'member' }))).toBe(abort);
  });

  it('an error the server answered with keeps its status and detail', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ code: 'box_busy', detail: 'Box is busy' }), { status: 409 })));
    expect(await fail(request('https://api.example/x', { token: 'v1.capability' }))).toMatchObject({ status: 409, code: 'box_busy', message: 'Box is busy' });
  });

  // When control has no room to wake it returns 503 {error, reason}: the screen says which host it's waiting for from reason, and both paths must carry it
  it('keeps the reason the server answered with on both paths', async () => {
    const body = JSON.stringify({ error: 'box bx1 is frozen and no host has room to resume it right now', reason: 'host_starting' });
    vi.stubGlobal('fetch', vi.fn(async () => new Response(body, { status: 503 })));
    expect(await fail(request('https://api.example/x', { token: 'v1.capability' }))).toMatchObject({ status: 503, reason: 'host_starting' });
    h.apiRequest.mockResolvedValue({ ok: false, status: 503, data: body });
    expect(await fail(request('https://api.example/x', { token: 'member' }))).toMatchObject({ status: 503, reason: 'host_starting' });
    h.apiRequest.mockResolvedValue({ ok: false, status: 409, data: JSON.stringify({ code: 'box_busy' }) });
    expect(await fail(request('https://api.example/x', { token: 'member' }))).toMatchObject({ status: 409, reason: '' });
  });
});

// Anyone with the link can view a design page: the signed-out public page has no plugin host, so it calls directly with no identity; signed-in viewers go through the platform request as usual (signed in, so the server knows whether they're the owner)
describe('design page request', () => {
  it('without a sign-in goes straight to the server with no Authorization', async () => {
    const fetch = vi.fn(async () => new Response(JSON.stringify({ designs: [], owner: false }), { status: 200 }));
    vi.stubGlobal('fetch', fetch);
    expect(await api.design('', 'dsg_abc')).toEqual({ designs: [], owner: false });
    expect(h.apiRequest).not.toHaveBeenCalled();
    const [url, init] = fetch.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe('https://api.example/parallelsandbox/v1/designs/dsg_abc');
    expect(init.headers).toEqual({});
    expect(init.credentials).toBe('omit');
  });

  it('signed in goes through the platform request with the member sign-in', async () => {
    h.apiRequest.mockResolvedValue({ ok: true, status: 200, data: JSON.stringify({ designs: [], owner: true }) });
    expect(await api.design('member', 'dsg_abc')).toEqual({ designs: [], owner: true });
    expect(h.apiRequest).toHaveBeenCalledWith(expect.objectContaining({ url: 'https://api.example/parallelsandbox/v1/designs/dsg_abc', anonymous: false }));
  });
});

// A handover link refused by control (401): whichever request it is, tell the handover page the link has ended (lib/reviewAccess only acts on the link this page opened)
describe('review link refused', () => {
  it('a 401 on a review link request reports the link', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ error: 'review access expired or unavailable' }), { status: 401 })));
    const error = await fail(request('https://api.example/x', { token: 'rv1.box1.review1.1900000000.sig', method: 'POST' }));
    expect(error).toMatchObject({ status: 401, message: 'review access expired or unavailable' });
    expect(h.refused).toHaveBeenCalledWith('rv1.box1.review1.1900000000.sig');
  });

  it('other answers leave the link alone', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ error: 'review access does not permit this action' }), { status: 403 })));
    await fail(request('https://api.example/x', { token: 'rv1.box1.review1.1900000000.sig' }));
    vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ error: 'box is busy' }), { status: 409 })));
    await fail(request('https://api.example/x', { token: 'rv1.box1.review1.1900000000.sig' }));
    expect(h.refused).not.toHaveBeenCalled();
  });
});
