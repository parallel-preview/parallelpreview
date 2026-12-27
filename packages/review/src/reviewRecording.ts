import { claimMic, connectRealtimeTranscription, createLiveTranscript, createLivePreview, hasVoice, joinPolished, polishSegment, previewConnect, segmentText } from './host/voice';
import { ALL_PLUGINS, registerReloadGuard } from './host/platform';
import type { LiveTranscript, LivePolishOptions, LivePreview, RealtimeTranscriptionSession, TranscriptionConnect, VoiceActivity } from './voiceTypes';
import { readReportDraft, updateReportDraft, updateReportDraftAfterSuspend, type ReviewRecording, type TranscriptSegment } from './reportDrafts';
import { syncSpeechNotes } from './reportNoteEdit';
import { frameSize } from './frameSize';
import { waitForFirstFrame } from './firstFrame';

export interface ReviewRecorder {
  id: string;
  snapshot: () => Promise<Blob>;
  elapsed: () => number;
  stop: (options?: { background?: boolean; discard?: boolean }) => Promise<void>;
  audioAvailable: boolean;
  // Audio only (using the product in a browser, with the product in an iframe): messages say "recording", not "video".
  audioOnly: boolean;
  // onPolishing: in live mode, part of this note's speech is being polished by AI
  beginDictation: (onText: (text: string) => void, onError: () => void, onActivity?: (activity: VoiceActivity) => void, onPolishing?: (polishing: boolean) => void) => ReviewDictation;
}
// finish returns the time range of this note's speech in the transcript (from opening the capture to pressing done),
// stored on the note so later text edits update those transcript segments.
export interface ReviewDictation { finish: () => Promise<{ startMs: number; endMs: number }>; cancel: () => void }
// transcript / hint: the text the transcript line should show now, or the hint to show (shown when hint is not idle); see liveLine.ts.
// polishing: in live mode a segment is being polished by AI (the recording bar doesn't show it: that line only shows what was heard,
// and the polished text goes into the input box).
export interface ReviewRecordingStatus {
  seconds: number; transcript: string; transcriptionError: boolean; hint: VoiceActivity; polishing?: boolean;
}

// audioOnly: the product is open in an iframe in an ordinary browser (or the host app records itself), so frame pixels are
// unavailable; only audio and the transcript are recorded, and the page draws screenshots and hands them over.
// replay: the page structure recorded by rrweb, gzipped at the end and saved with the audio, to be replayed as video later
// (inside the box for ParallelPreview, or on the host app's backend).
// overlay: drawn over each frame after it is painted (laser pointer lines), so it is recorded into the video.
export type RecordingSource = { snapshot: () => Promise<Blob>; frame?: () => HTMLImageElement | HTMLCanvasElement; captureReport?: () => Promise<Blob>; events?: () => Promise<unknown[]>; replay?: () => Promise<unknown[]>; fps?: number; audioOnly?: boolean; overlay?: (ctx: CanvasRenderingContext2D, width: number, height: number) => void };
// The transcript appears while speaking (createLiveTranscript in host/voice); the recorder decides this, not the product: while
// speaking, the transcript line shows preview text (the preview connection follows transcribe);
// when a sentence ends the raw text appears, when a passage ends AI polish replaces the raw text, and new speech takes priority.
// Text spoken during a capture and the saved transcript also use the polished text.
// transcribe: where speech-to-text connects and how its token is obtained (ParallelPreview connects to the server; a host app
// may use its own backend). log: where recording and transcription problems are logged.
// polish: which model polishes and with what context (no polish if not given); also accepted as live.polish (the form shared by
// plugin shells); when both are given, the top-level one wins.
// Other live fields are ignored.
export interface ReviewRecordingOptions {
  transcribe: TranscriptionConnect; draftKey: string; reviewId?: string; log?: (message: string) => void;
  polish?: LivePolishOptions | null;
  live?: { polish?: LivePolishOptions | null } | null;
}

// At most this many characters of replay (uncompressed JSON); beyond that, collection stops and is marked truncated; audio continues.
const REPLAY_MAX_CHARS = 60 * 1024 * 1024;
// On finish in live mode, wait at most this long for the last passage to be polished (polish itself times out after 6s and
// keeps the raw text); no wait when going to the background
const LIVE_POLISH_WAIT_MS = 7000;
// When a capture is done, wait at most this long for this note's speech to be polished
const NOTE_POLISH_WAIT_MS = 7000;

const waitAtMost = (work: Promise<unknown>, ms: number) => Promise.race([work, new Promise((resolve) => setTimeout(resolve, ms))]);

async function gzipJson(value: unknown): Promise<Blob | undefined> {
  if (typeof CompressionStream === 'undefined') return undefined;
  const stream = new Blob([JSON.stringify(value)]).stream().pipeThrough(new CompressionStream('gzip'));
  return new Blob([await new Response(stream).arrayBuffer()], { type: 'application/gzip' });
}

async function paintSource(source: RecordingSource, canvas: HTMLCanvasElement) {
  if (!source.frame) await paint(await source.snapshot(), canvas);
  else {
    const element = source.frame();
    const { width, height } = frameSize(element);
    if (!width || !height) throw new Error('Screen not ready');
    if (canvas.width !== width || canvas.height !== height) { canvas.width = width; canvas.height = height; }
    // The live image is already decoded. Copy it directly instead of encoding a
    // JPEG and decoding that JPEG again eight times a second on the phone.
    canvas.getContext('2d')?.drawImage(element, 0, 0);
  }
  const ctx = source.overlay && canvas.getContext('2d');
  if (ctx) source.overlay!(ctx, canvas.width, canvas.height);
}

export function recordingTime(ms: number): string {
  const seconds = Math.max(0, Math.floor(ms / 1000));
  return `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, '0')}`;
}

async function paint(blob: Blob, canvas: HTMLCanvasElement) {
  const bitmap = await createImageBitmap(blob);
  try {
    if (canvas.width !== bitmap.width || canvas.height !== bitmap.height) {
      canvas.width = bitmap.width; canvas.height = bitmap.height;
    }
    canvas.getContext('2d')?.drawImage(bitmap, 0, 0);
  } finally { bitmap.close(); }
}

// Draw the locally rendered product into a canvas; captureStream encodes the actual
// sequence of frames. The child's touch/scroll/rendering path does not cross the network.
export async function startReviewRecording(source: RecordingSource, { transcribe, draftKey, reviewId, log = console.warn, polish = null, live }: ReviewRecordingOptions,
  onStatus: (status: ReviewRecordingStatus) => void): Promise<ReviewRecorder> {
  const logVoiceIssue = log;
  const audioOnly = !!source.audioOnly;
  if (typeof MediaRecorder === 'undefined' || (!audioOnly && !HTMLCanvasElement.prototype.captureStream)) throw new Error('Screen recording is unavailable on this device');
  const canvas = document.createElement('canvas');
  if (!audioOnly) {
    const waitStarted = Date.now();
    await waitForFirstFrame(async () => {
      if (source.frame) await paintSource(source, canvas);
      else await paint(await (source.captureReport ?? source.snapshot)(), canvas);
    }).catch((error) => {
      logVoiceIssue(`[review-recording] first frame failed after ${Date.now() - waitStarted}ms: ${error instanceof Error ? error.message : error}`);
      throw error;
    });
  }
  const fps = source.fps ?? 8;
  const videoTracks = audioOnly ? [] : canvas.captureStream(fps).getTracks();
  let microphone: MediaStream | null = null;
  try { microphone = await navigator.mediaDevices.getUserMedia({ audio: true }); }
  catch (error) { logVoiceIssue(`[RecordingFail-DEBUG] microphone unavailable ${error instanceof Error ? `${error.name}: ${error.message}` : error}`); /* The user can still use the product and attach typed notes with a screen recording. */ }
  // The always-listening mic (claimMic in host/voice) pauses its own capture while this records and resumes afterwards
  const releaseMic = microphone ? claimMic('review-recording') : () => {};
  const stream = new MediaStream([...videoTracks, ...(microphone?.getAudioTracks() || [])]);
  const mime = (audioOnly ? ['audio/mp4', 'audio/webm;codecs=opus', 'audio/webm'] : ['video/mp4', 'video/webm;codecs=vp8,opus', 'video/webm']).find((value) => MediaRecorder.isTypeSupported(value));
  // Audio only with no microphone: nothing to record, but this session's events and screenshots are still kept.
  let recorder: MediaRecorder | null = null;
  try {
    if (stream.getTracks().length) recorder = new MediaRecorder(stream, mime ? (audioOnly ? { mimeType: mime, audioBitsPerSecond: 48_000 } : { mimeType: mime, videoBitsPerSecond: 400_000 }) : undefined);
  } catch (error) { releaseMic(); stream.getTracks().forEach((track) => track.stop()); throw error; }
  const chunks: Blob[] = [];
  if (recorder) recorder.ondataavailable = (event) => { if (event.data.size) chunks.push(event.data); };
  if (recorder) recorder.onerror = (event) => {
    const error = (event as Event & { error?: DOMException }).error;
    logVoiceIssue(`[review-recording] recorder ${error?.name ?? 'error'} ${error?.message ?? ''} mime=${recorder?.mimeType} canvas=${canvas.width}x${canvas.height}`);
  };
  const started = Date.now();
  const recordingId = crypto.randomUUID();
  let closed = false, acceptTranscript = true, liveTranscript = '', transcriptionError = false, activity: VoiceActivity = 'idle', hint: VoiceActivity = 'idle';
  let transcriptionPromise: Promise<RealtimeTranscriptionSession | null> | null = null;
  const segmentsById = new Map<string, TranscriptSegment>(), events: unknown[] = [];
  let droppedEvents = 0;
  const replay: unknown[] = [];
  let replayChars = 0, replayTruncated = false;
  const addReplay = (next: unknown[]) => {
    if (!next.length || replayTruncated) return;
    const size = JSON.stringify(next).length;
    if (replayChars + size > REPLAY_MAX_CHARS) { replayTruncated = true; return; }
    replayChars += size;
    replay.push(...next);
  };
  const dictationListeners = new Set<{ error: () => void; activity?: (activity: VoiceActivity) => void }>();
  const addEvents = (next: unknown[]) => {
    for (const item of next) {
      if (events.length >= 4000) { events.shift(); droppedEvents++; }
      events.push(item);
    }
  };
  let polishing = false;
  const publish = () => onStatus({ seconds: Math.round((Date.now() - started) / 1000), transcript: liveTranscript, transcriptionError, hint, polishing });
  // Preview connection. Like a subtitle, the transcript line holds only the current sentence (preview while speaking, replaced by
  // the final sentence when done; never by the polished text), and switches to the next sentence as soon as it has text.
  // "Recording / recognizing" only appears before there is any text; once there is text it is not covered, so the line doesn't
  // flicker between text, a status and nothing.
  let preview: LivePreview | null = null;
  let voiceLine: LiveTranscript | null = null;
  const noteListeners = new Set<() => void>();
  // The transcript line always shows recorded text; preview text while speaking, and "recording" only when this sentence has no preview yet
  const updateLine = () => {
    if (!voiceLine) return;
    liveTranscript = voiceLine.current();
    hint = liveTranscript ? 'idle' : voiceLine.waitingPreview() ? 'hearing' : activity === 'recognizing' ? 'recognizing' : 'idle';
  };
  // Without a speech pipeline from the host app there is no live line; the connect below fails and marks the transcript unavailable.
  if (microphone && hasVoice()) {
    const segmentPolish = polish ?? live?.polish ?? null;
    preview = createLivePreview({ connect: previewConnect(transcribe), onText: (text) => voiceLine?.preview(text), log });
    voiceLine = createLiveTranscript({
      polish: segmentPolish ? (request) => polishSegment(segmentPolish, request, log) : null,
      resetPreview: () => preview?.reset(),
      onChange: () => {
        if (!voiceLine || !acceptTranscript) return;
        updateLine();
        polishing = voiceLine.polishing() && activity !== 'hearing';
        publish();
        noteListeners.forEach((listener) => listener());
      },
      log,
    });
  }
  const transcriptionFailed = (reason?: string) => {
    if (reason && !transcriptionError) logVoiceIssue(`[review-recording] transcription ${reason}`);
    transcriptionError = true; publish(); dictationListeners.forEach((listener) => listener.error());
  };
  if (microphone) {
    // A transcription failure leaves the video/audio intact and shows the partial text.
    transcriptionPromise = connectRealtimeTranscription(microphone, transcribe, () => {}, () => transcriptionFailed(), {
      log,
      recordingStartedAt: started,
      onItem: (item) => {
        if (!acceptTranscript) return;
        const text = item.text.trim();
        segmentsById.set(item.id, { startMs: item.startMs, endMs: item.endMs ?? item.startMs, text });
        voiceLine?.item(item);
      },
      onActivity: (next) => {
        if (!acceptTranscript) return;
        activity = next;
        dictationListeners.forEach((listener) => listener.activity?.(next));
        preview?.speaking(next === 'hearing');
        voiceLine?.activity(next);
      },
      onAudio: preview ? (pcm) => preview?.push(pcm) : undefined,
    }).then((session) => { if (!acceptTranscript) session.close(); return session; }).catch((error) => { transcriptionFailed(`connect ${error instanceof Error ? error.message : error}`); return null; });
  }
  try { recorder?.start(2000); }
  catch (error) { closed = true; releaseMic(); stream.getTracks().forEach((track) => track.stop()); throw error; }
  // While recording, until it is saved into the draft, block reloads for plugin version changes and web updates (registerReloadGuard):
  // otherwise publishing a new version would swap the plugin mid-session, drop the recording, reopen the product page and restart at 0:00.
  // Released once saved (or when there is nothing to save); if saving fails it stays blocked, and pressing done again re-saves.
  let reloadReleased = false;
  const unregisterReload = registerReloadGuard(() => (reloadReleased ? null : 'review-recording'), ALL_PLUGINS);
  const releaseReload = () => { reloadReleased = true; unregisterReload(); };
  let running = false, frameTicks = 0, freshFrames = 0, frameError = '';
  // If the canvas doesn't change no frames are emitted and the video freezes, ending well short of the audio: repaint the last
  // frame when no new frame is available.
  const repeatFrame = () => { if (canvas.width && canvas.height) canvas.getContext('2d')?.drawImage(canvas, 0, 0); };
  const frameTimer = window.setInterval(async () => {
    if (closed || audioOnly) return;
    frameTicks++;
    // The previous frame is still being captured (slow source): repaint the last frame so the timer doesn't stall.
    if (running) { repeatFrame(); return; }
    running = true;
    try { await paintSource(source, canvas); freshFrames++; } catch (error) {
      // The screen is mid-capture or not ready yet: repaint the last frame.
      frameError = error instanceof Error ? error.message : String(error);
      repeatFrame();
    }
    finally { running = false; }
  }, Math.round(1000 / fps));
  const eventTimer = window.setInterval(async () => {
    if (closed) return;
    try { if (source.events) addEvents(await source.events()); } catch { /* keep recording */ }
    try { if (source.replay) addReplay(await source.replay()); } catch { /* keep recording */ }
  }, 1000);
  const clockTimer = window.setInterval(publish, 1000);
  let stopPromise: Promise<void> | undefined, stopFailed = false;
  // The recording is complete and only needs saving into the draft: keep it if saving fails, so pressing "finish recording"
  // again re-saves just this part instead of losing it.
  let unsaved: ReviewRecording | undefined;
  const saveRecording = async () => {
    const record = unsaved!;
    try {
      // Text edited in the capture editor for screenshots in this recording must be applied to the transcript (reportNoteEdit.ts)
      await updateReportDraftAfterSuspend(draftKey, (draft) => draft.recordings.some((item) => item.id === record.id) ? draft
        : syncSpeechNotes({ ...draft, reviewId: draft.reviewId || reviewId, recordings: [...draft.recordings, record] }), { log });
      unsaved = undefined;
    } catch (error) {
      log(`[RecordingFail-DEBUG] save draft failed ${error instanceof Error ? `${error.name}: ${error.message}` : error} bytes=${(record.video ?? record.audio)?.size ?? 0} replay=${record.replay?.size ?? 0} mic=${!!microphone}`);
      throw error;
    }
  };
  const dropNotes = () => updateReportDraft(draftKey, (draft) => {
    const notes = draft.notes.filter((note) => note.source.recordingId !== recordingId);
    return notes.length === draft.notes.length ? draft : { ...draft, notes };
  });
  // Finishing failed before (stopFailed): if saving failed (unsaved is still set), pressing done again only re-saves this part;
  // discarding only clears this part's screenshots again.
  // Without this, a failure would keep returning the same error, even on discard, and the screen could not be left.
  const stop = (options?: { background?: boolean; discard?: boolean }) => {
    if (stopFailed && (unsaved || options?.discard)) {
      if (options?.discard) unsaved = undefined;
      stopFailed = false;
      stopPromise = unsaved ? saveRecording() : dropNotes();
    }
    const current = stopPromise ??= finish(options);
    current.catch(() => { if (stopPromise === current) stopFailed = true; });
    current.then(releaseReload, () => { if (!unsaved) releaseReload(); });
    return current;
  };
  const finish = async (options?: { background?: boolean; discard?: boolean }) => {
    closed = true;
    releaseMic();
    const endedAt = Date.now();
    const transcriptionWaitMs = options?.background ? 700 : 5000;
    clearInterval(frameTimer); clearInterval(eventTimer); clearInterval(clockTimer); preview?.close();
    const active = recorder && recorder.state !== 'inactive' ? recorder : null;
    const videoStopped = active
      ? new Promise<void>((resolve) => { active.onstop = () => resolve(); active.stop(); })
      : Promise.resolve();
    if (options?.discard) {
      // Close immediately; unmount/background cleanup shares stopPromise and cannot save later.
      acceptTranscript = false;
      dictationListeners.clear();
      noteListeners.clear();
      voiceLine?.close();
      void transcriptionPromise?.then((session) => session?.close());
      stream.getTracks().forEach((track) => track.stop());
      await videoStopped;
      chunks.length = 0;
      segmentsById.clear();
      events.length = 0;
      replay.length = 0;
      await dropNotes();
      return;
    }
    // More than half of the frames were repaints of the previous one: the video would look like a few still images, so log the
    // source and the last error.
    if (!audioOnly && frameTicks >= 10 && freshFrames * 2 < frameTicks) {
      logVoiceIssue(`[review-recording] frames fresh=${freshFrames}/${frameTicks} fps=${fps} canvas=${canvas.width}x${canvas.height} lastError=${frameError || 'slow capture'}`);
    }
    if (source.events && !options?.background) {
      try { addEvents(await Promise.race([source.events(), new Promise<unknown[]>((resolve) => setTimeout(() => resolve([]), 500))])); }
      catch { /* ignore */ }
    }
    // The product page sends its last batch of replay only after it receives "stop": wait a moment before collecting.
    if (source.replay) {
      await new Promise((resolve) => setTimeout(resolve, options?.background ? 100 : 400));
      try { addReplay(await source.replay()); } catch { /* ignore */ }
    }
    await videoStopped;
    let transcription: RealtimeTranscriptionSession | null = null;
    try {
      if (transcriptionPromise) {
        transcription = await Promise.race([transcriptionPromise, new Promise<null>((resolve) => setTimeout(() => resolve(null), transcriptionWaitMs))]);
        if (transcription) {
          const completed = await Promise.race([transcription.finish().then(() => true), new Promise<false>((resolve) => setTimeout(() => resolve(false), transcriptionWaitMs))]);
          if (!completed) transcriptionFailed(`finish timed out after ${transcriptionWaitMs}ms`);
        } else transcriptionFailed(`not connected after ${transcriptionWaitMs}ms`);
      }
    } catch { transcriptionFailed(); /* partial transcript is still useful; the session reported why */ }
    // live: hand over the remaining passage and wait for its polish (no wait when going to the background; unfinished ones keep the raw text)
    if (voiceLine) await waitAtMost(voiceLine.finish(), options?.background ? 0 : LIVE_POLISH_WAIT_MS);
    acceptTranscript = false;
    voiceLine?.close();
    noteListeners.clear();
    transcription?.close();
    stream.getTracks().forEach((track) => track.stop());
    const media = recorder ? new Blob(chunks, { type: recorder.mimeType || (audioOnly ? 'audio/webm' : 'video/webm') }) : undefined;
    // The recorder produced nothing: usually stopped right after starting (the phone app came back and left again within
    // milliseconds). This is not a save failure: throwing here would leave nothing to re-save, so done and discard would both
    // return the same error and the draft view could not be left.
    // If there is speech, a web replay or screenshots linked to this part, save it anyway (without video); otherwise skip this part.
    const noMedia = !!media && !media.size;
    if (noMedia) logVoiceIssue(`[RecordingFail-DEBUG] no media chunks=${chunks.length} mime=${recorder?.mimeType} ms=${endedAt - started} mic=${!!microphone} background=${!!options?.background} vis=${document.visibilityState}`);
    if (droppedEvents) events.unshift({ kind: 'dropped', count: droppedEvents });
    const transcript = savedTranscript();
    let replayFile: Blob | undefined;
    try { replayFile = replay.length ? await gzipJson(replay) : undefined; } catch { replayFile = undefined; }
    if (noMedia && !transcript.length && !replayFile && !(await readReportDraft(draftKey)).notes.some((note) => note.source.recordingId === recordingId)) return;
    unsaved = { id: recordingId, ...(noMedia ? {} : audioOnly ? { audio: media } : { video: media }), startedAt: started, durationMs: endedAt - started, transcript, events, timingVersion: 2, transcriptionError,
      ...(replayFile ? { replay: replayFile, ...(replayTruncated ? { replayTruncated: true } : {}) } : {}) };
    await saveRecording();
  };
  // The saved transcript: in live mode each polished passage becomes one segment (starting at its first sentence and ending at its
  // last; passages with only filler words are dropped);
  // raw-text passages, and recordings without live mode, stay sentence by sentence
  const savedTranscript = (): TranscriptSegment[] => {
    const merged: TranscriptSegment[] = [];
    const covered = new Set<string>();
    for (const segment of voiceLine?.segments() ?? []) {
      if (!segment.items.length || !segment.outcome || segment.outcome.kind === 'raw') continue;
      segment.items.forEach((item) => covered.add(item.id));
      merged.push({ startMs: segment.items[0].startMs, endMs: Math.max(...segment.items.map((item) => item.endMs ?? item.startMs)), text: segmentText(segment) });
    }
    return [...merged, ...[...segmentsById].filter(([id]) => !covered.has(id)).map(([, segment]) => segment)]
      .filter((segment) => segment.text).sort((a, b) => a.startMs - b.startMs);
  };
  const beginDictation = (onText: (text: string) => void, onError: () => void, onActivity?: (activity: VoiceActivity) => void, onPolishing?: (polishing: boolean) => void): ReviewDictation => {
    let since = Infinity;
    let until = Infinity;
    // live: serial number of the cut made when the capture opened (previews spoken after it belong to this note)
    let cutSerial = Infinity;
    const inNote = (item: { startMs: number }) => item.startMs >= since && item.startMs < until;
    // live: this note's text = polished text for passages entirely inside this note, raw text for passages that cross the capture
    // boundary and for sentences not yet in a passage, and finally the preview being spoken
    const liveNote = (live: LiveTranscript) => {
      const pieces: string[] = [];
      for (const segment of live.segments()) {
        const mine = segment.items.filter(inNote);
        if (!mine.length) continue;
        pieces.push(mine.length === segment.items.length ? segmentText(segment) : mine.map((item) => item.text.trim()).join(''));
      }
      pieces.push(...live.pendingItems().filter(inNote).map((item) => item.text.trim()));
      if (until === Infinity && cutSerial !== Infinity) pieces.push(...live.previews(cutSerial));
      return pieces.filter(Boolean).reduce((joined, text) => joinPolished(joined, text), '');
    };
    // A sentence spoken earlier that only arrives after the capture opened stays in the video's transcript, not in this note
    // (inNote splits by time)
    const publishNote = () => {
      if (!voiceLine) return;
      onText(liveNote(voiceLine));
      onPolishing?.(voiceLine.polishing());
    };
    const listener = { error: onError, activity: onActivity };
    dictationListeners.add(listener);
    noteListeners.add(publishNote);
    onActivity?.(activity);
    if (transcriptionError || !microphone) onError();
    // Use the microphone's sample clock at both boundaries, not the UI clock.
    // Also split an utterance already in progress before the screenshot opened.
    const ready = transcriptionPromise?.then(async (session) => {
      if (!session) throw new Error('Transcription unavailable');
      since = await session.checkpoint(false);
      // Sentences spoken before the capture form their own passage and are not polished together with this note's speech
      if (voiceLine) cutSerial = voiceLine.cut();
      if (dictationListeners.has(listener)) publishNote();
    });
    void ready?.catch((error) => {
      if (!dictationListeners.has(listener)) return;
      logVoiceIssue(`[review-recording] screenshot boundary ${error instanceof Error ? error.message : error}`);
      onError();
    });
    return {
      cancel: () => { dictationListeners.delete(listener); noteListeners.delete(publishNote); },
      finish: async () => {
        await ready;
        const transcription = await transcriptionPromise;
        if (!transcription || transcriptionError) throw new Error('Transcription unavailable');
        let timer: ReturnType<typeof setTimeout> | undefined;
        try {
          until = await Promise.race([transcription.checkpoint(), new Promise<never>((_, reject) => {
            timer = setTimeout(() => reject(new Error('Transcription timed out')), 10_000);
          })]).catch((error) => { logVoiceIssue(`[review-recording] screenshot note ${error instanceof Error ? error.message : error}`); throw error; });
          // live: this note's speech forms its own passage; wait for its polish before handing it over (at most NOTE_POLISH_WAIT_MS;
          // unfinished keeps the raw text)
          if (voiceLine) { voiceLine.cut(); await waitAtMost(voiceLine.settle(), NOTE_POLISH_WAIT_MS); }
          publishNote();
          onPolishing?.(false);
          dictationListeners.delete(listener);
          noteListeners.delete(publishNote);
          return { startMs: since, endMs: until };
        } finally { clearTimeout(timer); }
      },
    };
  };
  return { id: recordingId, snapshot: source.captureReport ?? source.snapshot, elapsed: () => (Date.now() - started) / 1000, stop, audioAvailable: !!microphone, audioOnly, beginDictation };
}
