import { api } from '../../api/client';
import { endpoints } from '../../config/api';
import { voice, type PolishComplete as Complete, type ReportDictationHook, type VoiceDictation, type VoiceNotice } from '../../shell';
import { logVoiceIssue } from './realtimeTranscription';
import { editContext, polishAvailable, polishEnabled, type PolishContext, type PolishRequest } from './polish';

// Dictation: the microphone, the transcript, tidying it up and writing it back are the shell's (voice.useDictation).
// This file connects it to the server: speech goes to /v1/transcription with a one-minute token, tidying up goes to
// POST /v1/ai/complete, with the box's name, goal, recent steps and the words on the takeover screen as context.
// Notices are translation keys the text box shows.

export type { VoiceDictation, VoiceNotice };

interface Options {
  sessionToken: string;
  // On a design page without signing in (sessionToken is empty) the speech token is that design's
  designId?: string;
  getInput: () => string;
  setInput: (value: string) => void;
  onSend: () => void;
  onAudio?: (audio: Blob) => void;
  // Context for tidying up; without it the text stays as heard. context may be async (it waits for the words on a
  // screenshot when the person stops); onStart runs when the microphone is pressed.
  polish?: { context: () => PolishContext | Promise<PolishContext>; request?: PolishRequest; onStart?: () => void } | null;
  // Another dictation app is listening instead: put the cursor in the text box so its words land here
  onDeferToJarvisVoice?: () => void;
}

const serverPolishRequest = (sessionToken: string): PolishRequest =>
  async ({ system, user }, signal) => (await api.aiComplete(sessionToken, { system, user, json: true }, signal)).content;

/** The model that tidies up text: the server's POST /v1/ai/complete. */
export const controlComplete = (sessionToken: string): Complete => {
  const request = serverPolishRequest(sessionToken);
  return ({ system, user, signal }) => request({ system, user }, signal ?? new AbortController().signal);
};

// A one-minute speech token: members and review links use their own, a design page without signing in uses the design's
// (on the account that drew it)
const voiceToken = (sessionToken: string, designId: string) =>
  !sessionToken && designId ? api.designTranscriptionToken(designId) : api.transcriptionToken(sessionToken);

/** Where speech goes: every connection gets a token of its own. */
export const transcriptionConnect = (sessionToken: string, designId = '') => () => voiceToken(sessionToken, designId).then((res) => endpoints.transcriptionWs(res.token));

const WARM_EVERY_MS = 20_000;
let warmedAt = 0;

// Opens the connection and the CORS preflight for tidying up when the microphone is pressed, so the request after
// speaking does neither. No cache: 'no-store' here: with it the preflight is not cached.
function warmPolish(): void {
  const now = Date.now();
  if (now - warmedAt < WARM_EVERY_MS) return;
  warmedAt = now;
  void fetch(endpoints.aiComplete, { method: 'OPTIONS' }).catch(() => {});
}

export function useVoiceDictation({ sessionToken, designId = '', getInput, setInput, onSend, onAudio, polish, onDeferToJarvisVoice }: Options): VoiceDictation {
  const request = polish?.request ?? serverPolishRequest(sessionToken);
  const complete: Complete = ({ system, user, signal }) => request({ system, user }, signal ?? new AbortController().signal);
  return voice.useDictation({
    connect: transcriptionConnect(sessionToken, designId),
    getInput,
    setInput,
    onSend,
    onAudio,
    onDeferToJarvisVoice,
    polish: polish && polishAvailable(sessionToken) && polishEnabled()
      ? {
        complete,
        context: async ({ before }) => editContext(await polish.context(), before),
        onStart: () => { warmPolish(); polish.onStart?.(); },
      }
      : null,
    log: logVoiceIssue,
  });
}

/** Whether this app turns speech into text at all: without it there is no microphone button and no consent to ask. */
export const speechAvailable = () => !voice.unavailable;

// Dictation for the report editor while nothing is being recorded; undefined when the app has no speech. The same
// token always gets the same hook, so the editor calls one hook across renders.
const reportDictations = new Map<string, ReportDictationHook>();
export function reportDictation(sessionToken: string): ReportDictationHook | undefined {
  if (!speechAvailable()) return undefined;
  let hook = reportDictations.get(sessionToken);
  if (!hook) {
    hook = function useReportDictation({ setInput, onAudio, context }) {
      return useVoiceDictation({ sessionToken, getInput: () => '', setInput, onSend: () => {}, onAudio, polish: { context } });
    };
    reportDictations.set(sessionToken, hook);
  }
  return hook;
}
