// @vitest-environment jsdom
// Circling a screenshot (ReportEditor): Cancel, Undo, Redo, Erase, Clear all and Text share one row of icons; the voice
// status shares a line with Add to report, status left and button right; hints float at the bottom of the image and
// fade after a moment; the input starts at one line.
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { VoiceActivity } from './voiceTypes';
import type { ReviewRecorder } from './reviewRecording';

vi.mock('./reviewI18n', () => ({ useReviewTranslation: () => ({ t: (key: string) => key }) }));
vi.mock('./host/ui', async (original) => ({ ...await original<typeof import('./host/ui')>(), renderIcon: () => null }));
vi.mock('./VoiceConsentDialog', () => ({ VoiceConsentDialog: () => null }));

let root: Root;
let container: HTMLDivElement;

beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} });
  URL.createObjectURL = () => 'blob:report';
  URL.revokeObjectURL = () => {};
  HTMLElement.prototype.setPointerCapture = () => {};
  HTMLImageElement.prototype.getBoundingClientRect = () => ({ left: 0, top: 0, width: 100, height: 100, right: 100, bottom: 100, x: 0, y: 0, toJSON: () => ({}) });
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
});

// Screenshot during a recording: the mic stays on and speech status is reported by the recording
function fakeRecorder() {
  const voice: { activity?: (activity: VoiceActivity) => void; polishing?: (polishing: boolean) => void } = {};
  const recorder = {
    audioAvailable: true,
    beginDictation: (_onText: unknown, _onError: unknown, onActivity?: (activity: VoiceActivity) => void, onPolishing?: (polishing: boolean) => void) => {
      voice.activity = onActivity; voice.polishing = onPolishing;
      return { finish: async () => ({ startMs: 0, endMs: 0 }), cancel: () => {} };
    },
  } as unknown as ReviewRecorder;
  return { recorder, voice };
}

async function render(recorder?: ReviewRecorder) {
  const { ReportEditor } = await import('./ReportEditor');
  await act(async () => root.render(<ReportEditor image={new Blob()} source={{ label: '首頁' } as never} draftKey="draft" recorder={recorder} onClose={() => {}} />));
  const byId = (id: string) => container.querySelector<HTMLElement>(`[data-testid="${id}"]`);
  return { byId, button: (id: string) => byId(id) as HTMLButtonElement };
}

async function stroke(stage: HTMLElement, from: number, to: number) {
  const Pointer = window.PointerEvent ?? MouseEvent;
  const fire = (type: string, at: number) => stage.dispatchEvent(new Pointer(type, { bubbles: true, clientX: at, clientY: at, pointerId: 1 } as PointerEventInit));
  await act(async () => { fire('pointerdown', from); });
  await act(async () => { fire('pointermove', to); });
  await act(async () => { fire('pointerup', to); });
}

describe('ReportEditor', () => {
  it('puts cancel and the five drawing tools in one row of icons', async () => {
    const { byId } = await render();
    const header = container.querySelector('header')!;
    const buttons = [...header.querySelectorAll('button')];
    expect(buttons.map((button) => button.getAttribute('aria-label'))).toEqual(['cancel', 'reportDrawUndo', 'reportDrawRedo', 'reportDrawErase', 'reportDrawClearAll', 'reportDrawText']);
    // Icons only, no text
    expect(buttons.every((button) => !button.textContent)).toBe(true);
    expect(byId('report-draw-tools')!.closest('header')).toBe(header);
    // The hint floats at the bottom of the drawing area (just above the input), not in the top row
    expect(byId('report-draw-hint')!.closest('[data-testid="report-draw-stage"]')).not.toBeNull();
    expect(byId('report-draw-hint')!.parentElement!.className).toMatch(/\bbottom-/);
  });

  it('floats the circle hint only right after opening, then fades it out: gone after 4 seconds', async () => {
    vi.useFakeTimers();
    try {
      const { byId } = await render();
      expect(byId('report-draw-hint')).not.toBeNull();
      await act(async () => { vi.advanceTimersByTime(3600); });
      expect(byId('report-draw-hint')!.className).not.toContain('opacity-0');
      // Fades during the last 0.3s
      await act(async () => { vi.advanceTimersByTime(100); });
      expect(byId('report-draw-hint')!.className).toContain('opacity-0');
      await act(async () => { vi.advanceTimersByTime(300); });
      expect(byId('report-draw-hint')).toBeNull();
    } finally { vi.useRealTimers(); }
  });

  it('on a long image, says "drag up with two fingers" after the circle hint fades, but not after a touch dismissed it', async () => {
    vi.useFakeTimers();
    // Drawing area 100x100, image 100x400: a tall image shown at full width
    vi.stubGlobal('ResizeObserver', class {
      constructor(private callback: (entries: { contentRect: { width: number; height: number } }[]) => void) {}
      observe() { this.callback([{ contentRect: { width: 100, height: 100 } }]); }
      disconnect() {}
    });
    const openLong = async () => {
      const { byId } = await render();
      const img = byId('report-draw-image') as HTMLImageElement;
      Object.defineProperty(img, 'naturalWidth', { value: 100 });
      Object.defineProperty(img, 'naturalHeight', { value: 400 });
      await act(async () => { img.dispatchEvent(new Event('load')); });
      expect(byId('report-draw-stage')!.dataset.fit).toBe('width');
      return byId;
    };
    try {
      // The first hint fades by itself; the "drag up with two fingers" hint follows in the same place and fades after 4s
      let byId = await openLong();
      await act(async () => { vi.advanceTimersByTime(4000); });
      expect(byId('report-draw-hint')).toBeNull();
      expect(byId('report-pan-hint')).not.toBeNull();
      await act(async () => { vi.advanceTimersByTime(4000); });
      expect(byId('report-pan-hint')).toBeNull();
      // Not seen until panned once: it shows again next time; touching the image now hides both and neither comes back
      await act(async () => root.unmount());
      root = createRoot(container);
      byId = await openLong();
      await stroke(byId('report-draw-stage')!, 10, 40);
      expect(byId('report-draw-hint')).toBeNull();
      await act(async () => { vi.advanceTimersByTime(8000); });
      expect(byId('report-pan-hint')).toBeNull();
    } finally { vi.useRealTimers(); }
  });

  it('starts the explain box at one line and grows it with the text', async () => {
    let height = 40;
    Object.defineProperty(HTMLTextAreaElement.prototype, 'scrollHeight', { configurable: true, get: () => height });
    try {
      const { byId } = await render();
      const explain = byId('report-explain') as HTMLTextAreaElement;
      expect(explain.rows).toBe(1);
      expect(explain.style.height).toBe('40px');
      height = 88;
      // Controlled textarea: set the value with the native setter and dispatch input so React picks it up
      await act(async () => {
        Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value')!.set!.call(explain, '第一行\n第二行\n第三行');
        explain.dispatchEvent(new Event('input', { bubbles: true }));
      });
      expect(explain.style.height).toBe('88px');
    } finally { delete (HTMLTextAreaElement.prototype as { scrollHeight?: number }).scrollHeight; }
  });

  it('undoes and redoes a stroke; a new stroke drops what was undone', async () => {
    const { byId, button } = await render();
    const strokes = () => byId('report-draw-strokes')!.querySelectorAll('polyline').length;
    await stroke(byId('report-draw-stage')!, 10, 40);
    expect(strokes()).toBe(1);
    // The first stroke hides the hint
    expect(byId('report-draw-hint')).toBeNull();
    expect(button('report-draw-redo').disabled).toBe(true);
    await act(async () => button('report-draw-undo').click());
    expect(strokes()).toBe(0);
    // Undoing everything does not bring the hint back
    expect(byId('report-draw-hint')).toBeNull();
    expect(button('report-draw-redo').disabled).toBe(false);
    await act(async () => button('report-draw-redo').click());
    expect(strokes()).toBe(1);
    expect(button('report-draw-redo').disabled).toBe(true);
    await act(async () => button('report-draw-undo').click());
    await stroke(byId('report-draw-stage')!, 20, 60);
    expect(strokes()).toBe(1);
    expect(button('report-draw-redo').disabled).toBe(true);
  });

  it('a second finger keeps a stroke that was already drawn, and drops one that had only just started', async () => {
    const { byId } = await render();
    const strokes = () => byId('report-draw-strokes')!.querySelectorAll('polyline').length;
    const stage = byId('report-draw-stage')!;
    // jsdom has no PointerEvent: use MouseEvent and add pointerId (to tell two fingers apart)
    const fire = (type: string, x: number, y: number, pointerId: number) => act(async () => {
      const event = new MouseEvent(type, { bubbles: true, clientX: x, clientY: y });
      Object.defineProperty(event, 'pointerId', { value: pointerId });
      stage.dispatchEvent(event);
    });
    // A second finger after drawing about 42px to zoom: the stroke is kept
    await fire('pointerdown', 10, 10, 1);
    await fire('pointermove', 40, 40, 1);
    await fire('pointerdown', 80, 80, 2);
    await fire('pointerup', 80, 80, 2);
    await fire('pointerup', 40, 40, 1);
    expect(strokes()).toBe(1);
    // A second finger right after pressing: that touch does not count
    await fire('pointerdown', 50, 50, 3);
    await fire('pointerdown', 90, 90, 4);
    await fire('pointerup', 90, 90, 4);
    await fire('pointerup', 50, 50, 3);
    expect(strokes()).toBe(1);
  });

  it('keeps the voice state beside "add report" on one row, and the button always says add report', async () => {
    const { recorder, voice } = fakeRecorder();
    const { button } = await render(recorder);
    const save = () => button('report-editor-save');
    const status = () => container.querySelector('[role="status"]')!;
    expect(status().textContent).toBe('reportListening');
    expect(save().textContent).toBe('reportSave');
    // Status on the left, Add to report on the right, on one line
    expect(status().parentElement).toBe(save().parentElement);
    // With constant sound and always "Recording", Add to report is still there and still clickable
    await act(async () => voice.activity!('hearing'));
    expect(status().querySelector('[data-testid="voice-activity"]')!.getAttribute('data-activity')).toBe('hearing');
    expect(save().textContent).toBe('reportSave');
    expect(save().disabled).toBe(false);
    await act(async () => voice.activity!('recognizing'));
    expect(status().textContent).toBe('voiceRecognizing');
    await act(async () => { voice.activity!('idle'); voice.polishing!(true); });
    expect(status().textContent).toBe('voicePolishing');
    await act(async () => voice.polishing!(false));
    expect(status().textContent).toBe('reportListening');
    expect(save().textContent).toBe('reportSave');
  });
});
