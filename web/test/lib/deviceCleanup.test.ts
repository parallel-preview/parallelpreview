// When the box list is read, clear what closed boxes left on the device: native product page data is kept only for boxes on the list, report drafts also
// for boxes stopped within seven days; designs and the host app's drafts are left alone.
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { BoxSummary } from '../../src/api/types';

const h = vi.hoisted(() => ({
  listAllBoxes: vi.fn(),
  pruneNative: vi.fn(async (_keep: string[]) => 2 as number | null),
  clearPreviews: vi.fn(async () => {}),
  draftKeys: [] as string[],
  deleted: [] as string[],
}));
vi.mock('../../src/api/client', () => ({ api: { listAllBoxes: h.listAllBoxes } }));
vi.mock('../../src/lib/nativeReview', () => ({ pruneNativeReviewData: h.pruneNative }));
vi.mock('../../src/lib/recordingVideoSource', () => ({ clearRecordingPreviews: h.clearPreviews }));
vi.mock('../../src/shell', async (importOriginal) => ({
  ...await importOriginal<Record<string, unknown>>(),
  pruneReportDrafts: async (shouldDelete: (key: string) => boolean) => {
    h.deleted = h.draftKeys.filter(shouldDelete);
    return h.deleted.length;
  },
}));

const NOW = Date.parse('2026-11-22T00:00:00Z');
const DAY = 24 * 3600_000;
const box = (id: string, status: string, endedAt?: number) => ({ id, status, createdAt: new Date(NOW - 30 * DAY).toISOString(), ...(endedAt ? { endedAt: new Date(endedAt).toISOString() } : {}) }) as unknown as BoxSummary;

describe('device cleanup after the box list loads', () => {
  beforeEach(() => {
    vi.resetModules();
    h.listAllBoxes.mockReset(); h.pruneNative.mockClear(); h.clearPreviews.mockClear();
    h.deleted = []; h.draftKeys = [];
  });

  it('keeps native product data only for boxes still on the list, and drafts also for boxes stopped within seven days', async () => {
    const { cleanUpDevice } = await import('../../src/lib/deviceCleanup');
    const list = [box('liveaaaaaaa1', 'ready'), box('frozenaaaaa1', 'frozen')];
    h.listAllBoxes.mockResolvedValue({ boxes: [...list, box('stoppednew01', 'terminated', NOW - 2 * DAY), box('stoppedold01', 'terminated', NOW - 9 * DAY)] });
    h.draftKeys = ['t1:liveaaaaaaa1', 't1:frozenaaaaa1', 't1:stoppednew01', 't1:stoppedold01', 't1:gonegonegone', 't1:dsg_abc123def456', 't1:modify', 't1:edit:item1', 't2:gonegonegone'];
    await cleanUpDevice('token', 't1', list, NOW);
    expect(h.pruneNative).toHaveBeenCalledWith(['liveaaaaaaa1', 'frozenaaaaa1']);
    expect(h.clearPreviews).toHaveBeenCalledTimes(1);
    expect(h.deleted).toEqual(['t1:stoppedold01', 't1:gonegonegone']);
  });

  it('runs once per account, then again only after six hours', async () => {
    const { cleanUpDevice } = await import('../../src/lib/deviceCleanup');
    h.listAllBoxes.mockResolvedValue({ boxes: [] });
    await cleanUpDevice('token', 't1', [], NOW);
    expect(cleanUpDevice('token', 't1', [], NOW + 3600_000)).toBeUndefined();
    await cleanUpDevice('token', 't2', [], NOW + 3600_000);
    await cleanUpDevice('token', 't1', [], NOW + 6 * 3600_000);
    expect(h.pruneNative).toHaveBeenCalledTimes(3);
  });

  it('leaves the drafts alone when the full box list cannot be read', async () => {
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const { cleanUpDevice } = await import('../../src/lib/deviceCleanup');
    h.listAllBoxes.mockRejectedValue(new Error('offline'));
    h.draftKeys = ['t1:gonegonegone'];
    await cleanUpDevice('token', 't1', [], NOW);
    expect(h.deleted).toEqual([]);
    expect(warn).toHaveBeenCalledWith(expect.stringContaining('[device-cleanup]'));
    warn.mockRestore();
  });
});
