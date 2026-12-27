// Voice input audio is streamed through the server to a speech-to-text service (the server keeps neither the audio
// nor the transcript). Apple guideline 5.1.2(i): before personal data goes to a third-party AI, the app must explain
// it and get consent in the app itself; the privacy policy alone is not enough. Asked once per device.
export const VOICE_CONSENT_KEY = 'psbx.voiceConsent.v1';

type Storage = Pick<globalThis.Storage, 'getItem' | 'setItem'>;

const defaultStorage = (): Storage | null => {
  try {
    return globalThis.localStorage ?? null;
  } catch {
    // localStorage unavailable (private mode): ask every time
    return null;
  }
};

export function hasVoiceConsent(storage: Storage | null = defaultStorage()): boolean {
  try {
    return storage?.getItem(VOICE_CONSENT_KEY) === '1';
  } catch {
    return false;
  }
}

export function grantVoiceConsent(storage: Storage | null = defaultStorage()): void {
  try {
    storage?.setItem(VOICE_CONSENT_KEY, '1');
  } catch {
    // If it can't be saved, ask again next time; don't block this recording
  }
}
