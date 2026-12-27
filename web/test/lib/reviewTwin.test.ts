// @vitest-environment jsdom
// Points the review twin picks are added to this device's report draft: each once, and ones the person deleted are not added back.
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { ReportDraft } from '../../src/shell';
import { importTwinFindings, isTwinNote } from '../../src/lib/reviewTwin';

// This device's report draft (the shell's IndexedDB) replaced with an in-memory copy
const drafts = vi.hoisted(() => new Map<string, ReportDraft>());
vi.mock('../../src/shell', () => ({
  readReportDraft: async (key: string) => drafts.get(key),
  updateReportDraft: async (key: string, fn: (current: ReportDraft) => ReportDraft) => {
    drafts.set(key, fn(drafts.get(key) || { id: 'd1', text: '', notes: [], recordings: [] }));
  },
}));
const readReportDraft = async (key: string) => drafts.get(key);
const updateReportDraft = async (key: string, fn: (current: ReportDraft) => ReportDraft) => { drafts.set(key, fn(drafts.get(key)!)); };
vi.mock('../../src/api/client', () => ({ api: {} }));

afterEach(() => { localStorage.clear(); vi.unstubAllGlobals(); });

describe('importTwinFindings', () => {
  it('adds each finding to the draft once, labelled with its step, and never brings back a deleted one', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response(new Blob(['png'], { type: 'image/png' }))));
    const key = 'tenant-1:box-twin';
    const label = (step: number) => `驗收分身 · 第 ${step} 步`;
    const findings = [{ id: 'f1', step: 2, text: '清單上面多了「共 12 筆」', imageUrl: 'https://img/1.png' }, { id: 'f2', step: 4, text: '篩選另一套' }];
    expect(await importTwinFindings(key, 'rev-1', findings, label)).toBe(2);
    let draft = await readReportDraft(key);
    expect(draft?.reviewId).toBe('rev-1');
    expect(draft?.notes.map((n) => [n.id, n.text, n.source.label, !!n.image])).toEqual([
      ['twin-f1', '清單上面多了「共 12 筆」', '驗收分身 · 第 2 步', true],
      ['twin-f2', '篩選另一套', '驗收分身 · 第 4 步', false],
    ]);
    expect(draft?.notes.every((n) => isTwinNote(n.id))).toBe(true);
    await updateReportDraft(key, (current) => ({ ...current, notes: current.notes.filter((n) => n.id !== 'twin-f1') }));
    expect(await importTwinFindings(key, 'rev-1', findings, label)).toBe(0);
    draft = await readReportDraft(key);
    expect(draft?.notes.map((n) => n.id)).toEqual(['twin-f2']);
  });
});
