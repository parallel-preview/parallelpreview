// The half the host app does at startup: stash the pre-sign-in return in sessionStorage.
// The plugin only reads it (src/host/returns.ts); tests write it the way the host app does, to check that both sides agree on keys and format.

export function stashOAuthConsent(): void {
  try {
    const url = new URL(window.location.href);
    if (url.pathname.replace(/\/+$/, '') !== '/oauth/consent') return;
    const id = url.searchParams.get('request') || '';
    if (/^[A-Za-z0-9_-]{8,128}$/.test(id)) sessionStorage.setItem('psbx.pendingOAuthConsent', id);
  } catch { /* no sessionStorage */ }
}

export function stashBillingBuy(): void {
  try {
    const url = new URL(window.location.href);
    if (url.pathname.replace(/\/+$/, '') !== '/billing') return;
    const id = url.searchParams.get('buy') || '';
    if (/^[a-z0-9_]{3,40}$/.test(id)) sessionStorage.setItem('psbx.pendingBillingBuy', id);
  } catch { /* no sessionStorage */ }
}
