import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { InputMessage } from '../../src/api/types';
import { FingerGesture, LONG_PRESS_MS, type FingerGestureOptions, type PointerSample } from '../../src/lib/takeoverGesture';

const pt = (nx: number, ny: number, inside = true) => ({ nx, ny, inside, drawW: 400, drawH: 800 });
const at = (clientX: number, clientY: number, nx: number, ny: number, time: number, inside = true): PointerSample => (
  { clientX, clientY, pt: pt(nx, ny, inside), at: time }
);

function gesture(start: PointerSample, o: Partial<FingerGestureOptions> = {}) {
  const sent: InputMessage[] = [];
  const holds: PointerSample[] = [];
  const g = new FingerGesture(start, {
    send: (m) => sent.push(m),
    deviceScreen: true,
    press: true,
    rotated: false,
    onHold: (s) => holds.push(s),
    ...o,
  });
  return { g, sent, holds };
}

describe('FingerGesture', () => {
  beforeEach(() => { vi.useFakeTimers(); });
  afterEach(() => { vi.useRealTimers(); });

  it('a quick release is a tap and sends nothing itself', () => {
    const { g, sent } = gesture(at(100, 100, 0.25, 0.125, 0));
    vi.advanceTimersByTime(LONG_PRESS_MS - 1);
    expect(g.end(at(101, 101, 0.25, 0.125, LONG_PRESS_MS - 1))).toBe('tap');
    vi.advanceTimersByTime(1000);
    expect(sent).toEqual([]);
  });

  it('holding still presses the box and releasing lets go', () => {
    const { g, sent, holds } = gesture(at(100, 100, 0.25, 0.125, 0));
    vi.advanceTimersByTime(LONG_PRESS_MS);
    expect(g.isHeld).toBe(true);
    expect(holds).toHaveLength(1);
    expect(sent).toEqual([{ kind: 'down', nx: 0.25, ny: 0.125, button: 1 }]);
    expect(g.end(at(100, 100, 0.25, 0.125, 900))).toBe('hold');
    expect(sent[1]).toEqual({ kind: 'up', nx: 0.25, ny: 0.125, button: 1 });
  });

  it('moving after the hold drags, throttled, and lets go where the finger is (clamped to the screen)', () => {
    const { g, sent } = gesture(at(100, 100, 0.25, 0.125, 0));
    vi.advanceTimersByTime(LONG_PRESS_MS);
    g.move(at(150, 150, 0.375, 0.1875, 500));
    g.move(at(160, 160, 0.4, 0.2, 520));
    g.move(at(200, 200, 0.5, 0.25, 560));
    g.move(at(500, 900, 1.2, 1.1, 600, false));
    expect(sent.map((m) => m.kind)).toEqual(['down', 'move', 'move']);
    expect(sent[1]).toEqual({ kind: 'move', nx: 0.375, ny: 0.1875 });
    expect(sent[2]).toEqual({ kind: 'move', nx: 0.5, ny: 0.25 });
    expect(g.end(null)).toBe('hold');
    expect(sent[3]).toEqual({ kind: 'up', nx: 1, ny: 1, button: 1 });
  });

  it('moving first is a scroll and never turns into a long press', () => {
    const phone = gesture(at(100, 400, 0.25, 0.5, 0));
    phone.g.move(at(100, 300, 0.25, 0.375, 50));
    vi.advanceTimersByTime(2000);
    expect(phone.sent).toEqual([]);
    expect(phone.g.end(at(100, 300, 0.25, 0.375, 2000))).toBe('scroll');
    // Phone: one wheel event on release (finger up 100px, content down 100/800)
    expect(phone.sent).toEqual([{ kind: 'wheel', nx: 0.25, ny: 0.5, dy: 0.125 }]);

    const desk = gesture(at(100, 400, 0.25, 0.5, 0), { deviceScreen: false });
    desk.g.move(at(100, 380, 0.25, 0.475, 50));
    desk.g.move(at(100, 360, 0.25, 0.45, 100));
    expect(desk.sent.map((m) => m.kind)).toEqual(['wheel', 'wheel']);
    expect(desk.g.end(at(100, 360, 0.25, 0.45, 110))).toBe('scroll');
    vi.advanceTimersByTime(2000);
    expect(desk.sent.every((m) => m.kind === 'wheel')).toBe(true);
  });

  it('a box that does not take press (old boxd) only ever taps and scrolls', () => {
    const { g, sent } = gesture(at(100, 100, 0.25, 0.125, 0), { press: false });
    vi.advanceTimersByTime(5000);
    expect(g.isHeld).toBe(false);
    expect(g.end(at(100, 100, 0.25, 0.125, 5000))).toBe('tap');
    expect(sent).toEqual([]);
  });

  it('a press that starts outside the screen is not held', () => {
    const { g, sent } = gesture(at(5, 5, -0.1, 0.5, 0, false));
    vi.advanceTimersByTime(1000);
    expect(sent).toEqual([]);
    expect(g.end(null)).toBe('tap');
  });

  it('cancel lets go of a held finger, and stops a pending hold', () => {
    const held = gesture(at(100, 100, 0.25, 0.125, 0));
    vi.advanceTimersByTime(LONG_PRESS_MS);
    held.g.move(at(200, 200, 0.5, 0.25, 600));
    held.g.cancel();
    expect(held.sent.at(-1)).toEqual({ kind: 'up', nx: 0.5, ny: 0.25, button: 1 });
    held.g.cancel();
    expect(held.sent.filter((m) => m.kind === 'up')).toHaveLength(1);

    const pending = gesture(at(100, 100, 0.25, 0.125, 0));
    pending.g.cancel();
    vi.advanceTimersByTime(1000);
    expect(pending.sent).toEqual([]);
  });

  it('a rotated screen scrolls with the finger moving sideways', () => {
    const { g, sent } = gesture(at(300, 100, 0.25, 0.5, 0), { rotated: true });
    g.move(at(200, 100, 0.25, 0.375, 50));
    g.end(null);
    expect(sent).toEqual([{ kind: 'wheel', nx: 0.25, ny: 0.5, dy: -0.125 }]);
  });
});
