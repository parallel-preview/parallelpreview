// Why a "use it" session ended other than by Done or Give up (lib/reviewTrace): for example the whole page is torn down when the plugin updates,
// which otherwise leaves nothing in the log.
import { describe, expect, it, vi } from 'vitest';
import { changedDeps, reviewStopLine, stopReason } from '../../src/lib/reviewTrace';

vi.mock('../../src/config/api', () => ({ APP_VERSION: '1.10.9999' }));

describe('stopReason', () => {
  const surface = {};
  const before = { consented: true, surface, url: 'https://a/', attempt: 0 };

  it('plugin unloaded first: plugin-unload', () => {
    expect(stopReason(false, before, before, '/box/k3l3/use', true)).toBe('plugin-unload');
  });

  it('page torn down while the address still says use: remount; otherwise the person left', () => {
    expect(stopReason(false, before, before, '/box/k3l3/use', false)).toBe('remount');
    expect(stopReason(false, before, before, '/review/abc/def/use', false)).toBe('remount');
    expect(stopReason(false, before, before, '/box/k3l3', false)).toBe('leave');
  });

  it('still mounted: names what changed', () => {
    expect(stopReason(true, before, { ...before, url: 'https://b/', attempt: 1 }, '/box/k3l3/use', false)).toBe('deps:url,attempt');
    expect(stopReason(true, before, { ...before, surface: {} }, '/box/k3l3/use', false)).toBe('deps:surface');
    expect(stopReason(true, before, before, '/box/k3l3/use', false)).toBe('deps:?');
  });
});

describe('changedDeps', () => {
  it('compares by identity, including keys only on one side', () => {
    expect(changedDeps({ a: 1, b: NaN }, { a: 1, b: NaN, c: 2 })).toEqual(['c']);
  });
});

describe('reviewStopLine', () => {
  it('names the box, review, why, how long it recorded, where and whether the app was in front', () => {
    expect(reviewStopLine('k3l3xfio8nf5', 'rv1', 'web', 'plugin-unload', 107.6, '/box/k3l3xfio8nf5/use', 'visible'))
      .toBe('[review-stop] box=k3l3xfio8nf5 review=rv1 kind=web why=plugin-unload recording=108s route=/box/k3l3xfio8nf5/use vis=visible');
    expect(reviewStopLine('b', undefined, 'screen', 'leave', undefined, '/box/b', 'hidden'))
      .toBe('[review-stop] box=b review=- kind=screen why=leave recording=- route=/box/b vis=hidden');
  });
});
