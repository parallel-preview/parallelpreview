import type { BoxMessage, BoxRunning } from '../api/types';
import type { TimelineItem } from './useBoxTimeline';
import type { ReportReceipt } from './reports';
import type { ReportTarget } from './useReportReceipt';

export interface ReviewRound {
  id: string;
  kind: 'ai' | 'human';
  number: number;
  items: TimelineItem[];
  // Human rounds: the reports people sent. AI rounds: the report with the review twin's points on that round's version
  receipts: ReportReceipt[];
  working: boolean;
  // AI rounds: the version handed over in it
  reviewId?: string;
  // The number on the tab: points waiting in this round for the person to decide
  badge?: number;
  // What the person's turn is in a human round: write is the round where a report can be written, passed is a round
  // the person closed with "Reviewed, passed" (no reports taken)
  turn?: 'write' | 'passed';
}

// A report on a draft version (reviewId is that version's id, starting with dsn_) belongs to the design and is not a
// review round of the sandbox.
const isDesignReport = (message: BoxMessage) => !!message.report?.reviewId?.startsWith('dsn_');

// reportReceipts: the reports sent, from the messages as read, turned into receipts: people's for the "human" rounds, the
// review twin's for the AI round of its version.
// Box messages keep only reports on the box (older design reports still hang under the box); design messages
// (GET /v1/designs/<dsg_…>/messages) are all reports on one of its versions.
export function reportReceipts(messages: BoxMessage[], kind: ReportTarget['kind'] = 'box'): ReportReceipt[] {
  return messages.filter((message) => message.report?.id && (kind === 'design' || !isDesignReport(message))).map((message) => ({
    id: message.report!.id, at: message.at, deliveredAt: message.deliveredAt,
    ...(message.report!.reviewId ? { reviewId: message.report!.reviewId } : {}),
    ...(message.report!.from?.kind === 'twin' ? { twin: true } : {}),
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
// The review twin's points never make a human turn: they belong to the AI turn that handed the version over, and work
// that begins after they are delivered is a new AI turn. reviewId is the version waiting for (or still taking) feedback.
export function reviewRounds(items: TimelineItem[], receipts: ReportReceipt[], running: BoxRunning | null,
  observedStarts: string[] = [], turn?: ReviewRound['turn'], reviewId?: string): ReviewRound[] {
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
  // The AI round that handed a version over: known from an earlier report on it, else the newest one, else (nothing was
  // recorded between two versions) a round of its own.
  const handedOver = (id: string): ReviewRound => {
    const known = rounds.find((round) => round.kind === 'ai' && round.reviewId === id);
    if (known) return known;
    let round = rounds[rounds.length - 1].kind === 'ai' ? rounds[rounds.length - 1] : rounds[rounds.length - 2];
    if (round.reviewId) { round = make(`ai-${id}`, 'ai', round.number + 1); rounds.push(round); }
    round.reviewId = id;
    return round;
  };
  const deliveredTo = (round: ReviewRound) => round.receipts.flatMap((receipt) => receipt.deliveredAt ? [time(receipt.deliveredAt)] : []);
  for (const entry of entries) {
    const version = entry.receipt?.reviewId ? handedOver(entry.receipt.reviewId) : undefined;
    if (entry.receipt?.twin) { version?.receipts.push(entry.receipt); continue; }
    let last = rounds[rounds.length - 1];
    if (entry.receipt) {
      if (last.kind === 'ai') { last = make(`human-${entry.receipt.id}`, 'human', last.number); rounds.push(last); }
      last.receipts.push(entry.receipt);
      continue;
    }
    const ai = last.kind === 'ai' ? last : rounds[rounds.length - 2];
    const reports = last.kind === 'ai' ? last.receipts : [...last.receipts, ...ai.receipts];
    if (reports.length) {
      const delivered = [...(last.kind === 'human' ? deliveredTo(last) : []), ...deliveredTo(ai)];
      // An exec that began before feedback arrived belongs to the previous AI round.
      // Running-process timestamps have whole-second precision; receipt timestamps include microseconds.
      const started = entry.work ? entry.at + 999 : entry.at - (entry.item?.kind === 'event' ? entry.item.ms || 0 : 0);
      if (delivered.some((at) => at <= started)) {
        last = make(`ai-after-${reports[0].id}`, 'ai', last.number + 1); rounds.push(last);
      } else last = ai;
    }
    if (entry.item) last.items.push(entry.item);
    if (entry.work && activeStarts.has(entry.work)) last.working = true;
  }
  if (reviewId) handedOver(reviewId);
  if (turn) {
    let last = rounds[rounds.length - 1];
    if (last.kind === 'ai') { last = make(`draft-after-${last.id}`, 'human', last.number); rounds.push(last); }
    last.turn = turn;
  }
  return rounds.reverse();
}
