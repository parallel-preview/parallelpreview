// Editing a circled screenshot's text before sending: for a note captured while talking in the "use it" view, the same
// words in the session transcript must change with it.
import { describe, expect, it } from 'vitest';
import { editReportNote, syncSpeechNotes } from './reportNoteEdit';
import type { ReportDraft, ReportNote, TranscriptSegment } from './reportDrafts';

const segment = (startMs: number, text: string): TranscriptSegment => ({ startMs, endMs: startMs + 1500, text });
const session = (seconds: number) => ({ kind: 'session' as const, label: '你進去用的過程', seconds, recordingId: 'rec1' });
function draftWith(notes: ReportNote[], transcript: TranscriptSegment[]): ReportDraft {
  return { id: 'd1', text: '', notes, recordings: [{ id: 'rec1', durationMs: 120_000, transcript, events: [], timingVersion: 2 }] };
}
const transcript = (draft: ReportDraft) => draft.recordings[0].transcript.map((item) => [item.startMs, item.text]);

describe('editReportNote', () => {
  it('rewrites the spoken lines of that screenshot as one line and leaves the rest of the transcript alone', () => {
    const draft = draftWith(
      [{ id: 'n1', text: '數字跟文字 沒有對齊', source: session(39), speech: { startMs: 39_000, endMs: 45_000 } }],
      [segment(10_000, '先看大盤'), segment(39_200, '數字跟文字'), segment(41_000, '沒有對齊'), segment(46_000, '下一個')],
    );
    const next = editReportNote(draft, 'n1', '數字要靠右對齊');
    expect(next.notes[0].text).toBe('數字要靠右對齊');
    expect(transcript(next)).toEqual([[10_000, '先看大盤'], [39_200, '數字要靠右對齊'], [46_000, '下一個']]);
    expect(next.recordings[0].transcript[1].endMs).toBe(42_500);
    // Editing again still replaces the same line
    expect(transcript(editReportNote(next, 'n1', '靠右對齊'))).toEqual([[10_000, '先看大盤'], [39_200, '靠右對齊'], [46_000, '下一個']]);
  });

  it('finds the lines of an older screenshot (no saved speech time) by its text, nearest to its second', () => {
    const draft = draftWith(
      [{ id: 'n1', text: '這個時間 可以拿掉', source: session(59) }],
      [segment(5_000, '這個時間可以拿掉'), segment(59_100, '這個時間'), segment(60_500, '可以拿掉'), segment(70_000, '好')],
    );
    const next = editReportNote(draft, 'n1', '這個時間不要顯示');
    expect(transcript(next)).toEqual([[5_000, '這個時間可以拿掉'], [59_100, '這個時間不要顯示'], [70_000, '好']]);
    expect(next.notes[0].speech).toBeTruthy();
    expect(transcript(editReportNote(next, 'n1', '拿掉時間'))).toEqual([[5_000, '這個時間可以拿掉'], [59_100, '拿掉時間'], [70_000, '好']]);
  });

  it('clearing the text hides that line but keeps its place, so typing again puts it back', () => {
    const draft = draftWith([{ id: 'n1', text: '顏色錯誤', source: session(101), speech: { startMs: 101_000, endMs: 104_000 } }], [segment(101_300, '顏色錯誤')]);
    const cleared = editReportNote(draft, 'n1', '');
    expect(transcript(cleared)).toEqual([[101_300, '']]);
    expect(transcript(editReportNote(cleared, 'n1', '要用股價的顏色'))).toEqual([[101_300, '要用股價的顏色']]);
  });

  it('does not add a line when nothing was said while the screenshot was open', () => {
    const draft = draftWith([{ id: 'n1', text: '打的字', source: session(20), speech: { startMs: 20_000, endMs: 25_000 } }], [segment(30_000, '後來講的')]);
    const next = editReportNote(draft, 'n1', '改過的字');
    expect(next.notes[0].text).toBe('改過的字');
    expect(next.recordings).toBe(draft.recordings);
  });

  it('leaves the transcript alone when an older screenshot text no longer matches what was said', () => {
    const draft = draftWith([{ id: 'n1', text: '手改過的字', source: session(20) }], [segment(20_100, '原本講的')]);
    const next = editReportNote(draft, 'n1', '再改');
    expect(next.recordings).toBe(draft.recordings);
    expect(next.notes[0].speech).toBeUndefined();
  });

  it('only changes the text for screenshots that are not from a recording', () => {
    const draft: ReportDraft = { id: 'd1', text: '', notes: [{ id: 'n1', text: '舊', source: { kind: 'design', label: '草稿 v1' } }], recordings: [] };
    expect(editReportNote(draft, 'n1', '新').notes[0]).toEqual({ id: 'n1', text: '新', source: { kind: 'design', label: '草稿 v1' } });
    expect(editReportNote(draft, 'missing', '新')).toBe(draft);
    expect(editReportNote(draft, 'n1', '舊')).toBe(draft);
  });
});

// Speech text corrected in the editor while taking the screenshot: the recording was not saved yet, so the draft's
// transcript holds the words originally heard and must be matched to the screenshot text.
describe('syncSpeechNotes', () => {
  it('puts the text corrected in the screenshot editor into the transcript', () => {
    const draft = draftWith(
      [{ id: 'n1', text: '這個到底 意義 在哪？然後數字是對的嗎 上市只有1000家這樣', source: session(19.8), speech: { startMs: 19_800, endMs: 31_000 } }],
      [segment(5_000, '打開台股大盤'), segment(23_000, '這個到底 V 在哪？'), segment(26_000, '然後數字'), segment(40_000, '好')],
    );
    expect(transcript(syncSpeechNotes(draft))).toEqual([[5_000, '打開台股大盤'], [23_000, '這個到底 意義 在哪？然後數字是對的嗎 上市只有1000家這樣'], [40_000, '好']]);
  });

  it('leaves the transcript alone when the screenshot text is what was said (spaces aside)', () => {
    const draft = draftWith(
      [{ id: 'n1', text: '這個時間 可以拿掉', source: session(59), speech: { startMs: 59_000, endMs: 63_000 } }],
      [segment(59_100, '這個時間'), segment(60_500, '可以拿掉')],
    );
    expect(syncSpeechNotes(draft)).toBe(draft);
  });

  it('does nothing for typed screenshots, older screenshots without speech time, or before the recording is saved', () => {
    const typed = draftWith([{ id: 'n1', text: '打的字', source: session(20), speech: { startMs: 20_000, endMs: 25_000 } }], [segment(30_000, '後來講的')]);
    expect(syncSpeechNotes(typed)).toBe(typed);
    const older = draftWith([{ id: 'n1', text: '手改過的字', source: session(20) }], [segment(20_100, '原本講的')]);
    expect(syncSpeechNotes(older)).toBe(older);
    const recording: ReportDraft = { id: 'd1', text: '', notes: typed.notes, recordings: [] };
    expect(syncSpeechNotes(recording)).toBe(recording);
  });
});
