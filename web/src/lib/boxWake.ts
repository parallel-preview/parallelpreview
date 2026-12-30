import { useEffect, useRef, useState } from 'react';
import { api, ApiError } from '../api/client';
import type { WakeProgress } from '../api/types';
import { reportError } from './clientLog';

// boxWake.ts — while a person has a box open in the app, a frozen box wakes on its own, without waiting for the AI to wake it.
// control's POST /v1/boxes/:id/wake (with presence) records that a person is looking and wakes a frozen box: awake within 8 seconds (a phone frozen with it reconnects too, and iPhone reopens the app from before freezing)
// returns {status}; while still waking it returns 202 {status, phase, phone, doing} and finishes in the background, so this asks again a few seconds later; no room returns 503 {error, reason} (reason says which host it waits for); out of points returns 402.
// A page with a box open checks in every minute: control doesn't freeze it, or freeze the phone first, for 10 minutes after the last check-in. After 30 minutes without the person touching anything on the page, check-ins stop
// (a forgotten window shouldn't keep a box billing), and the box freezes as usual afterwards; one touch wakes it again.

export const WAKE_POLL_MS = 3_000;
export const WAKE_RETRY_MS = 5_000;
// Hosts are being added (503 no_room, host_starting): takes minutes, so ask less often
export const WAKE_RETRY_ADDING_MS = 15_000;
// No host can run this box (503 no_capable_host): it waits for ParallelPreview to update its hosts, and retrying right away won't help; while this page is open, ask once a minute and open it once it can
export const WAKE_RETRY_NO_HOST_MS = 60_000;
export const PRESENCE_MS = 60_000;
export const PRESENCE_IDLE_MS = 30 * 60_000;

// Wake failures that will resolve shortly: unreachable (0), timeout (408, 504), too many requests (429), temporary server errors (5xx, including the no-room 503).
// Other 4xx (402 out of points, no such box, no permission) won't change on retry, so stop and show the person.
export function wakeRetryable(reason: unknown): boolean {
  if (!(reason instanceof ApiError)) return true;
  return reason.status === 0 || reason.status === 408 || reason.status === 429 || reason.status >= 500;
}

// Which host it waits for when there is no room: adding means hosts are being added (control returns no_room, host_starting); none means no host can run this box (no_capable_host,
// e.g. it needs a fixed egress), waiting for ParallelPreview to update its hosts; empty means there is room, or a 503 gave no reason (not necessarily host-related, so described as a normal wake).
export type WakeHost = '' | 'adding' | 'none';

export function wakeHost(reason: unknown): WakeHost {
  if (!(reason instanceof ApiError) || reason.status !== 503) return '';
  if (reason.reason === 'no_room' || reason.reason === 'host_starting') return 'adding';
  return reason.reason === 'no_capable_host' ? 'none' : '';
}

// WakeWait — waiting for the box to wake: since when, how far it has woken (box: the box is still thawing; phone: the box is awake and the phone is still coming back),
// which platform the phone is, and which host it waits for when there is no room.
export interface WakeWait {
  since: number;
  phase: 'box' | 'phone';
  phone: string;
  host: WakeHost;
  // What control is doing with the box during phase box (WakeProgress.doing)
  doing?: WakeProgress['doing'];
}

// WakeTarget — what this page opens, deciding how far the wake must get: web is a web page running in the box, openable once the box is awake;
// screen is the box's screen, which is the phone's screen when a phone is attached, so it waits for the phone frozen with it to reconnect too. Either way control brings the phone back in the background.
export type WakeTarget = 'web' | 'screen';

const WAITS_FOR: Record<WakeTarget, readonly WakeWait['phase'][]> = { web: ['box'], screen: ['box', 'phone'] };

const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

// wakeUntilAwake — keeps waking until the part target needs is awake (web: the box is awake; screen: the phone frozen with it has reconnected too), passing the wait state to onWait each time it isn't yet.
// No room, timeouts and temporary disconnects wait and retry; failures that can't wake (out of points, no such box, already stopped) throw the original error. When cancelled() is true it stops and returns.
export async function wakeUntilAwake(token: string, boxId: string, target: WakeTarget, onWait: (wait: WakeWait) => void, cancelled: () => boolean): Promise<void> {
  let wait = null as WakeWait | null;
  for (;;) {
    let delay = WAKE_POLL_MS;
    try {
      const progress = await api.wakeBox(token, boxId, true);
      if (!progress?.phase || !WAITS_FOR[target].includes(progress.phase)) return;
      wait = { since: wait?.since || Date.now(), phase: progress.phase, phone: progress.phone || '', host: '', doing: progress.doing };
    } catch (reason) {
      if (!wakeRetryable(reason)) throw reason;
      const host = wakeHost(reason);
      wait = { since: wait?.since || Date.now(), phase: wait?.phase || 'box', phone: wait?.phone || '', host, doing: wait?.doing };
      delay = host === 'adding' ? WAKE_RETRY_ADDING_MS : host === 'none' ? WAKE_RETRY_NO_HOST_MS : WAKE_RETRY_MS;
    }
    if (cancelled()) return;
    onWait(wait);
    await sleep(delay);
    if (cancelled()) return;
  }
}

// wakeErrorKey — the sentence shown when the box can't be woken (locale key): out of points says clearly whom to ask, everything else is "Can't open", with the raw error written to the log.
export function wakeErrorKey(reason: unknown): string {
  return reason instanceof ApiError && reason.status === 402 ? 'reviewWakeNoCredits' : 'reviewOpenFailed';
}

export interface BoxAwake {
  // Waiting for the box to wake; null when awake (or not yet asked)
  wait: WakeWait | null;
  // Asked at least once and the part this page needs is awake (for a screen: the phone has reconnected, or control says there is no phone to bring back): before that, "phone missing" may only mean the reconnection hasn't started yet
  answered?: boolean;
  // The sentence to show when the box can't be woken (locale key); empty means all is well
  error: string;
  retry: () => void;
}

const pageVisible = () => typeof document === 'undefined' || document.visibilityState !== 'hidden';

// useBoxAwake — used by pages with a box open (box page, use it, screen view, takeover, handover link): checks in on open, wakes a frozen box and provides the wait state,
// and checks in every minute while awake. target is what the page opens (WakeTarget); once the part it needs is awake, it stops reporting a wait.
// frozen means the list just read the box as frozen: the person hadn't touched anything for a long time, check-ins stopped and the box froze; one touch wakes it again.
// After waking, onAwake is called (reread the box, so status and screen update). token is a member's token or a handover link's token (control accepts both on /wake).
// archived means the list just read the box as archived (frozen must be true too): the wait screen says from the start that it is restoring from a cold snapshot.
export function useBoxAwake(boxId: string, token: string, target: WakeTarget, frozen: boolean, onAwake?: () => void | Promise<void>, archived = false): BoxAwake {
  const [wait, setWait] = useState<WakeWait | null>(null);
  const [error, setError] = useState('');
  const [attempt, setAttempt] = useState(0);
  const [answered, setAnswered] = useState(false);
  const [here, setHere] = useState(pageVisible);
  const lastTouch = useRef(Date.now());
  const awake = useRef(onAwake);
  awake.current = onAwake;
  // Waiting and wake failures belong to one box: when the box changes or the caller stops (empty boxId, e.g. the handover link has ended), the previous state isn't carried over
  useEffect(() => { setWait(null); setError(''); }, [boxId]);
  // Whether the person is present: the page is visible and they touched it (tap, type, scroll) within PRESENCE_IDLE_MS. Switching back to this page counts as a touch.
  useEffect(() => {
    const touched = () => {
      lastTouch.current = Date.now();
      setHere(pageVisible());
    };
    const events = ['pointerdown', 'keydown', 'touchstart', 'wheel'] as const;
    for (const name of events) window.addEventListener(name, touched, { capture: true, passive: true });
    document.addEventListener('visibilitychange', touched);
    const idle = window.setInterval(() => setHere(pageVisible() && Date.now() - lastTouch.current < PRESENCE_IDLE_MS), PRESENCE_MS);
    return () => {
      for (const name of events) window.removeEventListener(name, touched, { capture: true });
      document.removeEventListener('visibilitychange', touched);
      window.clearInterval(idle);
    };
  }, []);
  useEffect(() => {
    if (!here || !boxId || !token || error) return;
    let cancelled = false;
    let timer = 0;
    const run = async () => {
      let waited = false;
      // The list already says it is frozen: start counting the wait right away, without waiting for the first response
      if (frozen) setWait((value) => value || { since: Date.now(), phase: 'box', phone: '', host: '', doing: archived ? 'restoring' : undefined });
      try {
        // Count from the moment the screen started waiting: don't restart from 0 when the wake's first response arrives (the person would see 4 seconds jump back to 3)
        await wakeUntilAwake(token, boxId, target, (value) => { waited = true; setWait((prev) => ({ ...value, since: prev?.since || value.since })); }, () => cancelled);
      } catch (reason) {
        if (cancelled) return;
        setWait(null);
        if (!(reason instanceof ApiError && reason.status === 402)) reportError(`[box-wake] box=${boxId}: ${reason instanceof Error ? `${reason.name} ${reason.message}` : reason}`);
        setError(wakeErrorKey(reason));
        return;
      }
      if (cancelled) return;
      setWait(null);
      setAnswered(true);
      if (waited || frozen) void awake.current?.();
      timer = window.setTimeout(() => void run(), PRESENCE_MS);
    };
    void run();
    return () => {
      cancelled = true;
      window.clearTimeout(timer);
    };
  }, [here, boxId, token, target, error, attempt, frozen, archived]);
  return { wait, error, answered, retry: () => { setError(''); setAttempt((value) => value + 1); } };
}
