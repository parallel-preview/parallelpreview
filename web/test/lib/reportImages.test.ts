import { describe, expect, it } from 'vitest';
import { reportNoteLimit, withImageNotes } from '../../src/lib/reportImages';
import type { ReportDraft } from '../../src/shell';
import { attachmentSource } from '../../src/host/review';

// Images attached in the report section: each becomes the last note of the draft (with empty text), and the draft records its round if it has none yet;
// beyond a report's limit, only up to the limit are added.
const source = attachmentSource('你附的圖');
const draft = (notes = 0, reviewId?: string): ReportDraft => ({
  id: 'd1', reviewId, text: '', recordings: [],
  notes: Array.from({ length: notes }, (_, i) => ({ id: `n${i}`, text: '圈的', source: { kind: 'session', label: '你進去用的過程' } })),
});
const image = () => new Blob(['x'], { type: 'image/png' });

describe('attaching images to a report draft', () => {
  it('adds each image as its own note after the existing ones, with empty text', () => {
    const [a, b] = [image(), image()];
    const { draft: next, skipped } = withImageNotes(draft(1), [a, b], source, 'rv1');
    expect(skipped).toBe(0);
    expect(next.notes.map((note) => note.id.startsWith('n') ? note.id : 'new')).toEqual(['n0', 'new', 'new']);
    expect(next.notes.slice(1)).toMatchObject([{ text: '', source, image: a }, { text: '', source, image: b }]);
    expect(next.reviewId).toBe('rv1');
  });

  it('keeps the round the draft was already bound to', () => {
    expect(withImageNotes(draft(0, 'rv-old'), [image()], source, 'rv-new').draft.reviewId).toBe('rv-old');
  });

  it('stops at the report limit and says how many were left out', () => {
    const { draft: next, skipped } = withImageNotes(draft(reportNoteLimit - 1), [image(), image(), image()], source);
    expect(next.notes).toHaveLength(reportNoteLimit);
    expect(skipped).toBe(2);
    const full = draft(reportNoteLimit);
    expect(withImageNotes(full, [image()], source)).toEqual({ draft: full, skipped: 1 });
  });
});
