import type {
  LiveTranscript, LiveTranscriptOptions, LivePolishOptions, LivePolishRequest, LivePreview, LivePreviewOptions, LiveSegment, PolishOutcome,
  RealtimeTranscriptionOptions, RealtimeTranscriptionSession, TranscriptionConnect,
} from '../voiceTypes';
import { reviewHost } from './index';

// The speech pipeline the recorder drives, from the host app. hasVoice() is false when the app gave none:
// the recorder then records without a transcript and shows the transcription as unavailable.

export function hasVoice(): boolean {
  return !!reviewHost().voice;
}

function voice() {
  const value = reviewHost().voice;
  if (!value) throw new Error('speech transcription is not connected');
  return value;
}

export function connectRealtimeTranscription(stream: MediaStream, connect: TranscriptionConnect, onTranscript: (transcript: string) => void,
  onError: (error: Error) => void, options?: RealtimeTranscriptionOptions): Promise<RealtimeTranscriptionSession> {
  const value = reviewHost().voice;
  if (!value) return Promise.reject(new Error('speech transcription is not connected'));
  return value.connectRealtimeTranscription(stream, connect, onTranscript, onError, options);
}

export function createLiveTranscript(options: LiveTranscriptOptions): LiveTranscript {
  return voice().createLiveTranscript(options);
}

export function polishSegment(options: LivePolishOptions, request: LivePolishRequest, log?: (message: string) => void): Promise<PolishOutcome> {
  return voice().polishSegment(options, request, log);
}

export function segmentText(segment: LiveSegment): string {
  const value = reviewHost().voice;
  if (value) return value.segmentText(segment);
  return segment.outcome?.kind === 'polished' ? segment.outcome.text : segment.raw;
}

export function createLivePreview(options: LivePreviewOptions): LivePreview {
  return voice().createLivePreview(options);
}

export function previewConnect(connect: TranscriptionConnect): () => Promise<string> {
  return voice().previewConnect(connect);
}

export function joinPolished(base: string, text: string): string {
  const value = reviewHost().voice;
  if (value) return value.joinPolished(base, text);
  if (!base) return text;
  if (!text) return base;
  return /[　-鿿＀-￯]$/.test(base) || /^[　-鿿＀-￯]/.test(text) ? base + text : `${base} ${text}`;
}

export function claimMic(name?: string): () => void {
  const value = reviewHost().voice;
  return value ? value.claimMic(name) : () => {};
}
