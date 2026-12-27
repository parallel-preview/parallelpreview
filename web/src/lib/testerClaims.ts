import { useEffect } from 'react';
import { api } from '../api/client';
import { deviceAccountToken } from './reportSender';

// After sending a report, a tester signs in to claim credits. Signing in navigates away and comes back by reopening the same link, so the claim code
// is kept on this device; back on this page and signed in, the account is recorded for it (control transfers the credits once the sender accepts), then the code is deleted.

const KEY = 'psbx.pendingClaims';

export interface PendingClaim { boxId: string; testerId: string; claim: string }

function read(): PendingClaim[] {
  try {
    const value = JSON.parse(localStorage.getItem(KEY) || '[]');
    return Array.isArray(value) ? value.filter((item) => item && typeof item.testerId === 'string' && typeof item.claim === 'string') : [];
  } catch { return []; }
}

function write(claims: PendingClaim[]): void {
  try {
    if (claims.length) localStorage.setItem(KEY, JSON.stringify(claims.slice(-20)));
    else localStorage.removeItem(KEY);
  } catch { /* can't store it: press again after coming back */ }
}

export function savePendingClaim(claim: PendingClaim): void {
  write([...read().filter((item) => item.testerId !== claim.testerId), claim]);
}

// usePendingClaims: when the tester page (a link sent out for testing) opens, signed in on this device with unrecorded claims for this box, send them
export function usePendingClaims(boxId: string, token: string, enabled: boolean): void {
  useEffect(() => {
    if (!enabled) return;
    const account = deviceAccountToken();
    if (!account) return;
    for (const claim of read().filter((item) => item.boxId === boxId)) {
      api.claimTesterPoints(token, boxId, claim.testerId, claim.claim, account)
        .then(() => write(read().filter((item) => item.testerId !== claim.testerId)))
        .catch(() => { /* retry next time it opens */ });
    }
  }, [boxId, token, enabled]);
}
