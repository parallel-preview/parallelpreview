import { describe, expect, it } from 'vitest';
import { reportReceipts, reviewRounds, withSentReceipt } from '../../src/lib/reviewRounds';
import type { TimelineItem } from '../../src/lib/useBoxTimeline';
import type { ReportReceipt } from '../../src/lib/reports';
import type { BoxRunning } from '../../src/api/types';

const at = (seconds: number) => new Date(1750000000000 + seconds * 1000).toISOString();
const event = (seconds: number, actor?: string, ms = 0): TimelineItem => ({ kind: 'event', key: `e${seconds}`, at: at(seconds), actor, ms, eventKind: 'exec', text: `step ${seconds}`, command: '', raw: false, ok: true });
const receipt = (id: string, seconds: number, delivered?: number): ReportReceipt => ({ id, at: at(seconds), deliveredAt: delivered == null ? null : at(delivered), text: id, noteCount: 1, recordingCount: 1 });
const work = (seconds: number): BoxRunning => ({ foreground: [{ cmd: 'test', startedAt: at(seconds), running: true }], background: [], top: [], load1: 0, at: at(seconds) });
const labels = (rounds: ReturnType<typeof reviewRounds>) => rounds.map((round) => `${round.kind}${round.number}`);

describe('review rounds', () => {
  it('shows newest turns first, with independent contents for each round', () => {
    const rounds = reviewRounds([event(1), event(15), event(30)], [receipt('r2', 40), receipt('r1', 10, 12)], null);
    expect(labels(rounds)).toEqual(['human2', 'ai2', 'human1', 'ai1']);
    expect(rounds[1].items.map((item) => item.key)).toEqual(['e15', 'e30']);
    expect(rounds[3].items.map((item) => item.key)).toEqual(['e1']);
    expect(rounds[0].receipts[0].id).toBe('r2');
  });
  it('does not create an AI reply or loader from upload, receipt, human actions, or background servers', () => {
    for (const delivered of [undefined, 12]) {
      const rounds = reviewRounds([event(1), event(15, 'human')], [receipt('r1', 10, delivered)], { ...work(15), foreground: [], background: [{ bgId: 'server', cmd: 'web server', startedAt: at(15), running: true }] });
      expect(labels(rounds)).toEqual(['human1', 'ai1']);
      expect(rounds.some((round) => round.working)).toBe(false);
    }
  });
  it('starts AI2 immediately on real work and keeps its tab after the work ends', () => {
    const reports = [receipt('r1', 10, 12)];
    const live = reviewRounds([event(1)], reports, work(15));
    expect(labels(live)).toEqual(['ai2', 'human1', 'ai1']);
    expect(live[0].working).toBe(true);
    const done = reviewRounds([event(1)], reports, null, [at(15)]);
    expect(labels(done)).toEqual(labels(live));
    expect(done[0].working).toBe(false);
  });
  it('matches whole-second process starts to sub-second delivery times', () => {
    const sent = { ...receipt('r1', 10), deliveredAt: new Date(Date.parse(at(12)) + 450).toISOString() };
    expect(labels(reviewRounds([], [sent], work(12)))).toEqual(['ai2', 'human1', 'ai1']);
  });
  it('does not mistake a pre-feedback command completing later for a new reply', () => {
    expect(labels(reviewRounds([event(15, undefined, 6000)], [receipt('r1', 10, 12)], null))).toEqual(['human1', 'ai1']);
  });
  it('groups additional feedback before AI responds in the same human turn', () => {
    const rounds = reviewRounds([], [receipt('a', 10), receipt('b', 20)], null, [], 'write');
    expect(labels(rounds)).toEqual(['human1', 'ai1']);
    expect(rounds[0].receipts).toHaveLength(2);
    expect(rounds[0].turn).toBe('write');
  });
  it('opens a follow-up draft after the AI round while the AI works on the feedback', () => {
    const rounds = reviewRounds([event(1)], [receipt('a', 10, 12)], work(15), [], 'write');
    expect(labels(rounds)).toEqual(['human2', 'ai2', 'human1', 'ai1']);
    expect(rounds[0].turn).toBe('write');
    expect(rounds[0].receipts).toHaveLength(0);
    expect(rounds[1].working).toBe(true);
  });
  it('closes the person\'s round with the pass instead of a draft when the version passed', () => {
    const rounds = reviewRounds([event(1)], [], null, [], 'passed');
    expect(labels(rounds)).toEqual(['human1', 'ai1']);
    expect(rounds[0]).toMatchObject({ id: 'draft-after-ai-first', turn: 'passed', receipts: [] });
  });
  it('retains fourteen rounds in reverse order with stable IDs after refresh', () => {
    const reports = Array.from({ length: 14 }, (_, i) => receipt(`r${i}`, i * 20 + 10, i * 20 + 12));
    const events = Array.from({ length: 14 }, (_, i) => event(i * 20 + 1));
    const first = reviewRounds(events, reports, null);
    expect(first).toHaveLength(28);
    expect(labels(first).slice(0, 4)).toEqual(['human14', 'ai14', 'human13', 'ai13']);
    expect(reviewRounds([...events].reverse(), [...reports].reverse(), null)).toEqual(first);
  });
  it('keeps the twin\'s points out of the person\'s rounds: they stay with the version they are about', () => {
    const on = (item: ReportReceipt, reviewId: string, twin = false): ReportReceipt => ({ ...item, reviewId, ...(twin ? { twin } : {}) });
    // Only the twin's points went to the AI: no human round appears, and the AI's work on them is a new round
    let rounds = reviewRounds([event(1), event(15)], [on(receipt('twin-v1', 10, 12), 'v1', true)], null, [], 'write', 'v2');
    expect(labels(rounds)).toEqual(['human2', 'ai2', 'ai1']);
    expect(rounds.map((round) => [round.reviewId, round.receipts.map((item) => item.id)])).toEqual([[undefined, []], ['v2', []], ['v1', ['twin-v1']]]);
    // Sent next to the person's own report, before or after it, and while the AI is already changing things
    for (const sent of [8, 11, 20]) {
      rounds = reviewRounds([event(1), event(15)], [on(receipt('r1', 10, 12), 'v1'), on(receipt('twin-v1', sent, 22), 'v1', true)], null, [], 'write', 'v1');
      expect(labels(rounds)).toEqual(['human2', 'ai2', 'human1', 'ai1']);
      expect(rounds.map((round) => round.receipts.map((item) => item.id))).toEqual([[], [], ['r1'], ['twin-v1']]);
      expect(rounds.map((round) => round.reviewId)).toEqual([undefined, undefined, undefined, 'v1']);
    }
  });
  it('gives a version handed over without any recorded work an AI round of its own', () => {
    const rounds = reviewRounds([event(1)], [{ ...receipt('r1', 10, 12), reviewId: 'v1' }], null, [], 'write', 'v2');
    expect(labels(rounds)).toEqual(['human2', 'ai2', 'human1', 'ai1']);
    expect(rounds[1].reviewId).toBe('v2');
  });
  it('leaves reports on a draft version out of the sandbox rounds', () => {
    const msg = (id: string, reviewId: string) => ({ id: 1, at: at(10), sender: 'human', text: '', report: { id, reviewId, text: id, notes: [], recordings: [] } }) as never;
    expect(reportReceipts([msg('box-report', 'rev-1'), msg('design-report', 'dsn_abc')]).map((receipt) => receipt.id)).toEqual(['box-report']);
    const twins = { id: 2, at: at(11), sender: 'human', text: '', report: { id: 'twin-rev-1', reviewId: 'rev-1', text: '', from: { kind: 'twin' }, notes: [{ id: 'twin-f1', text: 'x' }], recordings: [] } } as never;
    expect(reportReceipts([twins])).toEqual([expect.objectContaining({ id: 'twin-rev-1', twin: true, noteCount: 1 })]);
    // Every message on a design is a report on one of its versions, and the receipt carries which version
    expect(reportReceipts([msg('design-report', 'dsn_abc')], 'design')).toEqual([expect.objectContaining({ id: 'design-report', reviewId: 'dsn_abc' })]);
  });
  it('puts a just-sent report in its round until the next read brings it back', () => {
    const sent = receipt('new', 50);
    expect(withSentReceipt([receipt('old', 10)], sent).map((item) => item.id)).toEqual(['new', 'old']);
    expect(withSentReceipt([receipt('new', 50, 51)], sent)).toEqual([receipt('new', 50, 51)]);
    expect(withSentReceipt([receipt('old', 10)], null).map((item) => item.id)).toEqual(['old']);
  });
});
