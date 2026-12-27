import { voice, type ReviewPolishContext } from '../../shell';
import { isReviewAccessToken, reviewAccess } from '../reviewAccess';
import type { TimelineItem } from '../useBoxTimeline';

// Tidying up dictated text: how it is done is the shell's (voice.useDictation, startReviewRecording). Here: who can
// have it, the switch, and the context the model gets: the app's name, the box's name, its goal and recent steps, the
// words read off the takeover screen (screenText.ts), and what the text box already held.

export const POLISH_APP_NAME = 'ParallelPreview';
// Turned off when this localStorage key is '1'; on by default
export const POLISH_OFF_KEY = 'psbx.voicePolish.off';
export const SCREEN_CHARS = 1500;
const GOAL_CHARS = 500;
const STEP_CHARS = 200;
const STEP_COUNT = 12;

type Storage = Pick<globalThis.Storage, 'getItem' | 'setItem' | 'removeItem'>;

const defaultStorage = (): Storage | null => {
  try {
    return globalThis.localStorage ?? null;
  } catch {
    return null;
  }
};

export function polishEnabled(storage: Storage | null = defaultStorage()): boolean {
  try {
    return storage?.getItem(POLISH_OFF_KEY) !== '1';
  } catch {
    return true;
  }
}

export function setPolishEnabled(on: boolean, storage: Storage | null = defaultStorage()): void {
  try {
    if (on) storage?.removeItem(POLISH_OFF_KEY);
    else storage?.setItem(POLISH_OFF_KEY, '1');
  } catch {
    // It cannot be stored: stays on
  }
}

// One model call: ({ system, user }, signal) → the model's text
export type PolishRequest = (req: { system: string; user: string }, signal: AbortSignal) => Promise<string>;

// Only for a signed-in member: a review link or a takeover token cannot call /v1/ai/complete
export function polishAvailable(sessionToken: string): boolean {
  return !!sessionToken && !sessionToken.startsWith('v1.') && !isReviewAccessToken(sessionToken) && !reviewAccess();
}

export interface PolishContext {
  // The box's name
  window?: string;
  // Its goal, recent steps and the words on the takeover screen (screenContext)
  screen?: string;
}

/** The context for tidying up; field.before is what the text box already held. */
export function editContext(context: PolishContext, before: string): ReviewPolishContext {
  return {
    app: POLISH_APP_NAME,
    window: context.window || undefined,
    screen: context.screen || undefined,
    field: { editable: true, before },
  };
}

const clip = (text: string, max: number) => (text.length > max ? `${text.slice(0, max)}…` : text);
const oneLine = (text: string) => text.replace(/\s+/g, ' ').trim();

/** The last items of the box's timeline, one per line, messages with who wrote them. */
export function timelineSteps(items: TimelineItem[], count = STEP_COUNT): string[] {
  return items
    .slice(-count)
    .map((item) => {
      const text = clip(oneLine(item.text), STEP_CHARS);
      if (!text) return '';
      if (item.kind === 'msg') return `${item.sender === 'agent' ? 'AI' : 'Person'}: ${text}`;
      return `- ${text}`;
    })
    .filter(Boolean);
}

/** What is on the screen, for the model: the box's goal, its recent steps and the words read off the takeover screen, within SCREEN_CHARS. */
export function screenContext({ goal, steps = [], seen }: { goal?: string; steps?: string[]; seen?: string }): string {
  return voice.joinScreen([
    goal?.trim() ? `Goal of this work: ${clip(goal.trim(), GOAL_CHARS)}` : '',
    steps.length ? `Recent steps:\n${steps.join('\n')}` : '',
    seen?.trim() ? `Words on the screen:\n${seen.trim()}` : '',
  ], { maxChars: SCREEN_CHARS });
}

/** The same without words read off a screen. */
export const boxScreen = ({ goal, steps }: { goal?: string; steps?: string[] }): string => screenContext({ goal, steps });
