import React, { useEffect, useLayoutEffect, useRef, useState } from 'react';
import { flushSync } from 'react-dom';
import { Button, renderIcon } from './host/ui';
import type { VoiceDictation } from './voiceTypes';
import type { VoiceActivity } from './voiceTypes';
import { hasVoiceConsent } from './voiceConsent';
import { VoiceConsentDialog } from './VoiceConsentDialog';
import { updateReportDraft, type ReportLabel, type ReportSource } from './reportDrafts';
import type { ReviewDictation, ReviewRecorder } from './reviewRecording';
import { VoiceActivityHint } from './VoiceActivityHint';
import { clampPan, fillSize, markPanHintSeen, pointOnImage, readPanHintSeen, reportFit, REPORT_MAX_SCALE, type ReportView, type Size } from './reportView';
import { useReviewTranslation } from './reviewI18n';

type Point = { x: number; y: number };
type Stroke = Point[];
// Text written on the image: x, y is where it was placed on the image (0-1).
type Label = ReportLabel & { id: string };
// Lines and text on the image form one state; Undo restores one state at a time and Redo brings one back.
type Marks = { strokes: Stroke[]; labels: Label[] };
type Tool = 'draw' | 'erase' | 'text';
// How close the eraser must come to a line to remove it, in screen px.
const ERASE_PX = 16;
// A pointer that moves less than this many px is a tap, not a drag.
const TAP_PX = 8;
// On-screen size of text on the image (CSS px): red text with a white halo and no box, readable on any background.
// When saved it is scaled to the image's real resolution, so the saved image matches what was seen. HALO is the halo
// width and also the padding around a text box.
const LABEL_FONT = 12, LABEL_LINE = 16, LABEL_HALO = 2;
const MARK_RED = '#ee3636';
const LABEL_HALO_SHADOW = '0 0 1px #fff, 0 0 2px #fff, 0 0 2px #fff, 0 0 3px #fff';
// All icons in the top toolbar share one size
const TOOL_ICON = { className: 'size-4.5' };
// Bottom inputs (explanation, text on the image): same corner radius as the small buttons beside them
const FIELD = 'rounded-[5px] bg-muted px-3 text-sm';
// Hint floating at the bottom of the image: slides in, holds, fades; total duration per hint (ms)
const HINT_MS = 4000, HINT_FADE_MS = 300;

// A one-line hint floating at the bottom of the drawing area, just above the input, that fades after a moment. At the top
// edge it would cover the top of the screenshot and look stuck there.
function FloatHint({ text, testId, onDone }: { text: string; testId: string; onDone: () => void }) {
  const [leaving, setLeaving] = useState(false);
  useEffect(() => {
    const leave = setTimeout(() => setLeaving(true), HINT_MS - HINT_FADE_MS);
    const done = setTimeout(onDone, HINT_MS);
    return () => { clearTimeout(leave); clearTimeout(done); };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);
  return <div className="pointer-events-none absolute inset-x-0 bottom-2 flex justify-center px-2">
    <span className={`rounded-full bg-black/85 px-3 py-1 text-center text-xs text-white/90 transition-opacity duration-300 ${leaving ? 'opacity-0' : 'animate-in fade-in-0 slide-in-from-bottom-2'}`} data-testid={testId}>{text}</span>
  </div>;
}

// Every stroke is drawn on the same image; a single-point stroke is drawn as a dot.
function strokePoints(stroke: Stroke): Point[] { return stroke.length === 1 ? [stroke[0], stroke[0]] : stroke; }
// How long a stroke is on screen (px)
function strokeLength(stroke: Stroke, rect: { width: number; height: number }) {
  let length = 0;
  for (let i = 1; i < stroke.length; i++) length += Math.hypot((stroke[i].x - stroke[i - 1].x) * rect.width, (stroke[i].y - stroke[i - 1].y) * rect.height);
  return length;
}

// Voice dictation when there is no recording (a screenshot taken separately, e.g. from a draft or the screenshot list):
// the caller wires it to its own transcription and polish (e.g. via the server).
// It is called on every render (it is a hook), so for a given editor it must always be passed or never be passed.
export type ReportDictationHook = (options: { setInput: (text: string) => void; onAudio: (audio: Blob) => void; context: () => { screen: string } }) => VoiceDictation;

// No dictation: typing only.
function useNoDictation(): VoiceDictation {
  return NO_DICTATION;
}
const NO_DICTATION: VoiceDictation = {
  isRecording: false, isPreparing: false, isTranscribing: false, isPolishing: false, livePolishing: false, isVoiceMode: false, activity: 'idle', audioLevels: [], transcript: '', notice: '',
  polished: null,
  startRecording: async () => false, stopForSend: () => {}, stopForInsert: async () => null, discard: () => {}, revertPolish: () => false, dismissPolish: () => {}, abort: () => {},
};

let measureCtx: CanvasRenderingContext2D | null = null;
function labelFont(px: number) { return `600 ${px}px ${getComputedStyle(document.body).fontFamily || 'sans-serif'}`; }
// Line breaking for text on the image: the screen and the saved image share one layout, so they never disagree on line
// count. Text placed on the left half grows rightward, on the right half leftward.
function layoutLabel(label: ReportLabel, imageWidth: number) {
  measureCtx = measureCtx || document.createElement('canvas').getContext('2d');
  const ctx = measureCtx!; ctx.font = labelFont(LABEL_FONT);
  const right = label.x > 0.5;
  const maxWidth = Math.max(LABEL_FONT * 4, (right ? label.x : 1 - label.x) * imageWidth - 2 * LABEL_HALO);
  const lines: string[] = [];
  for (const paragraph of label.text.split('\n')) {
    let line = '';
    for (const char of [...paragraph]) {
      if (line && ctx.measureText(line + char).width > maxWidth) { lines.push(line); line = char.trimStart(); } else line += char;
    }
    lines.push(line);
  }
  const width = Math.max(...lines.map((line) => ctx.measureText(line).width)) + 2 * LABEL_HALO;
  return { lines, width, height: lines.length * LABEL_LINE + 2 * LABEL_HALO, right };
}
// Top-left corner of a text box on the image (CSS px): horizontally anchored at the placed point, vertically centred on
// it, and kept within the image's top and bottom edges.
function labelBox(label: ReportLabel, imageWidth: number, imageHeight: number) {
  const layout = layoutLabel(label, imageWidth);
  const left = label.x * imageWidth - (layout.right ? layout.width : 0);
  const top = Math.max(0, Math.min(imageHeight - layout.height, label.y * imageHeight - layout.height / 2));
  return { ...layout, left, top };
}

// voiceConsentBody: the consent dialog text for first use of voice without a recording (the caller explains where audio
// goes and what context is sent); defaults to a generic sentence.
export function ReportEditor({ image, source, draftKey, reviewId, recorder, onClose, useDictation = useNoDictation, voiceConsentBody }: {
  image: Blob; source: ReportSource; draftKey: string; reviewId?: string; recorder?: ReviewRecorder | null; onClose: () => void;
  useDictation?: ReportDictationHook; voiceConsentBody?: string;
}) {
  const { t } = useReviewTranslation();
  const [url, setUrl] = useState('');
  const [text, setText] = useState(''); const textRef = useRef('');
  const audioRef = useRef<Blob | null>(null);
  const dictation = useRef<ReviewDictation | null>(null);
  const [dictationFailed, setDictationFailed] = useState(false);
  const [dictationActivity, setDictationActivity] = useState<VoiceActivity>('idle');
  const [dictationPolishing, setDictationPolishing] = useState(false);
  const lastSpeech = useRef('');
  // marks: finished lines and text; drawing: the stroke whose finger is still down; history: marks before each change, which
  // Undo restores; future: marks removed by Undo, which Redo restores, cleared on any new change.
  const [marks, setMarks] = useState<Marks>({ strokes: [], labels: [] });
  const { strokes, labels } = marks;
  const [drawing, setDrawing] = useState<Stroke | null>(null);
  const drawStartedAt = useRef(0);
  const [history, setHistory] = useState<Marks[]>([]);
  const [future, setFuture] = useState<Marks[]>([]);
  const [tool, setTool] = useState<Tool>('draw');
  const erasing = tool === 'erase';
  const erasedThisDrag = useRef(false);
  // editing: the text box being typed into; its text is typed in the input at the bottom so the keyboard does not cover it.
  // isNew: just created; removed if left empty, with no Undo step. original: the text before editing an existing box; no
  // Undo step if unchanged.
  const [editing, setEditing] = useState<{ id: string; isNew: boolean; original: string } | null>(null);
  const labelInput = useRef<HTMLInputElement>(null);
  // The bottom input starts at one line and grows with spoken or typed text up to four lines (then scrolls inside);
  // dictated text scrolls to the latest sentence.
  const explain = useRef<HTMLTextAreaElement>(null);
  useLayoutEffect(() => {
    const el = explain.current;
    if (!el) return;
    el.style.height = 'auto';
    el.style.height = `${el.scrollHeight}px`;
    if (document.activeElement !== el) el.scrollTop = el.scrollHeight;
  }, [text, editing]);
  // In text mode: where the finger went down, or the text box being dragged.
  const textGesture = useRef<{ start: Point; screen: Point; labelId?: string; origin?: Point; moved: boolean } | null>(null);
  const [imageSize, setImageSize] = useState({ width: 0, height: 0 });
  const [view, setView] = useState<ReportView>({ scale: 1, x: 0, y: 0 });
  const [saving, setSaving] = useState(false); const [error, setError] = useState('');
  // The no-microphone notice is amber; only error is red.
  const [notice, setNotice] = useState('');
  const [consent, setConsent] = useState(false);
  const img = useRef<HTMLImageElement>(null);
  // The drawing area takes the height left between the toolbar and the bottom input (reportView.ts):
  //   a wide image fits entirely, never taller than the drawing area (otherwise the wrapper is squashed, the stroke layer
  //   shrinks with it, and lines land above the finger);
  //   an image taller than the drawing area (portrait screenshot, one phone of a draft, a long schema) opens at full
  //   width aligned to the top; drag up with two fingers to see the rest.
  const stage = useRef<HTMLDivElement>(null);
  const [stageSize, setStageSize] = useState<Size>({ width: 0, height: 0 });
  const [natural, setNatural] = useState<Size>({ width: 0, height: 0 });
  useEffect(() => {
    const el = stage.current;
    if (!el) return;
    // contentRect is the content size without padding; observe reports once immediately.
    const observer = new ResizeObserver(([entry]) => setStageSize({ width: entry.contentRect.width, height: entry.contentRect.height }));
    observer.observe(el);
    return () => observer.disconnect();
  }, []);
  const fit = reportFit(natural, stageSize);
  const fill = fillSize(natural, stageSize);
  // At full width the image sits at the top; panning and zooming never move it out of the drawing area
  const placed = (next: ReportView) => fit === 'width' ? clampPan(next, fill, stageSize) : next;
  // When the fit changes (image loaded, drawing area resized), reset to the initial view: the top when at full width
  useEffect(() => { setView({ scale: 1, x: 0, y: 0 }); }, [fit]);
  useEffect(() => { if (fit === 'width') setView((current) => clampPan(current, fill, stageSize)); }, [fit, fill.width, fill.height, stageSize.width, stageSize.height]);
  const [panHint, setPanHint] = useState(() => !readPanHintSeen());
  const panned = () => { if (panHint) { setPanHint(false); markPanHintSeen(); } };
  // The hint (one finger circles, two fingers pan and zoom; it describes gestures, not tools) floats at the bottom of the
  // image only when the editor opens (FloatHint) and fades after a moment. Touching the drawing area or switching tools
  // hides it for the rest of this session, even after undoing everything.
  const [drawHint, setDrawHint] = useState(true);
  // Touching the drawing area or switching tools hides both hints, and the tall-image hint does not follow (if unseen it
  // shows again next time; it counts as seen after one pan).
  const hideHints = () => { setDrawHint(false); setPanHint(false); };
  // With a mouse (desktop), a different set of hints without one-finger/two-finger wording
  const [mouse] = useState(() => typeof window !== 'undefined' && typeof window.matchMedia === 'function' && window.matchMedia('(pointer: fine)').matches);
  // The image's on-screen size (excluding pinch zoom): text box line breaks and positions are based on it.
  useEffect(() => {
    const el = img.current;
    if (!el) return;
    const observer = new ResizeObserver(() => setImageSize({ width: el.clientWidth, height: el.clientHeight }));
    observer.observe(el);
    return () => observer.disconnect();
  }, [url]);
  const pointers = useRef(new Map<number, Point>());
  const pinch = useRef<{ distance: number; center: Point; view: typeof view } | null>(null);
  const setDictatedText = (next: string) => {
    const previous = lastSpeech.current;
    const current = textRef.current;
    const at = previous ? current.lastIndexOf(previous) : -1;
    let merged: string;
    if (at >= 0) merged = current.slice(0, at) + next + current.slice(at + previous.length);
    else {
      // Keep manual corrections; append only words not already dictated.
      let shared = 0;
      while (shared < previous.length && previous[shared] === next[shared]) shared++;
      const added = next.slice(shared).trim();
      merged = added ? [current, added].filter(Boolean).join(' ') : current;
    }
    lastSpeech.current = next;
    textRef.current = merged; setText(merged);
  };
  // On stop (Add to report), polish the spoken text with AI first, then save right away (as when sending, no extra step)
  const voice = useDictation({ setInput: setDictatedText, onAudio: (audio) => { audioRef.current = audio; }, context: () => ({ screen: source.label }) });
  const speechActivity = recorder ? dictationActivity : voice.activity;
  const livePolishing = recorder ? dictationPolishing : voice.livePolishing;
  useEffect(() => {
    if (recorder) {
      if (!recorder.audioAvailable) { setNotice(t(recorder.audioOnly ? 'reviewMicUnavailableAudio' : 'reviewMicUnavailable')); return; }
      dictation.current = recorder.beginDictation(setDictatedText, () => { setDictationFailed(true); }, setDictationActivity, setDictationPolishing);
      return () => { dictation.current?.cancel(); dictation.current = null; };
    }
    // Each screenshot starts listening after the one-time consent.
    if (useDictation === useNoDictation) return;
    if (hasVoiceConsent()) void voice.startRecording();
    else setConsent(true);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [recorder]);
  useEffect(() => { const src = URL.createObjectURL(image); setUrl(src); return () => URL.revokeObjectURL(src); }, [image]);
  // Relative position on the image: getBoundingClientRect already includes zoom and pan, so multiplying by the original
  // size on save gives original image coordinates
  const point = (e: React.PointerEvent): Point => pointOnImage({ x: e.clientX, y: e.clientY }, img.current!.getBoundingClientRect());
  // Remember the state before a change for Undo; a new change discards whatever Undo had removed.
  const remember = (before: Marks) => { setHistory((past) => [...past, before]); setFuture([]); };
  const change = (next: Marks) => { remember(marks); setMarks(next); };
  // Done typing: an empty text box is removed; a new box left empty leaves no Undo step either.
  const finishEditing = () => {
    if (!editing) return;
    const label = labels.find((item) => item.id === editing.id);
    if (label && !label.text.trim()) setMarks((current) => ({ ...current, labels: current.labels.filter((item) => item.id !== editing.id) }));
    if (label && (editing.isNew ? !label.text.trim() : label.text === editing.original)) setHistory((past) => past.slice(0, -1));
    setEditing(null);
  };
  // The current lines and text, excluding the box being typed that is still empty: Undo should never return to an empty box.
  const settled = (): Marks => ({ ...marks, labels: labels.filter((item) => item.id !== editing?.id || item.text.trim()) });
  // Start typing into a text box: open the keyboard as the finger lifts (iOS only opens the keyboard during a user gesture).
  const startEditing = (next: { id: string; isNew: boolean; original: string }) => {
    flushSync(() => setEditing(next));
    labelInput.current?.focus();
  };
  const setLabelText = (id: string, text: string) => setMarks((current) => ({ ...current, labels: current.labels.map((item) => item.id === id ? { ...item, text } : item) }));
  // Erase: remove the lines and text boxes the finger touches; one drag is one step, restored by a single Undo.
  const eraseAt = (e: React.PointerEvent) => {
    const rect = img.current!.getBoundingClientRect(), p = point(e);
    const near = (q: Point) => Math.hypot((q.x - p.x) * rect.width, (q.y - p.y) * rect.height) < ERASE_PX;
    // Text box sizes are in unzoomed image units, so the finger position is converted to the same scale before comparing.
    const zoom = imageSize.width ? rect.width / imageSize.width : 1;
    const touches = (label: Label) => {
      const box = labelBox(label, imageSize.width, imageSize.height), px = p.x * imageSize.width, py = p.y * imageSize.height, pad = ERASE_PX / zoom;
      return px > box.left - pad && px < box.left + box.width + pad && py > box.top - pad && py < box.top + box.height + pad;
    };
    const left = { strokes: strokes.filter((stroke) => !stroke.some(near)), labels: labels.filter((label) => !touches(label)) };
    if (left.strokes.length === strokes.length && left.labels.length === labels.length) return;
    if (erasedThisDrag.current) setMarks(left);
    else { erasedThisDrag.current = true; change(left); }
  };
  const undo = () => { if (!history.length) return; setEditing(null); setFuture((next) => [...next, settled()]); setMarks(history[history.length - 1]); setHistory(history.slice(0, -1)); };
  const redo = () => { if (!future.length) return; setEditing(null); setHistory((past) => [...past, settled()]); setMarks(future[future.length - 1]); setFuture(future.slice(0, -1)); };
  const clearAll = () => { if (strokes.length || labels.length) { setEditing(null); change({ strokes: [], labels: [] }); } };
  const pickTool = (next: Tool) => { finishEditing(); hideHints(); setTool((current) => current === next ? 'draw' : next); };
  // Text mode: tapping an empty spot opens a text box there; tapping a box edits its text, dragging moves it.
  const textDown = (e: React.PointerEvent) => {
    const labelId = (e.target as HTMLElement).closest<HTMLElement>('[data-label-id]')?.dataset.labelId;
    const label = labelId ? labels.find((item) => item.id === labelId) : undefined;
    textGesture.current = { start: point(e), screen: { x: e.clientX, y: e.clientY }, labelId: label?.id, origin: label && { x: label.x, y: label.y }, moved: false };
  };
  const textMove = (e: React.PointerEvent) => {
    const gesture = textGesture.current;
    if (!gesture) return;
    if (!gesture.moved && Math.hypot(e.clientX - gesture.screen.x, e.clientY - gesture.screen.y) < TAP_PX) return;
    if (!gesture.labelId || !gesture.origin) return;
    if (!gesture.moved) { gesture.moved = true; const before = settled(); finishEditing(); remember(before); }
    const p = point(e), x = Math.max(0, Math.min(1, gesture.origin.x + p.x - gesture.start.x)), y = Math.max(0, Math.min(1, gesture.origin.y + p.y - gesture.start.y));
    setMarks((current) => ({ ...current, labels: current.labels.map((item) => item.id === gesture.labelId ? { ...item, x, y } : item) }));
  };
  const textUp = (e: React.PointerEvent) => {
    const gesture = textGesture.current;
    textGesture.current = null;
    if (!gesture || gesture.moved || Math.hypot(e.clientX - gesture.screen.x, e.clientY - gesture.screen.y) >= TAP_PX) return;
    if (gesture.labelId) {
      if (editing?.id === gesture.labelId) { labelInput.current?.focus(); return; }
      const before = settled(), original = labels.find((item) => item.id === gesture.labelId)?.text ?? '';
      finishEditing(); remember(before); startEditing({ id: gesture.labelId, isNew: false, original });
      return;
    }
    const before = settled(), id = crypto.randomUUID();
    finishEditing(); remember(before);
    setMarks((current) => ({ ...current, labels: [...current.labels.filter((item) => item.id !== editing?.id || item.text.trim()), { id, x: gesture.start.x, y: gesture.start.y, text: '' }] }));
    startEditing({ id, isNew: true, original: '' });
  };
  const save = async () => {
    if (saving || voice.isPreparing || voice.isTranscribing || voice.isPolishing || !img.current) return;
    setSaving(true); setError('');
    try {
      let speech: { startMs: number; endMs: number } | undefined;
      if (dictation.current && !dictationFailed) {
        try { speech = await dictation.current.finish(); }
        catch { setDictationFailed(true); }
      } else if (!recorder && voice.isRecording) await voice.stopForInsert();
      voice.dismissPolish();
      const canvas = document.createElement('canvas'); const image = img.current;
      canvas.width = image.naturalWidth; canvas.height = image.naturalHeight;
      const ctx = canvas.getContext('2d')!; ctx.drawImage(image, 0, 0);
      ctx.strokeStyle = '#ee3636'; ctx.lineWidth = Math.max(3, canvas.width / 110); ctx.lineCap = 'round'; ctx.lineJoin = 'round';
      for (const stroke of strokes) {
        ctx.beginPath(); strokePoints(stroke).forEach((p, i) => { if (i === 0) ctx.moveTo(p.x * canvas.width, p.y * canvas.height); else ctx.lineTo(p.x * canvas.width, p.y * canvas.height); }); ctx.stroke();
      }
      const written = labels.filter((label) => label.text.trim());
      // Draw text at its on-screen position and line breaks, scaled to the image's real resolution: halo stroke first, then
      // red fill.
      const ratio = image.clientWidth ? canvas.width / image.clientWidth : 1;
      ctx.font = labelFont(LABEL_FONT * ratio); ctx.textBaseline = 'middle'; ctx.lineJoin = 'round';
      for (const label of written) {
        const box = labelBox(label, image.clientWidth, image.clientHeight);
        box.lines.forEach((line, i) => {
          const x = (box.left + LABEL_HALO) * ratio, y = (box.top + LABEL_HALO + LABEL_LINE * (i + 0.5)) * ratio;
          ctx.strokeStyle = '#ffffff'; ctx.lineWidth = 2 * LABEL_HALO * ratio; ctx.strokeText(line, x, y);
          ctx.fillStyle = MARK_RED; ctx.fillText(line, x, y);
        });
      }
      // Text and its position are attached separately, so the AI does not have to read it from the image.
      const noteLabels = written.map((label) => ({ text: label.text.trim(), x: Math.round(label.x * 1000) / 1000, y: Math.round(label.y * 1000) / 1000 }));
      const marked = await new Promise<Blob>((resolve, reject) => canvas.toBlob((blob) => blob ? resolve(blob) : reject(new Error('capture')), 'image/jpeg', 0.88));
      await updateReportDraft(draftKey, (draft) => ({ ...draft, reviewId: draft.reviewId || reviewId, notes: [...draft.notes, { id: crypto.randomUUID(), text: textRef.current, image: marked, audio: audioRef.current || undefined, source, ...(noteLabels.length ? { labels: noteLabels } : {}), ...(speech ? { speech } : {}) }] }));
      onClose();
    } catch { setError(t('reviewSaveFailed')); }
    finally { setSaving(false); }
  };
  return <div role="dialog" aria-modal="true" aria-label={t('reportHere')} className="fixed inset-0 flex flex-col bg-background text-foreground" style={{ zIndex: 'calc(var(--z-overlay) + 1)' }} data-testid="report-editor" data-no-sidebar-swipe>
    {/* Cancel, Undo, Redo, Erase, Clear all and Text share one row of icons; hints float at the bottom of the drawing area.
        Buttons are one size smaller with little vertical padding so the image in the middle can be as large as possible;
        touch targets are still padded to 44px, with a little extra gap between tools. Six buttons fit at 320px wide even
        with the app's default 19.75px font size. */}
    {/* The image touches the top and bottom bars, each separated by a thin line, so the screenshot's own title bar does not
        merge with this row. Stacked above the drawing area (z-10) so the buttons' extended touch area is not taken by the
        drawing area and does not leave a red dot. */}
    <header className="relative z-10 flex shrink-0 items-center gap-2 border-b border-border px-3 pb-0.5" style={{ paddingTop: 'calc(var(--app-inset-top) + 0.125rem)' }}>
      <Button variant="ghost" size="icon-sm" disabled={saving} onClick={onClose} aria-label={t('cancel')} title={t('cancel')} data-testid="report-editor-cancel">{renderIcon('close', TOOL_ICON)}</Button>
      <div className="ml-auto flex items-center gap-2" role="toolbar" aria-label={t('reportDrawTools')} data-testid="report-draw-tools">
        <Button variant="ghost" size="icon-sm" disabled={saving || !history.length} onClick={undo} aria-label={t('reportDrawUndo')} title={t('reportDrawUndo')} data-testid="report-draw-undo">{renderIcon('undo', TOOL_ICON)}</Button>
        <Button variant="ghost" size="icon-sm" disabled={saving || !future.length} onClick={redo} aria-label={t('reportDrawRedo')} title={t('reportDrawRedo')} data-testid="report-draw-redo">{renderIcon('redo', TOOL_ICON)}</Button>
        <Button variant={erasing ? 'default' : 'ghost'} size="icon-sm" disabled={saving || (!strokes.length && !labels.length && !erasing)} aria-pressed={erasing} onClick={() => pickTool('erase')} aria-label={t('reportDrawErase')} title={t('reportDrawErase')} data-testid="report-draw-erase">{renderIcon('eraser-outline', TOOL_ICON)}</Button>
        <Button variant="ghost" size="icon-sm" disabled={saving || (!strokes.length && !labels.length)} onClick={clearAll} aria-label={t('reportDrawClearAll')} title={t('reportDrawClearAll')} data-testid="report-draw-clear">{renderIcon('trash', TOOL_ICON)}</Button>
        <Button variant={tool === 'text' ? 'default' : 'ghost'} size="icon-sm" disabled={saving} aria-pressed={tool === 'text'} onClick={() => pickTool('text')} aria-label={t('reportDrawText')} title={t('reportDrawText')} data-testid="report-draw-text">{renderIcon('text', TOOL_ICON)}</Button>
      </div>
    </header>
    {/* Drawing area: one finger draws or types, two fingers zoom and pan. On desktop, wheel / two-finger trackpad scroll
        pans (at full width) and Ctrl (trackpad pinch) zooms. The image fills the drawing area with no padding so it is as
        large as possible. */}
    <div ref={stage} className={`relative flex min-h-0 flex-1 touch-none justify-center overflow-hidden bg-muted ${fit === 'width' ? 'items-start' : 'items-center'} ${erasing ? 'cursor-cell' : tool === 'text' ? 'cursor-text' : 'cursor-crosshair'}`} data-testid="report-draw-stage" data-fit={fit}
      onWheel={(e) => {
        if (fit !== 'width' && !e.ctrlKey) return;
        if (e.ctrlKey) setView((current) => placed({ ...current, scale: Math.max(1, Math.min(REPORT_MAX_SCALE, current.scale * Math.exp(-e.deltaY / 400))) }));
        else { setView((current) => placed({ ...current, x: current.x - e.deltaX, y: current.y - e.deltaY })); panned(); }
      }}
      onPointerDown={(e) => {
        if (!img.current) return; e.currentTarget.setPointerCapture(e.pointerId); hideHints();
        // Text mode: after a tap the browser sends a compatibility mousedown that moves focus back to the page and closes the
        // keyboard just opened (always on Android); block that synthetic mouse event.
        if (tool === 'text') e.preventDefault();
        pointers.current.set(e.pointerId, { x: e.clientX, y: e.clientY });
        if (pointers.current.size === 1) {
          if (erasing) { erasedThisDrag.current = false; eraseAt(e); } else if (tool === 'text') textDown(e); else { drawStartedAt.current = Date.now(); setDrawing([point(e)]); }
        }
        if (pointers.current.size === 2) {
          // A second finger means zoom: a stroke that just began (under 0.25s and under 24px) and the tap are dropped; a longer
          // stroke is kept (a finished circle not yet released survives another finger or a palm touching).
          const [a, b] = [...pointers.current.values()];
          if (drawing && (Date.now() - drawStartedAt.current >= 250 || strokeLength(drawing, img.current.getBoundingClientRect()) >= 24)) change({ ...marks, strokes: [...strokes, drawing] });
          setDrawing(null); textGesture.current = null;
          pinch.current = { distance: Math.hypot(a.x - b.x, a.y - b.y), center: { x: (a.x + b.x) / 2, y: (a.y + b.y) / 2 }, view };
        }
      }}
      onPointerMove={(e) => {
        if (!pointers.current.has(e.pointerId)) return;
        pointers.current.set(e.pointerId, { x: e.clientX, y: e.clientY });
        if (pointers.current.size === 2 && pinch.current) {
          const [a, b] = [...pointers.current.values()], start = pinch.current;
          const dx = (a.x + b.x) / 2 - start.center.x, dy = (a.y + b.y) / 2 - start.center.y;
          setView(placed({ scale: Math.max(1, Math.min(REPORT_MAX_SCALE, start.view.scale * Math.hypot(a.x - b.x, a.y - b.y) / Math.max(1, start.distance))), x: start.view.x + dx, y: start.view.y + dy }));
          if (fit === 'width' && Math.hypot(dx, dy) > 12) panned();
        } else if (pointers.current.size === 1 && !pinch.current) {
          if (erasing) eraseAt(e);
          else if (tool === 'text') textMove(e);
          else setDrawing((current) => current && [...current, point(e)]);
        }
      }}
      onPointerUp={(e) => {
        pointers.current.delete(e.pointerId);
        if (!pointers.current.size) {
          pinch.current = null;
          if (drawing) { change({ ...marks, strokes: [...strokes, drawing] }); setDrawing(null); }
          if (tool === 'text') textUp(e);
        }
      }}
      onPointerCancel={() => { pointers.current.clear(); pinch.current = null; setDrawing(null); textGesture.current = null; }}>
      <div className={`relative shrink-0 ${fit === 'width' ? '' : 'max-h-full max-w-full'}`} style={{ transform: `translate(${view.x}px,${view.y}px) scale(${view.scale})`, ...(fit === 'width' ? { width: fill.width } : {}) }}>
        <img ref={img} src={url} alt="" draggable={false} onLoad={(e) => setNatural({ width: e.currentTarget.naturalWidth, height: e.currentTarget.naturalHeight })}
          className={fit === 'width' ? 'block h-auto w-full select-none' : 'max-w-full select-none object-contain'}
          style={fit === 'width' ? undefined : stageSize.height > 0 ? { maxHeight: stageSize.height } : undefined} data-testid="report-draw-image" />
        <svg className="pointer-events-none absolute inset-0 h-full w-full" viewBox="0 0 100 100" preserveAspectRatio="none" data-testid="report-draw-strokes">
          {[...strokes, ...(drawing ? [drawing] : [])].map((stroke, index) => <polyline key={index} points={strokePoints(stroke).map((p) => `${p.x * 100},${p.y * 100}`).join(' ')} fill="none" stroke="#ee3636" strokeWidth="3" vectorEffect="non-scaling-stroke" strokeLinecap="round" strokeLinejoin="round" />)}
        </svg>
        {imageSize.width > 0 && labels.map((label) => {
          const box = labelBox(label, imageSize.width, imageSize.height), active = editing?.id === label.id;
          // The box being typed shows a blinking caret after its text, so it is clear where text will appear.
          return <div key={label.id} data-label-id={label.id} className={`absolute select-none whitespace-pre font-semibold ${tool === 'text' ? 'cursor-move' : 'pointer-events-none'}`}
            style={{ left: box.left, top: box.top, width: box.width + (active ? 3 : 0), height: box.height, padding: LABEL_HALO, color: MARK_RED, font: labelFont(LABEL_FONT), lineHeight: `${LABEL_LINE}px`, textShadow: LABEL_HALO_SHADOW }}
            data-testid="report-draw-label">{box.lines.join('\n')}{active && <span className="ml-px inline-block h-3.5 w-0.5 animate-pulse align-[-2px]" style={{ background: MARK_RED, boxShadow: LABEL_HALO_SHADOW }} />}</div>;
        })}
      </div>
      {/* Hints float at the bottom of the image just above the input and fade after a moment; for a tall image the "drag up
          with two fingers" hint waits until the first fades, so the two never show together. */}
      {drawHint ? <FloatHint key="draw" text={t(mouse ? 'reportDrawHintMouse' : 'reportDrawHint')} testId="report-draw-hint" onDone={() => setDrawHint(false)} />
        : fit === 'width' && panHint && <FloatHint key="pan" text={t(mouse ? 'reportPanHintMouse' : 'reportPanHint')} testId="report-pan-hint" onDone={() => setPanHint(false)} />}
    </div>
    {/* The bottom is as compact as the top: the input starts at one line and grows with text, input and buttons use the
        small control height, and padding is minimal, leaving the space to the image. The input keeps text-sm (iOS zooms the
        page when focusing text smaller than 16px). */}
    <div className="flex shrink-0 flex-col gap-1.5 border-t border-border px-3 pt-1.5" style={{ paddingBottom: 'max(6px,var(--app-inset-bottom),var(--mobile-panel-bottom,0px))' }}>
      {editing ? <form className="flex items-center gap-2" onSubmit={(e) => { e.preventDefault(); finishEditing(); }}>
        <input ref={labelInput} aria-label={t('reportLabelText')} placeholder={t('reportLabelText')} enterKeyHint="done" maxLength={200} value={labels.find((item) => item.id === editing.id)?.text ?? ''} onChange={(e) => setLabelText(editing.id, e.target.value)} className={`h-(--control-height-sm) min-w-0 flex-1 ${FIELD}`} data-testid="report-label-input" />
        <Button type="submit" size="sm" className="px-4" data-testid="report-label-done">{t('reportLabelDone')}</Button>
      </form>
      : <textarea ref={explain} rows={1} aria-label={t('reportExplain')} placeholder={t('reportExplain')} value={text} maxLength={2000} onChange={(e) => { textRef.current = e.target.value; setText(e.target.value); }} className={`max-h-22 min-h-(--control-height-sm) resize-none overflow-y-auto py-1 ${FIELD}`} data-testid="report-explain" />}
      {error ? <p role="alert" className="text-sm text-destructive">{error}</p>
        : (notice || voice.notice) && <p role="alert" className="text-sm text-amber-700 dark:text-amber-300">{notice || t(voice.notice)}</p>}
      {/* While speaking it shows "Recording" (red dot); while AI polishes a finished passage, "Polishing"; while waiting for a
          finished sentence's text, "Recognizing". Status on the left, Add to report on the right, on one line: not on the
          button (constant sound would keep it reading "Recording" and hide Add to report), and not on a separate line. */}
      {/* This row is fixed at one small button's height, so the drawing area does not jump when Add to report hides while
          typing on the image. */}
      <div className="flex min-h-(--control-height-sm) items-center gap-3">
        <p className="min-w-0 flex-1 truncate text-xs text-muted-foreground" role="status">{voice.isPolishing ? t('voicePolishing') : saving || voice.isTranscribing ? t('reportFinishingVoice') : !dictationFailed && (recorder?.audioAvailable || voice.isRecording)
          ? (speechActivity === 'hearing' ? <VoiceActivityHint activity={speechActivity} /> : livePolishing ? t('voicePolishing')
            : speechActivity === 'idle' ? t('reportListening') : <VoiceActivityHint activity={speechActivity} />) : ''}</p>
        {!editing && <Button size="sm" className="shrink-0 px-4" disabled={saving || voice.isPreparing || voice.isTranscribing || voice.isPolishing} onClick={() => void save()} data-testid="report-editor-save">{t('reportSave')}</Button>}
      </div>
    </div>
    {consent && <VoiceConsentDialog title={t('voiceConsentTitle')} body={voiceConsentBody || t('voiceConsentBody')} onClose={() => setConsent(false)} onAllow={() => void voice.startRecording()} />}
  </div>;
}
