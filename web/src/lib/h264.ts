// h264.ts: minimal parsing of an Annex-B byte stream, enough to feed WebCodecs' VideoDecoder.
// Each binary message from the box is one access unit (one frame) containing one or more NALs,
// each preceded by a start code (00 00 01 or 00 00 00 01).

export const NAL_IDR = 5;
export const NAL_SPS = 7;

// nalTypes lists the type of every NAL in this access unit.
export function nalTypes(au: Uint8Array): number[] {
  const out: number[] = [];
  for (const [start] of nalRanges(au)) out.push(au[start] & 0x1f);
  return out;
}

// isKeyAccessUnit: only units containing an IDR are key frames. The decoder must get a key frame before it can decode
// what follows.
export function isKeyAccessUnit(au: Uint8Array): boolean {
  return nalTypes(au).includes(NAL_IDR);
}

// codecStringOf: builds the codec string WebCodecs wants (avc1.PPCCLL) from the SPS.
// profile_idc, constraint flags and level_idc are the SPS's first three bytes; no SPS returns an empty string.
export function codecStringOf(au: Uint8Array): string {
  for (const [start, end] of nalRanges(au)) {
    if ((au[start] & 0x1f) !== NAL_SPS) continue;
    if (end - start < 4) return '';
    const hex = (n: number) => n.toString(16).padStart(2, '0');
    return `avc1.${hex(au[start + 1])}${hex(au[start + 2])}${hex(au[start + 3])}`;
  }
  return '';
}

// spsOf: the SPS in this access unit (without the start code), or null.
// When the box changes screen size, the same stream continues with a key frame at the new size and the SPS changes
// with it: comparing it tells us the decoder needs reconfiguring.
export function spsOf(au: Uint8Array): Uint8Array | null {
  for (const [start, end] of nalRanges(au)) {
    if ((au[start] & 0x1f) === NAL_SPS) return au.subarray(start, end);
  }
  return null;
}

// nalRanges walks the content range of each NAL (without the start code).
function* nalRanges(au: Uint8Array): Generator<[number, number]> {
  let i = 0;
  let start = -1;
  while (i < au.length) {
    const len = startCodeLength(au, i);
    if (len === 0) {
      i++;
      continue;
    }
    if (start >= 0) yield [start, i];
    i += len;
    start = i;
  }
  if (start >= 0 && start < au.length) yield [start, au.length];
}

function startCodeLength(au: Uint8Array, i: number): number {
  if (au[i] !== 0 || au[i + 1] !== 0) return 0;
  if (au[i + 2] === 1) return 3;
  if (au[i + 2] === 0 && au[i + 3] === 1) return 4;
  return 0;
}
