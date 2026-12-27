import type { VoiceActivity } from './voiceTypes';

// The transcript line in the "use it" view (when there is no live text) shows one thing at a time: either a sentence or
// "Recording / Recognizing…". Finished sentences are queued and each shows for at least TEXT_MIN_MS, in turn, so every
// sentence can be read. The hint only appears before there is any text; once there is text the hint never replaces it,
// so text does not flicker in and out.
export const TEXT_MIN_MS = 3000;

export interface LiveLine { text: string; hint: VoiceActivity }

export function createLiveLine(onChange: (line: LiveLine) => void) {
  const queue: string[] = [];
  const seen = new Set<string>();
  let current = '';
  let shownAt = 0;
  let activity: VoiceActivity = 'idle';
  let timer: ReturnType<typeof setTimeout> | undefined;
  let last = '';
  const emit = (line: LiveLine) => {
    const key = `${line.hint}\n${line.text}`;
    if (key === last) return;
    last = key;
    onChange(line);
  };
  const update = () => {
    if (timer !== undefined) { clearTimeout(timer); timer = undefined; }
    const waited = Date.now() - shownAt;
    if (current && waited < TEXT_MIN_MS) {
      timer = setTimeout(update, TEXT_MIN_MS - waited);
      emit({ text: current, hint: 'idle' });
      return;
    }
    if (queue.length) {
      current = queue.shift()!;
      shownAt = Date.now();
      timer = setTimeout(update, TEXT_MIN_MS);
      emit({ text: current, hint: 'idle' });
      return;
    }
    emit({ text: current, hint: current ? 'idle' : activity });
  };
  return {
    // Queue each sentence (id) once: speech-to-text reports the same sentence several times
    text: (id: string, text: string) => {
      if (!text || seen.has(id)) return;
      seen.add(id);
      queue.push(text);
      update();
    },
    activity: (next: VoiceActivity) => {
      activity = next;
      update();
    },
    close: () => {
      if (timer !== undefined) clearTimeout(timer);
      timer = undefined;
    },
  };
}
