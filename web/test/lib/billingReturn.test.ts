import { afterEach, describe, expect, it } from 'vitest';
import { parseRoute } from '../../src/lib/router';
import { hasPendingBillingBuy, takeBillingBuy } from '../../src/host/returns';
import { stashBillingBuy } from '../hostStash';

describe('official site buy link', () => {
  const g = globalThis as unknown as { window?: unknown; sessionStorage?: unknown };
  afterEach(() => { delete g.window; delete g.sessionStorage; });
  function fakeBrowser(href: string) {
    const store = new Map<string, string>();
    const win = {
      location: { href },
      history: { state: null, replaceState: (_s: unknown, _t: string, url: string) => { win.location.href = new URL(url, win.location.href).href; } },
    };
    g.window = win;
    g.sessionStorage = { getItem: (k: string) => store.get(k) ?? null, setItem: (k: string, v: string) => { store.set(k, v); }, removeItem: (k: string) => { store.delete(k); } };
    return { store, win };
  }

  it('opens the billing page with or without the buy id', () => {
    expect(parseRoute('/billing', '?buy=pro_monthly', '').name).toBe('billing');
  });

  it('keeps the buy id across login and hands it to the billing page once', () => {
    const { win } = fakeBrowser('https://app.example.com/billing?buy=credits_3500');
    stashBillingBuy();
    // Sent back to home after sign-in: home still sees the unfinished purchase
    win.location.href = 'https://app.example.com/';
    expect(hasPendingBillingBuy()).toBe(true);
    expect(takeBillingBuy()).toBe('credits_3500');
    expect(hasPendingBillingBuy()).toBe(false);
    expect(takeBillingBuy()).toBeNull();
  });

  it('takes the id from the address when already signed in and clears it from the address', () => {
    const { win } = fakeBrowser('https://app.example.com/billing?buy=max_annual');
    expect(takeBillingBuy()).toBe('max_annual');
    expect(win.location.href).toBe('https://app.example.com/billing');
    expect(takeBillingBuy()).toBeNull();
  });

  it('ignores other pages and malformed ids', () => {
    const { store } = fakeBrowser('https://app.example.com/account?buy=pro_monthly');
    stashBillingBuy();
    expect(store.size).toBe(0);
    fakeBrowser('https://app.example.com/billing?buy=' + encodeURIComponent('https://evil.example/'));
    stashBillingBuy();
    expect(hasPendingBillingBuy()).toBe(false);
    expect(takeBillingBuy()).toBeNull();
  });
});
