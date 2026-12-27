// Which card a sandbox tool call gets in the conversation (lib/sandboxChatCall): handovers and takeover requests get the list cell, opening a box gets the cloud computer card.
import { describe, expect, it } from 'vitest';
import { sandboxChatCall } from '../../src/lib/sandboxChatCall';

const call = (id: string, method: string, args: Record<string, unknown> = {}) => ({ role: 'assistant', tool_calls: [{ id, function: {
  name: 'mcp__sandbox__sandbox', arguments: JSON.stringify({ method, args }),
} }] });
const result = (id: string, data: unknown) => ({ role: 'tool', tool_call_id: id, content: JSON.stringify(data) });

describe('sandboxChatCall', () => {
  it('a web service declared after start appears on its original card without duplicate status cards', () => {
    const messages = [call('start', 'sandbox_start'), result('start', { id: 'box' }),
      call('status', 'sandbox_status', { id: 'box' }), result('status', { id: 'box', webUrl: 'https://box.example.com' })];
    expect(sandboxChatCall('sandbox_start', {}, messages[1].content, 'start', messages)).toEqual({ kind: 'preview', boxId: 'box', url: 'https://box.example.com', stopped: false });
    expect(sandboxChatCall('sandbox_status', { id: 'box' }, messages[3].content, 'status', messages)).toBeNull();
  });

  it('a stopped box marks its preview card stopped', () => {
    const messages = [call('start', 'sandbox_start'), result('start', { id: 'box', webUrl: 'https://box.example.com' }),
      call('stop', 'sandbox_stop', { id: 'box' }), result('stop', { ok: true })];
    expect(sandboxChatCall('sandbox_start', {}, messages[1].content, 'start', messages)).toMatchObject({ kind: 'preview', stopped: true });
  });

  it('a new handover is the card of that review, and its box card shows before the waiting call returns', () => {
    const args = { id: 'box', what: '訂單頁加上取貨日期篩選', open: 'web', port: 5173 };
    const review = result('review', { ok: true, reviewId: 'rv1', shareUrl: 'https://app.example.com/review/x', status: 'waiting' });
    expect(sandboxChatCall('sandbox_review', args, review.content, 'review', [call('review', 'sandbox_review', args), review])).toEqual({ kind: 'review', boxId: 'box', reviewId: 'rv1', later: false });
    expect(sandboxChatCall('sandbox_review', args, undefined, 'review', [call('review', 'sandbox_review', args)])).toEqual({ kind: 'review', boxId: 'box', reviewId: '', later: false });
  });

  it('a handover followed by a newer one on the same box is the superseded one; resuming the same round does not count', () => {
    const args = { id: 'box', what: '第一版' };
    const first = result('r1', { ok: true, reviewId: 'rv1' });
    const messages = [call('r1', 'sandbox_review', args), first, call('again', 'sandbox_review', { id: 'box', reviewId: 'rv1' }), call('other', 'sandbox_review', { id: 'other', what: '別的箱子' })];
    expect(sandboxChatCall('sandbox_review', args, first.content, 'r1', messages)).toMatchObject({ later: false });
    messages.push(call('r2', 'sandbox_review', { id: 'box', what: '第二版' }));
    expect(sandboxChatCall('sandbox_review', args, first.content, 'r1', messages)).toMatchObject({ later: true });
  });

  it('resuming the same review (reviewId, no what) draws no second card', () => {
    expect(sandboxChatCall('sandbox_review', { id: 'box', reviewId: 'rv1' }, '{"ok":true}', 'again', [])).toBeNull();
  });

  it('a takeover is a takeover card until the AI asks again on the same box', () => {
    const first = result('t1', { takeoverUrl: 'https://app.example.com/box/box?t=a' });
    const messages = [call('t1', 'sandbox_takeover', { id: 'box' }), first, call('t2', 'sandbox_takeover', { id: 'box' })];
    expect(sandboxChatCall('sandbox_takeover', { id: 'box' }, first.content, 't1', messages)).toEqual({ kind: 'takeover', boxId: 'box', later: true });
    expect(sandboxChatCall('sandbox_takeover', { id: 'box' }, undefined, 't2', messages)).toEqual({ kind: 'takeover', boxId: 'box', later: false });
  });
});
