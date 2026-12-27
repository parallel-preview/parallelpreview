import { describe, expect, it } from 'vitest';
import { joinVideos } from './videoJoin';

// Builds video files the way the phone app records them: iOS WebKit fragmented MP4 (moov durations 0), Android WebView 126+
// Chromium MP4 (moov has durations,
// mfra at the end, swapped track ids), and older Android WebView WebM (no sizes on Segment / Cluster). Whether real joined
// videos actually play is checked separately with ffmpeg and a browser inside a box.
const u32 = (value: number) => [(value >>> 24) & 255, (value >>> 16) & 255, (value >>> 8) & 255, value & 255];
const u64 = (value: number) => [...u32(Math.floor(value / 2 ** 32)), ...u32(value >>> 0)];
const ascii = (text: string) => [...text].map((char) => char.charCodeAt(0));
const zeros = (count: number) => new Array<number>(count).fill(0);
const box = (type: string, ...payload: number[][]) => { const body = payload.flat(); return [...u32(8 + body.length), ...ascii(type), ...body]; };
const full = (version: number, flags: number) => [version, ...u32(flags).slice(1)];
const read64 = (bytes: Uint8Array, at: number) => new DataView(bytes.buffer).getUint32(at) * 2 ** 32 + new DataView(bytes.buffer).getUint32(at + 4);
function includes(haystack: Uint8Array, needle: number[]) {
  outer: for (let at = 0; at + needle.length <= haystack.length; at++) {
    for (let i = 0; i < needle.length; i++) if (haystack[at + i] !== needle[i]) continue outer;
    return true;
  }
  return false;
}

// ---- MP4 ----
interface Ids { audio: number; video: number }
const trak = (id: number, timescale: number, handler: string, entry: number[], duration: number) => box('trak',
  box('tkhd', full(0, 3), u32(0), u32(0), u32(id), u32(0), u32(duration), zeros(60)),
  box('mdia',
    box('mdhd', full(0, 0), u32(0), u32(0), u32(timescale), u32(duration), zeros(4)),
    box('hdlr', full(0, 0), u32(0), ascii(handler), zeros(13)),
    box('minf', box('stbl', box('stsd', full(0, 0), u32(1), entry)))));
const moov = ({ ids, width = 720, duration = 0 }: { ids: Ids; width?: number; duration?: number }) => box('moov',
  box('mvhd', full(0, 0), u32(0), u32(0), u32(600), u32(duration), zeros(80)),
  trak(ids.audio, 48000, 'soun', box('mp4a', zeros(28)), duration),
  trak(ids.video, 600, 'vide', box('avc1', zeros(24), [width >> 8, width & 255], zeros(52)), duration),
  box('mvex', box('trex', full(0, 0), u32(ids.audio), u32(1), u32(0), u32(0), u32(0)), box('trex', full(0, 0), u32(ids.video), u32(1), u32(0), u32(0), u32(0))));
// Audio: count samples of 1024 each (tfhd default duration); video: each sample's duration is written in trun
const fragment = (sequence: number, ids: Ids, audio: { at: number; count: number }, video: { at: number; durations: number[] }, tfhdFlags = 0x020008) => [
  ...box('moof', box('mfhd', full(0, 0), u32(sequence)),
    box('traf', box('tfhd', full(0, tfhdFlags), u32(ids.audio), tfhdFlags & 0x1 ? u64(0) : [], u32(1024)), box('tfdt', full(1, 0), u64(audio.at)), box('trun', full(0, 0x201), u32(audio.count), u32(0), zeros(4 * audio.count))),
    box('traf', box('tfhd', full(0, 0x020000), u32(ids.video)), box('tfdt', full(1, 0), u64(video.at)), box('trun', full(0, 0x301), u32(video.durations.length), u32(0), video.durations.flatMap((value) => [...u32(value), ...u32(4)])))),
  ...box('mdat', ascii(`payload-${sequence}-${audio.at}`)),
];
const mp4 = (head: Parameters<typeof moov>[0], fragments: number[][], tail: number[] = []) =>
  new Blob([new Uint8Array([...box('ftyp', ascii('iso5'), u32(1), ascii('isomiso5')), ...moov(head), ...fragments.flat(), ...tail])], { type: 'video/mp4' });
const WEBKIT: Ids = { audio: 1, video: 2 };

function topLevel(bytes: Uint8Array) {
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const out: string[] = [];
  for (let at = 0; at < bytes.byteLength; at += view.getUint32(at)) out.push(String.fromCharCode(...bytes.subarray(at + 4, at + 8)));
  return out;
}
// The value at offset after the payload of every box of this type (in order of appearance)
function scan(bytes: Uint8Array, type: string, offset: number, wide = false) {
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const values: number[] = [];
  for (let at = 0; at + 8 <= bytes.byteLength; at++) {
    if (String.fromCharCode(...bytes.subarray(at + 4, at + 8)) !== type) continue;
    values.push(wide ? read64(bytes, at + 8 + offset) : view.getUint32(at + 8 + offset));
  }
  return values;
}

describe('joinVideos: MP4', () => {
  it('appends the later part after the earlier one (iOS WebKit): moof/mdat moved over, start times shifted, sequence numbers continued', async () => {
    // First part: audio 0 to 10240/48000 s, video two frames of 300 from 26/600, so length (26+600)/600 s
    const first = mp4({ ids: WEBKIT }, [fragment(1, WEBKIT, { at: 0, count: 10 }, { at: 26, durations: [300, 300] })]);
    const second = mp4({ ids: WEBKIT }, [fragment(1, WEBKIT, { at: 0, count: 4 }, { at: 26, durations: [300] }), fragment(2, WEBKIT, { at: 4096, count: 4 }, { at: 326, durations: [300] })]);
    const joined = await joinVideos([first, second]);
    expect(joined).not.toBeNull();
    const bytes = new Uint8Array(await joined!.blob.arrayBuffer());
    expect(topLevel(bytes)).toEqual(['ftyp', 'moov', 'moof', 'mdat', 'moof', 'mdat', 'moof', 'mdat']);
    expect(joined!.blob.type).toBe('video/mp4');
    const length = 626 / 600;
    expect(joined!.offsetsMs).toEqual([0, Math.round(length * 1000)]);
    expect(joined!.durationMs).toBe(Math.round((length + 626 / 600) * 1000));
    expect(scan(bytes, 'mfhd', 4)).toEqual([1, 2, 3]);
    // Both tracks shift by the same seconds, so audio and video stay in sync
    expect(scan(bytes, 'tfdt', 4, true)).toEqual([0, 26, Math.round(length * 48000), 26 + 626, 4096 + Math.round(length * 48000), 326 + 626]);
    // moov durations were 0 and stay 0 after joining; mdat is untouched
    expect(scan(bytes, 'mvhd', 16)).toEqual([0]);
    expect(new TextDecoder().decode(bytes)).toContain('payload-2-4096');
  });

  it('maps the tracks by type when the later part numbered them the other way (Android Chromium), drops mfra and stretches the moov durations', async () => {
    const swapped: Ids = { audio: 2, video: 1 };
    const first = mp4({ ids: WEBKIT, duration: 626 }, [fragment(1, WEBKIT, { at: 0, count: 10 }, { at: 26, durations: [300, 300] })], box('mfra', zeros(8)));
    const second = mp4({ ids: swapped, duration: 626 }, [fragment(1, swapped, { at: 0, count: 4 }, { at: 26, durations: [300, 300] })], box('mfra', zeros(8)));
    const joined = await joinVideos([first, second]);
    expect(joined).not.toBeNull();
    const bytes = new Uint8Array(await joined!.blob.arrayBuffer());
    expect(topLevel(bytes)).toEqual(['ftyp', 'moov', 'moof', 'mdat', 'moof', 'mdat']);
    // The second part's audio (was 2) and video (was 1) become the first part's 1 and 2
    expect(scan(bytes, 'tfhd', 4)).toEqual([1, 2, 1, 2]);
    // moov durations scale to the joined total: two equal parts, so double
    expect(scan(bytes, 'mvhd', 16)).toEqual([1252]);
    expect(scan(bytes, 'tkhd', 20)).toEqual([1252, 1252]);
    expect(scan(bytes, 'mdhd', 16)).toEqual([1252, 1252]);
  });

  it('keeps the parts apart when they cannot be joined', async () => {
    const part = (width?: number) => mp4({ ids: WEBKIT, width }, [fragment(1, WEBKIT, { at: 0, count: 2 }, { at: 0, durations: [300] })]);
    // Rotated mid-session: different frame size (stsd)
    expect(await joinVideos([part(720), part(1280)])).toBeNull();
    // tfhd carries an absolute offset (base_data_offset)
    expect(await joinVideos([part(), mp4({ ids: WEBKIT }, [fragment(1, WEBKIT, { at: 0, count: 2 }, { at: 0, durations: [300] }, 0x020009)])])).toBeNull();
    // One MP4 and one WebM, and an unrecognised file
    expect(await joinVideos([part(), new Blob([new Uint8Array([0x1a, 0x45, 0xdf, 0xa3, 0x80])])])).toBeNull();
    expect(await joinVideos([new Blob(['x']), new Blob(['y'])])).toBeNull();
    // Only one part
    expect(await joinVideos([part()])).toBeNull();
  });
});

// ---- WebM ----
const ebmlId = (id: number) => id > 0xffffff ? u32(id) : id > 0xffff ? u32(id).slice(1) : id > 0xff ? u32(id).slice(2) : [id];
const size = (n: number) => n < 127 ? [0x80 | n] : [0x40 | (n >> 8), n & 255];
const el = (id: number, ...payload: number[][]) => { const body = payload.flat(); return [...ebmlId(id), ...size(body.length), ...body]; };
const unknown = (id: number, ...payload: number[][]) => [...ebmlId(id), 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, ...payload.flat()];
const uint = (n: number) => n < 256 ? [n] : n < 65536 ? [n >> 8, n & 255] : u32(n);
type Kind = 'audio' | 'video';
const block = (number: number, rel: number, label: string) => el(0xa3, [0x80 | number, (rel >> 8) & 255, rel & 255, 0x80], ascii(label));
function webm(part: number, numbers: Record<Kind, number>, clusters: { tc: number; blocks: [Kind, number][] }[]) {
  return new Blob([new Uint8Array([
    ...el(0x1a45dfa3, el(0x4282, ascii('webm'))),
    ...unknown(0x18538067,
      el(0x1549a966, el(0x2ad7b1, uint(1_000_000))),
      el(0x1654ae6b, ...(['audio', 'video'] as Kind[]).map((kind) => el(0xae, el(0xd7, [numbers[kind]]), el(0x73c5, [part, numbers[kind]]), el(0x83, [kind === 'video' ? 1 : 2]), el(0x86, ascii(kind === 'video' ? 'V_VP8' : 'A_OPUS'))))),
      ...clusters.map((cluster) => unknown(0x1f43b675, el(0xe7, uint(cluster.tc)), ...cluster.blocks.map(([kind, rel]) => block(numbers[kind], rel, `${part}-${kind}-${cluster.tc + rel}`))))),
  ])], { type: 'video/webm;codecs=vp8,opus' });
}

describe('joinVideos: WebM (older Android WebView)', () => {
  it('appends the later part\'s clusters with shifted timecodes and its tracks numbered like the first part', async () => {
    // First part: audio blocks every 20ms, last at 1020, so it ends at 1040 (audio decides; the last video frame at 1000 adds no gap)
    const first = webm(1, { audio: 1, video: 2 }, [
      { tc: 0, blocks: [['audio', 0], ['video', 0], ['audio', 20], ['video', 500], ['audio', 40]] },
      { tc: 1000, blocks: [['audio', 0], ['video', 0], ['audio', 20]] },
    ]);
    // The second part's track numbers are swapped
    const second = webm(2, { audio: 2, video: 1 }, [{ tc: 0, blocks: [['video', 0], ['audio', 0], ['audio', 20]] }]);
    const joined = await joinVideos([first, second]);
    expect(joined).not.toBeNull();
    expect(joined!.offsetsMs).toEqual([0, 1040]);
    expect(joined!.durationMs).toBe(1080);
    expect(joined!.blob.type).toBe('video/webm;codecs=vp8,opus');
    const bytes = new Uint8Array(await joined!.blob.arrayBuffer());
    const original = new Uint8Array(await first.arrayBuffer());
    // The first part is untouched, followed by Clusters with rewritten timecodes
    expect([...bytes.subarray(0, original.length)]).toEqual([...original]);
    expect([...bytes.subarray(original.length, original.length + 22)]).toEqual([0x1f, 0x43, 0xb6, 0x75, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xe7, 0x88, ...u64(1040)]);
    // The second part's video (was 1) and audio (was 2) become the first part's 2 and 1
    expect(includes(bytes, block(2, 0, '2-video-0'))).toBe(true);
    expect(includes(bytes, block(1, 0, '2-audio-0'))).toBe(true);
    expect(includes(bytes, block(1, 20, '2-audio-20'))).toBe(true);
    expect(bytes.length).toBe(original.length + 22 + block(2, 0, '2-video-0').length + block(1, 0, '2-audio-0').length + block(1, 20, '2-audio-20').length);
  });

  it('keeps the parts apart when the tracks differ', async () => {
    const part = (numbers: Record<Kind, number>) => webm(1, numbers, [{ tc: 0, blocks: [['audio', 0], ['video', 0]] }]);
    const videoOnly = new Blob([new Uint8Array([
      ...el(0x1a45dfa3, el(0x4282, ascii('webm'))),
      ...unknown(0x18538067, el(0x1654ae6b, el(0xae, el(0xd7, [1]), el(0x83, [1]), el(0x86, ascii('V_VP8')))), unknown(0x1f43b675, el(0xe7, [0]), block(1, 0, 'v'))),
    ])]);
    expect(await joinVideos([part({ audio: 1, video: 2 }), videoOnly])).toBeNull();
  });
});
