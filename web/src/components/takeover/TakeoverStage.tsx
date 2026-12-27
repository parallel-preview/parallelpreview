import { useCallback, useEffect, useImperativeHandle, useRef, useState, type ReactNode, type RefObject, forwardRef } from 'react';
import { loadNative } from '../../host/native';
import { useTranslation } from '../../i18n/react';
import { Button } from '../../shell';
import type { InputMessage } from '../../api/types';
import { bridge, currentPlatform, hasTouch, isCapacitor, isMacOS } from '../../lib/platform';
import {
  buttonFromPointer,
  clamp01,
  keyEventToInput,
  mapPointToFrame,
  pasteShortcut,
  wheelDeltaToPixels,
  type FramePoint,
} from '../../lib/takeoverInput';
import { FingerGesture, type PointerSample } from '../../lib/takeoverGesture';
import { ScreenView } from '../boxes/ScreenView';
import { frameSize } from '../../shell';
import './TakeoverStage.css';

// Sentinel for the hidden input: the value always holds one space, so Backspace on an Android soft keyboard can fire deleteContentBackward.
const IME_SENTINEL = ' ';
const MOVE_THROTTLE_MS = 50;
const WHEEL_THROTTLE_MS = 30;
// Width of that box while composing on a computer; matches .tk-ime-composing in TakeoverStage.css
const DESK_IME_WIDTH = 240;
// After a finger taps the screen, how long to wait for the box to report whether the tapped spot accepts typing (from the tap to the box's input method switching focus and reporting back, normally one or two hundred ms).
// If nothing new arrives in that time and the box still says it accepts typing (the same field tapped again, e.g. after pressing "Done"), bring the dismissed keyboard back.
const REOPEN_AFTER_TAP_MS = 500;

// How the phone's soft keyboard is opened and closed outside the tap itself (the box's report arrives asynchronously):
// Android (Chrome, WebView) has the VirtualKeyboard API: the input sets virtualkeyboardpolicy=manual, focusing doesn't open the keyboard, only show() / hide() do;
// iPhone doesn't: focus stays on the hidden input, switching inputmode from none to text brings the keyboard up and back to none dismisses it (tested in WKWebView).
interface VirtualKeyboardLike { show: () => void; hide: () => void }
const virtualKeyboard: VirtualKeyboardLike | undefined = typeof navigator !== 'undefined'
  ? (navigator as Navigator & { virtualKeyboard?: VirtualKeyboardLike }).virtualKeyboard
  : undefined;

// The Android app shell also asks the native side to open and close the keyboard: whether WebView's VirtualKeyboard.show() works depends on the OS version, and older WebViews lack the API.
// Calling both doesn't open it twice. iOS's Keyboard.show isn't implemented, so it isn't called.
function nativeKeyboard(open: boolean): void {
  if (currentPlatform !== 'android') return;
  void loadNative()
    .then(({ Keyboard }) => (open ? Keyboard.show() : Keyboard.hide()))
    .catch(() => { /* not the app shell, or the plugin isn't there */ });
}

// Read this device's clipboard: the desktop app goes through the bridge, the mobile app through native Clipboard, browsers through navigator.clipboard
// (Android Chrome asks for clipboard permission the first time; iPhone first shows a "Paste" button to tap). Throws if it can't read.
async function readClipboardText(): Promise<string> {
  const b = bridge();
  if (b) return b.readClipboardText();
  if (isCapacitor) {
    const { Clipboard } = await loadNative();
    const read = await Clipboard.read();
    return typeof read?.value === 'string' ? read.value : '';
  }
  return navigator.clipboard.readText();
}

export interface TakeoverStageHandle {
  focus: () => void;
  toggleSoftKeyboard: () => void;
  // Explicitly show or hide the soft keyboard. The keyboard button uses this: on iPhone, tapping a button blurs the input first,
  // so by click time "is it open?" already reads closed and a toggle would bring it back; so the button records the state on press and does the opposite on release.
  setSoftKeyboard: (open: boolean) => void;
  softKeyboardOpen: boolean;
  // Paste button: types the text from this device's clipboard into the focused field in the box. The phone or computer in the box has its own clipboard,
  // so long-pressing a field there can't paste what the person copied on their own phone. Returns true once sent.
  pasteFromDevice: () => Promise<boolean>;
}

interface Props {
  deviceScreen?: boolean;
  frameUrl: string | null;
  // With H.264 the screen is on this canvas; only one of the two exists.
  frameCanvas?: HTMLCanvasElement | null;
  frameCount?: number;
  waitingLabel: ReactNode;
  sendInput: (message: InputMessage) => void;
  interactive: boolean;
  onSoftKeyboardChange?: (open: boolean) => void;
  onFocusChange?: (focused: boolean) => void;
  imgRef?: RefObject<HTMLImageElement | HTMLCanvasElement | null>;
  onViewAspect?: (ratio: number) => void;
  // Full screen: if the container is portrait and the screen landscape, rotate 90 degrees to fill it, and send taps and swipes mapped back through the rotation
  rotateToFit?: boolean;
  // Called whenever the size of the screen area (CSS pixels) changes: during takeover the box's screen is resized to match
  onStageSize?: (width: number, height: number) => void;
  // Whether the tapped spot in the box is a field that accepts typing (useTakeoverSession.boxEditable). With finger input the soft keyboard opens and closes by this;
  // after the keyboard button is pressed, the button wins until the box changes its answer.
  boxEditable?: boolean;
  // The box understands press and release (useTakeoverSession.pressInput): holding a finger is a long press, holding and moving is a drag, and a desktop mouse can drag.
  // Older boxes don't, so only taps and swipes are sent.
  pressInput?: boolean;
  zoomable?: boolean;
  // A finger held on the screen (long press): on a phone this usually means wanting to paste, so the button bar highlights the paste button (useTakeoverControls.hintPaste).
  onHold?: () => void;
}

export const TakeoverStage = forwardRef<TakeoverStageHandle, Props>(function TakeoverStage(
  { frameUrl, frameCanvas = null, frameCount = 0, deviceScreen = false, waitingLabel, sendInput, interactive, onSoftKeyboardChange, onFocusChange, imgRef: externalImgRef, onViewAspect, rotateToFit = false, onStageSize, boxEditable = false, pressInput = false, zoomable = false, onHold },
  ref,
) {
  const { t } = useTranslation();
  const [zoom, setZoom] = useState(1);
  const [pan, setPan] = useState({ x: 0, y: 0 });
  const touches = useRef(new Map<number, { x: number; y: number }>());
  const pinch = useRef<{ distance: number; x: number; y: number; zoom: number; pan: { x: number; y: number } } | null>(null);
  const stageRef = useRef<HTMLDivElement>(null);
  const localImgRef = useRef<HTMLImageElement | HTMLCanvasElement | null>(null);
  const imgRef = externalImgRef ?? localImgRef;
  const viewportRef = useRef<HTMLDivElement>(null);
  const imeRef = useRef<HTMLTextAreaElement>(null);
  const composingRef = useRef(false);
  // A click on the screen on a computer: typing also goes through the hidden input, so input methods such as Zhuyin and Cangjie can compose (no IME appears while focus is on a non-editable div).
  // It shares the box with the phone's soft keyboard, and this flag tells them apart: here the soft keyboard doesn't count as open, and keys are sent by the screen's own rules.
  const deskTypingRef = useRef(false);
  const kbOpenRef = useRef(false);
  const kbToggleIntentRef = useRef(false);
  const boxEditableRef = useRef(boxEditable);
  // Number of times the box changed its answer (typing allowed / not): whether something new arrived after the tap
  const imeSeqRef = useRef(0);
  const reopenTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const lastMoveTs = useRef(0);
  // Wheel input is accumulated before sending, like touch: one scroll fires dozens of wheel events, and one message per event would jam the box's end.
  const wheelRef = useRef({ dy: 0, lastSend: 0, timer: 0 as number | ReturnType<typeof setTimeout> });
  // One finger (or a mouse pressed on a phone screen) from press to release; touch says whether it is a real finger (whether to bring the keyboard back after a tap)
  const fingerRef = useRef<{ id: number; touch: boolean; gesture: FingerGesture } | null>(null);
  // The mouse button held on a desktop screen: moves before release are a drag
  const mouseRef = useRef<{ id: number; button: 1 | 2 | 3; last: FramePoint } | null>(null);
  const rippleSeq = useRef(0);
  const [ripples, setRipples] = useState<{ id: number; x: number; y: number; dead: boolean }[]>([]);
  const [kbOpen, setKbOpen] = useState(false);
  const [deskComposing, setDeskComposing] = useState(false);

  const showRipple = useCallback((x: number, y: number, dead: boolean) => {
    const id = ++rippleSeq.current;
    setRipples((rs) => [...rs.slice(-4), { id, x, y, dead }]);
    setTimeout(() => setRipples((rs) => rs.filter((r) => r.id !== id)), 500);
  }, []);

  const resetIme = useCallback(() => {
    const ta = imeRef.current;
    if (!ta) return;
    ta.value = IME_SENTINEL;
    try { ta.setSelectionRange(IME_SENTINEL.length, IME_SENTINEL.length); } catch { /* ignore */ }
  }, []);

  // focusDeskTyping — on a computer, put typing focus on the hidden input and move it to where the click landed, so the composing text and candidate window appear there.
  const focusDeskTyping = useCallback((clientX?: number, clientY?: number) => {
    const ta = imeRef.current;
    const stage = stageRef.current;
    if (!ta || !stage) return;
    if (clientX !== undefined && clientY !== undefined) {
      const r = stage.getBoundingClientRect();
      ta.style.left = `${Math.max(8, Math.min(clientX - r.left - 8, r.width - DESK_IME_WIDTH - 8))}px`;
      ta.style.top = `${Math.max(8, Math.min(clientY - r.top + 14, r.height - 48))}px`;
    }
    deskTypingRef.current = true;
    if (document.activeElement !== ta) ta.focus({ preventScroll: true });
  }, []);

  // Typing focus: on phones, the screen itself until it has been tapped; on computers, the hidden input. After a phone has tapped the screen, focus is already on the hidden input
  // (keyboard dismissed); don't steal it, so the keyboard can be brought up once the box says it accepts typing.
  const focusTyping = useCallback(() => {
    if (kbOpenRef.current) return;
    if (hasTouch && document.activeElement === imeRef.current && !deskTypingRef.current) return;
    if (hasTouch) stageRef.current?.focus();
    else focusDeskTyping();
  }, [focusDeskTyping]);

  const isRotated = useCallback(() => !!imgRef.current?.closest('[data-rotated]'), [imgRef]);

  // When only the content area of the screen is enlarged, a tap outside it (the hidden part) doesn't count as a tap on the screen.
  const pointFromEvent = useCallback((e: { clientX: number; clientY: number }): FramePoint | null => {
    const img = imgRef.current;
    if (!img) return null;
    const point = mapPointToFrame(img.getBoundingClientRect(), frameSize(img), e.clientX, e.clientY, isRotated());
    const view = viewportRef.current?.getBoundingClientRect();
    if (!point || !view) return point;
    const visible = e.clientX >= view.left && e.clientX <= view.right && e.clientY >= view.top && e.clientY <= view.bottom;
    return visible ? point : { ...point, inside: false };
  }, [imgRef, isRotated]);

  const sendClick = useCallback((cx: number, cy: number, button: 1 | 2 | 3, p: FramePoint | null) => {
    showRipple(cx, cy, !p?.inside);
    if (p?.inside) sendInput({ kind: 'click', nx: p.nx, ny: p.ny, button });
  }, [sendInput, showRipple]);

  const sample = useCallback((e: { clientX: number; clientY: number }): PointerSample => (
    { clientX: e.clientX, clientY: e.clientY, pt: pointFromEvent(e), at: Date.now() }
  ), [pointFromEvent]);

  // Anything held must be released: when the system takes the finger away, the screen becomes inoperable or closes, the finger or mouse button on the box's end must not stay pressed.
  const releaseHeld = useCallback(() => {
    fingerRef.current?.gesture.cancel();
    fingerRef.current = null;
    const m = mouseRef.current;
    mouseRef.current = null;
    if (m) sendInput({ kind: 'up', nx: clamp01(m.last.nx), ny: clamp01(m.last.ny), button: m.button });
  }, [sendInput]);

  useEffect(() => {
    if (!interactive) releaseHeld();
  }, [interactive, releaseHeld]);

  useEffect(() => releaseHeld, [releaseHeld]);

  const sendText = useCallback(async (text: string) => {
    if (text) sendInput({ kind: 'text', text });
  }, [sendInput]);

  const pasteFromClipboard = useCallback(async (): Promise<boolean> => {
    try {
      const text = await readClipboardText();
      if (!text) return false;
      sendInput({ kind: 'text', text });
      return true;
    } catch {
      // Clipboard permission denied → don't send
      return false;
    }
  }, [sendInput]);

  const markKeyboard = useCallback((open: boolean) => {
    if (kbOpenRef.current === open) return;
    kbOpenRef.current = open;
    setKbOpen(open);
    onSoftKeyboardChange?.(open);
  }, [onSoftKeyboardChange]);

  // showSoftKeyboard — opening or closing the phone's soft keyboard keeps focus on the hidden input either way: when the box later says it accepts typing, the keyboard comes up without another tap.
  const showSoftKeyboard = useCallback((open: boolean) => {
    const ta = imeRef.current;
    if (!ta) return;
    if (open) {
      // Clicked with a mouse (the box is already the desktop typing focus): release it first, then focus for the soft keyboard
      if (deskTypingRef.current) ta.blur();
      if (!virtualKeyboard) ta.inputMode = 'text';
      if (document.activeElement !== ta) ta.focus();
      virtualKeyboard?.show();
      nativeKeyboard(true);
      markKeyboard(true);
      return;
    }
    if (virtualKeyboard) virtualKeyboard.hide();
    else ta.inputMode = 'none';
    nativeKeyboard(false);
    markKeyboard(false);
  }, [markKeyboard]);

  const cancelReopen = useCallback(() => {
    if (reopenTimer.current) clearTimeout(reopenTimer.current);
    reopenTimer.current = null;
  }, []);

  // Keyboard button: open is just open; closing also drops focus (the most reliable way to dismiss), and the next finger tap on the screen takes it back.
  const setSoftKeyboard = useCallback((open: boolean) => {
    const ta = imeRef.current;
    if (!ta) return;
    cancelReopen();
    if (!open) {
      if (document.activeElement === ta) ta.blur();
      markKeyboard(false);
      return;
    }
    if (kbOpenRef.current && document.activeElement === ta) return;
    showSoftKeyboard(true);
  }, [cancelReopen, markKeyboard, showSoftKeyboard]);

  // A finger tapped the screen: the box says it accepts typing but the keyboard is dismissed ("Done" was pressed and the same field tapped again, so the box's focus didn't change and it won't report again);
  // wait a moment to see whether the box changes its answer; if not, bring the keyboard back. Tapping elsewhere makes the box say typing isn't accepted, so nothing is shown.
  const scheduleReopen = useCallback(() => {
    cancelReopen();
    if (!boxEditableRef.current || kbOpenRef.current) return;
    const seq = imeSeqRef.current;
    reopenTimer.current = setTimeout(() => {
      reopenTimer.current = null;
      if (seq !== imeSeqRef.current || !boxEditableRef.current || kbOpenRef.current) return;
      if (document.activeElement !== imeRef.current || deskTypingRef.current) return;
      showSoftKeyboard(true);
    }, REOPEN_AFTER_TAP_MS);
  }, [cancelReopen, showSoftKeyboard]);

  // On phones, focusing the hidden input doesn't open the keyboard: showSoftKeyboard opens and closes it (see the notes on virtualKeyboard).
  useEffect(() => {
    const ta = imeRef.current;
    if (!ta || !hasTouch) return;
    if (virtualKeyboard) ta.setAttribute('virtualkeyboardpolicy', 'manual');
    else ta.inputMode = 'none';
  }, []);

  // The box changed its answer: a typing field brings up the keyboard, anything else dismisses it. Only followed while the person uses fingers (focus on the hidden input, not mouse typing);
  // computers have a physical keyboard, so it is ignored there. This is also when a keyboard-button override goes back to following the box.
  useEffect(() => {
    if (boxEditableRef.current === boxEditable) return;
    boxEditableRef.current = boxEditable;
    imeSeqRef.current += 1;
    cancelReopen();
    const ta = imeRef.current;
    if (!interactive || !ta || document.activeElement !== ta || deskTypingRef.current) return;
    if (boxEditable !== kbOpenRef.current) showSoftKeyboard(boxEditable);
  }, [boxEditable, interactive, cancelReopen, showSoftKeyboard]);

  useEffect(() => cancelReopen, [cancelReopen]);

  useImperativeHandle(ref, () => ({
    focus: focusTyping,
    toggleSoftKeyboard: () => setSoftKeyboard(!kbOpenRef.current),
    setSoftKeyboard,
    get softKeyboardOpen() { return kbOpenRef.current; },
    pasteFromDevice: pasteFromClipboard,
  }), [focusTyping, setSoftKeyboard, pasteFromClipboard]);

  // Tell the parent the size of the screen area (during takeover the box's screen follows). While the soft keyboard is open the area is only temporarily shorter
  // (Android and iOS apps shrink the web page), so it isn't followed; once dismissed it returns to the original size.
  useEffect(() => {
    const el = stageRef.current;
    if (!el || !onStageSize) return;
    let lastW = 0;
    const measure = () => {
      const w = el.clientWidth;
      const h = el.clientHeight;
      if (!w || !h) return;
      if (kbOpenRef.current && w === lastW) return;
      lastW = w;
      onStageSize(w, h);
    };
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(el);
    return () => observer.disconnect();
  }, [onStageSize]);

  useEffect(() => {
    if (interactive) focusTyping();
  }, [interactive, focusTyping]);

  return (
    <div
      ref={stageRef}
      className="tk-stage"
      tabIndex={interactive ? 0 : -1}
      role="application"
      aria-label={t('takeoverStageLabel')}
      data-testid="takeover-stage"
      onFocus={() => onFocusChange?.(true)}
      onBlur={(e) => {
        if (e.relatedTarget === imeRef.current) return;
        onFocusChange?.(false);
      }}
      onPointerDown={(e) => {
        if (!interactive) return;
        e.preventDefault();
        if (zoomable && e.pointerType === 'touch') {
          touches.current.set(e.pointerId, { x: e.clientX, y: e.clientY });
          try { e.currentTarget.setPointerCapture(e.pointerId); } catch { /* ignore */ }
          if (touches.current.size === 2) {
            releaseHeld();
            const [a, b] = [...touches.current.values()];
            pinch.current = { distance: Math.max(1, Math.hypot(a.x - b.x, a.y - b.y)), x: (a.x + b.x) / 2, y: (a.y + b.y) / 2, zoom, pan };
            return;
          }
          if (pinch.current) return;
        }
        if (!e.isPrimary) return;
        const touch = e.pointerType === 'touch';
        if (touch) {
          // Typing focus always goes to the hidden input (focusing doesn't open the keyboard on phones): so the keyboard can be brought up when the box later says the tap hit an input field;
          // iPhone only opens the keyboard for focus taken during the tap itself, and the box's report arrives one or two hundred ms later, too late to focus then.
          const ta = imeRef.current;
          if (ta) {
            if (deskTypingRef.current) { deskTypingRef.current = false; setDeskComposing(false); }
            if (document.activeElement !== ta) ta.focus({ preventScroll: true });
          }
        } else if (kbOpenRef.current) imeRef.current?.focus(); else focusDeskTyping(e.clientX, e.clientY);
        // Fingers, and a mouse on a phone screen (when the box understands press and hold): only on release or once the hold completes is it known whether it was a tap, swipe or long press
        if (touch || (deviceScreen && pressInput)) {
          fingerRef.current?.gesture.cancel();
          fingerRef.current = {
            id: e.pointerId,
            touch,
            gesture: new FingerGesture(sample(e), {
              send: sendInput,
              deviceScreen,
              press: pressInput,
              rotated: isRotated(),
              onHold: (s) => { showRipple(s.clientX, s.clientY, false); if (touch) onHold?.(); },
            }),
          };
          try { (e.currentTarget as HTMLElement).setPointerCapture(e.pointerId); } catch { /* ignore */ }
          return;
        }
        const p = pointFromEvent(e);
        const button = buttonFromPointer(e.button);
        if (!pressInput) {
          sendClick(e.clientX, e.clientY, button, p);
          return;
        }
        // A desktop mouse: press holds and release releases; moving while held is a drag
        showRipple(e.clientX, e.clientY, !p?.inside);
        if (!p?.inside) return;
        mouseRef.current = { id: e.pointerId, button, last: p };
        try { (e.currentTarget as HTMLElement).setPointerCapture(e.pointerId); } catch { /* ignore */ }
        sendInput({ kind: 'down', nx: p.nx, ny: p.ny, button });
      }}
      onPointerMove={(e) => {
        if (!interactive) return;
        if (zoomable && e.pointerType === 'touch' && touches.current.has(e.pointerId)) {
          touches.current.set(e.pointerId, { x: e.clientX, y: e.clientY });
          const start = pinch.current;
          if (start) {
            if (touches.current.size === 2) {
              const [a, b] = [...touches.current.values()];
              setZoom(Math.max(1, Math.min(4, start.zoom * Math.hypot(a.x - b.x, a.y - b.y) / start.distance)));
              setPan({ x: start.pan.x + (a.x + b.x) / 2 - start.x, y: start.pan.y + (a.y + b.y) / 2 - start.y });
            }
            return;
          }
        }
        const f = fingerRef.current;
        if (f && f.id === e.pointerId) {
          f.gesture.move(sample(e));
          return;
        }
        if (e.pointerType === 'touch') return;
        const now = Date.now();
        if (now - lastMoveTs.current < MOVE_THROTTLE_MS) return;
        const p = pointFromEvent(e);
        const m = mouseRef.current;
        if (m && m.id === e.pointerId) {
          // Dragging outside the screen while held still sends (clamped to the edge); released only on release
          if (!p) return;
          lastMoveTs.current = now;
          m.last = p;
          sendInput({ kind: 'move', nx: clamp01(p.nx), ny: clamp01(p.ny) });
          return;
        }
        if (!p?.inside) return;
        lastMoveTs.current = now;
        sendInput({ kind: 'move', nx: p.nx, ny: p.ny });
      }}
      onPointerUp={(e) => {
        if (!interactive) return;
        touches.current.delete(e.pointerId);
        if (pinch.current) {
          if (touches.current.size === 0) pinch.current = null;
          return;
        }
        const f = fingerRef.current;
        if (f && f.id === e.pointerId) {
          fingerRef.current = null;
          if (f.gesture.end(sample(e)) !== 'tap') return;
          const { clientX, clientY, pt } = f.gesture.start;
          sendClick(clientX, clientY, 1, pt);
          if (f.touch && pt?.inside) scheduleReopen();
          return;
        }
        const m = mouseRef.current;
        if (!m || m.id !== e.pointerId) return;
        mouseRef.current = null;
        const p = pointFromEvent(e) ?? m.last;
        sendInput({ kind: 'up', nx: clamp01(p.nx), ny: clamp01(p.ny), button: m.button });
      }}
      onPointerCancel={(e) => {
        touches.current.delete(e.pointerId);
        if (touches.current.size === 0) pinch.current = null;
        releaseHeld();
      }}
      onWheel={(e) => {
        if (!interactive) return;
        const p = pointFromEvent(e);
        if (!p?.inside) return;
        const w = wheelRef.current;
        w.dy += wheelDeltaToPixels(e.deltaY, e.deltaMode, p.drawH) / p.drawH;
        const flush = () => {
          clearTimeout(w.timer as ReturnType<typeof setTimeout>);
          w.timer = 0;
          if (!w.dy) return;
          w.lastSend = Date.now();
          sendInput({ kind: 'wheel', nx: p.nx, ny: p.ny, dy: w.dy });
          w.dy = 0;
        };
        if (Date.now() - w.lastSend >= WHEEL_THROTTLE_MS) flush();
        else if (!w.timer) w.timer = setTimeout(flush, WHEEL_THROTTLE_MS);
      }}
      onContextMenu={(e) => e.preventDefault()}
      onKeyDown={(e) => {
        if (!interactive) return;
        if (e.nativeEvent.isComposing) return;
        if (pasteShortcut(e, isMacOS)) {
          e.preventDefault();
          void pasteFromClipboard();
          return;
        }
        const message = keyEventToInput(e);
        if (!message) return;
        e.preventDefault();
        sendInput(message);
      }}
      onPaste={(e) => {
        if (!interactive) return;
        const text = e.clipboardData?.getData('text');
        if (text) {
          e.preventDefault();
          void sendText(text);
        }
      }}
    >
      <textarea
        ref={imeRef}
        className={deskComposing ? 'tk-ime tk-ime-composing' : 'tk-ime'}
        data-testid="takeover-ime"
        autoCapitalize="none"
        autoCorrect="off"
        autoComplete="off"
        spellCheck={false}
        aria-hidden="true"
        tabIndex={-1}
        // Focusing alone doesn't count as the keyboard being open (focusing doesn't open it on phones); showSoftKeyboard records open/closed
        onFocus={resetIme}
        onBlur={(e) => {
          setDeskComposing(false);
          if (deskTypingRef.current) { deskTypingRef.current = false; return; }
          // The keyboard went away together with focus ("Done" on the iPhone keyboard, or a tap elsewhere on the page). The next focus won't open the keyboard at first.
          if (hasTouch && !virtualKeyboard) e.currentTarget.inputMode = 'none';
          markKeyboard(false);
        }}
        onCompositionStart={() => { composingRef.current = true; if (deskTypingRef.current) setDeskComposing(true); }}
        onCompositionEnd={(e) => {
          composingRef.current = false;
          setDeskComposing(false);
          if (e.data) sendInput({ kind: 'text', text: e.data });
          resetIme();
        }}
        onKeyDown={(e) => {
          e.stopPropagation();
          // The input method is composing (keyCode 229 is a key taken by the IME): leave keys to the IME, composed text is sent on compositionend
          if (e.nativeEvent.isComposing || e.keyCode === 229) return;
          if (deskTypingRef.current) {
            // A computer keyboard sends keys like the screen itself does, including Ctrl / ⌘ combinations and Shift+Tab
            if (pasteShortcut(e, isMacOS)) {
              e.preventDefault();
              void pasteFromClipboard();
              return;
            }
            const message = keyEventToInput(e);
            if (!message) return;
            e.preventDefault();
            sendInput(message);
            return;
          }
          if (['ArrowUp', 'ArrowDown', 'ArrowLeft', 'ArrowRight', 'Tab', 'Escape'].includes(e.key)) {
            e.preventDefault();
            sendInput({ kind: 'key', key: e.key });
          }
        }}
        onPaste={(e) => {
          e.stopPropagation();
          const text = e.clipboardData?.getData('text');
          if (text) { e.preventDefault(); sendInput({ kind: 'text', text }); resetIme(); }
        }}
        onInput={(e) => {
          if (composingRef.current) return;
          const ev = e.nativeEvent as InputEvent;
          const ta = e.currentTarget;
          const inputType = ev.inputType || '';
          if (inputType === 'insertCompositionText' || inputType === 'insertFromComposition') return;
          if (inputType === 'deleteContentBackward' || ta.value.length < IME_SENTINEL.length) {
            sendInput({ kind: 'key', key: 'Backspace' });
            resetIme();
            return;
          }
          if (inputType === 'insertLineBreak' || ev.data === '\n') {
            sendInput({ kind: 'key', key: 'Enter' });
            resetIme();
            return;
          }
          const text = ev.data ?? ta.value.slice(IME_SENTINEL.length);
          if (text) sendInput({ kind: 'text', text });
          resetIme();
        }}
      />
      {/* Takeover is for operating the box: the whole screen is scaled proportionally (object-fit: contain), not the viewing mode's "enlarge only the part with content";
          that would crop large white input fields as blank margins, and the person couldn't tap them */}
      <ScreenView src={frameUrl} canvas={frameCanvas} frameKey={frameCount} fit="screen" imgRef={imgRef} viewportRef={viewportRef} imgTestId="takeover-frame" rotateToFit={rotateToFit} zoom={zoomable ? zoom : 1} pan={pan} onViewAspect={onViewAspect} className="h-full w-full">
        <div className="tk-stage-waiting" data-testid="takeover-waiting">{waitingLabel}</div>
      </ScreenView>
      {zoomable && interactive && (frameUrl || frameCanvas) && (
        <div className="absolute inset-x-3 bottom-3 flex flex-col items-center gap-1 rounded-lg bg-card p-2 shadow-[var(--shadow-l)]" data-testid="takeover-zoom-controls" onPointerDown={(e) => e.stopPropagation()} onKeyDown={(e) => e.stopPropagation()}>
          <div className="text-center text-xs text-muted-foreground">{t('takeoverZoomHint')}</div>
          <div className="flex items-center gap-2">
            <Button variant="outline" className="size-11" aria-label={t('takeoverZoomOut')} disabled={zoom <= 1} onClick={() => setZoom((v) => Math.max(1, v / 1.5))} data-testid="takeover-zoom-out">−</Button>
            <Button variant="outline" className="h-11" onClick={() => { setZoom(1); setPan({ x: 0, y: 0 }); }} data-testid="takeover-zoom-reset">{t('takeoverZoomReset')}</Button>
            <Button variant="outline" className="size-11" aria-label={t('takeoverZoomIn')} disabled={zoom >= 4} onClick={() => setZoom((v) => Math.min(4, v * 1.5))} data-testid="takeover-zoom-in">+</Button>
          </div>
        </div>
      )}
      {ripples.map((r) => (
        <span key={r.id} className={`tk-ripple${r.dead ? ' dead' : ''}`} style={{ left: r.x, top: r.y }} />
      ))}
      {hasTouch && kbOpen ? null : null}
    </div>
  );
});
