// Speech to text for an app without its own: what is said into the microphone becomes sentences over the server's
// /v1/transcription (server/speech describes the events). Sentences are cut here, by the silence between them, so
// words show up when a sentence ends; there is no text while it is still being said and no tidying up by a model.
import type { LiveTranscript, RealtimeTranscriptionOptions, RealtimeTranscriptionSession, ReviewVoiceHost, TranscriptItemUpdate, TranscriptionConnect, VoiceActivity } from '@parallelpreview/review';

const RATE = 24_000;
const BATCH = RATE / 10; // 100 ms

/** Joins two pieces of speech: scripts written without spaces run together, others get a space. */
export function joinSpeech(base: string, text: string): string {
  if (!base || !text) return base || text;
  const spaceless = /[\u3000-\u9fff\uff00-\uffef]/;
  return spaceless.test(base.slice(-1)) || spaceless.test(text[0]) ? base + text : `${base} ${text}`;
}

/** Loudness of one batch, 0 to 1 (root mean square). */
export function loudness(pcm: Int16Array): number {
  let sum = 0;
  for (const sample of pcm) sum += sample * sample;
  return pcm.length ? Math.sqrt(sum / pcm.length) / 0x8000 : 0;
}

export interface Sentence { pcm: Int16Array; startMs: number; endMs: number }

const LEAD_BATCHES = 3; // kept from before the first loud batch, so the first syllable is whole
const QUIET_BATCHES = 7; // this much silence ends a sentence
const MAX_BATCHES = 200; // a sentence without a pause is cut here (20 s)
const FLOOR_BATCHES = 50; // the room's own noise is the quietest batch of the last 5 s,
const FLOOR_MAX = 0.02; // and never as loud as speech, for someone who starts talking right away

/** Cuts 100 ms batches of 24 kHz audio into sentences. Times count from the first batch. */
export function createSentenceCutter(onSpeaking: (speaking: boolean) => void, onSentence: (sentence: Sentence) => void) {
  let batches: Int16Array[] = [];
  let levels: number[] = [];
  let samples = 0;
  let speaking = false;
  let loud = 0;
  let quiet = 0;
  const cut = () => {
    if (!speaking) { batches = []; return; }
    const size = batches.reduce((sum, batch) => sum + batch.length, 0);
    const pcm = new Int16Array(size);
    let at = 0;
    for (const batch of batches) { pcm.set(batch, at); at += batch.length; }
    const heard = loud;
    batches = []; speaking = false; loud = 0; quiet = 0;
    onSpeaking(false);
    // One loud batch alone is a click or a cough
    if (heard > 1) onSentence({ pcm, startMs: Math.round((samples - size) / RATE * 1000), endMs: Math.round(samples / RATE * 1000) });
  };
  return {
    push(pcm: Int16Array) {
      const level = loudness(pcm);
      levels = [...levels.slice(1 - FLOOR_BATCHES), level];
      const isLoud = level > Math.max(0.006, Math.min(FLOOR_MAX, ...levels) * 2.5);
      samples += pcm.length;
      batches.push(pcm);
      if (isLoud) { loud += 1; quiet = 0; } else quiet += 1;
      if (!speaking) {
        if (!isLoud) { loud = 0; batches = batches.slice(-LEAD_BATCHES); return; }
        speaking = true;
        onSpeaking(true);
      }
      if (quiet >= QUIET_BATCHES || batches.length >= MAX_BATCHES) cut();
    },
    /** Ends the sentence being said now. */
    cut,
    ms: () => Math.round(samples / RATE * 1000),
  };
}

// The microphone runs at its own rate: average it down (or repeat samples) to 24 kHz.
const WORKLET = `
class SpeechCapture extends AudioWorkletProcessor {
  constructor() { super(); this.step = sampleRate / ${RATE}; this.at = 0; this.sum = 0; this.count = 0; this.value = 0; this.out = new Int16Array(${BATCH}); this.used = 0; }
  process(inputs) {
    const channel = inputs[0] && inputs[0][0];
    if (!channel) return true;
    for (let i = 0; i < channel.length; i++) {
      this.sum += channel[i]; this.count += 1; this.at += 1;
      while (this.at >= this.step) {
        this.at -= this.step;
        if (this.count) { this.value = Math.max(-1, Math.min(1, this.sum / this.count)); this.sum = 0; this.count = 0; }
        this.out[this.used++] = this.value * 0x7fff;
        if (this.used === this.out.length) { this.port.postMessage(this.out); this.used = 0; }
      }
    }
    return true;
  }
}
registerProcessor('speech-capture', SpeechCapture);`;

async function openCapture(stream: MediaStream, onBatch: (pcm: Int16Array) => void): Promise<() => void> {
  const context = new AudioContext();
  const module = URL.createObjectURL(new Blob([WORKLET], { type: 'application/javascript' }));
  try {
    await context.audioWorklet.addModule(module);
  } catch (error) {
    void context.close();
    throw error;
  } finally {
    URL.revokeObjectURL(module);
  }
  const source = context.createMediaStreamSource(stream);
  const node = new AudioWorkletNode(context, 'speech-capture');
  node.port.onmessage = (event: MessageEvent<Int16Array>) => onBatch(event.data);
  source.connect(node);
  node.connect(context.destination); // silent: the processor writes no output, but an unconnected node may not run
  void context.resume();
  let stopped = false;
  return () => {
    if (stopped) return; // finish() stops it, and close() follows
    stopped = true;
    node.port.onmessage = null; source.disconnect(); node.disconnect(); void context.close();
  };
}

const base64 = (pcm: Int16Array) => {
  const bytes = new Uint8Array(pcm.buffer, pcm.byteOffset, pcm.byteLength);
  let text = '';
  for (let i = 0; i < bytes.length; i += 0x8000) text += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  return btoa(text);
};

interface Turn extends Sentence { id: string; item: string; text: string; settled: boolean }
interface ServerEvent { type?: string; item_id?: string; transcript?: string; error?: { message?: string } }

const RETRY_MS = [500, 1000, 2000, 4000];

/**
 * Sends sentences to the server and hands back their text. The connection is opened again when it drops, and the
 * sentences that had no answer yet go again; onLost is called when it cannot be opened any more.
 */
export function createSentenceSender(connect: TranscriptionConnect, onText: (turn: Turn) => void, onFailed: (error: Error) => void) {
  let turns: Turn[] = [];
  let socket: WebSocket | null = null;
  let opening: Promise<void> | null = null;
  let closed = false;
  let count = 0;
  let waiters: (() => void)[] = [];
  const unanswered = () => turns.filter((turn) => !turn.settled);
  const settle = (turn: Turn, text: string) => {
    turn.text = text;
    turn.settled = true;
    turn.pcm = new Int16Array(0);
    onText(turn);
    if (!unanswered().length) { waiters.forEach((done) => done()); waiters = []; }
  };
  const giveUp = (error: Error) => {
    closed = true;
    onFailed(error);
    unanswered().forEach((turn) => settle(turn, ''));
  };
  const write = (turn: Turn) => {
    socket!.send(JSON.stringify({ type: 'input_audio_buffer.append', audio: base64(turn.pcm) }));
    socket!.send(JSON.stringify({ type: 'input_audio_buffer.commit' }));
  };
  const dial = async () => {
    const next = new WebSocket(String(await connect()));
    await new Promise<void>((resolve, reject) => {
      next.onopen = () => resolve();
      next.onerror = () => reject(new Error('speech to text did not answer'));
      next.onclose = () => reject(new Error('speech to text did not answer'));
    });
    if (closed) { next.close(); return; }
    next.onerror = null;
    next.onclose = () => { if (socket === next) { socket = null; if (!closed && unanswered().length) void open(0); } };
    next.onmessage = (event) => {
      const message = JSON.parse(String(event.data)) as ServerEvent;
      // Commits are acknowledged in the order they were sent
      if (message.type === 'input_audio_buffer.committed') { const turn = unanswered().find((item) => !item.item); if (turn) turn.item = message.item_id || ''; return; }
      const turn = turns.find((item) => !item.settled && item.item && item.item === message.item_id);
      if (!turn) return;
      if (message.type?.endsWith('input_audio_transcription.completed')) settle(turn, (message.transcript || '').trim());
      else if (message.type?.endsWith('input_audio_transcription.failed')) { settle(turn, ''); onFailed(new Error(message.error?.message || 'speech to text failed')); }
    };
    socket = next;
    unanswered().forEach((turn) => { turn.item = ''; write(turn); });
  };
  const open = (attempt: number): Promise<void> => opening ??= dial().then(() => { opening = null; }, (error: Error) => {
    opening = null;
    if (closed) return;
    if (attempt >= RETRY_MS.length) { giveUp(error); return; }
    setTimeout(() => { if (!closed && !socket) void open(attempt + 1); }, RETRY_MS[attempt]);
  });
  return {
    /** The first connection: rejects when there is no speech to text to connect to. */
    start: () => dial(),
    send(sentence: Sentence) {
      if (closed) return;
      const turn: Turn = { ...sentence, id: `s${++count}`, item: '', text: '', settled: false };
      turns.push(turn);
      if (socket) write(turn); else void open(0);
    },
    waiting: () => unanswered().length > 0,
    answered: () => unanswered().length ? new Promise<void>((done) => { waiters.push(done); }) : Promise.resolve(),
    text: () => turns.map((turn) => turn.text).reduce(joinSpeech, ''),
    close() { closed = true; socket?.close(); socket = null; unanswered().forEach((turn) => settle(turn, '')); },
  };
}

export async function connectRealtimeTranscription(stream: MediaStream, connect: TranscriptionConnect, onTranscript: (transcript: string) => void,
  onError: (error: Error) => void, options: RealtimeTranscriptionOptions = {}): Promise<RealtimeTranscriptionSession> {
  let speaking = false;
  let shown: VoiceActivity = 'idle';
  let ended = false;
  const showActivity = () => {
    const next: VoiceActivity = speaking ? 'hearing' : sender.waiting() ? 'recognizing' : 'idle';
    if (next !== shown && !ended) { shown = next; options.onActivity?.(next); }
  };
  const startedAt = Date.now() - (options.recordingStartedAt ?? Date.now());
  const sender = createSentenceSender(connect, (turn) => {
    if (ended) return;
    if (turn.text) {
      options.onItem?.({ id: turn.id, startMs: startedAt + turn.startMs, endMs: startedAt + turn.endMs, text: turn.text, final: true });
      onTranscript(sender.text());
    }
    showActivity();
  }, (error) => { options.log?.(`[transcription] ${error.message}`); if (!ended) onError(error); });
  const cutter = createSentenceCutter((on) => { speaking = on; showActivity(); }, (sentence) => { sender.send(sentence); showActivity(); });
  const stopCapture = await openCapture(stream, (pcm) => { options.onAudio?.(pcm); cutter.push(pcm); });
  try {
    await sender.start();
  } catch (error) {
    stopCapture();
    sender.close();
    throw error;
  }
  return {
    checkpoint: async (waitForTranscript = true) => {
      cutter.cut();
      const until = startedAt + cutter.ms();
      if (waitForTranscript) await sender.answered();
      return until;
    },
    finish: async () => {
      cutter.cut();
      stopCapture();
      await sender.answered();
      return sender.text();
    },
    close: () => { ended = true; stopCapture(); sender.close(); },
  };
}

// The live line of a recording: the sentence heard last. Sentences stay as they were heard.
function createLiveLine(onChange: () => void): LiveTranscript {
  const items: TranscriptItemUpdate[] = [];
  let activity: VoiceActivity = 'idle';
  let cuts = 0;
  const text = () => items.map((item) => item.text).reduce(joinSpeech, '');
  return {
    activity: (next) => { activity = next; onChange(); },
    item: (item) => { items.push(item); items.sort((a, b) => a.startMs - b.startMs); onChange(); },
    preview: () => {},
    cut: () => ++cuts,
    settle: async () => {},
    finish: async () => {},
    segments: () => [],
    parts: () => items.map((item) => item.text),
    pendingItems: () => items,
    previews: () => [],
    polishing: () => false,
    text,
    current: () => items[items.length - 1]?.text ?? '',
    waitingPreview: () => activity === 'hearing',
    waitingText: () => activity === 'recognizing',
    finalize: async () => ({ raw: text(), outcome: { kind: 'raw', reason: 'unsupported' } }),
    close: () => {},
  };
}

/** For configureReviewHost({ voice }): reviews get a transcript. */
export const reviewSpeech: ReviewVoiceHost = {
  connectRealtimeTranscription,
  createLiveTranscript: (options) => createLiveLine(options.onChange),
  polishSegment: async () => ({ kind: 'raw', reason: 'unsupported' }),
  segmentText: (segment) => segment.raw,
  createLivePreview: () => ({ push: () => {}, speaking: () => {}, reset: () => {}, close: () => {} }),
  previewConnect: () => async () => '',
  joinPolished: joinSpeech,
  claimMic: () => () => {},
};
