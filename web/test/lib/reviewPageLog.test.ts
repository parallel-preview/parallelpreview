// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest';
import { logPageEvent, pageEventLine } from '../../src/lib/reviewPageLog';

describe('review page lifecycle log', () => {
  afterEach(() => { vi.restoreAllMocks(); });

  it('names the box, review, recording time and memory when the system closes the product page', () => {
    expect(pageEventLine({ kind: 'terminated', at: 1, url: 'https://box.example/', sinceOpenMs: 81_400, availableMemoryMB: 96, count: 1 }, 'n9doitvzdpiu', '422584ec589e405dc499', 77.2))
      .toBe('[NativeReview] product page terminated box=n9doitvzdpiu review=422584ec589e405dc499 recording=77s sinceOpen=81s availMB=96 url=https://box.example/ count=1');
  });

  it('adds what the app and the product page were doing just before the page was closed', () => {
    const pageStatus = { at: 9_000, gap: 18_400, vis: 'visible', mic: 1, micMuted: 0, nodes: 3120, path: '/SYSTEM_FLOW_FOLDER/flow-1', receivedAt: 10_000 };
    expect(pageEventLine({ kind: 'terminated', at: 12_500, url: 'https://box.example/', sinceOpenMs: 231_000, availableMemoryMB: 3018, count: 1, pageStatus },
      'rderl54uyho7', 'review-1', 2.4, { visibility: 'visible', visibleForMs: 2_300, mic: 1, micMuted: 1 }))
      .toBe('[NativeReview] product page terminated box=rderl54uyho7 review=review-1 recording=2s sinceOpen=231s availMB=3018 url=https://box.example/ count=1'
        + ' ps=visible psVisibleFor=2s psMic=1/1 pageAge=2.5s pageGap=18400ms pageVis=visible pageMic=1/0 pageNodes=3120 pagePath=/SYSTEM_FLOW_FOLDER/flow-1');
  });

  it('writes a closed product page as an error, a full page load and a memory warning as warnings, once each', () => {
    const error = vi.spyOn(console, 'error').mockImplementation(() => {});
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    logPageEvent({ kind: 'terminated', at: 1, url: 'https://box.example/', sinceOpenMs: 1_000 }, 'box-1', undefined, undefined);
    logPageEvent({ kind: 'navigation', at: 2, url: 'https://box.example/', sinceOpenMs: 2_000, type: 'reload' }, 'box-1', 'review-1', 3);
    logPageEvent({ kind: 'memoryWarning', at: 3, url: 'https://box.example/', sinceOpenMs: 3_000, availableMemoryMB: 210 }, 'box-1', 'review-1', 4);
    expect(error).toHaveBeenCalledWith(expect.stringMatching(/^\[NativeReview\] product page terminated box=box-1 review=- recording=- sinceOpen=1s availMB=- url=https:\/\/box\.example\/ ps=visible psVisibleFor=\d+s psMic=0\/0$/));
    expect(warn).toHaveBeenCalledWith(expect.stringMatching(/^\[NativeReview\] product page navigation box=box-1 review=review-1 recording=3s sinceOpen=2s availMB=- url=https:\/\/box\.example\/ type=reload ps=visible/));
    expect(warn).toHaveBeenCalledWith(expect.stringMatching(/^\[NativeReview\] product page memoryWarning box=box-1 .*availMB=210 /));
    expect(error).toHaveBeenCalledTimes(1);
    expect(warn).toHaveBeenCalledTimes(2);
  });
});
