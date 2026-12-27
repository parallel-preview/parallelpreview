import { afterEach, describe, expect, it, vi } from 'vitest';


// After iOS drops an IndexedDB connection, every transaction on the old connection fails, and a close event may not fire.
function fakeIndexedDB() {
  const stored = new Map<string, unknown>();
  const connections: { broken: boolean; closed: boolean }[] = [];
  // Storage as a whole is suspended by iOS (screen locked, app in background): new connections fail too.
  // blobsRejected: an iPhone web page embedded in another site (iframe) always gets "Error preparing Blob/File data".
  const storage = { suspended: false, blobsRejected: false };
  const open = () => {
    const state = { broken: false, closed: false };
    connections.push(state);
    const request: { result?: unknown; onsuccess?: () => void; onupgradeneeded?: () => void } = {};
    const connection = {
      onclose: null as null | (() => void),
      close: () => { state.closed = true; },
      transaction: () => {
        const tx: { oncomplete?: () => void; onerror?: (event: unknown) => void; onabort?: () => void; error?: Error; objectStore: () => unknown } = { objectStore: () => store };
        const req: { result?: unknown; onsuccess?: () => void; onerror?: () => void; error?: Error } = {};
        const finish = (apply: () => unknown) => setTimeout(() => {
          if (storage.blobsRejected) {
            const error = Object.assign(new Error('Error preparing Blob/File data to be stored in object store'), { name: 'UnknownError' });
            req.error = error; tx.error = error; req.onerror?.(); tx.onerror?.({ target: req }); return;
          }
          if (state.broken || storage.suspended) {
            const error = new Error('Attempt to delete range from database without an in-progress transaction');
            req.error = error; tx.error = error; req.onerror?.(); tx.onerror?.({ target: req }); return;
          }
          req.result = apply(); req.onsuccess?.(); tx.oncomplete?.();
        });
        const store = {
          get: (key: string) => { finish(() => stored.get(key)); return req; },
          put: (value: unknown, key: string) => { finish(() => stored.set(key, value)); return req; },
          delete: (key: string) => { finish(() => stored.delete(key)); return req; },
          getAllKeys: () => { finish(() => [...stored.keys()]); return req; },
        };
        return tx;
      },
    };
    setTimeout(() => { request.result = connection; request.onsuccess?.(); });
    return request;
  };
  return { stored, connections, storage, factory: { open } };
}

describe('review draft storage', () => {
  afterEach(() => { vi.unstubAllGlobals(); vi.resetModules(); });

  it('opening a draft saved before the fix puts the text corrected in the screenshot editor into the transcript', async () => {
    const idb = fakeIndexedDB();
    idb.stored.set('t:box', { id: 'd1', text: '', recordings: [{ id: 'rec1', durationMs: 61_000, events: [], timingVersion: 2, transcript: [{ startMs: 23_000, endMs: 25_000, text: '這個到底 V 在哪？' }] }],
      notes: [{ id: 'n1', text: '這個到底 意義 在哪？', source: { kind: 'session', label: '你進去用的過程', seconds: 19.8, recordingId: 'rec1' }, speech: { startMs: 19_800, endMs: 30_000 } }] });
    vi.stubGlobal('indexedDB', idb.factory);
    const { loadReportDraft, updateReportDraft } = await import('./reportDrafts');
    await loadReportDraft('t:box');
    let loaded: { recordings: { transcript: { text: string }[] }[] } | undefined;
    await updateReportDraft('t:box', (draft) => { loaded = draft; return draft; });
    expect(loaded!.recordings[0].transcript.map((segment) => segment.text)).toEqual(['這個到底 意義 在哪？']);
  });

  it('reopens the database and saves again after the system breaks the connection', async () => {
    const idb = fakeIndexedDB();
    vi.stubGlobal('indexedDB', idb.factory);
    const { updateReportDraft } = await import('./reportDrafts');
    await updateReportDraft('t:box', (draft) => ({ ...draft, text: 'first' }));
    expect((idb.stored.get('t:box') as { text: string }).text).toBe('first');

    idb.connections[0].broken = true;
    await updateReportDraft('t:box', (draft) => ({ ...draft, text: 'second' }));
    expect((idb.stored.get('t:box') as { text: string }).text).toBe('second');
    expect(idb.connections).toHaveLength(2);
    expect(idb.connections[0].closed).toBe(true);
  });

  it('keeps the recording and saves it once the app is back in the foreground', async () => {
    const idb = fakeIndexedDB();
    vi.stubGlobal('indexedDB', idb.factory);
    const { updateReportDraftAfterSuspend } = await import('./reportDrafts');
    idb.storage.suspended = true;
    const foreground = vi.fn(async () => { idb.storage.suspended = false; });
    await updateReportDraftAfterSuspend('t:box', (draft) => ({ ...draft, text: 'kept' }), { foreground, log: () => {} });
    expect(foreground).toHaveBeenCalledTimes(1);
    expect((idb.stored.get('t:box') as { text: string }).text).toBe('kept');
  });

  it('reports the storage error after the last attempt', async () => {
    const idb = fakeIndexedDB();
    vi.stubGlobal('indexedDB', idb.factory);
    const { updateReportDraftAfterSuspend } = await import('./reportDrafts');
    idb.storage.suspended = true;
    const foreground = vi.fn(async () => {});
    await expect(updateReportDraftAfterSuspend('t:box', (draft) => ({ ...draft, text: 'lost' }), { attempts: 3, foreground, log: () => {} }))
      .rejects.toThrow('without an in-progress transaction');
    expect(foreground).toHaveBeenCalledTimes(2);
    expect(idb.stored.has('t:box')).toBe(false);
  });

  it('keeps the draft in memory when the page is embedded and iOS refuses to store files, so finishing still works', async () => {
    const idb = fakeIndexedDB();
    idb.storage.blobsRejected = true;
    vi.stubGlobal('indexedDB', idb.factory);
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const { readReportDraft, updateReportDraft } = await import('./reportDrafts');
    const audio = new Blob(['a'], { type: 'audio/mp4' });
    await updateReportDraft('t:draft', (draft) => ({ ...draft, recordings: [{ id: 'rec1', audio, durationMs: 53_000, events: [], transcript: [], timingVersion: 2 }] }));
    await updateReportDraft('t:draft', (draft) => ({ ...draft, text: 'more' }));
    const draft = await readReportDraft('t:draft');
    expect(draft.recordings.map((recording) => recording.id)).toEqual(['rec1']);
    expect(draft.text).toBe('more');
    expect(idb.stored.has('t:draft')).toBe(false);
    expect(warn).toHaveBeenCalledTimes(1);
  });

  it('deletes drafts that can no longer be sent, but keeps the ones opened in this session', async () => {
    const idb = fakeIndexedDB();
    const recording = { id: 'rec1', video: new Blob(['v'], { type: 'video/mp4' }), durationMs: 1000, events: [], transcript: [] };
    idb.stored.set('t:gonebox00001', { id: 'd1', text: '', notes: [], recordings: [recording] });
    idb.stored.set('t:gonebox00002', { id: 'd2', text: '', notes: [], recordings: [recording] });
    idb.stored.set('t:livebox00001', { id: 'd3', text: '', notes: [], recordings: [recording] });
    idb.stored.set('t:modify', { id: 'd4', text: 'keep', notes: [], recordings: [] });
    vi.stubGlobal('indexedDB', idb.factory);
    const local = new Map<string, string>([['psbx-report-sent:t:gonebox00001', 'd1']]);
    vi.stubGlobal('localStorage', { getItem: (key: string) => local.get(key) ?? null, setItem: (key: string, value: string) => { local.set(key, value); }, removeItem: (key: string) => { local.delete(key); } });
    const { loadReportDraft, pruneReportDrafts } = await import('./reportDrafts');
    await loadReportDraft('t:gonebox00002');
    const removed = await pruneReportDrafts((key) => /^t:gonebox/.test(key));
    expect(removed).toBe(1);
    expect([...idb.stored.keys()].sort()).toEqual(['t:gonebox00002', 't:livebox00001', 't:modify']);
    expect(local.has('psbx-report-sent:t:gonebox00001')).toBe(false);
  });

  it('still reports other storage errors so the save can be retried', async () => {
    const idb = fakeIndexedDB();
    idb.storage.suspended = true;
    vi.stubGlobal('indexedDB', idb.factory);
    const { updateReportDraft } = await import('./reportDrafts');
    await expect(updateReportDraft('t:other', (draft) => ({ ...draft, text: 'x' }))).rejects.toThrow('Attempt to delete range');
  });
});
