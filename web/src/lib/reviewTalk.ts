import { useEffect, useRef, useState } from 'react';
import type { RecordingSource, ReviewRecorder, ReviewRecording, TranscriptSegment } from '../shell';
import type { ReviewSurface } from './reviewSurface';

// Who the speech during "use it" is for. Normally everything said tells the AI what to change; when the product itself has
// the microphone open too, both hear the same words, so the person picks who they are talking to right now
// (components/boxes/ReviewTalkSwitch.tsx):
//   Talk to the product (product, the default): the product hears as usual; these lines are marked in the report and the
//   AI does not act on them.
//   Tell AI what to change (ai): the product receives silence (hear in reviewSurface); the screen works as usual.
// Each switch adds a talk entry to the recording's activity log (stored with that recording and carried across the pieces
// a trip to the background makes); it decides who each transcript line was said to, written into that line's to on sending.

export type TalkTo = 'product' | 'ai';
interface TalkEvent { kind: 'talk'; to: TalkTo; at: number }
const isTalk = (event: unknown): event is TalkEvent => !!event && typeof event === 'object' && (event as { kind?: unknown }).kind === 'talk';

// forAi: the laser pointer is on or a screenshot is being circled; what is said then is always about a change, so it goes to the AI whoever was picked.
export function useReviewTalk(surface: ReviewSurface, recorder: ReviewRecorder | null, forAi: boolean) {
  const [since, setSince] = useState(0);
  const [pick, setPick] = useState<TalkTo>('product');
  // Once the product has listened, the choice stays: a product that opens and closes the microphone for every line doesn't make the area jump up and down.
  const [shown, setShown] = useState(false);
  useEffect(() => surface.watchMic((value) => { setSince(value); if (value) setShown(true); }), [surface]);
  const wanted: TalkTo = forAi ? 'ai' : pick;
  const to: TalkTo = since ? wanted : 'ai';
  useEffect(() => { surface.hear(wanted === 'product'); }, [surface, wanted]);
  useEffect(() => () => surface.hear(true), [surface]);

  const queue = useRef<TalkEvent[]>([]);
  const now = useRef<{ to: TalkTo; since: number }>({ to: 'ai', since: 0 });
  useEffect(() => {
    const before = now.current;
    now.current = { to, since };
    if (before.to === to) return;
    // The product just opened the microphone: count from when it started listening, not from when this page learned of it
    queue.current.push({ kind: 'talk', to, at: to === 'product' && before.since !== since ? since : Date.now() });
    // The transcript splits here: lines before and after a switch are never merged into one segment
    recorder?.beginDictation(() => {}, () => {}).cancel();
  }, [to, since, recorder]);

  return {
    to, shown, listening: !!since, pick: setPick,
    // The recording source plus the switches. Each recording piece starts with who is being talked to now (coming back from the background starts a new piece).
    source: (source: RecordingSource): RecordingSource => {
      queue.current = now.current.to === 'product' ? [{ kind: 'talk', to: 'product', at: Date.now() }] : [];
      return { ...source, events: async () => {
        const page = await source.events?.() ?? [];
        return [...queue.current.splice(0), ...page];
      } };
    },
  };
}

// Was this line said to the product: whoever was picked halfway through it.
export function saidToProduct(recording: Pick<ReviewRecording, 'startedAt' | 'events'>, segment: TranscriptSegment): boolean {
  if (recording.startedAt == null) return false;
  const at = recording.startedAt + (segment.startMs + segment.endMs) / 2;
  const last = recording.events.filter(isTalk).filter((event) => event.at <= at).reduce<TalkEvent | null>((latest, event) => (!latest || event.at >= latest.at ? event : latest), null);
  return last?.to === 'product';
}

// The transcript and activity log that are sent: a line emptied while editing is left out, lines said to the product carry to; talk entries are already in the transcript and are not sent separately.
export function sentSpeech(recording: ReviewRecording) {
  return {
    transcript: recording.transcript.filter((segment) => segment.text).map((segment) => (saidToProduct(recording, segment) ? { ...segment, to: 'product' as const } : segment)),
    events: recording.events.filter((event) => !isTalk(event)),
  };
}
