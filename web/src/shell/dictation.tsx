// Dictation into a text box, for an app without its own: the words land in the box sentence by sentence.
import { useEffect, useRef, useState } from 'react';
import type { VoiceApi, VoiceDictation, VoiceDictationBarProps, VoiceDictationOptions, VoiceNotice } from './index';
import type { RealtimeTranscriptionSession, VoiceActivity } from '@parallelpreview/review';
import { useTranslation } from '../i18n/react';
import { joinScreen, ocrText } from './screenText';
import { connectRealtimeTranscription, joinSpeech, loudness } from './speech';

const LEVELS = 40;
const FINISH_MS = 15_000; // no words by then: keep the ones already in the box

type Phase = 'idle' | 'preparing' | 'recording' | 'transcribing';
interface Take { base: string; text: string; stream: MediaStream; session: RealtimeTranscriptionSession | null; recorder: MediaRecorder | null; audio: Promise<void> | null }

function recordAudio(stream: MediaStream, onAudio: (audio: Blob) => void): { recorder: MediaRecorder; audio: Promise<void> } {
  const recorder = new MediaRecorder(stream);
  const chunks: Blob[] = [];
  const audio = new Promise<void>((resolve) => {
    recorder.ondataavailable = (event) => { if (event.data.size) chunks.push(event.data); };
    recorder.onstop = () => { if (chunks.length) onAudio(new Blob(chunks, { type: recorder.mimeType })); resolve(); };
  });
  recorder.start(1000);
  return { recorder, audio };
}

export function useDictation(options: VoiceDictationOptions): VoiceDictation {
  const latest = useRef(options);
  latest.current = options;
  const [phase, setPhase] = useState<Phase>('idle');
  const [activity, setActivity] = useState<VoiceActivity>('idle');
  const [audioLevels, setAudioLevels] = useState<number[]>([]);
  const [transcript, setTranscript] = useState('');
  const [notice, setNotice] = useState<VoiceNotice>('');
  const take = useRef<Take | null>(null);
  const starting = useRef(false);

  const release = () => {
    const current = take.current;
    take.current = null;
    current?.session?.close();
    if (current?.recorder?.state === 'recording') current.recorder.stop();
    current?.stream.getTracks().forEach((track) => track.stop());
    setPhase('idle'); setActivity('idle'); setAudioLevels([]); setTranscript('');
  };
  useEffect(() => () => { starting.current = false; release(); }, []);

  const startRecording = async () => {
    if (take.current || starting.current) return false;
    starting.current = true;
    setNotice(''); setPhase('preparing');
    latest.current.onStart?.();
    let stream: MediaStream;
    try {
      stream = await (latest.current.getMicrophone?.() ?? navigator.mediaDevices.getUserMedia({ audio: true }));
    } catch {
      starting.current = false;
      setPhase('idle'); setNotice('micAccessDenied');
      return false;
    }
    if (!starting.current) { stream.getTracks().forEach((track) => track.stop()); return false; } // left meanwhile
    const { connect, onAudio, log } = latest.current;
    const current: Take = { base: latest.current.getInput(), text: '', stream, session: null, recorder: null, audio: null };
    take.current = current;
    starting.current = false;
    if (onAudio) Object.assign(current, recordAudio(stream, onAudio));
    const write = (text: string) => {
      if (take.current !== current) return;
      current.text = text;
      const next = joinSpeech(current.base, text);
      setTranscript(next);
      latest.current.setInput(next);
    };
    setTranscript(current.base);
    setPhase('recording');
    try {
      const session = await connectRealtimeTranscription(stream, connect, write, () => { if (take.current === current) setNotice(onAudio ? 'voiceAudioOnly' : 'voiceConversionFailed'); }, {
        log,
        onActivity: setActivity,
        onAudio: (pcm) => setAudioLevels((levels) => [...levels.slice(1 - LEVELS), Math.min(1, loudness(pcm) * 6)]),
      });
      if (take.current !== current) { session.close(); return false; }
      current.session = session;
      return true;
    } catch (error) {
      log?.(`[dictation] ${error instanceof Error ? error.message : error}`);
      if (take.current !== current) return false;
      setNotice(onAudio ? 'voiceAudioOnly' : 'voiceConversionFailed');
      if (!onAudio) release();
      return false;
    }
  };

  const stop = async () => {
    const current = take.current;
    if (!current) return;
    setPhase('transcribing');
    if (current.recorder?.state === 'recording') current.recorder.stop();
    await current.audio;
    if (current.session) {
      const heard = await Promise.race([current.session.finish(), new Promise<null>((done) => { setTimeout(() => done(null), FINISH_MS); })]);
      if (take.current !== current) return;
      if (heard === '') setNotice('voiceNotRecognized');
    }
    release();
  };

  return {
    isRecording: phase === 'recording', isPreparing: phase === 'preparing', isTranscribing: phase === 'transcribing', isPolishing: false, livePolishing: false,
    isVoiceMode: phase !== 'idle', activity, audioLevels, transcript, notice, polished: null,
    startRecording,
    stopForInsert: async () => { await stop(); return null; },
    // The box takes the text in on its next render; send after that
    stopForSend: () => { void stop().then(() => setTimeout(() => latest.current.onSend())); },
    discard: () => { const current = take.current; release(); if (current) latest.current.setInput(current.base); },
    abort: () => { starting.current = false; release(); },
    revertPolish: () => false,
    dismissPolish: () => setNotice(''),
  };
}

const ROUND = 'flex size-9 shrink-0 items-center justify-center rounded-full focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary disabled:opacity-50 touch-input:size-11';

/** The row under a text box while someone speaks into it: what was heard, the sound level, stop, and stop and send. */
export function DictationBar({ isPreparing, isTranscribing, audioLevels, transcript, placeholder, onCancel, onSend, onDiscard, surface = 'raised' }: VoiceDictationBarProps) {
  const { t } = useTranslation();
  const [pressed, setPressed] = useState<'stop' | 'send'>('stop');
  const spinner = <span aria-hidden="true" className="size-4 animate-spin rounded-full border-2 border-current border-r-transparent" />;
  const idle = !isPreparing && !isTranscribing;
  return <div className={`flex w-full flex-col gap-1.5 rounded-[18px] px-3 py-2 ${surface === 'field' ? 'bg-muted' : 'bg-card shadow-lg'}`} data-testid="voice-bar">
    {(transcript || placeholder) && <p className={`max-h-28 overflow-y-auto whitespace-pre-wrap break-words px-1 text-[15px] leading-6 ${transcript ? '' : 'text-muted-foreground'}`}>{transcript || placeholder}</p>}
    <div className="flex items-center gap-2">
      {onDiscard && <button type="button" className={`${ROUND} bg-foreground/5`} aria-label={t('cancel')} onClick={onDiscard} data-testid="voice-discard">
        <svg viewBox="0 0 24 24" className="size-5" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" aria-hidden="true"><path d="M18 6 6 18M6 6l12 12" /></svg>
      </button>}
      <div className="flex h-8 min-w-0 flex-1 items-center justify-end gap-[3px] overflow-hidden" aria-hidden="true">
        {audioLevels.map((level, index) => <span key={index} className={`w-[3px] shrink-0 rounded-full ${level < 0.06 ? 'bg-foreground/35' : 'bg-foreground'}`} style={{ height: level < 0.06 ? 3 : 4 + level * 22 }} />)}
      </div>
      <button type="button" className={`${ROUND} bg-foreground/5`} disabled={!idle} aria-label={t('voiceStopKeep')} title={t('voiceStopKeep')} onClick={() => { setPressed('stop'); onCancel(); }} data-testid="voice-stop">
        {isTranscribing && pressed === 'stop' ? spinner : <span aria-hidden="true" className="size-3.5 rounded-[3px] bg-current" />}
      </button>
      {onSend && <button type="button" className={`${ROUND} bg-primary text-primary-foreground`} disabled={!idle} aria-label={t('voiceStopSend')} title={t('voiceStopSend')} onClick={() => { setPressed('send'); onSend(); }} data-testid="voice-send">
        {isTranscribing && pressed === 'send' ? spinner : <svg viewBox="0 0 24 24" className="size-5" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true"><path d="M12 19V5M5 12l7-7 7 7" /></svg>}
      </button>}
    </div>
  </div>;
}

export const speechVoice: VoiceApi = { alwaysLive: true, useDictation, DictationBar, revertPolish: () => null, joinScreen, ocrText };
