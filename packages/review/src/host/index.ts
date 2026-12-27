import type { ComponentType, ReactNode } from 'react';
import type { i18n as I18n } from 'i18next';
import type {
  LiveTranscript, LiveTranscriptOptions, LivePolishOptions, LivePolishRequest, LivePreview, LivePreviewOptions, LiveSegment, PolishOutcome,
  RealtimeTranscriptionOptions, RealtimeTranscriptionSession, TranscriptionConnect,
} from '../voiceTypes';
import { defaultReviewHost } from './defaults';

// What the review components borrow from the app they run in. Everything is optional: the defaults
// are plain components and no speech pipeline, which is what the standalone ParallelPreview app uses.
// An app with its own design system and speech pipeline calls configureReviewHost once at startup,
// before any review component renders.

/** The streaming speech pipeline. Without it, reviews record but have no transcript. */
export interface ReviewVoiceHost {
  connectRealtimeTranscription(stream: MediaStream, connect: TranscriptionConnect, onTranscript: (transcript: string) => void,
    onError: (error: Error) => void, options?: RealtimeTranscriptionOptions): Promise<RealtimeTranscriptionSession>;
  createLiveTranscript(options: LiveTranscriptOptions): LiveTranscript;
  polishSegment(options: LivePolishOptions, request: LivePolishRequest, log?: (message: string) => void): Promise<PolishOutcome>;
  segmentText(segment: LiveSegment): string;
  createLivePreview(options: LivePreviewOptions): LivePreview;
  previewConnect(connect: TranscriptionConnect): () => Promise<string>;
  /** Joins two pieces of speech: CJK runs together, space-separated scripts get a space. */
  joinPolished(base: string, text: string): string;
  /** Marks the microphone as taken (other dictation in the app waits); returns the release. */
  claimMic(name?: string): () => void;
}

export interface ReviewUiHost {
  Button: ComponentType<any>;
  Input: ComponentType<any>;
  Dialog: ComponentType<any>;
  DialogContent: ComponentType<any>;
  DialogDescription: ComponentType<any>;
  DialogFooter: ComponentType<any>;
  DialogHeader: ComponentType<any>;
  DialogTitle: ComponentType<any>;
  /** Draws one of the review's icons: loader-circle, mic, chevron-left, chevron-right, close, undo, redo, eraser-outline, trash, text. */
  renderIcon(name: string, props?: { className?: string; [prop: string]: unknown }): ReactNode;
  /** Where floating viewers render, so they sit above the app's own layers. */
  FloatingPortal: ComponentType<{ children: ReactNode }>;
  cn(...classes: unknown[]): string;
}

export interface ReviewPlatformHost {
  /** Runs inside a native mobile shell: the review saves before the app is suspended. */
  isNativeApp: boolean;
  /** Native app going to background and back; returns the unsubscribe. */
  onAppStateChange?(listener: (active: boolean) => void): Promise<() => void>;
  /** Holds off app reloads and plugin updates while the guard returns a reason. */
  registerReloadGuard(guard: () => string | null, scope?: string): () => void;
  /** Hides the app's floating buttons while a viewer covers the screen; returns the release. */
  suppressFloatingButtons(): () => void;
  /** DOM replay events of the app itself, when the app records them. */
  subscribeReplay?(listener: (event: unknown) => void): Promise<() => void>;
}

export interface ReviewHost {
  ui: ReviewUiHost;
  platform: ReviewPlatformHost;
  voice: ReviewVoiceHost | null;
  /** The i18next instance the review strings live on (namespace "review"); the language follows it. */
  i18n: I18n | null;
}

export type ReviewHostConfig = { ui?: Partial<ReviewUiHost>; platform?: Partial<ReviewPlatformHost>; voice?: ReviewVoiceHost | null; i18n?: I18n | null };

let configured: ReviewHostConfig = {};
let current: ReviewHost | null = null;

export function configureReviewHost(config: ReviewHostConfig) {
  configured = {
    ui: { ...configured.ui, ...config.ui },
    platform: { ...configured.platform, ...config.platform },
    voice: config.voice !== undefined ? config.voice : configured.voice,
    i18n: config.i18n !== undefined ? config.i18n : configured.i18n,
  };
  current = null;
}

export function reviewHost(): ReviewHost {
  if (current) return current;
  const defaults = defaultReviewHost();
  current = {
    ui: { ...defaults.ui, ...configured.ui },
    platform: { ...defaults.platform, ...configured.platform },
    voice: configured.voice !== undefined ? configured.voice : defaults.voice,
    i18n: configured.i18n !== undefined ? configured.i18n : defaults.i18n,
  };
  return current;
}
