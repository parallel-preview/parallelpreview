// @vitest-environment jsdom
// The top of an AI round: the points the review twin picked, a tick on each, and one button that sends the ticked ones.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { TwinPoints } from '../../../src/lib/reviewTwin';
import { TwinPicks } from '../../../src/components/boxes/TwinPicks';

vi.mock('../../../src/i18n/react', () => ({ useTranslation: () => ({ t: (key: string, values?: Record<string, unknown>) => `${key}${values ? JSON.stringify(values) : ''}`, i18n: { language: 'en' } }) }));
vi.mock('../../../src/components/boxes/ReportDelivery', () => ({ ReportDelivery: ({ receipt }: { receipt: { id: string; text: string } }) => createElement('div', { 'data-testid': 'delivery' }, `${receipt.id}|${receipt.text}`) }));

let root: Root, container: HTMLDivElement;
beforeEach(() => { vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true); container = document.createElement('div'); document.body.append(container); root = createRoot(container); });
afterEach(async () => { await act(async () => root.unmount()); container.remove(); vi.unstubAllGlobals(); });
const findings = [{ id: 'f1', step: 3, text: 'One tap does nothing', imageUrl: 'https://img/1.png' }, { id: 'f2', step: 5, text: 'Too many words' }];
const points = (over: Partial<TwinPoints> = {}): TwinPoints => ({ status: 'ready', findings, open: true, ticked: [], toggle: vi.fn(), send: vi.fn(async () => {}), sending: false, error: '', receipt: null, see: vi.fn(), ...over });
const show = (twin: TwinPoints, receipt?: never) => act(async () => root.render(createElement(TwinPicks, { twin, boxId: 'b1', receipt, byOther: false })));
const all = (id: string) => [...container.querySelectorAll<HTMLElement>(`[data-testid="${id}"]`)];

describe('TwinPicks', () => {
  it('starts with nothing ticked and sends what the person ticks', async () => {
    const twin = points();
    await show(twin);
    expect(twin.see).toHaveBeenCalled();
    const boxes = [...container.querySelectorAll<HTMLInputElement>('input[type=checkbox]')];
    expect(boxes.map((box) => box.checked)).toEqual([false, false]);
    expect((all('twin-send')[0] as HTMLButtonElement).disabled).toBe(true);
    await act(async () => boxes[1].click());
    expect(twin.toggle).toHaveBeenCalledWith('f2');
    await show({ ...twin, ticked: ['f2'] });
    expect(all('twin-send')[0].textContent).toBe('twinSend{"count":1}');
    await act(async () => all('twin-send')[0].click());
    expect(twin.send).toHaveBeenCalledTimes(1);
  });
  it('keeps the points after sending, each saying whether it went to the AI', async () => {
    const twin = points({ open: false, findings: [{ ...findings[0], outcome: 'sent' }, { ...findings[1], outcome: 'removed' }], receipt: { id: 'twin-r1', at: '', text: 'again', noteCount: 1, recordingCount: 0 } });
    await show(twin);
    expect(twin.see).not.toHaveBeenCalled();
    expect(all('twin-point-state').map((state) => state.textContent)).toEqual(['selfTestStep{"n":3} · twinSent', 'selfTestStep{"n":5} · twinNotSent']);
    expect(container.querySelector('input')).toBeNull();
    expect(all('twin-send')).toHaveLength(0);
    expect(all('delivery')[0].textContent).toBe('twin-r1|');
  });
  it('says the twin is still using the version, and shows nothing when it found nothing', async () => {
    await show(points({ status: 'testing', findings: [], open: false }));
    expect(all('twin-running')).toHaveLength(1);
    await show(points({ findings: [], open: false }));
    expect(container.textContent).toBe('');
  });
});
