import { useCallback, useEffect, useState } from 'react';
import { api, ApiError } from '../api/client';
import type { BoxSummary, ReviewWakeRound } from '../api/types';
import { reportError } from './clientLog';
import { liveState } from './boxStatus';

// reviewWake.ts: "Wake all boxes" for Ready for you. When many boxes are waiting for you, wake them all at once, open
// each to the point where it can be reviewed, and send a push when ready.
// On press, control records this account's waiting boxes (in every product tab) as one round: it wakes them one by
// one, checks inside each box that the handover page opens, and once all have a result sends the push "All boxes are
// ready" (control POST /v1/reviews/wake). Woken boxes stay awake while you review them one by one.
// This file handles the button: it appears only when frozen or archived boxes are waiting; it asks once before
// starting (restoring from the archive counts as usage); after starting it polls the round every few seconds and the
// button becomes progress "n/total" (computed by control; total counts only what you still need to review); pressing
// it while waking asks whether to stop (control POST /v1/reviews/wake/stop), and when done or stopped it returns to
// the button (shown only if there are still frozen boxes).
// The box list is reread every 5 seconds, so woken boxes switch to their awake look, and their product pages are
// opened in the background by handover preloading (lib/reviewWarm.ts).

export const REVIEW_WAKE_POLL_MS = 3000;

// sleepingBoxes: waiting boxes that are frozen or archived, which give the button something to wake.
export function sleepingBoxes(waiting: BoxSummary[]): BoxSummary[] {
  return waiting.filter((box) => liveState(box.status) === 'frozen');
}

// wakeAllCounts: the numbers in the confirmation: the boxes this round will wake (every waiting one in every product
// tab), and how many of them are archived, where restoring counts as one use.
export function wakeAllCounts(waiting: BoxSummary[]): { total: number; archived: number } {
  return { total: waiting.length, archived: waiting.filter((box) => box.status === 'archived').length };
}

export interface ReviewWake {
  // The account's latest round; null if never pressed
  round: ReviewWakeRound | null;
  // Pressed, and control has not yet returned the round
  starting: boolean;
  // Stop pressed, and control has not yet answered
  stopping: boolean;
  // This round is still in progress
  running: boolean;
  // Starting or stopping failed (network down, control error)
  failed: 'start' | 'stop' | null;
  start: () => void;
  stop: () => void;
}

// useReviewWake: on opening the app, picks up a round still in progress (pressed, then the app was closed and
// reopened); starts a round, stops this round, and polls every few seconds until it is done.
export function useReviewWake(token: string): ReviewWake {
  const [round, setRound] = useState<ReviewWakeRound | null>(null);
  const [starting, setStarting] = useState(false);
  const [stopping, setStopping] = useState(false);
  const [failed, setFailed] = useState<'start' | 'stop' | null>(null);
  const running = !!round && !round.doneAt;

  useEffect(() => {
    setRound(null);
    if (!token) return;
    let live = true;
    // An older control without this endpoint (404) counts as never pressed
    api.reviewWakeStatus(token).then((res) => { if (live) setRound(res.round); }).catch(() => {});
    return () => { live = false; };
  }, [token]);

  useEffect(() => {
    if (!token || !running) return;
    let live = true;
    const id = setInterval(() => {
      api.reviewWakeStatus(token).then((res) => { if (live) setRound(res.round); }).catch(() => {});
    }, REVIEW_WAKE_POLL_MS);
    return () => { live = false; clearInterval(id); };
  }, [token, running]);

  const start = useCallback(() => {
    if (!token || starting || running) return;
    setStarting(true);
    setFailed(null);
    api.startReviewWake(token).then((res) => setRound(res.round)).catch((reason) => {
      // 409: no boxes are waiting anymore (just reviewed elsewhere, or closed by the AI); the button goes away on the
      // next list refresh
      if (reason instanceof ApiError && reason.status === 409) return;
      setFailed('start');
      reportError(`[review-wake] start: ${reason instanceof ApiError ? reason.status : 'network'} ${(reason as Error)?.message || ''}`);
    }).finally(() => setStarting(false));
  }, [token, starting, running]);

  const stop = useCallback(() => {
    if (!token || stopping || !running) return;
    setStopping(true);
    setFailed(null);
    api.stopReviewWake(token).then((res) => setRound(res.round)).catch((reason) => {
      setFailed('stop');
      reportError(`[review-wake] stop: ${reason instanceof ApiError ? reason.status : 'network'} ${(reason as Error)?.message || ''}`);
    }).finally(() => setStopping(false));
  }, [token, stopping, running]);

  return { round, starting, stopping, running, failed, start, stop };
}
