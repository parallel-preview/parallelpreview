// @vitest-environment jsdom
// How the previous page ended (lib/pageSession): vanished without wrapping up, or wrapped up during "use it", each writes one [page-end] line;
// what the native shell recorded is written as [NativeShell].
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { nativeShellLine, pageEndLine, type PageRecord } from '../../src/lib/pageSession';

vi.mock('../../src/config/api', () => ({ APP_VERSION: '1.10.9999' }));

const base: PageRecord = {
  id: 'p1', startedAt: 1_000_000, release: '1.10.3004', nav: 'navigate', processStartedAt: 999_000,
  lastBeat: 1_300_000, route: '/box/k3l3/use', vis: 'visible', visibleSince: 1_000_000, hiddenAt: null, review: null, ended: null,
};
const current = { nav: 'navigate', release: '1.10.3024', processStartedAt: 999_500 };

describe('pageEndLine', () => {
  it('a page that vanished while recording in the foreground, with the app process still the same (only the web view reloaded)', () => {
    const prev: PageRecord = { ...base, review: { box: 'k3l3', review: 'rv', kind: 'web', since: 1_100_000, recordingSince: 1_192_000 } };
    expect(pageEndLine(prev, current, 1_305_000)).toBe('[page-end] how=died app=same-process prev=p1 lived=300s silentFor=5s lastBeat='
      + new Date(1_300_000).toISOString() + ' vis=visible hiddenFor=- route=/box/k3l3/use review=k3l3/rv kind=web inUseFor=200s recording=108s'
      + ' release=1.10.3004 nowRelease=1.10.3024 nav=navigate');
  });

  it('a whole new app process after being killed in the background', () => {
    const prev: PageRecord = { ...base, vis: 'hidden', hiddenAt: 1_240_000 };
    const line = pageEndLine(prev, { ...current, processStartedAt: 5_000_000 }, 9_000_000)!;
    expect(line).toContain('how=died app=new-process');
    expect(line).toContain('vis=hidden hiddenFor=60s');
    expect(line).not.toContain('review=');
  });

  it('without the native status it says unknown', () => {
    expect(pageEndLine({ ...base, processStartedAt: undefined }, current, 1_400_000)).toContain('app=unknown');
  });

  it('a normal unload is only written when the page was in use or this start is a reload', () => {
    const unloaded: PageRecord = { ...base, ended: { at: 1_301_000, persisted: false } };
    expect(pageEndLine(unloaded, current, 1_302_000)).toBeNull();
    expect(pageEndLine(unloaded, { ...current, nav: 'reload' }, 1_302_000)).toContain('how=unloaded');
    const inUse: PageRecord = { ...unloaded, review: { box: 'b', kind: 'screen', since: 1_200_000, recordingSince: null } };
    expect(pageEndLine(inUse, current, 1_302_000)).toContain('how=unloaded app=same-process prev=p1 lived=301s silentFor=1s');
    expect(pageEndLine(inUse, current, 1_302_000)).toContain('review=b/- kind=screen inUseFor=101s recording=-');
  });
});

describe('nativeShellLine', () => {
  it('writes what the native shell recorded', () => {
    expect(nativeShellLine({ kind: 'mainTerminated', at: 1_000, availableMemoryMB: 812, appState: 'active', path: '/box/x/use' }))
      .toBe(`[NativeShell] mainTerminated at=${new Date(1_000).toISOString()} availableMemoryMB=812 appState=active path=/box/x/use`);
    expect(nativeShellLine({ kind: 'exitMetrics', at: 0, foreground: { memoryResourceLimit: 2 } }))
      .toBe(`[NativeShell] exitMetrics at=${new Date(0).toISOString()} foreground={"memoryResourceLimit":2}`);
  });
});

describe('startPageSession on the next start', () => {
  beforeEach(() => { localStorage.clear(); vi.resetModules(); delete (window as { __psbxPageSession?: unknown }).__psbxPageSession; delete (window as { __psbxPage?: unknown }).__psbxPage; });
  afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks(); });

  it('reports the page that vanished, writes its leftover log and clears both', async () => {
    vi.stubGlobal('BroadcastChannel', undefined);
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
    const dead: PageRecord = { ...base, lastBeat: Date.now() - 60_000, review: { box: 'k3l3', kind: 'web', since: Date.now() - 120_000, recordingSince: Date.now() - 100_000 } };
    localStorage.setItem('psbx.page.p1', JSON.stringify(dead));
    localStorage.setItem('psbx.log.p1.zz', JSON.stringify([{ level: 'error', message: '[transcription] audio ctx=interrupted', ts: 5 }]));
    const { startPageSession } = await import('../../src/lib/pageSession');
    // When the host's appLog loads, the log SDK takes over console; loading again first restores the console.warn from before its previous takeover,
    // replacing any spy installed earlier, so the spy is installed after loading
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    startPageSession();
    await vi.waitFor(() => expect(localStorage.getItem('psbx.log.p1.zz')).toBeNull());
    expect(localStorage.getItem('psbx.page.p1')).toBeNull();
    expect(warn).toHaveBeenCalledWith(`[transcription] audio ctx=interrupted [late page=p1 route=/box/k3l3/use at=${new Date(5).toISOString()}]`);
    expect(warn).toHaveBeenCalledWith(expect.stringMatching(/^\[page-end\] how=died app=unknown prev=p1 .* review=k3l3\/- kind=web /));
    expect(fetchMock).not.toHaveBeenCalled();
    // This page's own record is there
    expect(Object.keys(localStorage).some((key) => key.startsWith('psbx.page.') && key !== 'psbx.page.p1')).toBe(true);
  });
});
