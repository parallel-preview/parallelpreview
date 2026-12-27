// @vitest-environment jsdom
// The review twin's points stay out of the person's report: they are ticked and sent on their own.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ReportDraft } from '../../src/shell';
import { takeTwinOutOfDraft, useReviewTwin, type TwinPoints } from '../../src/lib/reviewTwin';

// This device's report draft (the shell's IndexedDB) replaced with an in-memory copy
const h = vi.hoisted(() => ({ drafts: new Map<string, unknown>(), reviewTwin: vi.fn(), seeTwin: vi.fn(async () => ({ ok: true })), sendTwin: vi.fn() }));
vi.mock('../../src/shell', async (importOriginal) => ({ ...(await importOriginal<object>()),
  updateReportDraft: vi.fn(async (key: string, fn: (current: unknown) => unknown) => { h.drafts.set(key, fn(h.drafts.get(key))); }) }));
vi.mock('../../src/api/client', async (importOriginal) => ({ ...(await importOriginal<object>()), api: { reviewTwin: h.reviewTwin, seeTwin: h.seeTwin, sendTwin: h.sendTwin } }));
vi.mock('../../src/i18n/react', () => ({ useTranslation: () => ({ t: (key: string) => key }) }));

let root: Root, twin: TwinPoints;
const onSent = vi.fn();
function Probe(props: { reviewId: string; sendable: boolean }) { twin = useReviewTwin({ token: 't', boxId: 'b1', enabled: true, onSent, ...props }); return null; }
const show = (reviewId: string, sendable = true) => act(async () => root.render(createElement(Probe, { reviewId, sendable })));
const points = (...ids: string[]) => ({ status: 'ready', findings: ids.map((id, i) => ({ id, step: i + 1, text: id })) });

beforeEach(() => { vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true); root = createRoot(document.createElement('div')); });
afterEach(async () => { await act(async () => root.unmount()); localStorage.clear(); vi.clearAllMocks(); h.drafts.clear(); vi.useRealTimers(); vi.unstubAllGlobals(); });

describe('useReviewTwin', () => {
  it('sends only the ticked points, once, and says what happened to each', async () => {
    h.reviewTwin.mockResolvedValue(points('f1', 'f2'));
    h.sendTwin.mockResolvedValue({ reportId: 'twin-r1', receiptToken: 'rr1.x' });
    await show('r1');
    expect(twin).toMatchObject({ open: true, ticked: [], receipt: null });
    await act(async () => twin.send());
    expect(h.sendTwin).not.toHaveBeenCalled();
    await act(async () => { twin.see(); twin.see(); });
    expect(h.seeTwin.mock.calls).toEqual([['t', 'b1', 'r1']]);
    await act(async () => twin.toggle('f1'));
    await act(async () => twin.toggle('f2'));
    await act(async () => twin.toggle('f2'));
    await act(async () => twin.send());
    expect(h.sendTwin.mock.calls).toEqual([['t', 'b1', 'r1', ['f1']]]);
    expect(twin.open).toBe(false);
    expect(twin.findings.map((finding) => finding.outcome)).toEqual(['sent', 'removed']);
    expect(twin.receipt).toMatchObject({ id: 'twin-r1', reviewId: 'r1', noteCount: 1, twin: true });
    expect(onSent).toHaveBeenCalledTimes(1);
    expect(h.drafts.size).toBe(0);
  });
  it('asks again while the twin is still using the version, and starts over on the next version', async () => {
    vi.useFakeTimers();
    h.reviewTwin.mockResolvedValueOnce({ status: 'testing', findings: [] }).mockResolvedValue(points('f1'));
    await show('r1');
    expect(twin).toMatchObject({ status: 'testing', open: false });
    await act(async () => { await vi.advanceTimersByTimeAsync(5000); });
    expect(twin).toMatchObject({ status: 'ready', open: true });
    await act(async () => twin.toggle('f1'));
    h.reviewTwin.mockResolvedValue(points('g1'));
    await show('r2');
    expect(twin).toMatchObject({ open: true, ticked: [], findings: [{ id: 'g1' }] });
  });
  it('is closed on a version that takes no feedback and on one already sent', async () => {
    h.reviewTwin.mockResolvedValue(points('f1'));
    await show('r1', false);
    expect(twin).toMatchObject({ open: false, findings: [{ id: 'f1' }] });
    h.reviewTwin.mockResolvedValue({ status: 'ready', findings: [{ id: 'f1', step: 1, text: 'a', outcome: 'sent' }, { id: 'f2', step: 2, text: 'b', outcome: 'removed' }] });
    await show('r2');
    expect(twin.open).toBe(false);
  });
  it('keeps the ticks when sending fails', async () => {
    h.reviewTwin.mockResolvedValue(points('f1'));
    h.sendTwin.mockRejectedValue(new TypeError('Load failed'));
    await show('r1');
    await act(async () => twin.toggle('f1'));
    await act(async () => twin.send());
    expect(twin).toMatchObject({ open: true, ticked: ['f1'], error: 'reportSendNetwork', receipt: null });
  });
});

describe('takeTwinOutOfDraft', () => {
  it('takes the twin\'s points out of a report being written in the earlier format, once', async () => {
    const draft = { id: 'd1', text: 'mine', notes: [{ id: 'n1', text: 'mine' }, { id: 'twin-f1', text: 'twin' }], recordings: [] } as unknown as ReportDraft;
    h.drafts.set('t1:b1', draft); h.drafts.set('t1:b2', draft);
    localStorage.setItem('psbx-twin-imported:t1:b1', '["f1"]');
    await takeTwinOutOfDraft('t1:b1');
    await takeTwinOutOfDraft('t1:b2');
    expect((h.drafts.get('t1:b1') as ReportDraft).notes.map((note) => note.id)).toEqual(['n1']);
    expect(localStorage.getItem('psbx-twin-imported:t1:b1')).toBeNull();
    expect(h.drafts.get('t1:b2')).toBe(draft);
  });
});
