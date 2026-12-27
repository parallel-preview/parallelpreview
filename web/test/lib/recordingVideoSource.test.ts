// @vitest-environment jsdom
// Recording preview in the app: what goes into the native temp file must be plain base64, even when the recording MIME type has codecs (which contain commas);
// preview files left from the previous round are cleared before the first write.
import { afterEach, describe, expect, it, vi } from 'vitest';

const h = vi.hoisted(() => ({ calls: [] as string[], written: [] as { path: string; data: string }[] }));
vi.mock('../../src/host/native', () => ({
  Capacitor: { isNativePlatform: () => true, convertFileSrc: (uri: string) => `capacitor://localhost/_capacitor_file_${uri}` },
  loadNative: async () => ({
    Directory: { Cache: 'CACHE' },
    Filesystem: {
      rmdir: vi.fn(async ({ path }: { path: string }) => { h.calls.push(`rmdir ${path}`); }),
      writeFile: vi.fn(async ({ path, data }: { path: string; data: string }) => { h.calls.push(`write ${path}`); h.written.push({ path, data }); return { uri: `/cache/${path}` }; }),
      deleteFile: vi.fn(async () => {}),
    },
  }),
}));

afterEach(() => { h.written.length = 0; h.calls.length = 0; vi.resetModules(); });

describe('recording preview source in the app', () => {
  it('writes only the base64 payload when the recording type carries codecs with a comma', async () => {
    const { recordingVideoSource } = await import('../../src/lib/recordingVideoSource');
    const bytes = new Uint8Array([0, 0, 0, 24, 102, 116, 121, 112, 255, 1, 2, 3]);
    const blob = new Blob([bytes], { type: 'video/mp4; codecs=avc1.42000a,mp4a.40.2' });
    const source = await recordingVideoSource(blob);
    expect(h.written).toHaveLength(1);
    expect(h.written[0].path).toMatch(/^review-preview\/.+\.mp4$/);
    expect(h.written[0].data).toBe(Buffer.from(bytes).toString('base64'));
    expect(source.url).toContain(h.written[0].path);
  });

  it('clears the previews left by an earlier run once, before the first preview is written', async () => {
    const { clearRecordingPreviews, recordingVideoSource } = await import('../../src/lib/recordingVideoSource');
    const blob = new Blob([new Uint8Array([1, 2, 3])], { type: 'video/mp4' });
    void clearRecordingPreviews();
    await recordingVideoSource(blob);
    await recordingVideoSource(blob);
    expect(h.calls.map((call) => call.split('/')[0])).toEqual(['rmdir review-preview', 'write review-preview', 'write review-preview']);
  });
});
