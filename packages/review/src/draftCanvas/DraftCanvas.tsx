import { createContext, useCallback, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState, type ChangeEvent, type ComponentType, type CSSProperties, type PointerEvent as ReactPointerEvent, type ReactNode } from 'react';
import type { readReportDraft, ReportNote, updateReportDraft, useReportDraft } from '../reportDrafts';
import type { editReportNote } from '../reportNoteEdit';
import type { grantVoiceConsent, hasVoiceConsent } from '../voiceConsent';
import type { VoiceDictation, VoiceNotice } from '../voiceTypes';
import {
  badgeAt, boardTiles, draftPages, drawMark, fetchDraftImage, fitView, keepInStage, markOnStage, markPath, markPoints, pageOfMark, pageTiles, pointOnTile, tilesSize, zoomAt,
  type DraftBoard, type DraftMark, type DraftPage, type DraftPoint, type DraftSize, type DraftTile, type DraftView,
} from './marks';
import { draftText, type DraftTextKey } from './text';
import './draftCanvas.css';

// DraftCanvas: looking at a screen draft and circling what should change.
//   Views      All screens: every draft image side by side; the wheel pans, Ctrl+wheel or two fingers zoom, holding space or dragging
//              the empty part moves. One by one: one phone as large as it fits. Wide windows start with all screens, narrow ones
//              with one by one. A mark is kept on the draft image, so both views show the same one.
//   Phones     One row on top and one at the bottom, the draft in between. Tapping the title opens what changed, the versions, all
//              screens and the page's own items. A draft opens filling the width: one finger circles, two fingers move. All screens
//              is a grid of small pictures that one finger scrolls; tapping one goes back to that page.
//   Marks      Drag for a circle (or an arrow), tap for a dot; "What should change here?" opens beside it. The line stays with a number;
//              tapping the number goes back to it.
//   Comments   Kept in this device's report draft (draftKey): one note per mark, with the mark on it. Circling starts listening, so you
//              just talk; typing stops listening and keeps what was typed. Circling the next one lets the previous one finish into text.
//              A device whose person chose not to use speech yet, or whose microphone is off, types after circling; tapping the
//              microphone once brings speech back. Wide windows always show the list on the right; narrow ones open it from the
//              bottom button, to check before sending.
//   Sending    Each mark's phone is cropped and drawn with its line and number as that note's image, then onSend runs; the page
//              decides where it goes.
//   Versions   Only the latest can be circled. When the AI draws a new version halfway, the canvas stays on the old one until its
//              comments are sent; without unsent comments it moves to the new one.
//
// The canvas is its own entry (@parallelpreview/review/draft-canvas) and takes everything it borrows from the app through `host`:
// a plugin that bundles its own copy still draws the app's buttons and writes the app's report drafts.

/** What the canvas borrows from the app it runs in. Keep one object for the lifetime of the page. */
export interface DraftCanvasHost {
  Button: ComponentType<any>;
  Dialog: ComponentType<any>;
  DialogContent: ComponentType<any>;
  DialogDescription: ComponentType<any>;
  DialogFooter: ComponentType<any>;
  DialogHeader: ComponentType<any>;
  DialogTitle: ComponentType<any>;
  NativeSelect: ComponentType<any>;
  ToggleGroup: ComponentType<any>;
  ToggleGroupItem: ComponentType<any>;
  /** Outline icons by name: mic, undo, trash, image, chevron-left, chevron-right, chevron-up, chevron-down, minus, plus, close. A missing one is not drawn */
  icons: Record<string, ComponentType<any> | undefined>;
  /** Shown in place of a comment's buttons while it is being spoken */
  DictationBar: ComponentType<any>;
  // The report drafts of this app (one store per app, not one per copy of this module)
  useReportDraft: typeof useReportDraft;
  readReportDraft: typeof readReportDraft;
  updateReportDraft: typeof updateReportDraft;
  editReportNote: typeof editReportNote;
  hasVoiceConsent: typeof hasVoiceConsent;
  grantVoiceConsent: typeof grantVoiceConsent;
}

export interface DraftVersionView { id: string; version: number; note: string; boards: DraftBoard[] }
export interface DraftSentNote { id: string; text: string; mark?: DraftMark; image?: string }
/** One sent report: version is the one it is about; status says whether it arrived; extra is what the canvas does not draw (recordings) */
export interface DraftSentReport { id: string; version: string; who?: string; text: string; notes: DraftSentNote[]; status?: ReactNode; extra?: ReactNode }
export type DraftDictationHook = (options: { getInput: () => string; setInput: (text: string) => void }) => VoiceDictation;

export interface DraftCanvasProps {
  host: DraftCanvasHost;
  lang: string;
  /** Oldest first */
  versions: DraftVersionView[];
  /** The version to open on; the latest when absent */
  initialVersion?: string;
  draftKey: string;
  /** What a comment is about, such as: Draft “Booking” v2 */
  sourceLabel: (version: DraftVersionView, board: number) => string;
  /** Speech into the comment boxes; without it there is no microphone. Give the same hook on every render */
  useDictation?: DraftDictationHook;
  /** Explained before speech is used for the first time; not asked when absent */
  consentBody?: string;
  sent?: DraftSentReport[];
  sending?: boolean;
  /** Called once every image is ready and saved in the draft; text is the overall comment */
  onSend: (text: string) => Promise<void>;
  /** Unsent things the canvas cannot draw (recordings) */
  pending?: ReactNode;
  onAttach?: (files: File[]) => void;
  nameField?: ReactNode;
  /** The draft's name */
  title: string;
  /** The page's own title bar. Wide windows get controls (version, view, tools); narrow ones get heading (name and version, tapped for the menu) in place of the page's title. latest says whether the latest version is shown */
  bar?: (parts: { controls: ReactNode; heading: ReactNode; latest: boolean }) => ReactNode;
  /** The page's own items in the menu the title opens on narrow windows (className draft-canvas-menu-row) */
  menu?: (latest: boolean) => ReactNode;
  /** Without bar: the left and right ends of the canvas's own row on wide windows */
  lead?: ReactNode;
  actions?: (latest: boolean) => ReactNode;
  banner?: ReactNode;
  /** Lets the back button close the layer that covers the canvas */
  layer?: { push: () => void; close: () => boolean };
  onEscape?: () => void;
}

type MarkedNote = ReportNote & { mark?: DraftMark };
type Mode = 'all' | 'page';
type Tool = 'circle' | 'arrow';
type Undo = { type: 'add'; id: string } | { type: 'remove'; note: MarkedNote; index: number };
type Gesture =
  | { type: 'draw'; tile: DraftTile; kind: Tool; points: DraftPoint[]; start: DraftSpot; far: boolean }
  | { type: 'pan'; start: DraftSpot; view: DraftView; far: boolean }
  | { type: 'pinch'; center: DraftSpot; distance: number; view: DraftView };
interface DraftSpot { x: number; y: number }

const OVERALL = '';
const SIDE_MIN_WIDTH = 900;
const TAP_PX = 8;
const NOTE_LIMIT = 40;
const SAVE_MS = 400;
const POPUP_GAP = 14;
const HINT_KEY = 'draftCanvas.fingerHintSeen';
const TYPE_KEY = 'draftCanvas.typeFirst';
const NOTICES: Partial<Record<VoiceNotice, DraftTextKey>> = { micAccessDenied: 'micFailed', voiceNotRecognized: 'notHeard', voiceConversionFailed: 'voiceFailed' };

const typesFirst = () => { try { return localStorage.getItem(TYPE_KEY) === '1'; } catch { return false; } };
const setTypesFirst = (on: boolean) => { try { if (on) localStorage.setItem(TYPE_KEY, '1'); else localStorage.removeItem(TYPE_KEY); } catch { /* a device that cannot remember asks again next time */ } };

const NO_DICTATION: VoiceDictation = {
  isRecording: false, isPreparing: false, isTranscribing: false, isPolishing: false, livePolishing: false, isVoiceMode: false,
  activity: 'idle', audioLevels: [], transcript: '', notice: '', polished: null,
  startRecording: async () => false, stopForSend: () => {}, stopForInsert: async () => null, discard: () => {}, revertPolish: () => false, dismissPolish: () => {}, abort: () => {},
};
const useNoDictation: DraftDictationHook = () => NO_DICTATION;

/** One listening lane, speaking into the note `id`. The canvas takes turns with two: while one note is still turning into text, the next can start */
function useVoiceLane(useDictation: DraftDictationHook | undefined, read: (id: string) => string, write: (id: string, text: string) => void) {
  const target = useRef(OVERALL), written = useRef<Promise<unknown>>(Promise.resolve());
  const [id, setId] = useState(OVERALL), [starting, setStarting] = useState(false);
  const dictation = (useDictation || useNoDictation)({ getInput: () => read(target.current), setInput: (text) => write(target.current, text) });
  const listening = dictation.isPreparing || dictation.isRecording;
  /** Stop, and wait for the text to reach the note; if it is already finishing, wait for that */
  const stop = () => {
    if (dictation.isRecording) written.current = Promise.all([written.current, dictation.stopForInsert()]).catch(() => {});
    return written.current;
  };
  return {
    id, dictation, listening, stop,
    // One closed while still opening can start again only after the browser has answered for the microphone
    free: !starting && !dictation.isVoiceMode,
    start: (next: string) => { target.current = next; setId(next); setStarting(true); void dictation.startRecording().catch(() => {}).then(() => setStarting(false)); },
    /** Finish: with nothing heard yet the microphone just closes; after speech, wait for the text */
    finish: () => {
      if (!dictation.isPreparing && (!dictation.isRecording || dictation.transcript || dictation.activity !== 'idle')) return stop();
      dictation.discard?.();
      return written.current;
    },
  };
}

function Icon({ name }: { name: string }) {
  const Glyph = useHost().icons[name];
  return Glyph ? <Glyph className="draft-canvas-icon" aria-hidden="true" /> : null;
}

const typing = (target: EventTarget | null) => target instanceof HTMLElement && (target.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(target.tagName));

function Field({ value, label, autoFocus, readOnly, live, onChange, onSubmit, testId }: { value: string; label: string; autoFocus?: boolean; readOnly?: boolean; /** Speech is being written in: keep the last line in view */ live?: boolean; onChange: (text: string) => void; onSubmit?: () => void; testId: string }) {
  const ref = useRef<HTMLTextAreaElement>(null);
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    el.style.height = 'auto';
    el.style.height = `${el.scrollHeight}px`;
    if (live) el.scrollTop = el.scrollHeight;
  }, [value, live]);
  useEffect(() => { if (autoFocus) ref.current?.focus({ preventScroll: true }); }, [autoFocus]);
  return <textarea ref={ref} rows={1} className="draft-canvas-field" value={value} placeholder={label} aria-label={label} readOnly={readOnly} maxLength={2000} data-testid={testId}
    onChange={(event) => onChange(event.target.value)}
    onKeyDown={(event) => {
      if (event.key === 'Enter' && !event.shiftKey && !event.nativeEvent.isComposing && onSubmit) { event.preventDefault(); onSubmit(); }
    }} />;
}

function BlobThumb({ blob }: { blob: Blob }) {
  const [url, setUrl] = useState('');
  useEffect(() => {
    const next = URL.createObjectURL(blob);
    setUrl(next);
    return () => URL.revokeObjectURL(next);
  }, [blob]);
  return url ? <img className="draft-canvas-thumb" src={url} alt="" /> : null;
}

const HostContext = createContext<DraftCanvasHost | null>(null);
const useHost = () => useContext(HostContext)!;

export function DraftCanvas(props: DraftCanvasProps) {
  return <HostContext.Provider value={props.host}><Canvas {...props} /></HostContext.Provider>;
}

function Canvas({ host, lang, versions, initialVersion, draftKey, sourceLabel, useDictation, consentBody, sent = [], sending = false, onSend, pending, onAttach, nameField, title, bar, menu, lead, actions, banner, layer, onEscape }: DraftCanvasProps) {
  const { Button, Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, NativeSelect, ToggleGroup, ToggleGroupItem, DictationBar,
    editReportNote, grantVoiceConsent, hasVoiceConsent, readReportDraft, updateReportDraft, useReportDraft } = host;
  const t = useMemo(() => draftText(lang), [lang]);
  const draft = useReportDraft(draftKey);
  const notes = useMemo(() => (draft?.notes || []) as MarkedNote[], [draft?.notes]);
  const latest = versions[versions.length - 1];

  // ── Which version ──
  const [shownId, setShownId] = useState(initialVersion || latest.id);
  const shown = versions.find((item) => item.id === shownId) || latest;
  const following = useRef(shown.id === latest.id);
  const [openId, setOpenId] = useState<string | null>(null);
  const marksHere = notes.some((note) => note.mark?.version === shown.id);
  const editable = shown.id === latest.id || marksHere;
  useEffect(() => {
    if (following.current && shown.id !== latest.id && !marksHere && !openId) setShownId(latest.id);
  }, [latest.id, shown.id, marksHere, openId]);
  const showVersion = (id: string) => { following.current = id === latest.id; setShownId(id); };
  const previous = versions[versions.findIndex((item) => item.id === shown.id) - 1];
  const boards = shown.boards;

  // ── Sizes ──
  const root = useRef<HTMLDivElement>(null), stageRef = useRef<HTMLDivElement>(null), sheet = useRef<HTMLDivElement>(null), ink = useRef<HTMLSpanElement>(null);
  const [width, setWidth] = useState(0);
  const [stage, setStage] = useState<DraftSize>({ width: 0, height: 0 });
  const [keyboard, setKeyboard] = useState(0);
  const compact = width > 0 && width < SIDE_MIN_WIDTH;
  useLayoutEffect(() => {
    const measure = () => {
      if (root.current) setWidth(root.current.clientWidth);
      const el = stageRef.current;
      if (el) setStage((old) => old.width === el.clientWidth && old.height === el.clientHeight ? old : { width: el.clientWidth, height: el.clientHeight });
    };
    measure();
    const observer = new ResizeObserver(measure);
    if (root.current) observer.observe(root.current);
    if (stageRef.current) observer.observe(stageRef.current);
    return () => observer.disconnect();
  }, []);
  useEffect(() => {
    const viewport = window.visualViewport;
    if (!viewport) return;
    const measure = () => {
      const bottom = root.current?.getBoundingClientRect().bottom ?? 0;
      setKeyboard(Math.max(0, Math.round(bottom - viewport.offsetTop - viewport.height)));
    };
    viewport.addEventListener('resize', measure); viewport.addEventListener('scroll', measure);
    return () => { viewport.removeEventListener('resize', measure); viewport.removeEventListener('scroll', measure); };
  }, []);

  // ── The two views ──
  const [chosenMode, setMode] = useState<Mode | null>(null);
  const mode: Mode = chosenMode || (compact ? 'page' : 'all');
  const [page, setPage] = useState(0);
  const pages = useMemo(() => draftPages(boards), [boards]);
  const at = Math.min(page, Math.max(0, pages.length - 1));
  const tiles = useMemo(() => mode === 'all' ? boardTiles(boards) : pageTiles(pages[at]), [mode, boards, pages, at]);
  const size = useMemo(() => tilesSize(tiles), [tiles]);
  const [view, setView] = useState<DraftView>({ x: 0, y: 0, scale: 1 });
  const viewRef = useRef(view); viewRef.current = view;
  const moved = useRef(false);
  const move = useCallback((next: DraftView) => { moved.current = true; setView(keepInStage(next, size, stage)); }, [size, stage]);
  // Another version, view or page starts over; a mere resize refits only while nobody has moved the canvas
  const scene = `${shown.id}|${mode}|${at}`, lastScene = useRef('');
  useLayoutEffect(() => {
    if (!stage.width || !stage.height) return;
    if (lastScene.current === scene && moved.current) return;
    lastScene.current = scene; moved.current = false;
    setView(fitView(mode, size, stage, compact));
  }, [scene, size, stage, mode, compact]);
  const zoom = (factor: number) => move(zoomAt(viewRef.current, viewRef.current.scale * factor, { x: stage.width / 2, y: stage.height / 2 }));
  const step = (delta: number) => { void closeNote(); setPage(Math.max(0, Math.min(pages.length - 1, at + delta))); };

  // ── What is written ──
  // Typing is kept here and saved on a pause: waiting for each save would move the caret
  const texts = useRef<Record<string, string>>({});
  const [, redraw] = useState(0);
  const saveTimer = useRef<ReturnType<typeof setTimeout>>(undefined);
  const [error, setError] = useState<DraftTextKey | ''>('');
  const store = useCallback((change: Parameters<typeof updateReportDraft>[1]) => updateReportDraft(draftKey, change).then(() => { setError((old) => old === 'saveFailed' ? '' : old); }, () => { setError('saveFailed'); }), [draftKey, updateReportDraft]);
  const flush = useCallback(() => {
    clearTimeout(saveTimer.current);
    const typed = { ...texts.current };
    if (!Object.keys(typed).length) return Promise.resolve();
    return store((current) => Object.entries(typed).reduce((next, [id, text]) => id === OVERALL ? (next.text === text ? next : { ...next, text }) : editReportNote(next, id, text), current));
  }, [store, editReportNote]);
  const latestDraft = useRef(draft); latestDraft.current = draft;
  const textOf = (id: string) => texts.current[id] ?? (id === OVERALL ? latestDraft.current?.text : latestDraft.current?.notes.find((note) => note.id === id)?.text) ?? '';
  const write = (id: string, text: string) => {
    texts.current = { ...texts.current, [id]: text };
    redraw((n) => n + 1);
    clearTimeout(saveTimer.current);
    saveTimer.current = setTimeout(() => void flush(), SAVE_MS);
  };
  useEffect(() => () => { void flush(); }, [flush]);
  // Sending starts a new draft: what was typed and the undo history belong to the previous one
  const [undo, setUndo] = useState<Undo[]>([]);
  const draftId = draft?.id, lastDraft = useRef(draftId);
  useEffect(() => {
    if (lastDraft.current && lastDraft.current !== draftId) { clearTimeout(saveTimer.current); texts.current = {}; setUndo([]); setOpenId(null); }
    lastDraft.current = draftId;
  }, [draftId]);

  // ── Speaking ──
  const lanes = [useVoiceLane(useDictation, textOf, write), useVoiceLane(useDictation, textOf, write)];
  // The note waiting to be spoken into, and the one waiting for consent before speech is used for the first time
  const [wanted, setWanted] = useState<string | null>(null);
  const [askConsent, setAskConsent] = useState<string | null>(null);
  const laneOf = (id: string) => lanes.find((lane) => lane.id === id && lane.dictation.isVoiceMode);
  const talking = (id: string) => wanted === id || !!laneOf(id);
  const speak = (id: string) => { if (consentBody && !hasVoiceConsent()) setAskConsent(id); else setWanted(id); };
  // One note listens at a time: the one listening finishes first, then a free lane starts
  useEffect(() => {
    if (wanted === null) return;
    lanes.forEach((lane) => { if (lane.listening) void lane.finish(); });
    const next = lanes.find((lane) => lane.free);
    if (next) { setWanted(null); next.start(wanted); }
  });
  const hush = async (id: string) => {
    if (wanted === id) setWanted(null);
    await laneOf(id)?.finish();
  };
  // Typing works any time while listening: it stops listening and keeps what was heard and what was typed. While finishing, the text is written once more, so it cannot be edited until then
  const locked = (id: string) => { const lane = laneOf(id); return !!lane && !lane.listening; };
  const typed = (id: string, text: string) => {
    if (wanted === id) setWanted(null);
    laneOf(id)?.dictation.abort();
    write(id, text);
  };
  const micDenied = lanes.some((lane) => lane.dictation.notice === 'micAccessDenied');
  useEffect(() => { if (micDenied) setTypesFirst(true); }, [micDenied]);

  // ── Marks ──
  const [tool, setTool] = useState<Tool>('circle');
  const [drawing, setDrawing] = useState<DraftMark | null>(null);
  // The note just circled, before Done was pressed on it
  const [freshId, setFreshId] = useState<string | null>(null);
  const [hint, setHint] = useState(() => { try { return !localStorage.getItem(HINT_KEY); } catch { return true; } });
  const removeNote = async (id: string, undoable = true) => {
    if (wanted === id) setWanted(null);
    laneOf(id)?.dictation.discard?.();
    if (openId === id) setOpenId(null);
    await flush();
    const index = notes.findIndex((note) => note.id === id), note = latestDraft.current?.notes[index] as MarkedNote | undefined;
    delete texts.current[id];
    await store((current) => {
      const left = current.notes.filter((item) => item.id !== id);
      return { ...current, notes: left, ...(left.length || current.recordings.length ? {} : { reviewId: undefined }) };
    });
    if (undoable && note) setUndo((old) => [...old, { type: 'remove', note, index }]);
  };
  // A dot left by a stray tap, with nothing written, goes away; a circle stays
  const closeNote = async () => {
    const id = openId;
    if (!id) return;
    setOpenId(null); setFreshId(null);
    await hush(id);
    const note = latestDraft.current?.notes.find((item) => item.id === id) as MarkedNote | undefined;
    if (note?.mark?.kind === 'dot' && !textOf(id).trim()) { await removeNote(id, false); setUndo((old) => old.filter((item) => item.type !== 'add' || item.id !== id)); }
    else await flush();
  };
  const addMark = async (mark: DraftMark) => {
    if (notes.length >= NOTE_LIMIT) { setDrawing(null); setError('limit'); return; }
    const id = crypto.randomUUID();
    const note: MarkedNote = { id, text: '', source: { kind: 'design', label: sourceLabel(shown, mark.board) }, mark };
    await store((current) => ({ ...current, reviewId: current.notes.length || current.recordings.length ? current.reviewId || shown.id : shown.id, notes: [...current.notes, note] }));
    setDrawing(null); setOpenId(id); setFreshId(id); setUndo((old) => [...old, { type: 'add', id }]);
    if (useDictation && !typesFirst()) speak(id);
    if (hint) { setHint(false); try { localStorage.setItem(HINT_KEY, '1'); } catch { /* the hint shows once more next time */ } }
  };
  const undoLast = () => {
    const last = undo[undo.length - 1];
    if (!last) return;
    setUndo(undo.slice(0, -1));
    if (last.type === 'add') void removeNote(last.id, false);
    else void store((current) => ({ ...current, reviewId: current.reviewId || last.note.mark?.version, notes: [...current.notes.slice(0, last.index), last.note, ...current.notes.slice(last.index)] }));
  };

  // Tapping a row in the list goes to its version and page and centers the mark
  const [focus, setFocus] = useState<DraftMark | null>(null);
  const showMark = (mark: DraftMark, id?: string) => {
    if (!versions.some((item) => item.id === mark.version)) return;
    if (openId && openId !== id) void closeNote();
    closeOver();
    if (compact) setMode('page');
    showVersion(mark.version); setFocus(mark);
    if (id) setOpenId(id);
  };
  useEffect(() => {
    if (!focus || focus.version !== shown.id || lastScene.current !== scene) return;
    if (mode === 'page') {
      const target = pageOfMark(pages, boards, focus);
      if (target >= 0 && target !== at) { setPage(target); return; }
      const rect = compact ? markOnStage(focus, tiles, boards, viewRef.current) : null;
      if (rect && (rect.y < 0 || rect.y + rect.h > stage.height)) move({ ...viewRef.current, y: viewRef.current.y + stage.height / 2 - rect.y - rect.h / 2 });
    } else {
      const scaled = viewRef.current.scale < 0.4 ? zoomAt(viewRef.current, 0.4, { x: 0, y: 0 }) : viewRef.current;
      const rect = markOnStage(focus, tiles, boards, scaled);
      if (rect) move({ ...scaled, x: scaled.x + stage.width / 2 - rect.x - rect.w / 2, y: scaled.y + stage.height / 2 - rect.y - rect.h / 2 });
    }
    setFocus(null);
  }, [focus, scene, shown.id, mode, compact, pages, boards, at, tiles, stage, move]);

  // ── Gestures ──
  const pointers = useRef(new Map<number, DraftSpot>()), gesture = useRef<Gesture | null>(null), space = useRef(false);
  const spot = (event: { clientX: number; clientY: number }): DraftSpot => {
    const box = stageRef.current!.getBoundingClientRect();
    return { x: event.clientX - box.left, y: event.clientY - box.top };
  };
  const pinchOf = () => {
    const [a, b] = [...pointers.current.values()];
    return { center: { x: (a.x + b.x) / 2, y: (a.y + b.y) / 2 }, distance: Math.max(1, Math.hypot(a.x - b.x, a.y - b.y)) };
  };
  const down = (event: ReactPointerEvent) => {
    if ((event.target as HTMLElement).closest('[data-draft-ui]') || event.button === 2) return;
    const start = spot(event);
    (document.activeElement as HTMLElement | null)?.blur?.();
    stageRef.current?.setPointerCapture?.(event.pointerId);
    pointers.current.set(event.pointerId, start);
    if (pointers.current.size === 2) {
      setDrawing(null);
      gesture.current = { type: 'pinch', ...pinchOf(), view: viewRef.current };
      return;
    }
    if (pointers.current.size > 2) return;
    const hit = editable && event.button === 0 && !space.current ? pointOnTile(tiles, boards, viewRef.current, start) : null;
    gesture.current = hit ? { type: 'draw', tile: hit.tile, kind: compact ? 'circle' : tool, points: [hit.point], start, far: false } : { type: 'pan', start, view: viewRef.current, far: false };
  };
  const drag = (event: ReactPointerEvent) => {
    if (!pointers.current.has(event.pointerId)) return;
    const now = spot(event), active = gesture.current;
    pointers.current.set(event.pointerId, now);
    if (!active) return;
    if (active.type === 'pinch') {
      if (pointers.current.size !== 2) return;
      const { center, distance } = pinchOf();
      const next = zoomAt(active.view, (active.view.scale * distance) / active.distance, active.center);
      move({ ...next, x: next.x + center.x - active.center.x, y: next.y + center.y - active.center.y });
      return;
    }
    if (!active.far && Math.hypot(now.x - active.start.x, now.y - active.start.y) < TAP_PX) return;
    active.far = true;
    if (active.type === 'pan') { move({ ...active.view, x: active.view.x + now.x - active.start.x, y: active.view.y + now.y - active.start.y }); return; }
    const hit = pointOnTile(tiles, boards, viewRef.current, now, active.tile);
    if (!hit) return;
    active.points.push(hit.point);
    setDrawing({ version: shown.id, board: active.tile.board, kind: active.kind, points: markPoints(active.kind, active.points) });
  };
  const up = (event: ReactPointerEvent) => {
    if (!pointers.current.delete(event.pointerId)) return;
    const active = gesture.current;
    gesture.current = null;
    if (!active || active.type === 'pinch') return;
    if (event.type === 'pointercancel') { setDrawing(null); return; }
    const wasOpen = !!openId;
    if (active.type === 'pan') { if (!active.far) void closeNote(); return; }
    void closeNote();
    // With a comment box open, a tap beside it only closes it; a drag circles the next one
    if (!active.far && wasOpen) return;
    const kind = active.far ? active.kind : 'dot';
    void addMark({ version: shown.id, board: active.tile.board, kind, points: markPoints(kind, active.points) });
  };
  useEffect(() => {
    const el = stageRef.current;
    if (!el) return;
    const wheel = (event: WheelEvent) => {
      if ((event.target as HTMLElement).closest('[data-draft-ui]')) return;
      event.preventDefault();
      const unit = event.deltaMode === 1 ? 16 : 1, current = viewRef.current;
      if (event.ctrlKey || event.metaKey) move(zoomAt(current, current.scale * Math.exp(-event.deltaY * unit * 0.004), spot(event)));
      else move({ ...current, x: current.x - (event.shiftKey ? event.deltaY : event.deltaX) * unit, y: current.y - (event.shiftKey ? 0 : event.deltaY) * unit });
    };
    el.addEventListener('wheel', wheel, { passive: false });
    return () => el.removeEventListener('wheel', wheel);
  }, [move]);

  // ── The layer over narrow windows: the menu the title opens, and the list to check before sending ──
  const [over, setOver] = useState<'menu' | 'panel' | null>(null);
  const openOver = (next: 'menu' | 'panel') => { void closeNote(); if (!over) layer?.push(); setOver(next); };
  function closeOver() { if (over && !layer?.close()) setOver(null); }
  useEffect(() => {
    const back = () => setOver(null);
    window.addEventListener('popstate', back);
    return () => window.removeEventListener('popstate', back);
  }, []);

  const keys = useRef<(event: KeyboardEvent) => void>(() => {});
  keys.current = (event) => {
    if (event.defaultPrevented || askConsent !== null) return;
    if (event.type === 'keyup') { if (event.key === ' ') space.current = false; return; }
    if (event.key === 'Escape') {
      if (openId) void closeNote(); else if (over) closeOver(); else onEscape?.();
      return;
    }
    if (typing(event.target)) return;
    if (event.key === ' ' && !(event.target as HTMLElement).matches?.('button:focus-visible')) { event.preventDefault(); space.current = true; }
    else if (event.key.toLowerCase() === 'z' && (event.metaKey || event.ctrlKey) && !event.shiftKey) { event.preventDefault(); undoLast(); }
    else if (mode === 'page' && !openId && (event.key === 'ArrowLeft' || event.key === 'ArrowRight')) step(event.key === 'ArrowLeft' ? -1 : 1);
  };
  useEffect(() => {
    const listen = (event: KeyboardEvent) => keys.current(event);
    window.addEventListener('keydown', listen); window.addEventListener('keyup', listen);
    return () => { window.removeEventListener('keydown', listen); window.removeEventListener('keyup', listen); };
  }, []);

  // ── Sending ──
  const images = useRef(new Map<string, Promise<Blob>>());
  const original = useCallback((url: string) => {
    let blob = images.current.get(url);
    if (!blob) {
      blob = fetchDraftImage(url);
      images.current.set(url, blob);
      blob.catch(() => images.current.delete(url));
    }
    return blob;
  }, []);
  const [preparing, setPreparing] = useState(false);
  const busy = preparing || sending;
  const count = notes.length;
  const ready = count > 0 || !!textOf(OVERALL).trim() || !!draft?.recordings.length;
  const submit = async () => {
    if (busy || !ready) return;
    setPreparing(true); setError('');
    try {
      setOpenId(null); setWanted(null);
      await Promise.all(lanes.map((lane) => lane.finish()));
      await flush();
      const current = await readReportDraft(draftKey);
      const color = getComputedStyle(ink.current!).color;
      const drawn = new Map<string, Blob>();
      for (const [index, note] of (current.notes as MarkedNote[]).entries()) {
        const target = note.mark && versions.find((item) => item.id === note.mark!.version);
        const board = target?.boards[note.mark!.board];
        if (note.mark && target && board) drawn.set(note.id, await drawMark(await original(board.url), note.mark, index + 1, target.boards, draftPages(target.boards), color));
      }
      await updateReportDraft(draftKey, (value) => ({ ...value, notes: value.notes.map((note) => drawn.has(note.id) ? { ...note, image: drawn.get(note.id) } : note) }));
    } catch (cause) {
      console.warn('[draft-canvas] could not prepare the images', cause);
      setError('imageFailed'); setPreparing(false);
      return;
    }
    try { await onSend(textOf(OVERALL)); }
    finally { setPreparing(false); }
  };

  // ── Drawing ──
  const sentHere = sent.filter((report) => report.version === shown.id);
  const sentBefore = previous ? sent.filter((report) => report.version === previous.id) : [];
  const numbered = notes.flatMap((note, index) => note.mark?.version === shown.id ? [{ id: note.id, mark: note.mark, number: index + 1, own: true }] : []);
  // On a version that can be circled, sent marks are gray dots and numbers go to the ones being written. On an old one they are numbered in order, matching the list
  const sentMarks = sentHere.flatMap((report) => report.notes).flatMap((note, index) => note.mark ? [{ id: note.id, mark: note.mark, number: index + 1, own: false }] : []);
  const marks = [...sentMarks, ...numbered];
  const open = numbered.find((item) => item.id === openId);
  const openRect = open ? markOnStage(open.mark, tiles, boards, view) : null;
  const openTalking = !!open && talking(open.id);

  // On narrow windows the comment box rises from the bottom: a mark behind it moves the draft up, and closing puts it back
  const beforeSheet = useRef<{ view: DraftView; moved: boolean } | null>(null);
  useLayoutEffect(() => {
    if (!compact || !open) {
      if (beforeSheet.current && !openId) { const saved = beforeSheet.current; beforeSheet.current = null; setView(saved.view); moved.current = saved.moved; }
      return;
    }
    if (focus) return;
    const rect = markOnStage(open.mark, tiles, boards, viewRef.current);
    if (!rect || !sheet.current || !stageRef.current) return;
    const limit = sheet.current.getBoundingClientRect().top - stageRef.current.getBoundingClientRect().top - 24;
    const over = Math.min(rect.y + rect.h - limit, rect.y - 24);
    if (over <= 0) return;
    beforeSheet.current ||= { view: viewRef.current, moved: moved.current };
    moved.current = true;
    setView({ ...viewRef.current, y: viewRef.current.y - over });
  }, [compact, open?.id, openId, openTalking, keyboard, stage, focus, tiles, boards]);

  const popupStyle = (): CSSProperties => {
    if (compact || !openRect) return compact ? { bottom: keyboard } : { left: 16, top: 16 };
    const box = 320, right = openRect.x + openRect.w + POPUP_GAP;
    const left = right + box <= stage.width ? right : openRect.x - POPUP_GAP - box >= 0 ? openRect.x - POPUP_GAP - box : Math.max(8, Math.min(stage.width - box - 8, openRect.x));
    // A mark in the lower half grows the box upward: the speech row and longer text never push it off the screen
    return openRect.y + openRect.h / 2 > stage.height / 2 ? { left, bottom: Math.max(8, stage.height - openRect.y - openRect.h) } : { left, top: Math.max(8, openRect.y) };
  };

  const micButton = (id: string) => useDictation && <Button type="button" variant="ghost" size="icon" aria-label={t('mic')} title={t('mic')} disabled={busy} onClick={() => { setTypesFirst(false); speak(id); }} data-testid="draft-canvas-mic"><Icon name="mic" /></Button>;
  const removeButton = (id: string) => <Button type="button" variant="ghost" size="icon" aria-label={t('remove')} title={t('remove')} onClick={() => void removeNote(id)} data-testid="draft-canvas-remove"><Icon name="trash" /></Button>;
  const doneButton = <Button type="button" size="sm" className="draft-canvas-done" onClick={() => void closeNote()} data-testid="draft-canvas-done">{t('done')}</Button>;
  /** The waveform and stop button while speaking, and the listening notices */
  const voiceRow = (id: string) => {
    const lane = laneOf(id), notice = lanes.map((item) => item.id === id && NOTICES[item.dictation.notice]).find(Boolean);
    return <>
      {talking(id) && <DictationBar surface="field" isPreparing={!lane || lane.dictation.isPreparing} isTranscribing={!!lane?.dictation.isTranscribing} isPolishing={!!lane?.dictation.isPolishing} audioLevels={lane?.dictation.audioLevels || []}
        onCancel={() => void lane?.stop()} onDiscard={() => { setWanted(null); lane?.dictation.discard?.(); }} />}
      {notice && <p role="status" className="draft-canvas-notice">{t(notice)}</p>}
    </>;
  };

  const versionPicker = versions.length > 1
    ? <NativeSelect className="draft-canvas-version" value={shown.id} aria-label={t('versions')} onChange={(event: ChangeEvent<HTMLSelectElement>) => { void closeNote(); showVersion(event.target.value); }} data-testid="draft-canvas-version">
      {[...versions].reverse().map((item) => <option key={item.id} value={item.id}>{t('version', { n: item.version })}</option>)}
    </NativeSelect>
    : <span className="draft-canvas-version-only" data-testid="draft-canvas-version">{t('version', { n: shown.version })}</span>;
  const modePicker = <ToggleGroup type="single" value={mode} aria-label={t('views')} onValueChange={(next: string) => { if (next) { void closeNote(); setMode(next as Mode); } }}>
    {(['all', 'page'] as const).map((value) => <ToggleGroupItem key={value} value={value} className="draft-canvas-toggle" data-testid={`draft-canvas-mode-${value}`}>{t(value)}</ToggleGroupItem>)}
  </ToggleGroup>;
  const undoButton = <Button type="button" variant="ghost" size={compact ? 'default' : 'icon'} aria-label={t('undo')} title={t('undo')} disabled={!undo.length || busy} onClick={undoLast} data-testid="draft-canvas-undo">{compact ? t('undo') : <Icon name="undo" />}</Button>;
  const tools = editable && <div className="draft-canvas-tools">
    <ToggleGroup type="single" value={tool} aria-label={t('tools')} onValueChange={(next: string) => { if (next) setTool(next as Tool); }}>
      {(['circle', 'arrow'] as const).map((value) => <ToggleGroupItem key={value} value={value} className="draft-canvas-toggle" data-testid={`draft-canvas-tool-${value}`}>{t(value)}</ToggleGroupItem>)}
    </ToggleGroup>
    {undoButton}
  </div>;
  const controls = <div className="draft-canvas-controls">{versionPicker}{modePicker}{tools}</div>;

  const sentList = (reports: DraftSentReport[]) => reports.map((report, at) => <div key={report.id} className="draft-canvas-report" data-testid="draft-canvas-sent" data-report-id={report.id}>
    {report.who && <p className="draft-canvas-who">{report.who}</p>}
    {report.notes.map((note, index) => {
      const mark = note.mark, number = editable ? null : reports.slice(0, at).reduce((sum, item) => sum + item.notes.length, 0) + index + 1;
      const content = <><span className={`draft-canvas-number is-sent${number ? '' : ' is-dot'}`}>{number}</span>{!mark && note.image && <img className="draft-canvas-thumb" src={note.image} alt="" />}<span className="draft-canvas-said">{note.text || t('noText')}</span></>;
      return mark && versions.some((item) => item.id === mark.version)
        ? <button key={note.id} type="button" className="draft-canvas-row" onClick={() => showMark(mark)}>{content}</button>
        : <div key={note.id} className="draft-canvas-row">{content}</div>;
    })}
    {report.text && <p className="draft-canvas-said">{report.text}</p>}
    {report.extra}
    {report.status}
  </div>);
  const total = (reports: DraftSentReport[]) => reports.reduce((sum, report) => sum + report.notes.length + (report.text ? 1 : 0), 0);

  const list = <div className="draft-canvas-list">
    {shown.note.trim() && <section data-testid="draft-canvas-changed"><h3>{t('changed')}</h3><p className="draft-canvas-changed">{shown.note}</p></section>}
    {(editable || count > 0) && <section data-testid="draft-canvas-comments">
      <h3>{t('comments')}{count > 0 && `（${count}）`}</h3>
      {!count && !pending && <p className="draft-canvas-empty">{t('empty')}</p>}
      {notes.map((note, index) => <div key={note.id} className="draft-canvas-row" data-testid="draft-canvas-comment" data-current={note.id === openId || undefined}>
        {note.mark
          ? <button type="button" className="draft-canvas-number" aria-label={`${index + 1}`} onClick={() => showMark(note.mark!, note.id)}>{index + 1}</button>
          : <span className="draft-canvas-number">{index + 1}</span>}
        {!note.mark && note.image && <BlobThumb blob={note.image} />}
        {compact || !note.mark
          ? <Field value={textOf(note.id)} label={t('ask')} readOnly={busy || locked(note.id)} live={talking(note.id)} onChange={(text) => typed(note.id, text)} testId="draft-canvas-comment-text" />
          : <button type="button" className={`draft-canvas-said${textOf(note.id).trim() ? '' : ' is-blank'}`} onClick={() => showMark(note.mark!, note.id)}>{textOf(note.id).trim() || t('noText')}</button>}
        <Button type="button" variant="ghost" size="icon" aria-label={t('remove')} title={t('remove')} disabled={busy} onClick={() => void removeNote(note.id)}><Icon name="trash" /></Button>
      </div>)}
      {pending}
    </section>}
    {sentHere.length > 0 && <section data-testid="draft-canvas-sent-here"><h3>{t('sentHere')}（{total(sentHere)}）</h3>{sentList(sentHere)}</section>}
    {sentBefore.length > 0 && <section data-testid="draft-canvas-previous"><h3>{t('previous')}（{total(sentBefore)}）</h3>{sentList(sentBefore)}</section>}
  </div>;

  const heading = <button type="button" className="draft-canvas-heading" aria-expanded={over === 'menu'} onClick={() => over === 'menu' ? closeOver() : openOver('menu')} data-testid="draft-canvas-heading">
    <strong>{title}</strong><span data-testid="draft-canvas-version">{t('version', { n: shown.version })}</span><Icon name={over === 'menu' ? 'chevron-up' : 'chevron-down'} />
  </button>;
  const earlier = sentHere.length ? sentHere : sentBefore;
  const menuPanel = <div className="draft-canvas-menu-layer" onClick={(event) => { if (event.target === event.currentTarget) closeOver(); }}>
    <div className="draft-canvas-menu" role="dialog" aria-label={title} data-testid="draft-canvas-menu">
      {shown.note.trim() && <section data-testid="draft-canvas-changed"><h3>{t('changed')}</h3><p className="draft-canvas-changed">{shown.note}</p></section>}
      {versions.length > 1 && <section><h3>{t('versions')}</h3><div className="draft-canvas-versions">
        {[...versions].reverse().map((item) => <Button key={item.id} type="button" variant={item.id === shown.id ? 'default' : 'outline'} aria-pressed={item.id === shown.id} onClick={() => { showVersion(item.id); closeOver(); }}>{t('version', { n: item.version })}</Button>)}
      </div></section>}
      <div className="draft-canvas-menu-rows">
        {pages.length > 1 && <button type="button" className="draft-canvas-menu-row" onClick={() => { setMode('all'); closeOver(); }} data-testid="draft-canvas-see-all">{t('seeAll')}</button>}
        {earlier.length > 0 && <button type="button" className="draft-canvas-menu-row" onClick={() => openOver('panel')} data-testid="draft-canvas-see-sent">{t(sentHere.length ? 'sentHere' : 'previous')}（{total(earlier)}）</button>}
        {menu?.(shown.id === latest.id)}
      </div>
    </div>
  </div>;

  const picker = useRef<HTMLInputElement>(null);
  const footer = (editable || count > 0) && <div className="draft-canvas-footer">
    {nameField}
    <Field value={textOf(OVERALL)} label={t('overall')} readOnly={busy || locked(OVERALL)} live={talking(OVERALL)} onChange={(text) => typed(OVERALL, text)} testId="draft-canvas-overall" />
    {voiceRow(OVERALL)}
    <div className="draft-canvas-actions">{!talking(OVERALL) && micButton(OVERALL)}{onAttach && <>
      <Button type="button" variant="ghost" size="icon" aria-label={t('attach')} title={t('attach')} disabled={busy} onClick={() => picker.current?.click()}><Icon name="image" /></Button>
      <input ref={picker} type="file" accept="image/*" multiple hidden onChange={(event) => { const files = [...event.target.files || []]; event.target.value = ''; if (files.length) onAttach(files); }} />
    </>}</div>
    {error && <p role="alert" className="draft-canvas-error">{t(error)}</p>}
    <Button type="button" className="draft-canvas-send" disabled={!ready || busy} onClick={() => void submit()} data-testid="draft-canvas-send">
      {preparing && !sending ? t('preparing') : compact ? count ? t('sendAll', { n: count }) : t('sendOne') : count ? `${t('send')}（${count}）` : t('send')}
    </Button>
  </div>;

  const behind = shown.id !== latest.id, gallery = compact && mode === 'all';
  return <div ref={root} className="draft-canvas" data-compact={compact || undefined} data-testid="draft-canvas" data-version={shown.version} data-mode={mode}>
    <span ref={ink} className="draft-canvas-ink" aria-hidden="true" />
    {bar ? bar({ controls: compact ? null : controls, heading: compact ? heading : null, latest: !behind })
      : <div className="draft-canvas-bar">
        {compact ? heading : <>{lead}{controls}{actions && <div className="draft-canvas-bar-end">{actions(!behind)}</div>}</>}
      </div>}
    {banner}
    {behind && <div className="draft-canvas-behind" role="status" data-testid="draft-canvas-behind">
      <span>{editable ? t('newVersion', { n: latest.version }) : t('oldVersion', { n: shown.version })}</span>
      <Button type="button" variant="outline" size="sm" onClick={() => { void closeNote(); showVersion(latest.id); }}>{t('seeLatest')}</Button>
    </div>}
    <div className="draft-canvas-body">
      <div ref={stageRef} className="draft-canvas-stage" data-editable={editable || undefined} data-gallery={gallery || undefined} onPointerDown={down} onPointerMove={drag} onPointerUp={up} onPointerCancel={up} data-testid="draft-canvas-stage">
        {stage.width > 0 && !gallery && tiles.map((tile) => <BoardTile key={`${shown.id}-${tile.board}-${tile.rect.x}-${tile.rect.y}`} board={boards[tile.board]} tile={tile} view={view} t={t}
          marks={[...marks, ...(drawing ? [{ id: 'drawing', mark: drawing, own: true }] : [])].filter((item) => item.mark.board === tile.board)} />)}
        {gallery && <PageGallery boards={boards} pages={pages} width={stage.width} t={t} marks={marks} onOpen={(index) => { setPage(index); setMode('page'); }} />}
        {!gallery && marks.map((item) => {
          const rect = markOnStage(item.mark, tiles, boards, view), board = boards[item.mark.board];
          const tile = rect && tiles.find((candidate) => candidate.board === item.mark.board);
          if (!rect || !tile || !board) return null;
          const center = badgeAt(item.mark, board);
          return <button key={item.id} type="button" data-draft-ui="" className={`draft-canvas-number draft-canvas-pin${item.own ? '' : editable ? ' is-sent is-dot' : ' is-sent'}`} aria-label={item.own || !editable ? `${item.number}` : t('sentHere')} data-testid="draft-canvas-pin" data-own={item.own}
            style={{ left: view.x + (center.x - tile.rect.x + tile.x) * view.scale, top: view.y + (center.y - tile.rect.y + tile.y) * view.scale }}
            onClick={() => { if (!item.own) { if (compact) openOver('panel'); return; } if (openId === item.id) return; void closeNote(); setOpenId(item.id); }}>{(item.own || !editable) && item.number}</button>;
        })}
        {hint && compact && !gallery && editable && !numbered.length && !drawing && <p className="draft-canvas-hint" data-testid="draft-canvas-hint">{t('hint')}</p>}
        {!compact && <div className="draft-canvas-zoom" data-draft-ui="">
          {mode === 'page' && pages.length > 1 && <PageSteps t={t} at={at} total={pages.length} onStep={step} />}
          <Button type="button" variant="ghost" size="icon" aria-label={t('zoomOut')} onClick={() => zoom(1 / 1.25)}><Icon name="minus" /></Button>
          <button type="button" className="draft-canvas-percent" title={t('fit')} aria-label={t('fit')} onClick={() => { moved.current = false; setView(fitView(mode, size, stage, compact)); }}>{Math.round(view.scale * 100)}%</button>
          <Button type="button" variant="ghost" size="icon" aria-label={t('zoomIn')} onClick={() => zoom(1.25)}><Icon name="plus" /></Button>
        </div>}
        {open && !gallery && (compact || openRect) && !over && <div ref={sheet} className="draft-canvas-popup" data-draft-ui="" role="group" aria-label={t('ask')} style={popupStyle()} data-testid="draft-canvas-popup">
          <div className="draft-canvas-popup-text"><span className="draft-canvas-number">{open.number}</span>
            <div className="draft-canvas-popup-field">
              <Field key={open.id} value={textOf(open.id)} label={t('ask')} autoFocus={!compact} readOnly={locked(open.id)} live={talking(open.id)} onChange={(text) => typed(open.id, text)} onSubmit={() => void closeNote()} testId="draft-canvas-text" />
              {compact && !talking(open.id) && micButton(open.id)}
            </div>
            {compact && <>{open.id !== freshId && removeButton(open.id)}{doneButton}</>}
          </div>
          {voiceRow(open.id)}
          {!compact && <div className="draft-canvas-actions">{!openTalking && micButton(open.id)}{removeButton(open.id)}{doneButton}</div>}
        </div>}
      </div>
      {!compact && width > 0 && <aside className="draft-canvas-side" data-testid="draft-canvas-side">{list}{footer}</aside>}
      {compact && over === 'menu' && menuPanel}
    </div>
    {compact && !gallery && (pages.length > 1 || editable || count > 0) && <div className="draft-canvas-bottom">
      {pages.length > 1 && <PageSteps t={t} at={at} total={pages.length} onStep={step} />}
      <div className="draft-canvas-bottom-end">
        {editable && undo.length > 0 && undoButton}
        {(editable || count > 0) && <Button type="button" variant={count ? 'default' : 'outline'} disabled={busy} onClick={() => openOver('panel')} data-testid="draft-canvas-review">{count ? t('sendAll', { n: count }) : t('writeOverall')}</Button>}
      </div>
    </div>}
    {compact && over === 'panel' && <div className="draft-canvas-panel" role="dialog" aria-label={t('comments')} style={{ paddingBottom: keyboard || undefined }} data-testid="draft-canvas-panel">
      <div className="draft-canvas-panel-bar"><strong>{t(count ? 'review' : 'comments')}</strong><Button type="button" variant="ghost" size="icon" aria-label={t('close')} onClick={closeOver}><Icon name="close" /></Button></div>
      {list}{footer}
    </div>}
    {askConsent !== null && <Dialog open onOpenChange={(next: boolean) => { if (!next) { setTypesFirst(true); setAskConsent(null); } }}>
      <DialogContent showCloseButton={false}>
        <DialogHeader><DialogTitle>{t('consentTitle')}</DialogTitle><DialogDescription>{consentBody}</DialogDescription></DialogHeader>
        <DialogFooter>
          <Button variant="outline" onClick={() => { setTypesFirst(true); setAskConsent(null); }}>{t('consentLater')}</Button>
          <Button onClick={() => { grantVoiceConsent(); setAskConsent(null); setWanted(askConsent); }}>{t('consentAllow')}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>}
  </div>;
}

function PageSteps({ t, at, total, onStep }: { t: ReturnType<typeof draftText>; at: number; total: number; onStep: (delta: number) => void }) {
  const { Button } = useHost();
  return <div className="draft-canvas-steps" data-testid="draft-canvas-steps">
    <Button type="button" variant="ghost" size="icon" aria-label={t('prev')} disabled={at === 0} onClick={() => onStep(-1)} data-testid="draft-canvas-prev"><Icon name="chevron-left" /></Button>
    <span>{t('pageOf', { n: at + 1, total })}</span>
    <Button type="button" variant="ghost" size="icon" aria-label={t('next')} disabled={at === total - 1} onClick={() => onStep(1)} data-testid="draft-canvas-next"><Icon name="chevron-right" /></Button>
  </div>;
}

/** All screens on a phone: two per row, a landscape screen gets its own row; tapping one goes to that page */
function PageGallery({ boards, pages, width, marks, t, onOpen }: { boards: DraftBoard[]; pages: DraftPage[]; width: number; marks: { id: string; mark: DraftMark; own: boolean }[]; t: ReturnType<typeof draftText>; onOpen: (index: number) => void }) {
  const gap = 12, half = (width - gap * 3) / 2;
  return <div className="draft-canvas-gallery" data-draft-ui="" data-testid="draft-canvas-gallery">
    {pages.map((page, index) => {
      const wide = page.rect.w > page.rect.h, scale = (wide ? width - gap * 2 : half) / page.rect.w;
      return <div key={index} className="draft-canvas-thumb-page" style={{ gridColumn: wide ? '1 / -1' : undefined, height: page.rect.h * scale + 28 }}>
        <BoardTile board={boards[page.board]} tile={pageTiles(page)[0]} view={{ x: 0, y: 0, scale }} t={t} marks={marks.filter((item) => item.mark.board === page.board)} />
        <button type="button" aria-label={t('pageOf', { n: index + 1, total: pages.length })} onClick={() => onOpen(index)} data-testid="draft-canvas-open-page"><span>{index + 1}</span></button>
      </div>;
    })}
  </div>;
}

function BoardTile({ board, tile, view, marks, t }: { board: DraftBoard; tile: DraftTile; view: DraftView; marks: { id: string; mark: DraftMark; own: boolean }[]; t: ReturnType<typeof draftText> }) {
  const { Button } = useHost();
  const [failed, setFailed] = useState(0);
  const { rect } = tile, { scale } = view;
  return <div className="draft-canvas-tile" style={{ left: view.x + tile.x * scale, top: view.y + tile.y * scale, width: rect.w * scale, height: rect.h * scale }} data-testid="draft-canvas-tile">
    {failed % 2 === 1
      ? <div role="alert" className="draft-canvas-broken" data-draft-ui=""><p>{t('loadFailed')}</p><Button type="button" variant="outline" size="sm" onClick={() => setFailed(failed + 1)}>{t('retry')}</Button></div>
      : <img key={failed} src={board.url} alt="" draggable={false} onError={() => setFailed(failed + 1)} style={{ left: -rect.x * scale, top: -rect.y * scale, width: board.width * scale, height: board.height * scale }} />}
    <svg viewBox={`${rect.x} ${rect.y} ${rect.w} ${rect.h}`} preserveAspectRatio="none" aria-hidden="true">
      {marks.map(({ id, mark, own }) => {
        const path = markPath(mark, board, 1 / scale);
        return path && <g key={id} className={own ? undefined : 'is-sent'}><path className="draft-canvas-halo" d={path} /><path className="draft-canvas-line" d={path} /></g>;
      })}
    </svg>
  </div>;
}
