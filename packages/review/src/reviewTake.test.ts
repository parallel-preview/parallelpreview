import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { ReportDraft, ReviewRecording } from './reportDrafts';

const h = vi.hoisted(() => ({ draft: undefined as unknown as ReportDraft, join: vi.fn() }));
vi.mock('./videoJoin', () => ({ joinVideos: h.join }));
vi.mock('./reportDrafts', () => ({
  readReportDraft: async () => h.draft,
  updateReportDraft: async (_key: string, change: (draft: ReportDraft) => ReportDraft) => { h.draft = change(h.draft); },
}));

const { joinRecordings } = await import('./reviewTake');

// The first part went to the background at 0:23 and the second was recorded two minutes later: everything in the second part
// moves to after 23 seconds in the joined video
const part = (id: string, startedAt: number, extra: Partial<ReviewRecording> = {}): ReviewRecording => ({ id, video: new Blob([id], { type: 'video/mp4' }), startedAt, durationMs: 23_400, transcript: [], events: [], timingVersion: 2, ...extra });

beforeEach(() => {
  h.join.mockReset();
  h.join.mockResolvedValue({ blob: new Blob(['joined'], { type: 'video/mp4' }), offsetsMs: [0, 23_000], durationMs: 31_000 });
});

describe('joinRecordings', () => {
  it('turns the parts of one review into one recording, moving the later part to where it continues', async () => {
    const earlier = part('earlier', 1_000);
    const first = part('rec1', 100_000, { transcript: [{ startMs: 1_000, endMs: 2_000, text: '進來了' }], events: [{ kind: 'navigation', at: 105_000 }] });
    const second = part('rec2', 243_000, { durationMs: 8_100, transcript: [{ startMs: 500, endMs: 1_500, text: '回來了' }], events: [{ kind: 'navigation', at: 244_000 }, { kind: 'dropped', count: 2 }] });
    h.draft = {
      id: 'd', text: '', recordings: [earlier, first, second],
      notes: [
        { id: 'n1', text: '回來了', source: { kind: 'session', label: '', seconds: 0.5, recordingId: 'rec2' }, speech: { startMs: 400, endMs: 1_600 } },
        { id: 'n2', text: '第一段', source: { kind: 'session', label: '', seconds: 3, recordingId: 'rec1' } },
        { id: 'n3', text: '別的', source: { kind: 'step', label: '' } },
      ],
    };
    // The ids may not arrive in time order: sorted by startedAt
    expect(await joinRecordings('k', ['rec2', 'rec1'])).toBe(true);
    expect(h.join).toHaveBeenCalledWith([first.video, second.video]);
    // A recording from another session is untouched; the joined one takes the first part's place
    expect(h.draft.recordings.map((item) => item.id)).toEqual(['earlier', 'rec1']);
    const merged = h.draft.recordings[1];
    expect(merged).toMatchObject({ startedAt: 100_000, durationMs: 31_000, timingVersion: 2 });
    expect(await merged.video!.text()).toBe('joined');
    expect(merged.transcript).toEqual([{ startMs: 1_000, endMs: 2_000, text: '進來了' }, { startMs: 23_500, endMs: 24_500, text: '回來了' }]);
    // Events drop the gap while away: something 1s after the second part started is at 24s in the joined video
    expect(merged.events).toEqual([{ kind: 'navigation', at: 105_000 }, { kind: 'navigation', at: 124_000 }, { kind: 'dropped', count: 2 }]);
    expect(h.draft.notes).toEqual([
      { id: 'n1', text: '回來了', source: { kind: 'session', label: '', seconds: 23.5, recordingId: 'rec1' }, speech: { startMs: 23_400, endMs: 24_600 } },
      { id: 'n2', text: '第一段', source: { kind: 'session', label: '', seconds: 3, recordingId: 'rec1' } },
      { id: 'n3', text: '別的', source: { kind: 'step', label: '' } },
    ]);
  });

  it('leaves the parts alone when the video cannot be joined or the draft changed meanwhile', async () => {
    const first = part('rec1', 1), second = part('rec2', 2);
    h.draft = { id: 'd', text: '', notes: [], recordings: [first, second] };
    h.join.mockResolvedValueOnce(null);
    expect(await joinRecordings('k', ['rec1', 'rec2'])).toBe(false);
    expect(h.draft.recordings).toEqual([first, second]);

    // Audio only (browser) or only one part: not joined
    expect(await joinRecordings('k', ['rec1'])).toBe(false);
    h.draft = { id: 'd', text: '', notes: [], recordings: [first, part('rec2', 2, { video: undefined, audio: new Blob(['a']) })] };
    expect(await joinRecordings('k', ['rec1', 'rec2'])).toBe(false);
    expect(h.join).toHaveBeenCalledOnce();

    // The second part changed while joining (e.g. a note's text was edited): don't overwrite it
    h.draft = { id: 'd', text: '', notes: [], recordings: [first, second] };
    h.join.mockImplementationOnce(async () => {
      h.draft = { ...h.draft, recordings: [first, { ...second, transcript: [{ startMs: 0, endMs: 1, text: '改過' }] }] };
      return { blob: new Blob(['joined']), offsetsMs: [0, 23_000], durationMs: 31_000 };
    });
    expect(await joinRecordings('k', ['rec1', 'rec2'])).toBe(false);
    expect(h.draft.recordings[1].transcript[0].text).toBe('改過');
  });
});
