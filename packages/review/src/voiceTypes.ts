// Shapes of the speech pipeline the review recorder drives. The pipeline itself (microphone capture,
// streaming transcription, live polishing) belongs to the host app and is handed in through
// configureReviewHost({ voice }); without it a review records screen and audio but no transcript.

export type VoiceActivity = 'idle' | 'hearing' | 'recognizing';

/** A sentence of the transcript; final is true once the recognizer has settled on its text. */
export interface TranscriptItemUpdate { id: string; startMs: number; endMs?: number; text: string; final: boolean; claimed?: boolean }

/** Where transcription connects to. Opaque to this package: it only passes it through to the host's pipeline. */
export type TranscriptionConnect = () => Promise<unknown>;

export type PolishOutcome =
  | { kind: 'polished'; text: string }
  | { kind: 'empty' }
  | { kind: 'raw'; reason: 'unsupported' | 'timeout' | 'failed' };

/** How a stretch of speech is tidied up by a model. Opaque to this package. */
export type LivePolishOptions = object;

export interface RealtimeTranscriptionSession {
  // Sends everything heard so far as sentences without stopping the microphone; resolves to the ms it covers.
  checkpoint: (waitForTranscript?: boolean) => Promise<number>;
  finish: () => Promise<string>;
  close: () => void;
}

export interface RealtimeTranscriptionOptions {
  recordingStartedAt?: number;
  onItem?: (item: TranscriptItemUpdate) => void;
  onActivity?: (activity: VoiceActivity) => void;
  log?: (message: string) => void;
  earlyTranscribe?: false | 'split' | 'resend';
  onAudio?: (pcm: Int16Array) => void;
}

export interface LiveSegment {
  raw: string;
  outcome: PolishOutcome | null;
  items: TranscriptItemUpdate[];
}

export interface LivePolishRequest { raw: string; before: string; signal: AbortSignal }

export interface LiveTranscriptOptions {
  polish?: ((request: LivePolishRequest) => Promise<PolishOutcome>) | null;
  resetPreview?: () => void;
  onChange: () => void;
  log?: (message: string) => void;
  pauseMs?: number;
  pasteAfterMs?: number;
  now?: () => number;
}

/** Turns transcript sentences into a live line and polished segments. */
export interface LiveTranscript {
  activity: (next: VoiceActivity) => void;
  preview: (text: string) => void;
  item: (item: TranscriptItemUpdate) => void;
  cut: () => number;
  settle: () => Promise<void>;
  finish: () => Promise<void>;
  segments: () => readonly LiveSegment[];
  parts: () => readonly string[];
  pendingItems: () => readonly TranscriptItemUpdate[];
  previews: (sinceCut?: number) => string[];
  polishing: () => boolean;
  text: () => string;
  current: () => string;
  waitingPreview: () => boolean;
  waitingText: () => boolean;
  finalize: () => Promise<{ raw: string; outcome: PolishOutcome }>;
  close: () => void;
}

export interface LivePreview {
  push(pcm: Int16Array): void;
  speaking(on: boolean): void;
  reset(): void;
  close(): void;
}

export interface LivePreviewOptions {
  connect: () => Promise<string>;
  onText: (text: string) => void;
  log?: (message: string) => void;
  device?: boolean;
}

export type VoiceNotice = '' | 'voiceConversionFailed' | 'micAccessDenied' | 'voiceNotRecognized' | 'voiceAudioOnly' | 'voicePolishFailed' | 'voiceJarvisListening';

export interface PolishRevert { base: string; raw: string; text: string; written: string }

/** A dictation into a text box (the report editor's microphone). */
export interface VoiceDictation {
  isRecording: boolean;
  isPreparing: boolean;
  isTranscribing: boolean;
  isPolishing: boolean;
  livePolishing: boolean;
  isVoiceMode: boolean;
  activity: VoiceActivity;
  audioLevels: number[];
  transcript: string;
  notice: VoiceNotice;
  polished: PolishRevert | null;
  startRecording: () => Promise<boolean>;
  stopForSend: () => void;
  stopForInsert: () => Promise<PolishRevert | null>;
  discard: () => void;
  revertPolish: () => boolean;
  dismissPolish: () => void;
  abort: () => void;
}
