// @vitest-environment jsdom
// Errors go to console.warn (the shell forwards the console to the host app's log service) instead of the network; logs an older plugin stored on this device
// are read out into the console and cleared.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const stored = () => Object.keys(localStorage).filter((key) => key.startsWith('psbx.log.'));

describe('clientLog writes errors to the console the shell ships', () => {
  let warn: ReturnType<typeof vi.spyOn>;
  const fetchMock = vi.fn();
  beforeEach(() => {
    localStorage.clear(); vi.resetModules(); delete (window as { __psbxPage?: unknown }).__psbxPage;
    warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    vi.stubGlobal('fetch', fetchMock);
  });
  afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks(); fetchMock.mockReset(); });

  it('writes the line with console.warn and sends nothing itself', async () => {
    const { reportError } = await import('../../src/lib/clientLog');
    reportError('[review-stop] box=a why=plugin-unload');
    expect(warn).toHaveBeenCalledWith('[review-stop] box=a why=plugin-unload');
    expect(fetchMock).not.toHaveBeenCalled();
    expect(stored()).toEqual([]);
  });

  it('carries the stack in an Error next to the line', async () => {
    const { reportError } = await import('../../src/lib/clientLog');
    reportError('[uncaught] boom', 'Error: boom\n    at a (bundle.js:1:2)');
    const [line, carrier] = warn.mock.calls[0] as [string, Error];
    expect(line).toBe('[uncaught] boom');
    expect(carrier).toBeInstanceOf(Error);
    expect(carrier.stack).toBe('Error: boom\n    at a (bundle.js:1:2)');
  });

  it('does not write again when the caller already printed the line', async () => {
    const { reportError } = await import('../../src/lib/clientLog');
    reportError('[NativeReview] product page navigation', undefined, false);
    expect(warn).not.toHaveBeenCalled();
  });

  it('clips long lines', async () => {
    const { reportError } = await import('../../src/lib/clientLog');
    reportError('x'.repeat(5000));
    expect((warn.mock.calls[0][0] as string).length).toBe(4000);
  });

  it('writes another page’s leftovers with their original time, marked late, and removes them', async () => {
    localStorage.setItem('psbx.log.oldpage.x1', JSON.stringify([{ level: 'error', message: '[NativeReview] product page terminated box=b', ts: 1234 }]));
    const { pendingLogKeys, drainPendingLogs } = await import('../../src/lib/clientLog');
    expect(pendingLogKeys()).toEqual([{ key: 'psbx.log.oldpage.x1', pageId: 'oldpage' }]);
    expect(drainPendingLogs('psbx.log.oldpage.x1', 'oldpage', '/box/b/use')).toBe(1);
    expect(warn).toHaveBeenCalledWith(`[NativeReview] product page terminated box=b [late page=oldpage route=/box/b/use at=${new Date(1234).toISOString()}]`);
    expect(localStorage.getItem('psbx.log.oldpage.x1')).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('removes leftovers it cannot read', async () => {
    localStorage.setItem('psbx.log.oldpage.x1', '{not json');
    const { drainPendingLogs } = await import('../../src/lib/clientLog');
    expect(drainPendingLogs('psbx.log.oldpage.x1', 'oldpage')).toBe(0);
    expect(localStorage.getItem('psbx.log.oldpage.x1')).toBeNull();
  });

  it('does not count this page’s own key as leftovers', async () => {
    const { PAGE_ID } = await import('../../src/lib/pageId');
    localStorage.setItem(`psbx.log.${PAGE_ID}.x1`, '[]');
    const { pendingLogKeys } = await import('../../src/lib/clientLog');
    expect(pendingLogKeys()).toEqual([]);
  });
});
