import type { BoxSummary } from '../api/types';
import { wakeRetryable } from './boxWake';

// reviewOpen.ts: opening a box from a handover link. When it cannot connect, times out or gets a gateway error, the
// screen keeps showing "Opening" and retries by itself; it only ends when the server says the link cannot be used
// (a 4xx other than 408 timeout or 429 too many requests). Requests are often cut while a box moves hosts or comes back
// from the archive; that is not a broken link, and showing "ended or invalid" would only make people leave.

export const OPEN_RETRY_MS = [2_000, 3_000, 5_000];

const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

// openReviewBox: retries until it reads the box, passing the time it started waiting to onWait on each failure. If the
// link cannot be used the original error is thrown; returns null once cancelled() is true.
export async function openReviewBox(load: () => Promise<BoxSummary>, onWait: (since: number) => void, cancelled: () => boolean): Promise<BoxSummary | null> {
  let since = 0;
  for (let attempt = 0; ; attempt++) {
    try {
      const box = await load();
      return cancelled() ? null : box;
    } catch (reason) {
      if (!wakeRetryable(reason)) throw reason;
    }
    if (cancelled()) return null;
    since ||= Date.now();
    onWait(since);
    await sleep(OPEN_RETRY_MS[Math.min(attempt, OPEN_RETRY_MS.length - 1)]);
    if (cancelled()) return null;
  }
}

// nextReviewUrl: when the same box has handed over a newer version since the one in the link, the sign-in-free URL of
// the new one, so the page moves to it; otherwise an empty string
export function nextReviewUrl(box: BoxSummary | null | undefined, reviewId: string): string {
  const review = box?.review;
  return review && review.id !== reviewId && review.shareUrl ? review.shareUrl : '';
}

