import { isReviewAccessToken } from './reviewAccess';
import type { ReportFrom } from '../api/types';

// Who sent a report: anyone with the link can give feedback; signing in only attaches a name.
//   Account  control identifies it from the sign-in token; nothing extra to send
//   Guest    someone not signed in who came in through a link: a fixed guest id for this device (created on first
//            use), plus a name they enter (optional, remembered on this device and filled in next time).
//            Reading messages passes this id, so only reports sent from this device are visible
// When someone came in through a handover link and this device is also signed in to an account, the report also
// carries that account's token (the multipart field `account`); if control verifies it, the report is recorded under
// that account.

const GUEST_ID_KEY = 'psbx.guestId';
const GUEST_NAME_KEY = 'psbx.guestName';
const GUEST_ID = /^[A-Za-z0-9_-]{8,64}$/;
export const GUEST_NAME_MAX = 40;

function newGuestId(): string {
  const bytes = new Uint8Array(16);
  crypto.getRandomValues(bytes);
  return Array.from(bytes, (byte) => byte.toString(16).padStart(2, '0')).join('');
}

// This device's guest id; empty when it cannot be stored (private mode, storage disabled), which control still
// accepts, just without an id
export function guestId(): string {
  try {
    const saved = localStorage.getItem(GUEST_ID_KEY);
    if (saved && GUEST_ID.test(saved)) return saved;
    const id = newGuestId();
    localStorage.setItem(GUEST_ID_KEY, id);
    return id;
  } catch { return ''; }
}

export function guestName(): string {
  try { return localStorage.getItem(GUEST_NAME_KEY) || ''; } catch { return ''; }
}

export function saveGuestName(name: string): void {
  const value = name.trim().slice(0, GUEST_NAME_MAX);
  try {
    if (value) localStorage.setItem(GUEST_NAME_KEY, value);
    else localStorage.removeItem(GUEST_NAME_KEY);
  } catch { /* cannot remember it; the guest types it each time */ }
}

// Whether a report sent with this token comes from a guest: no member token (a design page while signed out), or a
// capability token from a handover link
export function sendsAsGuest(token: string): boolean {
  return !token || isReviewAccessToken(token);
}

export function guestFrom(): { guestId: string; name?: string } {
  const name = guestName();
  return { guestId: guestId(), ...(name ? { name } : {}) };
}

// The member token this device is signed in with (stored by the shell); empty when signed out
export function deviceAccountToken(): string {
  try { return localStorage.getItem('accessToken') || ''; } catch { return ''; }
}

// Guests who left no name are numbered by when they first sent a report (Guest 1, Guest 2); messages are newest first
export function guestNumbers(reports: Array<{ from?: ReportFrom } | undefined>): Map<string, number> {
  const numbers = new Map<string, number>();
  for (const report of [...reports].reverse()) {
    const from = report?.from;
    if (from?.kind === 'guest' && from.guestId && !from.name && !numbers.has(from.guestId)) numbers.set(from.guestId, numbers.size + 1);
  }
  return numbers;
}

// The name shown on a report: self is the viewer's own account (their own reports are not labeled); other accounts
// show the account's name; guests show the name they entered, or their number if none
export function senderLabel(from: ReportFrom | undefined, numbers: Map<string, number>, self: string, t: (key: string, values?: Record<string, unknown>) => string): string {
  if (!from) return '';
  if (from.kind === 'account') {
    if (from.tenantId === self) return '';
    return from.name ? t('reportFromAccount', { name: from.name }) : t('reportFromAccountUnnamed');
  }
  if (from.name) return t('reportFromGuest', { name: from.name });
  const n = from.guestId ? numbers.get(from.guestId) : undefined;
  return n ? t('reportFromGuestNumber', { n }) : t('reportFromGuestUnnamed');
}
