import { APP_URL_BASE, isAppLinkHost } from '../config/api';

// A review capability belongs to one review, never to a member session.
export interface ReviewAccess { boxId: string; reviewId: string; token: string }
let active: ReviewAccess | null = null;

// The access of someone who came in through a link: a handover link (rv1, for that one version) or a link shared out
// for testing (pb1, for that shared record; it always opens the version the box currently hands over, and reports go
// to the sender)
export function isReviewAccessToken(token?: string | null): boolean {
  return /^rv1\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.\d+\.[A-Za-z0-9_-]+$/.test(token || '') || isPublishAccessToken(token);
}

export function isPublishAccessToken(token?: string | null): boolean {
  return /^pb1\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$/.test(token || '');
}

export function parseReviewAccess(href: string): ReviewAccess | null {
  try {
    const url = new URL(href, APP_URL_BASE);
    const path = url.pathname.match(/^\/review\/([A-Za-z0-9_-]+)\/([A-Za-z0-9_-]+)(?:\/(details|use|screen|media))?\/?$/);
    const token = decodeURIComponent(url.hash.slice(1));
    if (!path || !isReviewAccessToken(token)) return null;
    const parts = token.split('.');
    if (parts[1] !== path[1] || parts[2] !== path[2]) return null;
    return { boxId: path[1], reviewId: path[2], token };
  } catch { return null; }
}

// When iPhone / Android wakes the app with a review link (Universal Link, App Links): only review links on the app's
// domains (APP_HOSTS in config/api) are accepted; the shell's link routing hands over parallelsandbox://review/…
// (openRoutedLink in lib/nativeShell). The token must match the box and review in the URL.
// In the app this opens the box page of the person's own account, the same as tapping the card on the home page.
export function appReviewLink(url: string): ReviewAccess | null {
  const value = url.trim();
  const web = /^https:\/\/([^/?#]+)\/review\//i.exec(value);
  if (web) return isAppLinkHost(web[1]) ? parseReviewAccess(value) : null;
  const app = /^parallelsandbox:\/\/review(\/.*)$/i.exec(value);
  return app ? parseReviewAccess(`/review${app[1]}`) : null;
}

export function activateReviewAccess(access: ReviewAccess | null): void { active = access; }
export function reviewAccess(): ReviewAccess | null { return active; }

// The link's signed expiry (the token's 4th segment, in seconds): after it control refuses the link, and it no longer
// follows new versions handed over by the same box.
// Links shared out for testing carry no expiry; they end only when the sender closes that record.
export function reviewAccessExpiresAt(access: ReviewAccess): number {
  return isPublishAccessToken(access.token) ? Infinity : Number(access.token.split('.')[3]) * 1000;
}

// control refused this page's link (401: the handover was voided, the box was closed, or the link expired): whichever
// request hits it first (reading the box, waking, checking in, sending feedback), from that moment the handover page
// shows "link ended" (PublicReviewPage).
const refusedListeners = new Set<() => void>();
export function reviewAccessRefused(token: string): void {
  if (active?.token !== token) return;
  for (const listener of [...refusedListeners]) listener();
}
export function onReviewAccessRefused(listener: () => void): () => void {
  refusedListeners.add(listener);
  return () => { refusedListeners.delete(listener); };
}
export function reviewTokenFor(boxId: string): string { return active?.boxId === boxId ? active.token : ''; }
export function reviewDraftOwner(boxId: string): string { return active?.boxId === boxId ? `review-${active.reviewId}` : ''; }

// Keep the capability in the fragment through navigation and reload. It is not
// sent in a page request, placed in member storage, or copied to another box.
export function reviewNavigation(to: string): string {
  if (!active) return to;
  const base = `/review/${active.boxId}/${active.reviewId}`;
  const url = new URL(to, APP_URL_BASE);
  const box = url.pathname.match(/^\/box\/([A-Za-z0-9_-]+)(?:\/(use|screen|media))?\/?$/);
  const suffix = box?.[1] === active.boxId ? `/${box[2] || 'details'}` : '';
  return `${base}${suffix}#${encodeURIComponent(active.token)}`;
}

// Back from the box page under a box URL: if this device is signed in, go to the person's own box list as a full page
// load (leaving this box URL); signed out there is no list to return to, so no back button.
// Navigation under a box URL stays within this box (reviewNavigation); home is not part of it, so ordinary navigation
// would stay on the same page
export function reviewBack(): (() => void) | undefined {
  let signedIn = false;
  try { signedIn = !!localStorage.getItem('accessToken'); } catch { /* unreadable counts as signed out */ }
  return signedIn ? () => window.location.assign('/') : undefined;
}
