import type { BoxMessage, BoxRunning } from '../api/types';
import type { TimelineItem } from './useBoxTimeline';
import type { ReportReceipt } from './reports';
import type { ReportTarget } from './useReportReceipt';

export interface ReviewRound {
  id: string;
  kind: 'ai' | 'human';
  number: number;
  items: TimelineItem[];
  receipts: ReportReceipt[];
  working: boolean;
  // What the person's turn is in a human round: write is the round where a report can be written, passed is a round
  // the person closed with "Reviewed, passed" (no reports taken)
  turn?: 'write' | 'passed';
}

// A report on a draft version (reviewId is that version's id, starting with dsn_) belongs to the design and is not a
// review round of the sandbox.
const isDesignReport = (message: BoxMessage) => !!message.report?.reviewId?.startsWith('dsn_');

// reportReceipts: the reports the person sent, from the messages as read, turned into receipts for the "human" rounds.
// Box messages keep only reports on the box (older design reports still hang under the box); design messages
// (GET /v1/designs/<dsg_…>/messages) are all reports on one of its versions.
export function reportReceipts(messages: BoxMessage[], kind: ReportTarget['kind'] = 'box'): ReportReceipt[] {
  return messages.filter((message) => message.report?.id && (kind === 'design' || !isDesignReport(message))).map((message) => ({
    id: message.report!.id, at: message.at, deliveredAt: message.deliveredAt,
    ...(message.report!.reviewId ? { reviewId: message.report!.reviewId } : {}),
    text: message.report!.text || (message.report!.notes || []).map((note) => note.text).filter(Boolean).join('\n'),
    noteCount: message.report!.notes?.length || 0, recordingCount: message.report!.recordings?.length || 0,
  }));
}

// withSentReceipt: a report just sent appears in the messages only after the next reload, so add it now so the person
// sees right after sending which round it is in and whether it was delivered.
export function withSentReceipt(receipts: ReportReceipt[], sent: ReportReceipt | null): ReportReceipt[] {
  return sent && !receipts.some((receipt) => receipt.id === sent.id) ? [sent, ...receipts] : receipts;
}

const time = (value: string) => Date.parse(value);
const aiItem = (item: TimelineItem) => item.kind === 'msg' ? item.sender === 'agent'
  : item.actor !== 'human' && !['return', 'stop'].includes(item.eventKind || '');

// Build chronological turns from accepted reports and observed AI work, then present newest first.
// Receipt alone is not evidence that a new AI turn has begun. Long-running background servers
// and the agent's ten-minute "working" badge are deliberately not used as a work signal.
export function reviewRounds(items: TimelineItem[], receipts: ReportReceipt[], running: BoxRunning | null,
  observedStarts: string[] = [], turn?: ReviewRound['turn']): ReviewRound[] {
  const make = (id: string, kind: ReviewRound['kind'], number: number): ReviewRound => ({ id, kind, number, items: [], receipts: [], working: false });
  const rounds = [make('ai-first', 'ai', 1)];
  const foreground = running?.foreground?.filter((work) => work.running) || [];
  const activeStarts = new Set(foreground.map((work) => work.startedAt));
  type Entry = { at: number; item?: TimelineItem; receipt?: ReportReceipt; work?: string };
  const entries: Entry[] = [
    ...items.filter(aiItem).map((item) => ({ at: time(item.at), item })),
    ...receipts.map((receipt) => ({ at: time(receipt.at), receipt })),
    ...[...new Set([...observedStarts, ...activeStarts])].map((work) => ({ at: time(work), work })),
  ];
  entries.sort((a, b) => a.at - b.at || Number(!!a.receipt) - Number(!!b.receipt));
  for (const entry of entries) {
    let last = rounds[rounds.length - 1];
    if (entry.receipt) {
      if (last.kind === 'ai') { last = make(`human-${entry.receipt.id}`, 'human', last.number); rounds.push(last); }
      last.receipts.push(entry.receipt);
      continue;
    }
    if (last.kind === 'human') {
      const delivered = last.receipts.flatMap((receipt) => receipt.deliveredAt ? [time(receipt.deliveredAt)] : []);
      // An exec that began before feedback arrived belongs to the previous AI round.
      // Running-process timestamps have whole-second precision; receipt timestamps include microseconds.
      const started = entry.work ? entry.at + 999 : entry.at - (entry.item?.kind === 'event' ? entry.item.ms || 0 : 0);
      if (delivered.some((at) => at <= started)) {
        last = make(`ai-after-${last.receipts[0].id}`, 'ai', last.number + 1); rounds.push(last);
      } else last = rounds[rounds.length - 2];
    }
    if (entry.item) last.items.push(entry.item);
    if (entry.work && activeStarts.has(entry.work)) last.working = true;
  }
  if (turn) {
    let last = rounds[rounds.length - 1];
    if (last.kind === 'ai') { last = make(`draft-after-${last.id}`, 'human', last.number); rounds.push(last); }
    last.turn = turn;
  }
  return rounds.reverse();
}
