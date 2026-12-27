// Speech for an app that has none: the screens show no microphone (reports are typed and circled), and the screen-context helpers the AI's prompts use work on text alone.
import type { VoiceApi, VoiceDictation } from './index';
import { joinScreen, ocrText } from './screenText';

const idleDictation = (): VoiceDictation => ({
  isRecording: false, isPreparing: false, isTranscribing: false, isPolishing: false, livePolishing: false, isVoiceMode: false,
  activity: 'idle', audioLevels: [], transcript: '', notice: '', polished: null,
  startRecording: async () => false, stopForSend: () => {}, stopForInsert: async () => null, discard: () => {},
  revertPolish: () => false, dismissPolish: () => {}, abort: () => {},
});

export const idleVoice: VoiceApi = {
  unavailable: true,
  useDictation: idleDictation,
  DictationBar: () => null,
  revertPolish: () => null,
  joinScreen,
  ocrText,
};
