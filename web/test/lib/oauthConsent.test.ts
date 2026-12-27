import { afterEach, describe, expect, it } from 'vitest';
import { parseRoute } from '../../src/lib/router';
import { takePendingOAuthConsent } from '../../src/host/returns';
import { stashOAuthConsent } from '../hostStash';

describe('oauth consent route', () => {
  it('reads the request id', () => {
    expect(parseRoute('/oauth/consent', '?request=abcDEF12_-34', '')).toEqual({ name: 'oauth-consent', requestId: 'abcDEF12_-34' });
    expect(parseRoute('/oauth/consent/', '?request=abcDEF12_-34', '')).toEqual({ name: 'oauth-consent', requestId: 'abcDEF12_-34' });
  });
  it('rejects a missing or malformed request id', () => {
    expect(parseRoute('/oauth/consent', '', '').name).toBe('not-found');
    expect(parseRoute('/oauth/consent', '?request=short', '').name).toBe('not-found');
    expect(parseRoute('/oauth/consent', '?request=' + encodeURIComponent('../x/../../y12345'), '').name).toBe('not-found');
  });
});

describe('oauth consent login return', () => {
  const g = globalThis as unknown as { window?: unknown; sessionStorage?: unknown };
  afterEach(() => { delete g.window; delete g.sessionStorage; });
  function fakeBrowser(href: string) {
    const store = new Map<string, string>();
    g.window = { location: { href } };
    g.sessionStorage = { getItem: (k: string) => store.get(k) ?? null, setItem: (k: string, v: string) => { store.set(k, v); }, removeItem: (k: string) => { store.delete(k); } };
    return store;
  }
  it('keeps the consent page across login, once', () => {
    fakeBrowser('https://app.example.com/oauth/consent?request=Req_1234567890');
    stashOAuthConsent();
    expect(takePendingOAuthConsent()).toBe('/oauth/consent?request=Req_1234567890');
    expect(takePendingOAuthConsent()).toBeNull();
  });
  it('ignores other pages and bad ids', () => {
    const store = fakeBrowser('https://app.example.com/billing?request=Req_1234567890');
    stashOAuthConsent();
    expect(store.size).toBe(0);
    fakeBrowser('https://app.example.com/oauth/consent?request=' + encodeURIComponent('https://evil.example/'));
    stashOAuthConsent();
    expect(takePendingOAuthConsent()).toBeNull();
  });
});
