// @vitest-environment jsdom
// One draft (the design page, the public page, the box page's section): it opens as the canvas, one tap or drag is one comment, and after typing they are sent all at once;
// what each version changed, the comments sent on the version before and whether they arrived sit beside it. Others with the link, even signed out, report the same way:
// they only read what this device sent and can leave a name before sending. The final button and "who said it" are only for the account that drew it.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ReportDraft } from '../../../src/shell';
import { drawMark } from '../../../../packages/review/src/draftCanvas/marks';
import type { BoxMessage, Design } from '../../../src/api/types';

const h = vi.hoisted(() => ({ designMessages: vi.fn(), setDesignFinal: vi.fn(), sendReport: vi.fn(), draft: undefined as unknown, speech: true, listeners: new Set<() => void>() }));
vi.mock('../../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({ t: (key: string) => key, i18n: { language: 'en' } }) }));
vi.mock('../../../src/lib/reports', async (importOriginal) => ({ ...(await importOriginal<object>()), sendReport: h.sendReport }));
vi.mock('../../../src/lib/voice/useVoiceDictation', () => ({ speechAvailable: () => h.speech, useVoiceDictation: () => ({ isVoiceMode: false, notice: '', startRecording: vi.fn(), stopForInsert: vi.fn() }) }));
// Drawing a mark into the image before sending needs a browser canvas: here only whether it is drawn, and with which number
vi.mock('../../../../packages/review/src/draftCanvas/marks', async (importOriginal) => ({ ...(await importOriginal<object>()),
  fetchDraftImage: vi.fn(async (url: string) => new Blob([url])), drawMark: vi.fn(async (_image: Blob, _mark: unknown, number: number) => new Blob([`mark ${number}`])) }));
vi.mock('../../../src/shell', async (importOriginal) => {
  const { useSyncExternalStore } = await import('react');
  const read = () => h.draft as ReportDraft;
  return { ...(await importOriginal<object>()),
    useReportDraft: () => useSyncExternalStore((notify) => { h.listeners.add(notify); return () => h.listeners.delete(notify); }, read),
    readReportDraft: async () => read(),
    updateReportDraft: async (_key: string, change: (draft: ReportDraft) => ReportDraft) => { h.draft = change(read()); h.listeners.forEach((notify) => notify()); } };
});
vi.mock('../../../src/api/client', async () => {
  class ApiError extends Error { constructor(readonly status: number, readonly code: string, message: string) { super(message); } }
  return { ApiError, api: { designMessages: h.designMessages, setDesignFinal: h.setDesignFinal } };
});
vi.mock('../../../src/components/boxes/ReportDelivery', () => ({ reportContents: () => '', ReportDelivery: ({ receipt, target }: { receipt: { id: string }; target: { kind: string; id: string } }) =>
  createElement('p', { 'data-testid': 'report-delivery', 'data-report-id': receipt.id, 'data-target': `${target.kind}:${target.id}` }) }));
vi.mock('../../../src/components/boxes/SentReportContent', () => ({ SentReportContent: ({ report }: { report: { text: string } }) => createElement('p', { 'data-testid': 'sent-report-content' }, report.text) }));

let screenWidth = 1280;
let root: Root;
let container: HTMLDivElement;
beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} });
  vi.stubGlobal('PointerEvent', MouseEvent);
  // jsdom has no layout: a 1000×600 canvas in a 1280 wide window (a computer)
  vi.spyOn(HTMLElement.prototype, 'clientWidth', 'get').mockImplementation(function (this: HTMLElement) { return this.className === 'draft-canvas-stage' ? 1000 : screenWidth; });
  vi.spyOn(HTMLElement.prototype, 'clientHeight', 'get').mockReturnValue(600);
  localStorage.removeItem('draftCanvas.hintSeen');
  h.draft = { id: 'draft-1', text: '', notes: [], recordings: [] };
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.unstubAllGlobals(); vi.restoreAllMocks(); screenWidth = 1280; h.speech = true;
  h.designMessages.mockReset(); h.setDesignFinal.mockReset(); h.sendReport.mockReset(); h.listeners.clear();
  const { useDesignLocal } = await import('../../../src/lib/designLocal');
  useDesignLocal.setState({ final: {}, deleted: {} });
});

const version = (v: number): Design => ({ id: `dsn_${v}`, designId: 'dsg_abc', topic: '新手引導', version: v, note: v === 2 ? '第 2 張改成填帳號' : '',
  createdAt: `2026-10-30T1${v}:00:00Z`, images: [{ url: `https://img.example/v${v}.png`, width: 1200, height: 800 }] });
const report = (id: string, v: number, at: string, deliveredAt: string | null, from?: NonNullable<BoxMessage['report']>['from']): BoxMessage =>
  ({ at, sender: 'human', text: '', images: [], deliveredAt, report: { id, reviewId: `dsn_${v}`, text: `report ${id}`, notes: [], recordings: [], ...(from ? { from } : {}) } });

// guest: the signed-out public page (no token, not the account that drew it)
async function render(props: { guest?: boolean; versions?: number } = {}) {
  const { DesignUnitView } = await import('../../../src/components/boxes/DesignUnitView');
  await act(async () => root.render(createElement(DesignUnitView, {
    token: props.guest ? '' : 'member', owner: props.guest ? 'guest' : 't1', designs: props.versions === 1 ? [version(1)] : [version(2), version(1)], failed: false, onRetry: () => {},
    topic: '新手引導', onTopicChange: () => {}, manage: !props.guest, bar: ({ controls, final, state }) => createElement('div', { 'data-testid': 'bar', 'data-state': state }, controls, final),
  })));
  await act(async () => {});
}
const query = (testId: string) => Array.from(container.querySelectorAll<HTMLElement>(`[data-testid="${testId}"]`));
const point = (type: string, x: number, y: number) => query('draft-canvas-stage')[0].dispatchEvent(Object.assign(new MouseEvent(type, { bubbles: true, button: 0, clientX: x, clientY: y }), { pointerId: 1 }));
const tap = (x: number, y: number) => act(async () => { point('pointerdown', x, y); point('pointerup', x, y); });
const drag = (...points: [number, number][]) => act(async () => {
  point('pointerdown', ...points[0]);
  for (const at of points.slice(1)) point('pointermove', ...at);
  point('pointerup', ...points[points.length - 1]);
});
const type = (testId: string, text: string) => act(async () => {
  const field = query(testId)[0] as HTMLTextAreaElement;
  Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value')!.set!.call(field, text);
  field.dispatchEvent(new Event('input', { bubbles: true }));
});
const click = (testId: string, index = 0) => act(async () => query(testId)[index].click());
const draft = () => h.draft as ReportDraft & { notes: Array<{ mark?: { version: string; board: number; kind: string; points: number[][] } }> };

describe('design final', () => {
  // Not final / final toggles with one tap, without confirmation, and stays on this page; it sends the number of the latest version
  it('marks the latest version final with one tap and undoes it the same way', async () => {
    h.designMessages.mockResolvedValue({ messages: [] });
    h.setDesignFinal.mockResolvedValue({ final: true });
    await render();
    const state = () => query('bar')[0].dataset.state, toggle = () => query('design-final-toggle')[0];
    expect([state(), toggle().textContent]).toEqual(['designStateOpen', 'designFinalAction']);
    await act(async () => toggle().click());
    expect(h.setDesignFinal).toHaveBeenLastCalledWith('member', 'dsg_abc', true, 2);
    expect([state(), toggle().textContent]).toEqual(['designStateFinal', 'designUnfinalAction']);
    await act(async () => toggle().click());
    expect(h.setDesignFinal).toHaveBeenLastCalledWith('member', 'dsg_abc', false, 2);
  });

  it('goes back and says so when the change does not reach the server', async () => {
    h.designMessages.mockResolvedValue({ messages: [] });
    h.setDesignFinal.mockRejectedValue(new Error('offline'));
    await render();
    await click('design-final-toggle');
    expect(query('bar')[0].dataset.state).toBe('designStateOpen');
    expect(query('design-final-error')).toHaveLength(1);
  });

  it('is not there for someone who only has the link', async () => {
    h.designMessages.mockResolvedValue({ messages: [] });
    await render({ guest: true });
    expect(query('design-final-toggle')).toHaveLength(0);
  });
});

describe('draft canvas', () => {
  beforeEach(() => { h.designMessages.mockResolvedValue({ messages: [] }); });

  it('is ready to mark as soon as it opens: tap for a point, drag for a circle, then send them all at once', async () => {
    h.sendReport.mockImplementation(async () => { h.draft = { id: 'draft-2', text: '', notes: [], recordings: [] }; h.listeners.forEach((notify) => notify()); return { id: 'r9', at: '2026-10-30T13:00:00Z', reviewId: 'dsn_2', text: '留白多一點', noteCount: 2, recordingCount: 0 }; });
    await render();
    expect(query('draft-canvas')[0].dataset).toMatchObject({ mode: 'all', version: '2' });
    expect((query('draft-canvas-send')[0] as HTMLButtonElement).disabled).toBe(true);
    await tap(300, 200);
    await type('draft-canvas-text', '這顆按鈕改大');
    await click('draft-canvas-done');
    await drag([400, 200], [500, 200], [500, 300], [400, 300]);
    await type('draft-canvas-text', '這塊拿掉');
    await type('draft-canvas-overall', '留白多一點');
    expect(draft().notes.map((note) => [note.mark!.kind, note.mark!.version, note.source.kind])).toEqual([['dot', 'dsn_2', 'design'], ['circle', 'dsn_2', 'design']]);
    expect(query('draft-canvas-pin').map((pin) => pin.textContent)).toEqual(['1', '2']);
    expect(query('draft-canvas-send')[0].textContent).toContain('2');
    let sentDraft: ReportDraft | undefined;
    const original = h.sendReport.getMockImplementation()!;
    h.sendReport.mockImplementation(async (...args) => { sentDraft = draft(); return original(...args); });
    await click('draft-canvas-send');
    await act(async () => {});
    expect(h.sendReport).toHaveBeenCalledWith('member', { kind: 'design', id: 'dsg_abc' }, expect.any(String), 'dsn_2', '留白多一點');
    expect(sentDraft!.notes.map((note) => note.text)).toEqual(['這顆按鈕改大', '這塊拿掉']);
    expect(vi.mocked(drawMark).mock.calls.map((args) => args[2])).toEqual([1, 2]);
    expect(sentDraft!.notes.every((note) => note.image!.size > 0)).toBe(true);
    expect(query('draft-canvas-pin')).toHaveLength(0);
    expect(query('draft-canvas-sent')[0].dataset.reportId).toBe('r9');
  });

  it('drops an empty tap, keeps an empty circle, and brings back what was deleted', async () => {
    await render();
    await tap(300, 200);
    expect(draft().notes).toHaveLength(1);
    // Tapping beside an open comment only closes it
    await tap(600, 300);
    expect(draft().notes).toHaveLength(0);
    await drag([300, 200], [400, 260]);
    await tap(600, 300);
    expect(draft().notes).toHaveLength(1);
    expect(query('draft-canvas-popup')).toHaveLength(0);
    await click('draft-canvas-pin');
    await click('draft-canvas-remove');
    expect(draft().notes).toHaveLength(0);
    await click('draft-canvas-undo');
    expect(draft().notes).toHaveLength(1);
    await click('draft-canvas-undo');
    expect(draft().notes).toHaveLength(0);
  });

  it('has a microphone only in an app that turns speech into text', async () => {
    await render();
    await tap(300, 200);
    const spoken = query('draft-canvas-mic').length;
    await click('draft-canvas-remove');
    h.speech = false;
    await act(async () => root.unmount());
    root = createRoot(container);
    await render();
    await tap(300, 200);
    expect([spoken > 0, query('draft-canvas-mic').length]).toEqual([true, 0]);
  });

  it('keeps the same comments in both views', async () => {
    await render();
    await drag([300, 200], [400, 260]);
    await type('draft-canvas-text', '這塊拿掉');
    await click('draft-canvas-mode-page');
    expect(query('draft-canvas')[0].dataset.mode).toBe('page');
    expect(query('draft-canvas-pin')).toHaveLength(1);
    expect(query('draft-canvas-comment')).toHaveLength(1);
  });

  it('opens one screen at a time on a phone, with the list behind the button at the bottom', async () => {
    screenWidth = 390;
    await render();
    expect(query('draft-canvas')[0].dataset.mode).toBe('page');
    expect(query('draft-canvas-side')).toHaveLength(0);
    expect(query('draft-canvas-hint')).toHaveLength(1);
    await tap(400, 200);
    await type('draft-canvas-text', '字太小');
    expect(query('draft-canvas-hint')).toHaveLength(0);
    await click('draft-canvas-done');
    await click('draft-canvas-review');
    expect(query('draft-canvas-panel')).toHaveLength(1);
    expect((query('draft-canvas-comment-text')[0] as HTMLTextAreaElement).value).toBe('字太小');
  });

  it('shows what changed and that a newer version followed the comments on the one before', async () => {
    const old = report('r1', 1, '2026-10-30T11:30:00Z', '2026-10-30T11:31:00Z');
    old.report!.notes = [{ id: 'n1', text: '按鈕改大', mark: { version: 'dsn_1', board: 0, kind: 'dot', points: [[0.5, 0.5]] } }] as never;
    h.designMessages.mockResolvedValue({ messages: [old] });
    await render();
    expect(h.designMessages).toHaveBeenCalledWith('member', 'dsg_abc', 200, '');
    expect(query('draft-canvas-changed')[0].textContent).toContain('第 2 張改成填帳號');
    expect(query('draft-canvas-previous')[0].textContent).toContain('按鈕改大');
    // A new version followed: where the report got to no longer matters
    expect(query('design-answered')).toHaveLength(1);
    expect(query('report-delivery')).toHaveLength(0);
    // Tapping that comment goes back to its version with the spot marked; that version is read-only
    await act(async () => query('draft-canvas-previous')[0].querySelector('button')!.click());
    expect(query('draft-canvas')[0].dataset.version).toBe('1');
    expect(query('draft-canvas-pin').map((pin) => [pin.dataset.own, pin.textContent])).toEqual([['false', '1']]);
    expect(query('design-final-toggle')).toHaveLength(0);
    await tap(300, 200);
    expect(draft().notes).toHaveLength(0);
    await act(async () => query('draft-canvas-behind')[0].querySelector('button')!.click());
    expect(query('draft-canvas')[0].dataset.version).toBe('2');
  });

  it('stays on the version being marked when a newer one arrives', async () => {
    await render({ versions: 1 });
    await drag([300, 200], [400, 260]);
    await type('draft-canvas-text', '這塊拿掉');
    await click('draft-canvas-done');
    await render();
    expect(query('draft-canvas')[0].dataset.version).toBe('1');
    expect(query('draft-canvas-behind')).toHaveLength(1);
    await click('draft-canvas-pin');
    await click('draft-canvas-remove');
    expect(query('draft-canvas')[0].dataset.version).toBe('2');
  });

  it('lets someone with only the link report, reading the reports this device sent and asking for a name', async () => {
    h.designMessages.mockResolvedValue({ messages: [report('r1', 2, '2026-10-30T12:30:00Z', null, { kind: 'guest', guestId: 'g1' })] });
    await render({ guest: true });
    expect(h.designMessages).toHaveBeenCalledWith('', 'dsg_abc', 200, localStorage.getItem('psbx.guestId'));
    expect(query('report-guest-name')).toHaveLength(1);
    expect(query('report-delivery').map((item) => item.dataset.reportId)).toEqual(['r1']);
    expect(container.textContent).not.toContain('reportSentBy');
  });

  it('shows the account that drew it who sent each report', async () => {
    h.designMessages.mockResolvedValue({ messages: [
      report('own', 2, '2026-10-30T12:40:00Z', null, { kind: 'account', tenantId: 't1', name: 'Run' }),
      report('anon', 2, '2026-10-30T12:20:00Z', null, { kind: 'guest', guestId: 'g1' }),
    ] });
    await render();
    expect(query('report-guest-name')).toHaveLength(0);
    expect(query('draft-canvas-sent').map((item) => [item.dataset.reportId, item.textContent!.includes('reportSentBy')])).toEqual([['own', false], ['anon', true]]);
  });
});
