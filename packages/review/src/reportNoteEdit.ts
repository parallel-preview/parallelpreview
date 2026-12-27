import type { ReportDraft, ReportNote, ReviewRecording, TranscriptSegment } from './reportDrafts';

// editReportNote: edit the text of one circled note before sending. When the note was captured while talking
// during use, the spoken words are also in the recording's transcript: those segments are replaced with the new
// text (merged into one segment, timed at the first), so the transcript sent to the AI agrees with the report.
// If the text is cleared, the transcript segment stays with empty text (skipped on screen and when sending), so
// typing again later finds the same place.
export function editReportNote(draft: ReportDraft, noteId: string, text: string): ReportDraft {
  const note = draft.notes.find((item) => item.id === noteId);
  if (!note || note.text === text) return draft;
  const recording = note.source.recordingId ? draft.recordings.find((item) => item.id === note.source.recordingId) : undefined;
  const range = recording && (note.speech || legacySpeech(note, recording.transcript));
  const notes = draft.notes.map((item) => item.id === noteId ? { ...item, text, ...(range ? { speech: range } : {}) } : item);
  if (!recording || !range) return { ...draft, notes };
  const next = rewriteSpeech(recording, range, text);
  return { ...draft, notes, recordings: next === recording ? draft.recordings : draft.recordings.map((item) => item === recording ? next : item) };
}

// syncSpeechNotes: the spoken text may have been corrected in the editor at capture time (e.g. a misheard word),
// before the recording was saved, so the saved transcript still has the words as originally heard. Checked once
// when the recording is saved into the draft and once when a saved draft is opened: if the note text differs from
// its transcript range (ignoring whitespace), the range is replaced with the note text; otherwise nothing changes.
export function syncSpeechNotes(draft: ReportDraft): ReportDraft {
  let recordings = draft.recordings;
  for (const note of draft.notes) {
    const range = note.speech;
    const recording = range && recordings.find((item) => item.id === note.source.recordingId);
    if (!range || !recording) continue;
    const spoken = recording.transcript.filter((segment) => inRange(segment, range)).map((segment) => segment.text).join('');
    if (squash(spoken) === squash(note.text)) continue;
    const next = rewriteSpeech(recording, range, note.text);
    if (next !== recording) recordings = recordings.map((item) => item === recording ? next : item);
  }
  return recordings === draft.recordings ? draft : { ...draft, recordings };
}

// Replace this note's transcript segments with text: merged into one segment, timed at the first.
// If nothing was spoken at capture time (the text was typed), the transcript has no such segment and none is added.
function rewriteSpeech(recording: ReviewRecording, range: NonNullable<ReportNote['speech']>, text: string): ReviewRecording {
  const owned = recording.transcript.filter((segment) => inRange(segment, range));
  if (!owned.length) return recording;
  const merged: TranscriptSegment = { startMs: owned[0].startMs, endMs: Math.max(...owned.map((segment) => segment.endMs)), text: text.trim() };
  const transcript = recording.transcript.filter((segment) => !inRange(segment, range) || segment === owned[0]).map((segment) => segment === owned[0] ? merged : segment);
  return { ...recording, transcript };
}

// A transcript segment belongs to this note when it starts between opening the capture and pressing done
// (the same rule used to compose the text at capture time).
function inRange(segment: TranscriptSegment, range: NonNullable<ReportNote['speech']>) {
  return segment.startMs >= range.startMs && segment.startMs < range.endMs;
}

const squash = (value: string) => value.replace(/\s+/g, '');

// Notes in older drafts have no speech time range: find consecutive transcript segments in the same recording
// that join (ignoring whitespace) into this note's text, searching outward from the capture second. Returns their
// time range if found; if not (the text was edited by hand after capture), the transcript is left alone.
function legacySpeech(note: ReportNote, transcript: TranscriptSegment[]): ReportNote['speech'] {
  const target = squash(note.text);
  if (!target) return undefined;
  const at = (note.source.seconds ?? 0) * 1000;
  const starts = transcript.map((_, index) => index).sort((a, b) => Math.abs(transcript[a].startMs - at) - Math.abs(transcript[b].startMs - at));
  for (const start of starts) {
    let joined = '';
    for (let end = start; end < transcript.length; end++) {
      joined += squash(transcript[end].text);
      if (joined === target) return { startMs: transcript[start].startMs, endMs: transcript[end].startMs + 1 };
      if (!target.startsWith(joined)) break;
    }
  }
  return undefined;
}
