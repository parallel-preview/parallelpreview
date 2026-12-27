// joinVideos: join several videos recorded in the same session (before and after going to the background) end to end,
// without re-encoding. The phone app produces three kinds:
// - iOS WebKit: fragmented MP4, ftyp + moov (all durations 0) + moof/mdat groups.
// - Android WebView 126+ (Chromium): fragmented MP4, moov has durations and the file ends with mfra; track ids may be swapped
//   between parts (the first track to arrive gets the first id).
// - Older Android WebView: WebM, with no sizes written for the Segment or any Cluster.
// The first part is kept whole; later parts only contribute their data blocks (moof/mdat, Cluster), shifted in time to follow on,
// with tracks mapped by type (video / audio) to the first part's ids.
// Parts are joined only if their codec settings match; an unrecognised structure or a rotation mid-session (different frame size)
// returns null, and the caller keeps the separate parts.

export interface JoinedVideo { blob: Blob; offsetsMs: number[]; durationMs: number }

export async function joinVideos(blobs: Blob[]): Promise<JoinedVideo | null> {
  if (blobs.length < 2) return null;
  const parts = await Promise.all(blobs.map(async (blob) => new Uint8Array(await blob.arrayBuffer())));
  const type = blobs[0].type || '';
  if (parts.every((bytes) => text(bytes, 4, 4) === 'ftyp')) return joinMp4(parts, type || 'video/mp4');
  if (parts.every((bytes) => bytes[0] === 0x1a && bytes[1] === 0x45 && bytes[2] === 0xdf && bytes[3] === 0xa3)) return joinWebm(parts, type || 'video/webm');
  return null;
}

const text = (bytes: Uint8Array, at: number, length: number) => String.fromCharCode(...bytes.subarray(at, at + length));
const hex = (bytes: Uint8Array, start = 0, end = bytes.byteLength) => Array.from(bytes.subarray(start, end), (byte) => byte.toString(16).padStart(2, '0')).join('');
// 64-bit fields are read and written as two 32-bit halves (no BigInt, so old iOS WebViews work too).
const read64 = (view: DataView, at: number) => view.getUint32(at) * 2 ** 32 + view.getUint32(at + 4);
const write64 = (view: DataView, at: number, value: number) => { view.setUint32(at, Math.floor(value / 2 ** 32)); view.setUint32(at + 4, value % 2 ** 32); };
// Where each part starts in the joined video (seconds): the first keeps its own start, each later part follows the previous one's end.
function timeline(parts: { start: number; end: number }[]) {
  const positions: number[] = [];
  let position = parts[0].start;
  for (const part of parts) { positions.push(position); position += part.end - part.start; }
  return { positions, offsetsMs: positions.map((value) => Math.round((value - parts[0].start) * 1000)), total: position - parts[0].start };
}

// ---- MP4 ----

interface Box { type: string; start: number; header: number; end: number }
interface Mp4Track { handler: string; timescale: number; signature: string; defaultDuration: number }
interface Mp4Part { bytes: Uint8Array; head: Box[]; fragments: Box[]; tracks: Map<number, Mp4Track>; start: number; end: number }

function boxesIn(view: DataView, start: number, end: number): Box[] | null {
  const boxes: Box[] = [];
  for (let at = start; at < end;) {
    if (at + 8 > end) return null;
    let size = view.getUint32(at), header = 8;
    const type = String.fromCharCode(view.getUint8(at + 4), view.getUint8(at + 5), view.getUint8(at + 6), view.getUint8(at + 7));
    if (size === 1) {
      if (at + 16 > end) return null;
      size = read64(view, at + 8); header = 16;
    } else if (size === 0) size = end - at;
    if (size < header || at + size > end) return null;
    boxes.push({ type, start: at, header, end: at + size });
    at += size;
  }
  return boxes;
}
const childrenOf = (view: DataView, box: Box) => boxesIn(view, box.start + box.header, box.end) || [];
const childOf = (view: DataView, box: Box | undefined, type: string) => box ? childrenOf(view, box).find((item) => item.type === type) : undefined;
const payload = (box: Box) => box.start + box.header;
// mvhd / mdhd: version 0 has timescale@12, duration@16 (32-bit); version 1 has timescale@20, duration@24 (64-bit); tkhd's duration is at 20 / 28.
const timescaleOf = (view: DataView, box: Box) => view.getUint32(payload(box) + (view.getUint8(payload(box)) === 1 ? 20 : 12));
const trackIdOf = (view: DataView, tkhd: Box) => view.getUint32(payload(tkhd) + (view.getUint8(payload(tkhd)) === 1 ? 20 : 12));

function parseMp4(bytes: Uint8Array): Mp4Part | null {
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const top = boxesIn(view, 0, bytes.byteLength);
  if (!top || top[0]?.type !== 'ftyp' || top[1]?.type !== 'moov') return null;
  // mfra is a random-access index of absolute file offsets, which are wrong after joining: drop it (playback doesn't need it)
  const fragments = top.slice(2).filter((box) => !['free', 'skip', 'mfra'].includes(box.type));
  if (!fragments.length || fragments.some((box) => box.type !== 'moof' && box.type !== 'mdat')) return null;
  const moov = top[1];
  const mvex = childOf(view, moov, 'mvex');
  if (!childOf(view, moov, 'mvhd') || !mvex) return null;
  const defaults = new Map<number, { duration: number; signature: string }>();
  for (const trex of childrenOf(view, mvex).filter((box) => box.type === 'trex')) {
    defaults.set(view.getUint32(payload(trex) + 4), { duration: view.getUint32(payload(trex) + 12), signature: hex(bytes, payload(trex) + 8, trex.end) });
  }
  const tracks = new Map<number, Mp4Track>();
  for (const trak of childrenOf(view, moov).filter((box) => box.type === 'trak')) {
    const tkhd = childOf(view, trak, 'tkhd'), mdia = childOf(view, trak, 'mdia');
    const mdhd = childOf(view, mdia, 'mdhd'), hdlr = childOf(view, mdia, 'hdlr');
    const stsd = childOf(view, childOf(view, childOf(view, mdia, 'minf'), 'stbl'), 'stsd');
    if (!tkhd || !mdhd || !hdlr || !stsd) return null;
    const id = trackIdOf(view, tkhd), handler = text(bytes, payload(hdlr) + 8, 4);
    if ([...tracks.values()].some((track) => track.handler === handler)) return null;
    const edts = childOf(view, trak, 'edts');
    tracks.set(id, { handler, timescale: timescaleOf(view, mdhd), defaultDuration: defaults.get(id)?.duration ?? 0,
      signature: `${timescaleOf(view, mdhd)}:${hex(bytes, stsd.start, stsd.end)}:${edts ? hex(bytes, edts.start, edts.end) : ''}:${defaults.get(id)?.signature ?? ''}` });
  }
  if (!tracks.size) return null;
  // Start is the earliest tfdt across tracks; end is tfdt plus the durations of that group's samples (seconds).
  let start = Infinity, end = 0;
  for (const moof of fragments.filter((box) => box.type === 'moof')) {
    for (const traf of childrenOf(view, moof).filter((box) => box.type === 'traf')) {
      const tfhd = childOf(view, traf, 'tfhd'), tfdt = childOf(view, traf, 'tfdt');
      if (!tfhd || !tfdt) return null;
      const flags = view.getUint32(payload(tfhd)) & 0xffffff;
      // base_data_offset is an absolute offset in the file, which would be wrong once moved
      if (flags & 0x1) return null;
      const track = tracks.get(view.getUint32(payload(tfhd) + 4));
      if (!track) return null;
      const defaultDuration = flags & 0x8 ? view.getUint32(payload(tfhd) + 8 + (flags & 0x2 ? 4 : 0)) : track.defaultDuration;
      const decodeTime = readTfdt(view, tfdt).value;
      let total = 0;
      for (const trun of childrenOf(view, traf).filter((box) => box.type === 'trun')) {
        const runFlags = view.getUint32(payload(trun)) & 0xffffff;
        const count = view.getUint32(payload(trun) + 4);
        let cursor = payload(trun) + 8 + (runFlags & 0x1 ? 4 : 0) + (runFlags & 0x4 ? 4 : 0);
        const stride = [0x100, 0x200, 0x400, 0x800].filter((flag) => runFlags & flag).length * 4;
        if (cursor + count * stride > trun.end) return null;
        if (!(runFlags & 0x100)) total += count * defaultDuration;
        else for (let i = 0; i < count; i++, cursor += stride) total += view.getUint32(cursor);
      }
      start = Math.min(start, decodeTime / track.timescale);
      end = Math.max(end, (decodeTime + total) / track.timescale);
    }
  }
  if (!(end > start)) return null;
  return { bytes, head: top.slice(0, 2), fragments, tracks, start, end };
}

function readTfdt(view: DataView, box: Box) {
  const version = view.getUint8(payload(box));
  return { version, value: version === 1 ? read64(view, payload(box) + 4) : view.getUint32(payload(box) + 4) };
}
// If moov has durations (Chromium), scale them to the joined total; zeros (WebKit) stay zero.
function scaleDurations(view: DataView, moov: Box, factor: number): boolean {
  const scale = (box: Box | undefined, offset0: number, offset1: number) => {
    if (!box) return true;
    const at = payload(box), wide = view.getUint8(at) === 1;
    const value = wide ? read64(view, at + offset1) : view.getUint32(at + offset0);
    const next = Math.round(value * factor);
    if (!wide && next > 0xffffffff) return false;
    if (wide) write64(view, at + offset1, next); else view.setUint32(at + offset0, next);
    return true;
  };
  let ok = scale(childOf(view, moov, 'mvhd'), 16, 24) && scale(childOf(view, childOf(view, moov, 'mvex'), 'mehd'), 4, 4);
  for (const trak of childrenOf(view, moov).filter((box) => box.type === 'trak')) {
    ok = ok && scale(childOf(view, trak, 'tkhd'), 20, 28) && scale(childOf(view, childOf(view, trak, 'mdia'), 'mdhd'), 16, 24);
  }
  return ok;
}

function joinMp4(files: Uint8Array[], type: string): JoinedVideo | null {
  const parts: Mp4Part[] = [];
  for (const bytes of files) {
    const part = parseMp4(bytes);
    if (!part) return null;
    parts.push(part);
  }
  // Map each later part's track ids to the id of the first part's track of the same type; types and codec settings must match
  const firstByHandler = new Map([...parts[0].tracks].map(([id, track]) => [track.handler, { id, track }]));
  const idMaps: Map<number, number>[] = [];
  for (const part of parts) {
    if (part.tracks.size !== firstByHandler.size) return null;
    const map = new Map<number, number>();
    for (const [id, track] of part.tracks) {
      const first = firstByHandler.get(track.handler);
      if (!first || first.track.signature !== track.signature) return null;
      map.set(id, first.id);
    }
    idMaps.push(map);
  }
  const { positions, offsetsMs, total } = timeline(parts);
  const first = parts[0];
  const moov = first.bytes.slice(first.head[1].start, first.head[1].end);
  const moovView = new DataView(moov.buffer);
  if (!scaleDurations(moovView, { ...first.head[1], start: 0, end: moov.byteLength }, total / (first.end - first.start))) return null;
  const pieces: Uint8Array[] = [first.bytes.subarray(first.head[0].start, first.head[0].end), moov];
  let sequence = 0;
  for (const [index, part] of parts.entries()) {
    const shift = positions[index] - part.start;
    for (const box of part.fragments) {
      if (box.type === 'mdat') { pieces.push(part.bytes.subarray(box.start, box.end)); continue; }
      const moof = part.bytes.slice(box.start, box.end);
      const view = new DataView(moof.buffer);
      for (const child of childrenOf(view, { ...box, start: 0, end: moof.byteLength })) {
        if (child.type === 'mfhd') view.setUint32(payload(child) + 4, ++sequence);
        if (child.type !== 'traf') continue;
        const tfhd = childOf(view, child, 'tfhd')!, tfdt = childOf(view, child, 'tfdt')!;
        const id = view.getUint32(payload(tfhd) + 4);
        view.setUint32(payload(tfhd) + 4, idMaps[index].get(id)!);
        const { version, value } = readTfdt(view, tfdt);
        const next = value + Math.round(shift * part.tracks.get(id)!.timescale);
        if (next < 0 || (version === 0 && next > 0xffffffff)) return null;
        if (version === 1) write64(view, payload(tfdt) + 4, next); else view.setUint32(payload(tfdt) + 4, next);
      }
      pieces.push(moof);
    }
  }
  return { blob: new Blob(pieces as BlobPart[], { type }), offsetsMs, durationMs: Math.round(total * 1000) };
}

// ---- WebM ----

const EBML_SEGMENT = 0x18538067, CLUSTER = 0x1f43b675, TIMECODE = 0xe7, SIMPLE_BLOCK = 0xa3, BLOCK_GROUP = 0xa0, BLOCK = 0xa1;
const INFO = 0x1549a966, TRACKS = 0x1654ae6b, TRACK_ENTRY = 0xae, TRACK_NUMBER = 0xd7, TRACK_UID = 0x73c5, TRACK_TYPE = 0x83, TIMECODE_SCALE = 0x2ad7b1, VOID = 0xec;
// A Cluster without a size ends at the next Segment-level element
const SEGMENT_LEVEL = new Set([CLUSTER, INFO, TRACKS, 0x1c53bb6b, 0x1254c367, 0x114d9b74, 0x1043a770, 0x1941a469]);
interface Element { id: number; start: number; dataStart: number; end: number }
interface WebmTrack { type: number; signature: string; first: number; last: number; previous: number }
interface WebmPart { bytes: Uint8Array; clusters: { element: Element; timecode: number; children: Element[] }[]; tracks: Map<number, WebmTrack>; scale: number; start: number; end: number }

function vint(bytes: Uint8Array, at: number, keepMarker: boolean): { value: number; length: number; unknown: boolean } | null {
  const first = bytes[at];
  if (first === undefined || !first) return null;
  let length = 1;
  while (!(first & (0x80 >> (length - 1)))) length++;
  if (at + length > bytes.byteLength) return null;
  let value = keepMarker ? first : first & ((0x80 >> (length - 1)) - 1);
  let allOnes = value === (0x80 >> (length - 1)) - 1;
  for (let i = 1; i < length; i++) { value = value * 256 + bytes[at + i]; allOnes &&= bytes[at + i] === 0xff; }
  return { value, length, unknown: !keepMarker && allOnes };
}
// Read one element; for one without a size (unknown), end is set to limit and the caller finds its real end
function element(bytes: Uint8Array, at: number, limit: number): (Element & { unknown: boolean }) | null {
  const id = vint(bytes, at, true);
  const size = id && vint(bytes, at + id.length, false);
  if (!id || !size) return null;
  const dataStart = at + id.length + size.length;
  const end = size.unknown ? limit : dataStart + size.value;
  return end > limit ? null : { id: id.value, start: at, dataStart, end, unknown: size.unknown };
}
function childrenUntil(bytes: Uint8Array, start: number, limit: number, stopAtSegmentLevel: boolean): { children: Element[]; end: number } | null {
  const children: Element[] = [];
  let at = start;
  while (at < limit) {
    const child = element(bytes, at, limit);
    if (!child) return null;
    if (stopAtSegmentLevel && SEGMENT_LEVEL.has(child.id)) break;
    if (child.unknown) return null;
    children.push(child);
    at = child.end;
  }
  return { children, end: at };
}
const uint = (bytes: Uint8Array, el: Element) => { let value = 0; for (let i = el.dataStart; i < el.end; i++) value = value * 256 + bytes[i]; return value; };
// SimpleBlock / Block: starts with the track number (vint) and relative timecode (int16)
function blockOf(bytes: Uint8Array, el: Element, children?: Element[]): Element | undefined {
  if (el.id === SIMPLE_BLOCK) return el;
  return el.id === BLOCK_GROUP ? (children ?? childrenUntil(bytes, el.dataStart, el.end, false)?.children)?.find((child) => child.id === BLOCK) : undefined;
}

function parseWebm(bytes: Uint8Array): WebmPart | null {
  const header = element(bytes, 0, bytes.byteLength);
  const segment = header && element(bytes, header.end, bytes.byteLength);
  // The Segment must have no size, so that Clusters appended after it count as inside it
  if (!header || header.unknown || !segment || segment.id !== EBML_SEGMENT || !segment.unknown) return null;
  let scale = 1_000_000;
  const tracks = new Map<number, WebmTrack>();
  const clusters: WebmPart['clusters'] = [];
  for (let at = segment.dataStart; at < bytes.byteLength;) {
    const el = element(bytes, at, bytes.byteLength);
    if (!el) return null;
    if (el.id === CLUSTER) {
      const body = childrenUntil(bytes, el.dataStart, el.end, el.unknown);
      if (!body) return null;
      const timecode = body.children.find((child) => child.id === TIMECODE);
      if (!timecode) return null;
      clusters.push({ element: { ...el, end: body.end }, timecode: uint(bytes, timecode), children: body.children });
      at = body.end;
      continue;
    }
    // After the first Cluster only Clusters are accepted; before it only Info, Tracks and Void (SeekHead / Cues hold absolute offsets, so not joined)
    if (el.unknown || clusters.length || ![INFO, TRACKS, VOID].includes(el.id)) return null;
    if (el.id === VOID) { at = el.end; continue; }
    const children = childrenUntil(bytes, el.dataStart, el.end, false)?.children;
    if (!children) return null;
    if (el.id === INFO) { const value = children.find((child) => child.id === TIMECODE_SCALE); if (value) scale = uint(bytes, value); }
    if (el.id === TRACKS) {
      for (const entry of children.filter((child) => child.id === TRACK_ENTRY)) {
        const fields = childrenUntil(bytes, entry.dataStart, entry.end, false)?.children;
        const number = fields?.find((field) => field.id === TRACK_NUMBER), type = fields?.find((field) => field.id === TRACK_TYPE);
        if (!fields || !number || !type || uint(bytes, number) > 126) return null;
        const kind = uint(bytes, type);
        if ([...tracks.values()].some((track) => track.type === kind)) return null;
        tracks.set(uint(bytes, number), { type: kind, first: Infinity, last: -Infinity, previous: -Infinity,
          signature: fields.filter((field) => field.id !== TRACK_NUMBER && field.id !== TRACK_UID).map((field) => hex(bytes, field.start, field.end)).join('') });
      }
    }
    at = el.end;
  }
  if (!clusters.length || !tracks.size) return null;
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  for (const cluster of clusters) {
    for (const child of cluster.children) {
      const block = blockOf(bytes, child);
      if (!block) continue;
      const number = vint(bytes, block.dataStart, false);
      const track = number && tracks.get(number.value);
      // Track numbers are all one byte (limited to 126 above), so joining just swaps that byte
      if (!number || number.length !== 1 || !track || block.dataStart + 3 > block.end) return null;
      const relative = view.getInt16(block.dataStart + 1);
      const time = cluster.timecode + relative;
      track.first = Math.min(track.first, time);
      if (time > track.last) { track.previous = track.last; track.last = time; }
    }
  }
  const seconds = scale / 1e9;
  const used = [...tracks.values()].filter((track) => track.last > -Infinity);
  if (!used.length) return null;
  const hasAudio = used.some((track) => track.type === 2);
  // WebM blocks carry no duration: the last block adds its gap from the previous one. With audio, audio decides (video has few
  // frames per second, so its large gap would add a stretch of blank).
  const end = Math.max(...used.map((track) => track.last + ((track.type === 2 || !hasAudio) && track.previous > -Infinity ? track.last - track.previous : 0)));
  return { bytes, clusters, tracks, scale, start: Math.min(...used.map((track) => track.first)) * seconds, end: end * seconds };
}

function joinWebm(files: Uint8Array[], type: string): JoinedVideo | null {
  const parts: WebmPart[] = [];
  for (const bytes of files) {
    const part = parseWebm(bytes);
    if (!part || (parts.length && part.scale !== parts[0].scale)) return null;
    parts.push(part);
  }
  const firstByType = new Map([...parts[0].tracks].map(([number, track]) => [track.type, { number, track }]));
  const numberMaps: Map<number, number>[] = [];
  for (const part of parts) {
    if (part.tracks.size !== firstByType.size) return null;
    const map = new Map<number, number>();
    for (const [number, track] of part.tracks) {
      const first = firstByType.get(track.type);
      if (!first || first.track.signature !== track.signature) return null;
      map.set(number, first.number);
    }
    numberMaps.push(map);
  }
  const { positions, offsetsMs, total } = timeline(parts);
  const first = parts[0];
  const pieces: Uint8Array[] = [first.bytes.subarray(0, first.clusters.at(-1)!.element.end)];
  for (const [index, part] of parts.entries()) {
    if (!index) continue;
    const shift = Math.round((positions[index] - part.start) * 1e9 / part.scale);
    for (const cluster of part.clusters) {
      // Rewritten as a Cluster without a size; the timecode is written in 8 bytes so larger values still fit
      const timecode = cluster.timecode + shift;
      if (timecode < 0) return null;
      const head = new Uint8Array(4 + 8 + 2 + 8);
      head.set([0x1f, 0x43, 0xb6, 0x75, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, TIMECODE, 0x88]);
      write64(new DataView(head.buffer), 14, timecode);
      pieces.push(head);
      for (const child of cluster.children) {
        if (child.id === TIMECODE) continue;
        const copy = part.bytes.slice(child.start, child.end);
        const block = blockOf(part.bytes, child);
        if (block) {
          const at = block.dataStart - child.start;
          copy[at] = 0x80 | numberMaps[index].get(copy[at] & 0x7f)!;
        }
        pieces.push(copy);
      }
    }
  }
  return { blob: new Blob(pieces as BlobPart[], { type }), offsetsMs, durationMs: Math.round(total * 1000) };
}
