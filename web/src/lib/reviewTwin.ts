import { useCallback, useEffect, useRef, useState } from 'react';
import { updateReportDraft } from '../shell';
import { useTranslation } from '../i18n/react';
import { ApiError, api } from '../api/client';
import type { ReviewTwin, TwinFinding } from '../api/types';
import { reportError } from './clientLog';
import { reportSendFailure } from './reportSendError';
import { retainReportReceiptAccess } from './useReportReceipt';
import type { ReportReceipt } from './reports';

// reviewTwin.ts: the points the review twin picked on a version. On every handover it uses the version at the same time
// as the person. Its points sit in that version's AI round (TwinPicks); the person ticks the ones to change, and those go
// to the AI as a report of the twin's own. The person's report holds only what the person wrote, circled and recorded.

const POLL_MS = 5_000;

export interface TwinPoints {
  status: ReviewTwin['status'];
  findings: TwinFinding[];
  // Still to be decided: the person can tick and send. False once a version's points were sent, or the version takes no feedback
  open: boolean;
  ticked: string[];
  toggle: (id: string) => void;
  send: () => Promise<void>;
  sending: boolean;
  error: string;
  // The report the ticked points went in, until the messages bring it back
  receipt: ReportReceipt | null;
  // The points are in front of the person
  see: () => void;
}

interface Answer { reviewId: string; status: ReviewTwin['status']; findings: TwinFinding[] }

// useReviewTwin: one version's twin. While it is still using the version, ask every 5 seconds. With enabled false
// (testers from a link sent out for testing, no handover) it does not ask. sendable is whether that version takes feedback.
export function useReviewTwin({ token, boxId, reviewId = '', enabled, sendable = false, guest = false, onSent }: {
  token: string; boxId: string; reviewId?: string; enabled: boolean; sendable?: boolean; guest?: boolean; onSent?: () => void;
}): TwinPoints {
  const { t } = useTranslation();
  const [answer, setAnswer] = useState<Answer | null>(null);
  const [ticks, setTicks] = useState<{ reviewId: string; ids: string[] }>({ reviewId: '', ids: [] });
  const [sending, setSending] = useState(false);
  const [error, setError] = useState('');
  const [receipt, setReceipt] = useState<ReportReceipt | null>(null);
  const [asked, ask] = useState(0);
  const seen = useRef('');
  useEffect(() => {
    if (!enabled || !reviewId) return;
    let cancelled = false;
    let timer = 0;
    const check = async () => {
      let wait = POLL_MS;
      try {
        const twin = await api.reviewTwin(token, boxId, reviewId);
        if (cancelled) return;
        setAnswer({ reviewId, status: twin.status, findings: twin.findings });
        if (twin.status !== 'testing') return;
      } catch { wait = POLL_MS * 2; }
      if (!cancelled) timer = window.setTimeout(() => void check(), wait);
    };
    void check();
    return () => { cancelled = true; window.clearTimeout(timer); };
  }, [token, boxId, reviewId, enabled, asked]);

  // Another version's answer never stands in for this one
  const current = enabled && answer?.reviewId === reviewId ? answer : null;
  const findings = current?.findings || [];
  const sent = receipt?.reviewId === reviewId ? receipt : null;
  const open = sendable && findings.length > 0 && !sent && !findings.some((finding) => finding.outcome);
  const ticked = ticks.reviewId === reviewId ? ticks.ids : [];
  const toggle = (id: string) => setTicks({ reviewId, ids: ticked.includes(id) ? ticked.filter((item) => item !== id) : [...ticked, id] });
  const see = useCallback(() => {
    if (seen.current === reviewId) return;
    seen.current = reviewId;
    api.seeTwin(token, boxId, reviewId).catch(() => { seen.current = ''; });
  }, [token, boxId, reviewId]);
  const send = async () => {
    if (sending || !open || !ticked.length) return;
    setSending(true); setError('');
    try {
      const result = await api.sendTwin(token, boxId, reviewId, ticked);
      retainReportReceiptAccess({ kind: 'box', id: boxId }, result.reportId, result.receiptToken);
      setAnswer({ reviewId, status: 'ready', findings: findings.map((finding) => ({ ...finding, outcome: ticked.includes(finding.id) ? 'sent' : 'removed' })) });
      setReceipt({ id: result.reportId, boxId, reviewId, receiptToken: result.receiptToken, at: new Date().toISOString(), deliveredAt: null, text: '', noteCount: ticked.length, recordingCount: 0, twin: true });
      onSent?.();
    } catch (err) {
      const failure = reportSendFailure(err, guest);
      setError(t(failure.key, failure.values));
      reportError(`[twin-send] ${failure.key} ${err instanceof Error ? err.name : 'unknown'}${err instanceof ApiError ? ` status=${err.status} code=${err.code}` : ''}`);
      // Someone else may have sent them meanwhile
      ask((value) => value + 1);
    } finally { setSending(false); }
  };
  return { status: current?.status || 'none', findings, open, ticked, toggle, send, sending, error, receipt: sent, see };
}

// Reports being written on this device in the earlier format hold the twin's points among the person's own (ids starting
// "twin-"), and this key marks which drafts do. takeTwinOutOfDraft takes them out of such a draft, once: the points are in the AI round.
const mixedKey = (draftKey: string) => `psbx-twin-imported:${draftKey}`;

export async function takeTwinOutOfDraft(draftKey: string): Promise<void> {
  try { if (localStorage.getItem(mixedKey(draftKey)) === null) return; } catch { return; }
  await updateReportDraft(draftKey, (draft) => ({ ...draft, notes: draft.notes.filter((note) => !note.id.startsWith('twin-')) }));
  localStorage.removeItem(mixedKey(draftKey));
}
