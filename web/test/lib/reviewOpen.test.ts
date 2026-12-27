// Opening a box from a handover link: when the request is cut off, times out or hits a gateway error, keep waiting and read again; stop only when
// the link really cannot be used. When the same box hands over a new version, the old link moves to the new one.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

vi.mock('../../src/api/client', () => ({
  ApiError: class ApiError extends Error { constructor(public status: number, public code: string, message: string) { super(message); } },
}));
vi.mock('../../src/lib/clientLog', () => ({ reportError: vi.fn() }));

const { ApiError } = await import('../../src/api/client');
const { OPEN_RETRY_MS, nextReviewUrl, openReviewBox } = await import('../../src/lib/reviewOpen');
type Box = Parameters<typeof nextReviewUrl>[0];

const box = (review?: { id: string; shareUrl?: string }) => ({ id: 'b1', review: review && { what: '', url: '', createdAt: '', ...review } }) as unknown as NonNullable<Box>;

beforeEach(() => { vi.useFakeTimers(); });
afterEach(() => { vi.useRealTimers(); });

describe('openReviewBox', () => {
  it('keeps waiting through a cut connection, a timeout and a bad gateway, then opens', async () => {
    const load = vi.fn()
      .mockRejectedValueOnce(new ApiError(0, 'network', 'Load failed'))
      .mockRejectedValueOnce(new ApiError(504, 'http_error', 'timeout'))
      .mockRejectedValueOnce(new ApiError(502, 'http_error', 'bad gateway'))
      .mockResolvedValueOnce(box({ id: 'r1' }));
    const waits: number[] = [];
    const opened = openReviewBox(load, (since) => waits.push(since), () => false);
    await vi.advanceTimersByTimeAsync(OPEN_RETRY_MS.reduce((a, b) => a + b, 0));
    await expect(opened).resolves.toMatchObject({ id: 'b1' });
    expect(load).toHaveBeenCalledTimes(4);
    expect(waits).toHaveLength(3);
    expect(new Set(waits).size).toBe(1);
  });

  it('ends when the server says the link cannot be used', async () => {
    const load = vi.fn().mockRejectedValue(new ApiError(401, 'http_error', 'review access expired or unavailable'));
    await expect(openReviewBox(load, () => undefined, () => false)).rejects.toMatchObject({ status: 401 });
    expect(load).toHaveBeenCalledTimes(1);
  });

  it('stops asking once the page is gone', async () => {
    let gone = false;
    const load = vi.fn().mockRejectedValue(new ApiError(0, 'network', 'Load failed'));
    const opened = openReviewBox(load, () => { gone = true; }, () => gone);
    await vi.advanceTimersByTimeAsync(60_000);
    await expect(opened).resolves.toBeNull();
    expect(load).toHaveBeenCalledTimes(1);
  });
});

describe('nextReviewUrl', () => {
  it('points to the newer round on the same box only', () => {
    expect(nextReviewUrl(box({ id: 'r2', shareUrl: 'https://app/review/b1/r2#t' }), 'r1')).toBe('https://app/review/b1/r2#t');
    expect(nextReviewUrl(box({ id: 'r1', shareUrl: 'https://app/review/b1/r1#t' }), 'r1')).toBe('');
    expect(nextReviewUrl(box({ id: 'r2' }), 'r1')).toBe('');
    expect(nextReviewUrl(box(), 'r1')).toBe('');
    expect(nextReviewUrl(null, 'r1')).toBe('');
  });
});
