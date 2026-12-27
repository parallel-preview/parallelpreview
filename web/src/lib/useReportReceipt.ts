import { useEffect, useState } from 'react';
import { apiRequest, isLoggedIn } from '../host/api';
import { endpoints } from '../config/api';
import type { ReportReceipt } from './reports';

export interface ReportReceiptStatus {
  reportId: string;
  reportedAt: string;
  deliveredAt: string | null;
  dispatchState: 'queued' | 'leased' | 'host_accepted' | 'read' | 'tool_delivered';
  // The AI is a remote client (ChatGPT...) with a feedback card in its conversation: the card posts the
  // feedback back there while that conversation is open.
  conversation?: ReportConversation;
}
export interface ReportConversation {
  client: string;
  // The card was open in that conversation within the last minute.
  cardOpen: boolean;
  // When the card posted this feedback into the conversation.
  sentAt?: string | null;
}
// ReportTarget: where a report goes: a box (handover, box tab) or a design (dsg_; draft reports, including from the box page's draft tab).
// Both sides use the same format for reports and receipts; only the URL differs.
export interface ReportTarget { kind: 'box' | 'design'; id: string }
export function reportsUrl(target: ReportTarget): string {
  return `${target.kind === 'design' ? endpoints.design(target.id) : endpoints.box(target.id)}/reports`;
}

const accessKey = (target: ReportTarget, reportId: string) => `psbx-report-receipt:${target.id}:${reportId}`;
const retentionMs = 7 * 24 * 60 * 60 * 1000;
// This credential only reads one receipt. It never becomes a member session or
// a guest review credential, and a saved status is never treated as an AI ACK.
export function retainReportReceiptAccess(target: ReportTarget, reportId: string, receiptToken?: string): void {
  if (!receiptToken) return;
  try { localStorage.setItem(accessKey(target, reportId), JSON.stringify({ token: receiptToken, expiresAt: Date.now() + retentionMs })); }
  catch { /* The open composer still holds the server-issued receipt token. */ }
}
function retainedAccess(target: ReportTarget, reportId: string): string | undefined {
  try {
    const key = accessKey(target, reportId), raw = localStorage.getItem(key);
    if (!raw) return;
    const value = JSON.parse(raw) as { token?: unknown; expiresAt?: unknown };
    if (typeof value.token === 'string' && value.token.startsWith('rr1.') && typeof value.expiresAt === 'number' && value.expiresAt > Date.now()) return value.token;
    localStorage.removeItem(key);
  } catch { /* Receipt storage is optional. */ }
}

class ReceiptLookupError extends Error {
  constructor(readonly status: number) { super('Receipt status could not be read'); }
}
export function parseReportReceiptStatus(value: unknown, reportId: string): ReportReceiptStatus {
  const result = value as Partial<ReportReceiptStatus> | null;
  const states = ['queued', 'leased', 'host_accepted', 'read', 'tool_delivered'];
  if (!result || result.reportId !== reportId || typeof result.reportedAt !== 'string' || !Number.isFinite(Date.parse(result.reportedAt))
    || !states.includes(result.dispatchState || '') || (result.deliveredAt !== null && (typeof result.deliveredAt !== 'string' || !Number.isFinite(Date.parse(result.deliveredAt))))
    || (result.dispatchState === 'read' && !result.deliveredAt)
    || (result.conversation !== undefined && (typeof result.conversation?.client !== 'string' || typeof result.conversation.cardOpen !== 'boolean'
      || (result.conversation.sentAt != null && (typeof result.conversation.sentAt !== 'string' || !Number.isFinite(Date.parse(result.conversation.sentAt))))))) throw new Error('Receipt response did not match this report');
  return result as ReportReceiptStatus;
}

export async function readReportReceiptStatus(target: ReportTarget, reportId: string, receiptToken?: string, signal?: AbortSignal): Promise<ReportReceiptStatus | undefined> {
  const token = receiptToken || retainedAccess(target, reportId);
  // A logged-in owner can reopen a historical receipt. An anonymous guest must
  // have this receipt's rr1 token; rv1 and general guest APIs are never used.
  if (!token && !isLoggedIn()) return;
  const response = await apiRequest<unknown>({
    url: `${reportsUrl(target)}/${encodeURIComponent(reportId)}/receipt`, method: 'GET', signal,
    ...(token ? { anonymous: true, headers: { Authorization: `Bearer ${token}` } } : {}),
  });
  if (!response.ok) {
    if ([401, 403, 404].includes(response.status)) {
      try { localStorage.removeItem(accessKey(target, reportId)); } catch { /* storage unavailable */ }
    }
    throw new ReceiptLookupError(response.status);
  }
  const value = typeof response.data === 'string' ? JSON.parse(response.data) : response.data;
  return parseReportReceiptStatus(value, reportId);
}

export function useReportReceipt(receipt: ReportReceipt, target: ReportTarget) {
  const { kind, id } = target, scope = `${kind}:${id}`;
  const [live, setLive] = useState<{ scope: string; reportId: string; status?: ReportReceiptStatus; unavailable: boolean }>({ scope, reportId: receipt.id, unavailable: false });
  useEffect(() => {
    let stopped = false, terminal = false, inFlight = false, failures = 0;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const controller = new AbortController();
    setLive({ scope, reportId: receipt.id, unavailable: false });
    const poll = async () => {
      if (stopped || terminal || inFlight) return;
      if (timer) clearTimeout(timer);
      inFlight = true;
      try {
        const next = await readReportReceiptStatus({ kind, id }, receipt.id, receipt.receiptToken, controller.signal);
        if (stopped) return;
        failures = 0; setLive({ scope, reportId: receipt.id, status: next, unavailable: false });
        terminal = !next || next.dispatchState === 'read' || next.dispatchState === 'tool_delivered';
      } catch (error) {
        if (stopped || controller.signal.aborted) return;
        failures++; setLive((old) => ({ ...old, unavailable: true }));
        terminal = error instanceof ReceiptLookupError && [401, 403, 404].includes(error.status);
      } finally {
        inFlight = false;
        if (!stopped && !terminal) timer = setTimeout(() => void poll(), document.hidden ? 15_000 : Math.min(15_000, 2_000 * 2 ** Math.min(failures, 3)));
      }
    };
    const visible = () => { if (!document.hidden) void poll(); };
    document.addEventListener('visibilitychange', visible);
    void poll();
    return () => { stopped = true; controller.abort(); if (timer) clearTimeout(timer); document.removeEventListener('visibilitychange', visible); };
  }, [kind, id, scope, receipt.id, receipt.receiptToken]);
  // A new report must never briefly inherit the previous report's read badge.
  return live.scope === scope && live.reportId === receipt.id ? { status: live.status, unavailable: live.unavailable } : { status: undefined, unavailable: false };
}
