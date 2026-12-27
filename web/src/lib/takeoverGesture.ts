import type { InputMessage } from '../api/types';
import { clamp01, type FramePoint } from './takeoverInput';

export const TAP_TOLERANCE_PX = 14;
// Held this long without moving or releasing is a long press. If the finger lifts right after, the box keeps a phone press held until the phone
// recognizes it as a long press (boxd's devicePressMinHold), so no extra wait is needed here.
export const LONG_PRESS_MS = 400;
const TOUCH_SCROLL_THROTTLE_MS = 30;
const DRAG_THROTTLE_MS = 50;

export interface PointerSample {
  clientX: number;
  clientY: number;
  // Where this point lands on the box screen; null before the screen appears
  pt: FramePoint | null;
  at: number;
}

export interface FingerGestureOptions {
  send: (message: InputMessage) => void;
  // Phone screens: a swipe is sent as one wheel on release (on a phone one wheel is one whole native swipe; sending while moving jams the box side);
  // desktop screens send while moving.
  deviceScreen: boolean;
  // The box understands press and release (hello's press). Without it there is no long press, only tap and scroll.
  press: boolean;
  // Screen rotated 90 degrees to fill (landscape screen on an upright phone): vertical swipes follow the finger's horizontal movement
  rotated: boolean;
  // Gives on-screen feedback the moment a long press registers
  onHold?: (start: PointerSample) => void;
}

export type GestureEnd = 'tap' | 'scroll' | 'hold';

// FingerGesture: one finger from down to up (a mouse on a phone screen counts as a finger too):
//   released without moving is a tap (end returns tap; the screen sends the click since it also draws the ripple and decides whether to bring the keyboard back);
//   moving first is a scroll, sent as wheel;
//   held for LONG_PRESS_MS without moving is a long press: send down, the finger stays on the box screen, later movement drags (move), release sends up.
export class FingerGesture {
  private moved = false;
  private held = false;
  private timer: ReturnType<typeof setTimeout> | null = null;
  private lastX: number;
  private lastY: number;
  private dragPt: FramePoint | null;
  private pendingDy = 0;
  private lastSend = 0;

  constructor(readonly start: PointerSample, private readonly o: FingerGestureOptions) {
    this.lastX = start.clientX;
    this.lastY = start.clientY;
    this.dragPt = start.pt;
    if (o.press && start.pt?.inside) this.timer = setTimeout(() => this.hold(), LONG_PRESS_MS);
  }

  get isHeld(): boolean {
    return this.held;
  }

  private hold(): void {
    this.timer = null;
    const pt = this.start.pt;
    if (this.moved || !pt) return;
    this.held = true;
    this.o.onHold?.(this.start);
    this.o.send({ kind: 'down', nx: pt.nx, ny: pt.ny, button: 1 });
  }

  private clearTimer(): void {
    if (this.timer) clearTimeout(this.timer);
    this.timer = null;
  }

  move(s: PointerSample): void {
    if (this.held) {
      if (!s.pt) return;
      this.dragPt = s.pt;
      if (s.at - this.lastSend < DRAG_THROTTLE_MS) return;
      this.lastSend = s.at;
      this.o.send({ kind: 'move', nx: clamp01(s.pt.nx), ny: clamp01(s.pt.ny) });
      return;
    }
    if (!this.moved && Math.hypot(s.clientX - this.start.clientX, s.clientY - this.start.clientY) < TAP_TOLERANCE_PX) return;
    this.moved = true;
    this.clearTimer();
    this.pendingDy += this.o.rotated ? this.lastX - s.clientX : s.clientY - this.lastY;
    this.lastX = s.clientX;
    this.lastY = s.clientY;
    if (!this.o.deviceScreen && s.at - this.lastSend >= TOUCH_SCROLL_THROTTLE_MS && this.flushScroll()) this.lastSend = s.at;
  }

  private flushScroll(): boolean {
    const pt = this.start.pt;
    if (!pt || !this.pendingDy) return false;
    this.o.send({ kind: 'wheel', nx: clamp01(pt.nx), ny: clamp01(pt.ny), dy: -this.pendingDy / pt.drawH });
    this.pendingDy = 0;
    return true;
  }

  // end: release. s is the release point (falls back to the last move position if unavailable).
  end(s: PointerSample | null): GestureEnd {
    this.clearTimer();
    if (this.held) {
      this.release(s?.pt ?? this.dragPt);
      return 'hold';
    }
    if (this.moved) {
      // A phone wheel becomes a complete native swipe, not a scroll delta.
      // Send this gesture once on release; dozens of native swipes would
      // queue behind one another and delay the next tap by several seconds.
      this.flushScroll();
      return 'scroll';
    }
    return 'tap';
  }

  // cancel: the system took the finger away (pointercancel), or the screen became inoperable or closed. Anything held must be released, or the box's finger stays down.
  cancel(): void {
    this.clearTimer();
    if (this.held) this.release(this.dragPt);
  }

  private release(pt: FramePoint | null): void {
    this.held = false;
    const p = pt ?? this.start.pt;
    if (p) this.o.send({ kind: 'up', nx: clamp01(p.nx), ny: clamp01(p.ny), button: 1 });
  }
}
