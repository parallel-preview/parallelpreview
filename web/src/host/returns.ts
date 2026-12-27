// Return trips recorded before sign-in (the host app writes them into this tab's sessionStorage at startup): the AI tool's authorization consent page, and "Buy" on the website's pricing page.
// The host app writes, this reads; the keys must match the host app's.

const OAUTH_KEY = 'psbx.pendingOAuthConsent';
const OAUTH_RE = /^[A-Za-z0-9_-]{8,128}$/;
const BUY_KEY = 'psbx.pendingBillingBuy';
const BUY_RE = /^[a-z0-9_]{3,40}$/;

// Take the recorded request when returning home (taken only once); returns the path to navigate to.
export function takePendingOAuthConsent(): string | null {
  try {
    const id = sessionStorage.getItem(OAUTH_KEY);
    if (!id) return null;
    sessionStorage.removeItem(OAUTH_KEY);
    return OAUTH_RE.test(id) ? `/oauth/consent?request=${encodeURIComponent(id)}` : null;
  } catch { return null; }
}

// Whether a purchase is still pending (peek only): home uses it to decide whether to go to the billing page.
export function hasPendingBillingBuy(): boolean {
  try { return BUY_RE.test(sessionStorage.getItem(BUY_KEY) || ''); } catch { return false; }
}

// The billing page takes the id to buy (only once) and removes ?buy= from the URL too, so a reload doesn't open checkout again.
export function takeBillingBuy(): string | null {
  let id: string | null = null;
  try {
    id = sessionStorage.getItem(BUY_KEY);
    sessionStorage.removeItem(BUY_KEY);
  } catch { /* fall back to ?buy= in the URL */ }
  try {
    const url = new URL(window.location.href);
    const fromUrl = url.searchParams.get('buy');
    if (fromUrl !== null) {
      url.searchParams.delete('buy');
      window.history.replaceState(window.history.state, '', url.pathname + url.search + url.hash);
      if (!id) id = fromUrl;
    }
  } catch { /* no URL to read, so use only the stored one */ }
  return id && BUY_RE.test(id) ? id : null;
}
