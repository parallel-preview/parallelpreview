import { createContext, useContext, useSyncExternalStore } from 'react';
import { pageHistoryBack } from '../shell';
import { APP_URL_BASE } from '../config/api';
import { parseReviewAccess, reviewNavigation } from './reviewAccess';

// Returning from Stripe: Checkout paid or cancelled, a card saved for auto top-up (setup mode, no charge), or Back
// pressed in the customer portal.
export type BillingNotice = 'success' | 'cancel' | 'card' | 'return';

export type Route =
  | { name: 'home' }
  // media: "Screenshots and recordings" over the box page (/box/:id/media); the field exists only when it is open
  // publish: tests shared out (/box/:id/publish); tester is the person whose raw report or test run is being viewed
  // (/box/:id/publish/:testerId)
  | { name: 'box'; boxId: string; token: string; media?: true; view?: 'use' | 'screen' | 'publish'; tester?: string }
  // A design (draft) page: designs do not belong to a box, so they get their own page, opened in the same place as the
  // box page (the detail page)
  | { name: 'design'; designId: string }
  | { name: 'account' }
  | { name: 'billing'; notice: BillingNotice | null }
  | { name: 'auth-callback'; params: URLSearchParams }
  // MCP OAuth: an AI tool (Claude Code etc.) opens the browser here, and the signed-in person allows or denies
  | { name: 'oauth-consent'; requestId: string }
  | { name: 'not-found'; pathname: string };

const BILLING_NOTICES: BillingNotice[] = ['success', 'cancel', 'card', 'return'];

export function parseRoute(pathname: string, search: string, hash: string): Route {
  const path = pathname.replace(/\/+$/, '') || '/';
  const review = parseReviewAccess(`${APP_URL_BASE}${path}${search}${hash}`);
  if (review) {
    const suffix = path.split('/')[4];
    return { name: 'box', boxId: review.boxId, token: review.token, ...(suffix === 'media' ? { media: true } : suffix === 'use' || suffix === 'screen' ? { view: suffix } : {}) };
  }
  if (path === '/') return { name: 'home' };
  if (path === '/account') return { name: 'account' };
  if (path === '/billing') return { name: 'billing', notice: null };
  const billing = path.match(/^\/billing\/([a-z]+)$/);
  if (billing && BILLING_NOTICES.includes(billing[1] as BillingNotice)) {
    return { name: 'billing', notice: billing[1] as BillingNotice };
  }
  if (path === '/oauth/consent') {
    const requestId = new URLSearchParams(search).get('request') || '';
    return /^[A-Za-z0-9_-]{8,128}$/.test(requestId) ? { name: 'oauth-consent', requestId } : { name: 'not-found', pathname: path };
  }
  if (path === '/auth/callback') {
    const params = new URLSearchParams(hash.replace(/^#/, ''));
    for (const [key, value] of new URLSearchParams(search)) {
      if (!params.has(key)) params.set(key, value);
    }
    return { name: 'auth-callback', params };
  }
  const published = path.match(/^\/box\/([A-Za-z0-9_-]+)\/publish(?:\/([A-Za-z0-9_-]+))?$/);
  if (published) return { name: 'box', boxId: published[1], token: '', view: 'publish', ...(published[2] ? { tester: published[2] } : {}) };
  const box = path.match(/^\/box\/([A-Za-z0-9_-]+)(\/(?:media|use|screen))?$/);
  if (box) {
    const token = new URLSearchParams(search).get('t') || '';
    return box[2] === '/media' ? { name: 'box', boxId: box[1], token, media: true } : { name: 'box', boxId: box[1], token, ...(box[2] ? { view: box[2].slice(1) as 'use' | 'screen' } : {}) };
  }
  const design = path.match(/^\/design\/(dsg_[A-Za-z0-9_-]+)$/);
  if (design) return { name: 'design', designId: design[1] };
  return { name: 'not-found', pathname: path };
}

export function boxPath(boxId: string, token: string): string {
  return `/box/${encodeURIComponent(boxId)}${token ? `?t=${encodeURIComponent(token)}` : ''}`;
}

export function designPath(designId: string): string {
  return `/design/${encodeURIComponent(designId)}`;
}

// boxMediaPath: this box's "Screenshots and recordings"; opened during takeover it carries the takeover token, and
// closing it returns to the same takeover page.
export function boxMediaPath(boxId: string, token: string): string {
  return `/box/${encodeURIComponent(boxId)}/media${token ? `?t=${encodeURIComponent(token)}` : ''}`;
}

const listeners = new Set<() => void>();
let snapshot = typeof window !== 'undefined' ? window.location.href : '';

// A layer over another screen (pressing "Use it" on a review card in the conversation, components/chat/BoxOverlay.tsx):
// the box page and "use it" navigate inside this layer without changing the URL; navigating to home closes the layer.
// sessionId is the conversation it covers.
let overlay: { href: string; sessionId: string } | null = null;

function notify() {
  snapshot = window.location.href;
  for (const listener of listeners) listener();
}

/** Opens a layer over this conversation showing `to` (box page, "use it", design page) */
export function openOverlay(to: string, sessionId: string): void {
  overlay = { href: new URL(reviewNavigation(to), APP_URL_BASE).href, sessionId };
  notify();
}

export function closeOverlay(): void {
  if (!overlay) return;
  overlay = null;
  notify();
}

function overlayTo(to: string): void {
  const href = new URL(reviewNavigation(to), APP_URL_BASE).href;
  const url = new URL(href);
  overlay = parseRoute(url.pathname, url.search, url.hash).name === 'home' ? null : { ...overlay!, href };
  notify();
}

/** The conversation the open layer covers; null when there is none */
export function useOverlaySession(): string | null {
  useSyncExternalStore(subscribeRoute, getOverlayKey, () => '');
  return overlay?.sessionId ?? null;
}

// Opening, navigating and closing the layer never change the URL: whether to re-render depends on which conversation
// it covers and which page it is on
function getOverlayKey(): string {
  return overlay ? `${overlay.sessionId} ${overlay.href}` : '';
}

/** This component is rendered inside the overlay layer (wrapped by BoxOverlay) */
export const OverlayScope = createContext(false);
export const useInOverlay = (): boolean => useContext(OverlayScope);

if (typeof window !== 'undefined') {
  window.addEventListener('popstate', notify);
}

// subscribeRoute: notifies when the URL changes (navigate, back); components use useRoute
export function subscribeRoute(listener: () => void): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

function getSnapshot(): string {
  return snapshot;
}

function getOverlaySnapshot(): string {
  return overlay?.href ?? `${APP_URL_BASE}/`;
}

export function navigate(to: string, options: { replace?: boolean } = {}): void {
  if (overlay) { overlayTo(to); return; }
  to = reviewNavigation(to);
  if (options.replace) window.history.replaceState(null, '', to);
  else window.history.pushState(null, '', to);
  notify();
}

// pushLayer: pushes an extra history entry when opening a layer (screenshots and recordings, full-size image), so
// Android's back button and the browser's back close the layer first instead of leaving the page. Omitting `to` keeps
// the URL (full-size image). Call it in the click handler, not in an effect (StrictMode would push twice).
export function pushLayer(to?: string): void {
  if (overlay) { if (to) overlayTo(to); else notify(); return; }
  window.history.pushState({ psbxLayer: true }, '', to ? reviewNavigation(to) : window.location.href);
  notify();
}

// closeLayer: closes the topmost layer. If pushLayer pushed it, go back one entry and return true;
// when the URL was opened directly there is no entry to go back to, so return false and let the caller navigate.
// Going back uses the shell's pageHistoryBack, which counts only this page's own entries: product pages preloaded
// hidden by the list (lib/reviewWarm.ts) change their own URLs and add entries to the same tab's history, so
// window.history.back() would only go back inside that page, and this layer would never get popstate to close.
// Older app shells lack pageHistoryBack, so window.history.back() is used.
export function closeLayer(): boolean {
  // The overlay layer pushes no history: the caller navigates and closes it
  if (overlay) return false;
  if ((window.history.state as { psbxLayer?: boolean } | null)?.psbxLayer) {
    (pageHistoryBack ?? (() => window.history.back()))();
    return true;
  }
  return false;
}

export function useRoute(): Route {
  const inOverlay = useInOverlay();
  const href = useSyncExternalStore(subscribeRoute, inOverlay ? getOverlaySnapshot : getSnapshot, () => '');
  const url = new URL(href || 'http://localhost/');
  return parseRoute(url.pathname, url.search, url.hash);
}

export function currentRoute(): Route {
  const url = new URL(window.location.href);
  return parseRoute(url.pathname, url.search, url.hash);
}

export function boxUsePath(boxId: string): string { return `/box/${encodeURIComponent(boxId)}/use`; }
export function boxScreenPath(boxId: string): string { return `/box/${encodeURIComponent(boxId)}/screen`; }
export function boxPublishPath(boxId: string, testerId = ''): string {
  return `/box/${encodeURIComponent(boxId)}/publish${testerId ? `/${encodeURIComponent(testerId)}` : ''}`;
}
