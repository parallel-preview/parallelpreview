// Receipt boundary unit checks; the App wakeup is verified separately against
// the real API, native CLI, and headed browser.
import { describe, expect, it } from 'vitest';
import { parseReportReceiptStatus } from '../../src/lib/useReportReceipt';

const reportId = 'b9d4cd8b-6f99-4b3f-9a5b-3f71569d8b4e';
const queued = { reportId, reportedAt: '2026-09-30T18:00:00Z', deliveredAt: null, dispatchState: 'queued' };
describe('receipt identity and read acknowledgement', () => {
  it('rejects an acknowledgement for a different report', () => {
    expect(() => parseReportReceiptStatus({ ...queued, reportId: 'another-report', dispatchState: 'read', deliveredAt: '2026-09-30T18:01:00Z' }, reportId)).toThrow();
  });
  it('does not accept a read state without its acknowledged timestamp', () => {
    expect(() => parseReportReceiptStatus({ ...queued, dispatchState: 'read' }, reportId)).toThrow();
    expect(() => parseReportReceiptStatus({ ...queued, dispatchState: 'read', deliveredAt: 'not-a-date' }, reportId)).toThrow();
  });
  it('preserves accepted and legacy tool delivery as distinct from read', () => {
    for (const dispatchState of ['host_accepted', 'tool_delivered']) {
      expect(parseReportReceiptStatus({ ...queued, dispatchState, deliveredAt: '2026-09-30T18:01:00Z' }, reportId).dispatchState).toBe(dispatchState);
    }
    expect(parseReportReceiptStatus(queued, reportId).deliveredAt).toBeNull();
  });
  it('takes the conversation of a remote AI only with its documented types', () => {
    const conversation = { client: 'chatgpt', cardOpen: true, sentAt: '2026-11-19T02:00:00Z' };
    expect(parseReportReceiptStatus({ ...queued, conversation }, reportId).conversation).toEqual(conversation);
    expect(parseReportReceiptStatus({ ...queued, conversation: { client: 'chatgpt', cardOpen: false } }, reportId).conversation?.cardOpen).toBe(false);
    expect(() => parseReportReceiptStatus({ ...queued, conversation: { client: 7, cardOpen: true } }, reportId)).toThrow();
    expect(() => parseReportReceiptStatus({ ...queued, conversation: { client: 'chatgpt', cardOpen: 'yes' } }, reportId)).toThrow();
    expect(() => parseReportReceiptStatus({ ...queued, conversation: { ...conversation, sentAt: 'soon' } }, reportId)).toThrow();
  });
});
