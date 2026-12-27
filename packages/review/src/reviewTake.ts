import { joinVideos } from './videoJoin';
import { readReportDraft, updateReportDraft, type ReportDraft, type ReviewRecording } from './reportDrafts';

// joinRecordings: when the phone app goes to the background during use, the part recorded so far is saved into the
// report first (in the background the system may kill the app at any time), and recording resumes on return.
// On "finish recording", the parts of this session are joined back into one: one video, one transcript, with
// capture, speech and event times shifted to their place in the joined video. The report and what the AI receives
// show a single recording, as if the app had never left. If the videos can't be joined (joinVideos returns null),
// the separate parts are kept.
export async function joinRecordings(key: string, ids: string[]): Promise<boolean> {
  if (ids.length < 2) return false;
  const draft = await readReportDraft(key);
  const parts = draft.recordings.filter((item) => ids.includes(item.id)).sort((a, b) => (a.startedAt ?? 0) - (b.startedAt ?? 0));
  if (parts.length < 2 || parts.some((item) => !item.video || item.audio || item.replay)) return false;
  const joined = await joinVideos(parts.map((item) => item.video!));
  if (!joined) return false;
  const merged = mergeParts(parts, joined.offsetsMs, joined.blob, joined.durationMs);
  let applied = false;
  await updateReportDraft(key, (current) => {
    // The draft changed while joining (e.g. a note's text was edited and the transcript with it): skip the join and keep
    // the separate parts rather than overwrite those changes
    if (parts.some((part) => !current.recordings.includes(part))) return current;
    applied = true;
    return applyMerge(current, parts, joined.offsetsMs, merged);
  });
  return applied;
}

// Every time in a later part is shifted by that part's start in the joined video. Event `at` values are wall-clock
// times: the gap while the app was away is removed, so they count from the first part's startedAt like the video.
export function mergeParts(parts: ReviewRecording[], offsetsMs: number[], video: Blob, durationMs: number): ReviewRecording {
  const first = parts[0];
  const shiftEvent = (event: unknown, part: ReviewRecording, offset: number) => {
    if (!event || typeof event !== 'object' || typeof (event as { at?: unknown }).at !== 'number' || first.startedAt == null || part.startedAt == null) return event;
    return { ...(event as object), at: (event as { at: number }).at + first.startedAt + offset - part.startedAt };
  };
  return {
    id: first.id, video, startedAt: first.startedAt, durationMs,
    transcript: parts.flatMap((part, index) => part.transcript.map((segment) => ({ ...segment, startMs: segment.startMs + offsetsMs[index], endMs: segment.endMs + offsetsMs[index] }))),
    events: parts.flatMap((part, index) => index ? part.events.map((event) => shiftEvent(event, part, offsetsMs[index])) : part.events),
    ...(parts.every((part) => part.timingVersion === 2) ? { timingVersion: 2 as const } : {}),
    ...(parts.some((part) => part.transcriptionError) ? { transcriptionError: true } : {}),
  };
}

export function applyMerge(draft: ReportDraft, parts: ReviewRecording[], offsetsMs: number[], merged: ReviewRecording): ReportDraft {
  const offsetOf = new Map(parts.map((part, index) => [part.id, offsetsMs[index]]));
  return {
    ...draft,
    recordings: draft.recordings.flatMap((item) => item === parts[0] ? [merged] : offsetOf.has(item.id) ? [] : [item]),
    notes: draft.notes.map((note) => {
      const offset = note.source.recordingId ? offsetOf.get(note.source.recordingId) : undefined;
      if (offset === undefined) return note;
      return { ...note,
        source: { ...note.source, recordingId: merged.id, ...(note.source.seconds != null ? { seconds: note.source.seconds + offset / 1000 } : {}) },
        ...(note.speech ? { speech: { startMs: note.speech.startMs + offset, endMs: note.speech.endMs + offset } } : {}) };
    }),
  };
}
