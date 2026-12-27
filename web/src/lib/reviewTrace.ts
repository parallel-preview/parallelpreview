import { useEffect } from 'react';
import type { BoxSummary } from '../api/types';
import { reportError } from './clientLog';
import { pluginJustUnloaded, reviewActivity, setReviewActivity, type ReviewActivity } from './pageSession';

// Every time "use it" closes other than by "Finish recording" or "Discard", a [review-stop] line is written to the log:
//   why=leave          the person left "use it" (back, navigation)
//   why=plugin-unload  the ParallelPreview plugin was unloaded (the app swapping in a newly published version,
//                      disabled), taking the whole page down with it
//   why=remount        the URL is still "use it" but the view was torn down and remounted (a parent re-rendered, the
//                      app replaced the view)
//   why=deps:<names>   a condition changed while "use it" was open (product URL, review, consent, retry…), so it
//                      closed and reopened a segment; the new segment counts from 0:00
//   why=background     went to the background; this segment is saved first (a new segment starts on return)
// The line includes how long this segment recorded, the route at the time, and foreground or background, so a
// recording that restarts from 0:00 can be explained.
// While "use it" is open, whether it is recording is also given to pageSession for this page's live record: if the
// WebView is killed or the app closed, the next launch can see what was being recorded.

export type ReviewKind = ReviewActivity['kind'];

/** Compares the conditions recorded when "use it" started with those at close, returning the names that changed. */
export function changedDeps(before: Record<string, unknown>, after: Record<string, unknown>): string[] {
  return [...new Set([...Object.keys(before), ...Object.keys(after)])].filter((key) => !Object.is(before[key], after[key]));
}

/** Why "use it" closed other than by finish or discard. mounted: the view is still there (only conditions changed). */
export function stopReason(mounted: boolean, before: Record<string, unknown>, after: Record<string, unknown>, path: string, unloaded = pluginJustUnloaded()): string {
  if (unloaded) return 'plugin-unload';
  if (!mounted) return /\/use\/?$/.test(path) ? 'remount' : 'leave';
  const changed = changedDeps(before, after);
  return `deps:${changed.length ? changed.join(',') : '?'}`;
}

export function reviewStopLine(boxId: string, reviewId: string | undefined, kind: ReviewKind, why: string, recordingSeconds: number | undefined, path: string, visibility: string): string {
  const recording = recordingSeconds === undefined ? '-' : `${Math.round(recordingSeconds)}s`;
  return `[review-stop] box=${boxId} review=${reviewId || '-'} kind=${kind} why=${why} recording=${recording} route=${path} vis=${visibility}`;
}

export function logReviewStop(box: BoxSummary, kind: ReviewKind, why: string, recordingSeconds: number | undefined): void {
  const path = typeof location === 'undefined' ? '-' : location.pathname;
  const visibility = typeof document === 'undefined' ? '-' : document.visibilityState;
  reportError(reviewStopLine(box.id, box.review?.id, kind, why, recordingSeconds, path, visibility));
}

export function currentPath(): string {
  return typeof location === 'undefined' ? '-' : location.pathname;
}

/** Records the time "use it" is open in this page's live record; recording: whether it is recording now. */
export function useReviewTrace(box: BoxSummary, kind: ReviewKind, recording: boolean): void {
  const reviewId = box.review?.id;
  useEffect(() => {
    const activity: ReviewActivity = { box: box.id, review: reviewId, kind, since: Date.now(), recordingSince: null };
    setReviewActivity(activity);
    return () => { if (reviewActivity()?.box === box.id) setReviewActivity(null); };
  }, [box.id, reviewId, kind]);
  useEffect(() => {
    const activity = reviewActivity();
    if (!activity || activity.box !== box.id) return;
    setReviewActivity({ ...activity, recordingSince: recording ? Date.now() : null });
  }, [recording, box.id]);
}
