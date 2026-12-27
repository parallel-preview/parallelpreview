import { sentSpeech } from './reviewTalk';
import { request } from '../api/client';
import type { RewardKind } from '../api/types';
import { finishSentReportDraft, readReportDraft } from '../shell';
import { reportError } from './clientLog';
import { reportsUrl, retainReportReceiptAccess, type ReportTarget } from './useReportReceipt';
import { isReviewAccessToken } from './reviewAccess';
import { deviceAccountToken, guestFrom, sendsAsGuest } from './reportSender';

// Sends this device's review draft (the shell SDK's recorded report) to the reports of a box or a design (target).
// reviewId is the round this report is about: the handover id, or the dsn_ id of a design version (a design's
// "human" rounds are grouped under each version by it).
export interface ReportReceipt { id: string; at: string; deliveredAt?: string | null; boxId?: string; designId?: string; receiptToken?: string; reviewId?: string; text: string; noteCount: number; recordingCount: number; tester?: TesterReceipt;
  // The points the review twin picked that the person ticked: belongs to the AI round of that version
  twin?: boolean }
// Sent through a link shared out for testing: the report goes to the sender, and the reply is the tester's own record
// and claim code (for signing in later to collect credits or leave a cash account) and the reward
export interface TesterReceipt { id: string; claim: string; rewardKind: RewardKind; rewardAmount: number }
export class ReportTooLargeError extends Error { constructor() { super('Report exceeds upload limit'); this.name = 'ReportTooLargeError'; } }
// A recording or screenshot in the draft can no longer be read on this device (iOS may clear the files): say so up
// front, so the upload failure does not look like a network problem.
export class ReportMediaUnreadableError extends Error { constructor() { super('A recording or screenshot in the draft can no longer be read'); this.name = 'ReportMediaUnreadableError'; } }

export async function sendReport(token: string, target: ReportTarget, key: string, reviewId?: string, text?: string): Promise<ReportReceipt> {
  // A failed textarea autosave must not stop an upload of the already saved media.
  const draft = { ...await readReportDraft(key), ...(text === undefined ? {} : { text }) };
  const blobs = [...draft.notes.flatMap((note) => [note.image, note.audio]), ...draft.recordings.flatMap((recording) => [recording.video, recording.audio, recording.replay])].filter((blob): blob is Blob => !!blob);
  if (blobs.some((blob) => blob.size > 112 * 1024 * 1024) || blobs.reduce((sum, blob) => sum + blob.size, 0) > 124 * 1024 * 1024) throw new ReportTooLargeError();
  for (const blob of blobs) {
    try {
      await blob.slice(0, 1).arrayBuffer();
      if (blob.size > 1) await blob.slice(blob.size - 1).arrayBuffer();
    } catch { throw new ReportMediaUnreadableError(); }
  }
  const form = new FormData();
  let fileIndex = 0;
  const file = (blob: Blob | undefined) => {
    if (!blob) return undefined;
    const name = `file_${fileIndex++}`; form.append(name, blob, name); return name;
  };
  // The live handoff is the destination when a saved draft spans several rounds.
  // Never erase the routing ID: an unbound report cannot wake its original AI.
  const targetReviewId = reviewId || draft.reviewId;
  // device: the device sending the report (where the reviewer actually looked); ParallelPreview uses it to choose the
  // browser engine for later handovers
  // from: signed-out people send this device's guest id and the name they left (lib/reportSender.ts); control
  // identifies signed-in accounts itself
  form.append('report', JSON.stringify({ ...draft, reviewId: targetReviewId, device: { userAgent: navigator.userAgent },
    ...(sendsAsGuest(token) ? { from: guestFrom() } : {}),
    notes: draft.notes.map((note) => ({ ...note, image: file(note.image), audio: file(note.audio) })),
    recordings: draft.recordings.map((recording) => ({ ...recording, ...sentSpeech(recording), video: file(recording.video), audio: file(recording.audio), replay: file(recording.replay) })),
  }));
  // Came in through a handover link while this device is signed in: send that too, and if control verifies it the
  // report is recorded under that account
  const account = isReviewAccessToken(token) ? deviceAccountToken() : '';
  if (account) form.append('account', account);
  // A design report can be sent by anyone with the link: when signed out (empty token) it is sent without identity
  const result = await request<{ ok: boolean; reportId: string; reviewId?: string; receiptToken?: string; testerId?: string; claim?: string; rewardKind?: RewardKind; rewardAmount?: number }>(reportsUrl(target), { method: 'POST', token, form, open: target.kind === 'design' });
  if (!result?.ok || result.reportId !== draft.id) throw new Error('Report acceptance was not confirmed');
  const sentReviewId = result.reviewId || targetReviewId;
  const receipt: ReportReceipt = { id: draft.id, ...(target.kind === 'design' ? { designId: target.id } : { boxId: target.id }), receiptToken: result.receiptToken, ...(sentReviewId ? { reviewId: sentReviewId } : {}), at: new Date().toISOString(), deliveredAt: null, text: draft.text || draft.notes.map((note) => note.text).filter(Boolean).join('\n'), noteCount: draft.notes.length, recordingCount: draft.recordings.length,
    ...(result.testerId && result.claim ? { tester: { id: result.testerId, claim: result.claim, rewardKind: result.rewardKind || 'none', rewardAmount: result.rewardAmount || 0 } } : {}) };
  retainReportReceiptAccess(target, draft.id, result.receiptToken);
  // Local cleanup or a subsequent page refresh must never turn an accepted upload into a failure.
  await finishSentReportDraft(key, draft.id, reportError);
  return receipt;
}
