import { useEffect, useRef, useState } from 'react';
import { api, ApiError } from '../api/client';
import type { BoxSummary } from '../api/types';
import { reportError } from './clientLog';
import { liveState } from './boxStatus';
import { waitingKind } from './boxTabs';

// wakeAhead.ts: when the person opens the app (list mounts, back to foreground, product tab switch, back to the list from a box page), the first two frozen
// handovers on the page they are looking at are woken in the background,
// so they are already awake when tapped, without "Waking this box…". Only the first two, and last-used time is not updated.
// control's POST /v1/boxes/:id/wake-ahead does not record use, someone watching, or the handover being opened; the box stays awake 10 minutes waiting to be tapped,
// and if it isn't, it freezes again as usual with reclaim timing unchanged. Awake boxes aren't woken; control wakes at most two ahead per account.
// Failures to wake (already stopped, out of credits, no room) aren't shown: the list draws each box's own status, and the box page explains when it is opened (useBoxAwake).

export const WAKE_AHEAD_COUNT = 2;
// Don't wake the same box again within this window: switching foreground/background needn't call every time, and a box woken ahead stays awake 10 minutes anyway
export const WAKE_AHEAD_AGAIN_MS = 60_000;

// wakeAheadTargets: the frozen ones among the first two handovers in this row (newest on top, same order as the list).
export function wakeAheadTargets(boxes: BoxSummary[]): BoxSummary[] {
  return boxes
    .filter((box) => waitingKind(box) === 'review')
    .sort((a, b) => Date.parse(b.waiting?.at || '') - Date.parse(a.waiting?.at || ''))
    .slice(0, WAKE_AHEAD_COUNT)
    // Only frozen ones: archived boxes need a cold boot and come back only when actually opened
    .filter((box) => liveState(box.status) === 'frozen' && box.status !== 'archived');
}

const lastAsked = new Map<string, number>();

// wakeAhead: calls wake-ahead for wakeAheadTargets and returns which boxes it called. Results aren't awaited: the list reloads every 5 seconds and shows them awake once they are.
export function wakeAhead(token: string, boxes: BoxSummary[], now = Date.now()): string[] {
  const asked: string[] = [];
  for (const box of wakeAheadTargets(boxes)) {
    if (now - (lastAsked.get(box.id) || 0) < WAKE_AHEAD_AGAIN_MS) continue;
    lastAsked.set(box.id, now);
    asked.push(box.id);
    void api.wakeBoxAhead(token, box.id).catch((reason) => {
      // Stopped, not waiting for review (409), out of credits (402), two already woken ahead (429), no room (503), or a control without this endpoint (404) are expected; only log the unexpected
      if (reason instanceof ApiError && reason.status >= 500 && reason.status !== 503) reportError(`[wake-ahead] box=${box.id}: ${reason.status} ${reason.message}`);
    });
  }
  return asked;
}

export function resetWakeAhead(): void {
  lastAsked.clear();
}

// useWakeAhead: calls wakeAhead once each when the list mounts (app opened), the app returns to foreground, or the page in view changes (product tab switch, back from a
// box page) — only once the list has loaded.
// boxes are the boxes on the page in view; list is which page, null when the person isn't on the list (on a box page).
export function useWakeAhead(token: string, boxes: BoxSummary[] | null, list: string | null): void {
  const pending = useRef(true);
  const [round, setRound] = useState(0);
  useEffect(() => {
    const visible = () => {
      if (document.visibilityState !== 'visible') return;
      pending.current = true;
      setRound((value) => value + 1);
    };
    document.addEventListener('visibilitychange', visible);
    return () => document.removeEventListener('visibilitychange', visible);
  }, []);
  useEffect(() => {
    if (list === null) return;
    pending.current = true;
    setRound((value) => value + 1);
  }, [list]);
  useEffect(() => {
    if (!pending.current || !token || !boxes) return;
    pending.current = false;
    wakeAhead(token, boxes);
  }, [token, boxes, round]);
}
