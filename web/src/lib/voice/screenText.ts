import { voice, type OcrItem } from '../../shell';

// The words on the takeover screen, as context for tidying up dictated text. That screen is a picture (canvas or img), so
// the DOM has no words to read: this device reads them off the current frame.
//   - It starts when the microphone is pressed, so it is done by the time the person stops talking.
//   - On stop, an unchanged screen reuses that result and a changed one is read again, for READ_TIMEOUT_MS at most;
//     without a result the text is tidied up without these words.
// Getting the frame and each platform's own recognition are in screenTextDevice.ts; ordering the words is the shell's
// (voice.ocrText).

export type ScreenTextItem = OcrItem;
// One picture (base64 JPEG) → each piece of text and where it is; null when it cannot be read
export type Recognize = (image: string) => Promise<ScreenTextItem[] | null>;

export const READ_TIMEOUT_MS = 2000;
export const SCREEN_TEXT_CHARS = 1500;

export interface ScreenTextReader {
  // The microphone was pressed
  start(): void;
  // The person stopped: the words on the screen, '' when there are none; never throws
  read(): Promise<string>;
}

export function createScreenTextReader({ frame, recognize, timeoutMs = READ_TIMEOUT_MS }: {
  // The current frame (base64 JPEG); null when there is none
  frame: () => string | null;
  recognize: Recognize | null;
  timeoutMs?: number;
}): ScreenTextReader {
  let last: { image: string; result: Promise<ScreenTextItem[] | null> } | null = null;
  const run = (image: string) => {
    const result = recognize!(image).catch(() => null);
    last = { image, result };
    return result;
  };
  const grab = () => {
    try {
      return frame();
    } catch {
      return null;
    }
  };
  return {
    start() {
      if (!recognize) return;
      const image = grab();
      if (image) void run(image);
    },
    async read() {
      if (!recognize) return '';
      const image = grab();
      const pending = image && image !== last?.image ? run(image) : last?.result;
      if (!pending) return '';
      let timer: ReturnType<typeof setTimeout> | undefined;
      const timeout = new Promise<null>((resolve) => { timer = setTimeout(() => resolve(null), timeoutMs); });
      const items = await Promise.race([pending, timeout]).finally(() => clearTimeout(timer));
      return items?.length ? voice.ocrText(items, { maxChars: SCREEN_TEXT_CHARS }) : '';
    },
  };
}
