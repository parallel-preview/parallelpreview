import type { InputMessage } from '../api/types';

export interface FramePoint {
  nx: number;
  ny: number;
  inside: boolean;
  drawW: number;
  drawH: number;
}

export interface Rect {
  left: number;
  top: number;
  width: number;
  height: number;
}

// The screen is an object-fit: contain <img> with letterboxing: compute the actual drawn area first, then map to frame-relative coordinates (0..1).
// Relative coordinates are immune to scaling, DPR and stale frames during resolution changes; the box multiplies them back by its own screen size.
// rotated: the screen is turned 90 degrees clockwise (upright phone, fullscreen landscape screen), and rect is the rotated bounding box;
// the screen's top-left is at the rect's top-right; screen-right is viewport-down and screen-down is viewport-left.
export function mapPointToFrame(
  rect: Rect,
  natural: { width: number; height: number },
  clientX: number,
  clientY: number,
  rotated = false,
): FramePoint | null {
  if (rotated) {
    return mapPointToFrame({ left: 0, top: 0, width: rect.height, height: rect.width }, natural, clientY - rect.top, rect.left + rect.width - clientX);
  }
  if (!natural.width || !natural.height) return null;
  if (rect.width < 2 || rect.height < 2) return null;
  const scale = Math.min(rect.width / natural.width, rect.height / natural.height);
  const drawW = natural.width * scale;
  const drawH = natural.height * scale;
  const offX = rect.left + (rect.width - drawW) / 2;
  const offY = rect.top + (rect.height - drawH) / 2;
  const nx = (clientX - offX) / drawW;
  const ny = (clientY - offY) / drawH;
  return { nx, ny, drawW, drawH, inside: nx >= 0 && ny >= 0 && nx <= 1 && ny <= 1 };
}

export function clamp01(value: number): number {
  return Math.min(1, Math.max(0, value));
}

// PointerEvent.button (0 left / 1 middle / 2 right) -> X11 button number (1 left / 2 middle / 3 right)
export function buttonFromPointer(button: number): 1 | 2 | 3 {
  if (button === 2) return 3;
  if (button === 1) return 2;
  return 1;
}

export const MODIFIER_KEYS = new Set(['Shift', 'Control', 'Alt', 'Meta', 'CapsLock', 'NumLock', 'ScrollLock', 'Fn', 'Hyper', 'Super', 'OS']);

export interface KeyLike {
  key: string;
  metaKey?: boolean;
  ctrlKey?: boolean;
  altKey?: boolean;
  shiftKey?: boolean;
  isComposing?: boolean;
}

// Keyboard event -> input message. A single printable character without Ctrl/Alt/Meta -> text; anything else -> key (with modifiers); modifiers alone or composing -> null.
export function keyEventToInput(event: KeyLike): InputMessage | null {
  if (event.isComposing) return null;
  if (MODIFIER_KEYS.has(event.key)) return null;
  const modifiers: Array<'Control' | 'Alt' | 'Shift' | 'Meta'> = [];
  if (event.ctrlKey) modifiers.push('Control');
  if (event.altKey) modifiers.push('Alt');
  if (event.metaKey) modifiers.push('Meta');
  const printable = event.key.length === 1;
  if (printable && modifiers.length === 0) {
    return { kind: 'text', text: event.key };
  }
  if (event.shiftKey && !printable) modifiers.push('Shift');
  return modifiers.length > 0
    ? { kind: 'key', key: event.key, modifiers }
    : { kind: 'key', key: event.key };
}

// WheelEvent.deltaMode: 0 px, 1 line (about 16px), 2 page (uses the drawn area's height)
export function wheelDeltaToPixels(deltaY: number, deltaMode: number, drawH: number): number {
  if (deltaMode === 1) return deltaY * 16;
  if (deltaMode === 2) return deltaY * drawH;
  return deltaY;
}

export function pasteShortcut(event: KeyLike, isMac: boolean): boolean {
  const mod = isMac ? event.metaKey : event.ctrlKey;
  return !!mod && !event.altKey && event.key.toLowerCase() === 'v';
}
