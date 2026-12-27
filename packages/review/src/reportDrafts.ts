import { useEffect, useSyncExternalStore } from 'react';
import { syncSpeechNotes } from './reportNoteEdit';

// Report drafts (circled screenshots, recordings, transcripts), stored in this device's IndexedDB. Shared by
// ParallelPreview's "use it" view and the host app's change-request flow. The caller decides where a draft is sent
// (e.g. a box's reports); this module only saves, loads and clears.
// The database name and keys keep the psbx-* prefix so drafts already stored are not lost.

// design: reported from a draft / architecture diagram / schema; label names which one and its version (e.g. a draft's
// title and v3).
// attachment: an image the person attached to the report (photo library, file, paste), not captured from the box screen.
export interface ReportSource { kind: 'step' | 'session' | 'design' | 'attachment'; label: string; at?: string; seconds?: number; recordingId?: string }
// labels: text the person wrote on the image; x, y is its position on the image (0-1, top left is 0,0). It is drawn on the
// image too, but is attached separately so the AI does not have to read it from pixels.
export interface ReportLabel { text: string; x: number; y: number }
// speech: for a note captured while talking in the "use it" view, where its speech sits in the session transcript (ms, from
// opening the screenshot to pressing Finish). Editing the note text updates those transcript lines (reportNoteEdit.ts).
export interface ReportNote { id: string; text: string; source: ReportSource; image?: Blob; audio?: Blob; labels?: ReportLabel[]; speech?: { startMs: number; endMs: number } }
export interface TranscriptSegment { startMs: number; endMs: number; text: string }
// replay: page structure recorded with rrweb on the product page in the browser "use it" view (gzipped JSON); after
// sending it is rendered into video in the box.
// startedAt: when audio recording started (epoch ms), used to align the audio when rendering the replay.
export interface ReviewRecording { id: string; video?: Blob; audio?: Blob; replay?: Blob; replayTruncated?: boolean; startedAt?: number; durationMs: number; transcript: TranscriptSegment[]; events: unknown[]; timingVersion?: 2; transcriptionError?: boolean }
export interface ReportDraft { id: string; reviewId?: string; text: string; notes: ReportNote[]; recordings: ReviewRecording[] }
const sentKey = (key: string) => `psbx-report-sent:${key}`;
const drafts = new Map<string, ReportDraft>();
const listeners = new Set<() => void>();
const loading = new Map<string, Promise<void>>();
const writes = new Map<string, Promise<void>>();
const empty = (): ReportDraft => ({ id: crypto.randomUUID(), text: '', notes: [], recordings: [] });
let database: Promise<IDBDatabase> | undefined;
function db(): Promise<IDBDatabase> {
  if (database) return database;
  const opening = new Promise<IDBDatabase>((resolve, reject) => {
    const open = indexedDB.open('psbx-review-drafts', 1);
    open.onupgradeneeded = () => open.result.createObjectStore('drafts');
    open.onsuccess = () => {
      // iOS closes the connection when the app is suspended or memory is tight: drop it and reopen next time.
      open.result.onclose = () => { if (database === opening) database = undefined; };
      resolve(open.result);
    };
    open.onerror = () => reject(open.error);
  });
  database = opening;
  opening.catch(() => { if (database === opening) database = undefined; });
  return opening;
}
// After the system drops the connection, transactions keep failing (WebKit reports "Attempt to delete range from database
// without an in-progress transaction" or InvalidStateError), and a close event may not fire: retry on a new connection.
async function withConnection<T>(run: (connection: IDBDatabase) => Promise<T>): Promise<T> {
  const opened = db();
  try { return await run(await opened); }
  catch {
    if (database === opened) { database = undefined; void opened.then((connection) => connection.close(), () => {}); }
    return run(await db());
  }
}
async function read(key: string): Promise<ReportDraft | undefined> {
  return withConnection((connection) => new Promise((resolve, reject) => {
    const req = connection.transaction('drafts').objectStore('drafts').get(key);
    req.onsuccess = () => resolve(req.result); req.onerror = () => reject(req.error);
  }));
}
async function persist(key: string, value?: ReportDraft) {
  return withConnection((connection) => new Promise<void>((resolve, reject) => {
    const tx = connection.transaction('drafts', 'readwrite');
    if (value) tx.objectStore('drafts').put(value, key); else tx.objectStore('drafts').delete(key);
    tx.oncomplete = () => resolve();
    tx.onerror = (event) => reject((event.target as IDBRequest)?.error || tx.error || new Error('Draft storage failed'));
    tx.onabort = () => reject(tx.error || new Error('Draft storage transaction aborted'));
  }));
}
// In the iOS app WebView, blobs read from IndexedDB fail with NotFoundError once their record is
// written again, which broke previews and uploads of earlier screenshots and recordings. Keep loaded media in memory.
// An unreadable file is dropped: storing it fails ("Error preparing Blob/File data"), which would block every later save, delete included.
async function inMemory(draft: ReportDraft): Promise<ReportDraft> {
  const copy = (blob?: Blob) => blob && blob.arrayBuffer().then((data) => new Blob([data], { type: blob.type }), () => undefined);
  return { ...draft,
    notes: await Promise.all(draft.notes.map(async (note) => ({ ...note, image: await copy(note.image), audio: await copy(note.audio) }))),
    recordings: await Promise.all(draft.recordings.map(async (recording) => ({ ...recording, video: await copy(recording.video), audio: await copy(recording.audio), replay: await copy(recording.replay) }))),
  };
}
export async function loadReportDraft(key: string) {
  if (loading.has(key)) return loading.get(key);
  const promise = read(key).then(async (saved) => {
    // An accepted upload stays sent even if WebKit failed to remove its local blobs.
    try { if (saved?.id === localStorage.getItem(sentKey(key))) saved = undefined; } catch { /* storage unavailable */ }
    // Drafts saved by older versions have not synced text edited in the screenshot editor into the transcript: sync once on
    // open (in memory only; the next save writes it back)
    if (saved) saved = syncSpeechNotes(await inMemory(saved));
    if (!drafts.has(key)) drafts.set(key, saved || empty());
    listeners.forEach((listener) => listener());
  }).catch(() => { if (!drafts.has(key)) drafts.set(key, empty()); listeners.forEach((listener) => listener()); });
  loading.set(key, promise); return promise;
}
// A page embedded in another site (e.g. a product shown in an iframe in the "use it" view) cannot store files such as
// recordings and screenshots on iPhone: IndexedDB always fails with UnknownError "Error preparing Blob/File data to be
// stored in object store", however often it is retried.
// In that case the draft lives only in memory: finishing and sending to the AI still work, but it is gone after a reload.
const memoryOnly = new Set<string>();
function blobStorageRejected(error: unknown): boolean {
  return String((error as { message?: unknown } | null)?.message ?? '').includes('Error preparing Blob/File data');
}
export async function updateReportDraft(key: string, change: (current: ReportDraft) => ReportDraft): Promise<void> {
  await loadReportDraft(key);
  // Apply changes inside the per-box queue so two quick notes cannot overwrite each other.
  // Keep the previous draft visible when persistence fails so the user can retry.
  const pending = (writes.get(key) || Promise.resolve()).catch(() => {}).then(async () => {
    const next = change(drafts.get(key)!);
    if (next === drafts.get(key)) return;
    try { await persist(key, next); }
    catch (error) {
      if (!blobStorageRejected(error)) throw error;
      if (!memoryOnly.has(key)) {
        memoryOnly.add(key);
        console.warn(`[report-draft] ${key} can't store files here, keeping this draft in memory: ${(error as Error).name} ${(error as Error).message}`);
      }
    }
    drafts.set(key, next);
    listeners.forEach((listener) => listener());
  });
  writes.set(key, pending); await pending;
}
// When the app goes to the background, iOS suspends WebKit's storage process and aborts pending transactions (WebKit
// reports "Attempt to delete range from database without an in-progress transaction"); retrying fails until it is back in
// the foreground. A recording must not be lost this way: wait until the page is in the foreground and storage resumes,
// then save; failures in the foreground retry after a second, up to attempts times.
export function waitForForeground(settleMs = 1000): Promise<void> {
  return new Promise((resolve) => {
    const check = () => {
      if (document.visibilityState !== 'visible') return;
      document.removeEventListener('visibilitychange', check);
      setTimeout(resolve, settleMs);
    };
    document.addEventListener('visibilitychange', check);
    check();
  });
}
export async function updateReportDraftAfterSuspend(key: string, change: (current: ReportDraft) => ReportDraft,
  { attempts = 6, foreground = waitForForeground, log = console.warn }: { attempts?: number; foreground?: () => Promise<void>; log?: (message: string) => void } = {}): Promise<void> {
  for (let attempt = 1; ; attempt++) {
    try { return await updateReportDraft(key, change); }
    catch (error) {
      log(`[report-draft] save attempt ${attempt}/${attempts} failed visibility=${typeof document === 'undefined' ? '-' : document.visibilityState}: ${error instanceof Error ? `${error.name} ${error.message}` : error}`);
      if (attempt >= attempts) throw error;
      await foreground();
    }
  }
}
// The draft after all queued saves are written (for reads outside React, e.g. getting the segments before continuing a
// recording).
export async function readReportDraft(key: string): Promise<ReportDraft> {
  await loadReportDraft(key);
  await writes.get(key)?.catch(() => {});
  return drafts.get(key)!;
}
export function useReportDraft(key: string) {
  useEffect(() => { void loadReportDraft(key); }, [key]);
  return useSyncExternalStore((listener) => { listeners.add(listener); return () => { listeners.delete(listener); }; }, () => drafts.get(key));
}
export function reportDraftKey(tenantId: string, boxId: string) { return `${tenantId}:${boxId}`; }
// The draft was sent (the server accepted it): remember it as sent, switch to an empty draft, then clear its files from
// this device. Failing to clear is not an error: on reload, a draft whose id was sent counts as no draft (loadReportDraft).
export async function finishSentReportDraft(key: string, draftId: string, log: (message: string) => void = console.warn): Promise<void> {
  try { localStorage.setItem(sentKey(key), draftId); } catch { /* the server receipt remains authoritative */ }
  drafts.set(key, empty()); listeners.forEach((listener) => listener());
  try { await persist(key); }
  catch (error) { log(`[report-cleanup] ${error instanceof Error ? error.name : 'storage error'}`); }
}
// Delete drafts on this device that can no longer be sent (the caller decides which, e.g. those of removed boxes), along with
// their recordings and screenshots. Drafts read or changed in this session may be in use and are kept. Returns how many
// were deleted.
export async function pruneReportDrafts(shouldDelete: (key: string) => boolean): Promise<number> {
  const keys = await withConnection((connection) => new Promise<IDBValidKey[]>((resolve, reject) => {
    const req = connection.transaction('drafts').objectStore('drafts').getAllKeys();
    req.onsuccess = () => resolve(req.result); req.onerror = () => reject(req.error);
  }));
  const stale = keys.filter((key): key is string => typeof key === 'string' && !drafts.has(key) && !loading.has(key) && shouldDelete(key));
  for (const key of stale) {
    await persist(key);
    try { localStorage.removeItem(sentKey(key)); } catch { /* storage unavailable */ }
  }
  return stale.length;
}

export async function captureFrame(source: HTMLVideoElement | HTMLImageElement | HTMLCanvasElement): Promise<Blob> {
  const width = source instanceof HTMLVideoElement ? source.videoWidth : source instanceof HTMLImageElement ? source.naturalWidth : source.width;
  const height = source instanceof HTMLVideoElement ? source.videoHeight : source instanceof HTMLImageElement ? source.naturalHeight : source.height;
  if (!width || !height) throw new Error('No frame');
  const canvas = document.createElement('canvas'); canvas.width = width; canvas.height = height;
  const ctx = canvas.getContext('2d'); if (!ctx) throw new Error('No canvas');
  ctx.drawImage(source, 0, 0);
  return new Promise((resolve, reject) => canvas.toBlob((blob) => blob ? resolve(blob) : reject(new Error('No frame')), 'image/jpeg', 0.9));
}
