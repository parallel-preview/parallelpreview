import { joinRecordings, updateReportDraft } from '../shell';
import { reportError } from './clientLog';

// When the app goes to the background during a recording, the app itself saves one recording as several segments
// (coming back starts a new segment). Used by "use it" (pages/ReviewUsePage.tsx): the person pressed start only once,
// so discarding must drop the whole take and finishing must join it back into one.

// Discarding a recording also drops the segments saved before going to the background this time (including the
// screenshots in them); otherwise only the segment after returning would be dropped and the earlier part would stay
// in the report.
export function dropSegments(draftKey: string, ids: string[]) {
  if (!ids.length) return Promise.resolve();
  return updateReportDraft(draftKey, (draft) => ({ ...draft, recordings: draft.recordings.filter((item) => !ids.includes(item.id)),
    notes: draft.notes.filter((note) => !note.source.recordingId || !ids.includes(note.source.recordingId)) }));
}

// Finishing a recording: the segments saved across backgrounding this time are joined back into one (the SDK's
// joinRecordings). If they cannot be joined, the separate segments stay and finishing is not blocked.
// where is only for the log: which box (box=…) or which design (design=…).
export async function joinSegments(draftKey: string, ids: string[], where: string) {
  try { await joinRecordings(draftKey, ids); }
  catch (reason) { reportError(`[review-join] ${where} parts=${ids.length}: ${reason instanceof Error ? `${reason.name} ${reason.message}` : reason}`); }
}
