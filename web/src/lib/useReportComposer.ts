import { useEffect, useRef, useState } from 'react';
import { useTranslation } from '../i18n/react';
import { editReportNote, updateReportDraft, useReportDraft } from '../shell';
import { ApiError } from '../api/client';
import { attachmentSource } from '../host/review';
import { reportError } from './clientLog';
import { attachReportImages, reportNoteLimit } from './reportImages';
import { sendReport, type ReportReceipt } from './reports';
import { reportSendFailure } from './reportSendError';
import type { ReportTarget } from './useReportReceipt';
import type { ReportSendState } from '../components/boxes/ReportDrafts';
import { reviewSettled } from './reviewSettled';
import { takeTwinOutOfDraft } from './reviewTwin';

// useReportComposer: state and actions for the "your report" section. The box tab (sent to the box) and the draft tab (sent to the design) share this one:
// typed text saved to this device's draft after half a second idle, editing circle notes, attaching images, delete, discard, send (sending, draft kept for retry
// on failure, receipt once delivered). The UI is ReviewThread.
//   reviewId  which round a newly written report is for: for a box, the version waiting for review; for a design, its latest version.
//   send      a box sends to the version now waiting for review (a new handover starts a new round and the draft moves with it); a design sends to the version the draft recorded
//             (recorded when the first circle is added, so a newer AI version doesn't get the wrong one), or reviewId if none is recorded yet.
export function useReportComposer({ token, target, draftKey, reviewId, guest = false, onSent }: {
  token: string; target: ReportTarget; draftKey: string; reviewId?: string; guest?: boolean; onSent?: (receipt: ReportReceipt) => void;
}) {
  const { t } = useTranslation();
  const draft = useReportDraft(draftKey);
  const [text, setText] = useState('');
  useEffect(() => { setText(draft?.text || ''); }, [draft?.id]);
  useEffect(() => { takeTwinOutOfDraft(draftKey).catch((err) => reportError(`[twin-draft] ${err instanceof Error ? `${err.name} ${err.message}` : err}`)); }, [draftKey]);
  const [busy, setBusy] = useState(false);
  const [sendState, setSendState] = useState<ReportSendState>('idle');
  const [sendError, setSendError] = useState(''), [draftError, setDraftError] = useState('');
  const [receiptOpen, setReceiptOpen] = useState(false);
  const [receipt, setReceipt] = useState<ReportReceipt | null>(null);
  const sending = useRef(false), skipDraftSave = useRef(false);
  const hasReports = !!(draft?.notes.length || draft?.recordings.length || text.trim());
  // Draft save failures show under the report box and clear on the next successful save: typing saves often, so one occasional failure shouldn't stay up
  const saveFailed = () => setDraftError(t('reportDraftSaveFailed'));
  const act = async (fn: () => Promise<void>) => {
    if (busy) return; setBusy(true);
    try { await fn(); } catch { saveFailed(); }
    finally { setBusy(false); }
  };
  const saveText = (value: string) => updateReportDraft(draftKey, (current) => current.text === value ? current : ({ ...current, reviewId: current.reviewId || reviewId, text: value }))
    .then(() => setDraftError(''), saveFailed);
  // Attaching images: unreadable, over the limit, or failing to save to the draft all show under the report box
  const attachImages = (files: File[]) => void act(() => attachReportImages(draftKey, files, attachmentSource(t('reportAttachedImage')), reviewId)
    .then(({ skipped, unreadable }) => setDraftError(unreadable ? t('reportAttachUnreadable', { count: unreadable }) : skipped ? t('reportAttachLimit', { count: reportNoteLimit }) : ''), saveFailed));
  const send = async (value = text) => {
    if (sending.current || busy) return;
    sending.current = true; setBusy(true); setSendError(''); setSendState('sending'); setReceiptOpen(true); setReceipt(null);
    try {
      // Upload the existing recording directly. Re-saving its blobs here can fail on iOS before any request is made.
      const sent = await sendReport(token, target, draftKey, target.kind === 'design' ? draft?.reviewId || reviewId : reviewId, value);
      setReceipt(sent); setText(''); setDraftError(''); setSendState('sent');
      // Acceptance is final; a failed refresh after it does not mean the report failed to upload.
      onSent?.(sent);
      reviewSettled();
    } catch (err) {
      const failure = reportSendFailure(err, guest);
      setSendError(t(failure.key, failure.values)); setSendState('failed');
      reportError(`[${target.kind === 'design' ? 'design-report-send' : 'report-send'}] ${failure.key} ${err instanceof Error ? err.name : 'unknown'}${err instanceof ApiError ? ` status=${err.status} code=${err.code}` : ''}`);
    } finally { sending.current = false; setBusy(false); }
  };
  const deleteNote = (id: string) => void act(() => updateReportDraft(draftKey, (value) => ({ ...value, notes: value.notes.filter((note) => note.id !== id) })));
  const editNote = (id: string, value: string) => void updateReportDraft(draftKey, (current) => editReportNote(current, id, value)).then(() => setDraftError(''), saveFailed);
  const deleteRecording = (id: string) => void act(() => updateReportDraft(draftKey, (value) => ({ ...value, recordings: value.recordings.filter((recording) => recording.id !== id) })));
  const discard = (confirmText: string) => {
    if (!window.confirm(confirmText)) return;
    void act(async () => { await updateReportDraft(draftKey, (value) => ({ ...value, text: '', notes: [], recordings: [] })); setText(''); });
  };
  return {
    draft, text, setText, busy, hasReports, sendState, sendError, draftError, receipt, receiptOpen, setReceiptOpen, sending, skipDraftSave,
    saveText, attachImages, send, deleteNote, editNote, deleteRecording, discard,
  };
}

export type ReportComposer = ReturnType<typeof useReportComposer>;
