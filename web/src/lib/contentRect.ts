// contentRect: the box's screen is a fixed 1280x800, but a mobile web page or an Android device often fills only
// a strip of it, with empty background beside it: X's black around a narrow window or scrcpy, or the browser's
// white when a large window emulates a phone. From each side we look inward for a margin that is almost entirely
// one color: if the widest such margin exceeds 12% of the frame, it and every margin of the same color are cropped,
// and what remains is the content. Stray things such as the cursor or a translation popup cover only a small part of
// a margin and do not count as content.
// One cell of the sample image is four frame pixels, so the edge is only accurate to a cell, and converting back to
// the frame adds one more cell on each side: on a phone that shows as 6 to 40px of black border. After the rough
// range is found, refineFrameRect searches again near each cropped edge at full resolution for the real edge.

export interface Rect {
  x: number;
  y: number;
  width: number;
  height: number;
}

export const SAMPLE_WIDTH = 320;
export const SAMPLE_HEIGHT = 200;

const COLOR_TOLERANCE = 6;
const CONTENT_LINE = 0.15;
const MARGIN_UNIFORM = 0.97;
const DOMINANT_MARGIN = 0.12;
const MIN_CONTENT = 0.15;
const SAME_RECT_SLACK = 2;
// The outermost 1-2px of the screen is often a window border, which fills the two outermost lines after
// downscaling, so edge colors are read from the third line in.
const EDGE_INSET = 2;

export type Side = 'left' | 'right' | 'top' | 'bottom';
export type Rgb = [number, number, number];

// Detection: the content range on the sample image, the margin's background color, and which sides were actually
// cropped (refineFrameRect only re-searches those sides).
export interface Detection {
  rect: Rect;
  background: Rgb;
  sides: Side[];
}

// How many sample cells to look at on each side of an edge at full resolution: one cell of sampling error plus the
// extra cell toFrameRect adds; three cells cover it.
const REFINE_REACH = 3;

const SIDES: Side[] = ['left', 'right', 'top', 'bottom'];

function pixel(data: Uint8ClampedArray | Uint8Array, width: number, x: number, y: number): Rgb {
  const i = (y * width + x) * 4;
  return [data[i], data[i + 1], data[i + 2]];
}

function near(a: Rgb, b: Rgb): boolean {
  return Math.abs(a[0] - b[0]) <= COLOR_TOLERANCE && Math.abs(a[1] - b[1]) <= COLOR_TOLERANCE && Math.abs(a[2] - b[2]) <= COLOR_TOLERANCE;
}

// line: every point on the line `depth` lines in from `side`.
function line(side: Side, depth: number, width: number, height: number): Array<[number, number]> {
  const points: Array<[number, number]> = [];
  if (side === 'left' || side === 'right') {
    const x = side === 'left' ? depth : width - 1 - depth;
    for (let y = 0; y < height; y += 1) points.push([x, y]);
  } else {
    const y = side === 'top' ? depth : height - 1 - depth;
    for (let x = 0; x < width; x += 1) points.push([x, y]);
  }
  return points;
}

// edgeColor: the most common color on the edge line (bucketed by the top 5 bits of each channel; returns the
// bucket's average color).
function edgeColor(data: Uint8ClampedArray | Uint8Array, width: number, height: number, side: Side): Rgb {
  const buckets = new Map<number, { n: number; r: number; g: number; b: number }>();
  for (const [x, y] of line(side, EDGE_INSET, width, height)) {
    const [r, g, b] = pixel(data, width, x, y);
    const key = ((r >> 3) << 10) | ((g >> 3) << 5) | (b >> 3);
    const bucket = buckets.get(key) ?? { n: 0, r: 0, g: 0, b: 0 };
    bucket.n += 1;
    bucket.r += r;
    bucket.g += g;
    bucket.b += b;
    buckets.set(key, bucket);
  }
  let best = { n: 0, r: 0, g: 0, b: 0 };
  for (const bucket of buckets.values()) if (bucket.n > best.n) best = bucket;
  return [Math.round(best.r / best.n), Math.round(best.g / best.n), Math.round(best.b / best.n)];
}

// marginDepth: how many consecutive lines inward from `side` count as margin. Stops at a line where 15% or more is
// not the background, or when the background share of the whole margin drops below 97%. The two border lines count
// as margin, but hitting content right away means there is no margin.
function marginDepth(data: Uint8ClampedArray | Uint8Array, width: number, height: number, side: Side, color: Rgb): number {
  const limit = side === 'left' || side === 'right' ? width : height;
  let total = 0;
  let off = 0;
  for (let depth = EDGE_INSET; depth < limit; depth += 1) {
    const points = line(side, depth, width, height);
    let lineOff = 0;
    for (const [x, y] of points) if (!near(pixel(data, width, x, y), color)) lineOff += 1;
    const stop = lineOff / points.length >= CONTENT_LINE
      || (total + points.length - off - lineOff) / (total + points.length) < MARGIN_UNIFORM;
    if (stop) return depth === EDGE_INSET ? 0 : depth;
    total += points.length;
    off += lineOff;
  }
  return limit;
}

// detectContentRect: the content range (sample image coordinates); null when there is no clear margin, meaning the
// whole frame is content.
export function detectContentRect(data: Uint8ClampedArray | Uint8Array, width: number, height: number): Rect | null {
  return detectContent(data, width, height)?.rect ?? null;
}

// detectContent: like detectContentRect, but also returns the margin's background color and the cropped sides.
export function detectContent(data: Uint8ClampedArray | Uint8Array, width: number, height: number): Detection | null {
  const colors = new Map<Side, Rgb>();
  const depths = new Map<Side, number>();
  for (const side of SIDES) {
    const color = edgeColor(data, width, height, side);
    colors.set(side, color);
    depths.set(side, marginDepth(data, width, height, side, color));
  }
  const share = (side: Side) => (depths.get(side) ?? 0) / (side === 'left' || side === 'right' ? width : height);
  const dominant = SIDES.reduce((a, b) => (share(b) > share(a) ? b : a));
  if (share(dominant) < DOMINANT_MARGIN) return null;
  const background = colors.get(dominant)!;
  const trim = (side: Side) => (near(colors.get(side)!, background) ? depths.get(side)! : 0);
  const left = trim('left');
  const right = trim('right');
  const top = trim('top');
  const bottom = trim('bottom');
  const rect = { x: left, y: top, width: width - left - right, height: height - top - bottom };
  if (rect.width < width * MIN_CONTENT || rect.height < height * MIN_CONTENT) return null;
  const trimmed = { left, right, top, bottom };
  return { rect, background, sides: SIDES.filter((side) => trimmed[side] > 0) };
}

// ReadArea: reads a region of the frame at full resolution (frame coordinates) and returns RGBA.
export type ReadArea = (x: number, y: number, width: number, height: number) => Uint8ClampedArray | Uint8Array;

// refineFrameRect: the range converted back by toFrameRect is only accurate to one sample cell (plus the extra
// cell). In a band of REFINE_REACH cells on each side of every cropped edge, search from outside in at full
// resolution for the first line where 15% or more is not the background; that is the real content edge.
// If the whole band is background (the content is probably moving), keep the original edge. Left and right are
// searched first; top and bottom use the refined left and right.
export function refineFrameRect(rect: Rect, detection: Detection, read: ReadArea, frameWidth: number, frameHeight: number): Rect {
  let left = rect.x;
  let top = rect.y;
  let right = rect.x + rect.width;
  let bottom = rect.y + rect.height;
  for (const side of SIDES) {
    if (!detection.sides.includes(side)) continue;
    const horizontal = side === 'left' || side === 'right';
    const reach = Math.ceil(REFINE_REACH * (horizontal ? frameWidth / SAMPLE_WIDTH : frameHeight / SAMPLE_HEIGHT));
    const at = side === 'left' ? left : side === 'right' ? right : side === 'top' ? top : bottom;
    const lo = Math.max(0, at - reach);
    const hi = Math.min(horizontal ? frameWidth : frameHeight, at + reach);
    const area = horizontal
      ? { x: lo, y: top, width: hi - lo, height: bottom - top }
      : { x: left, y: lo, width: right - left, height: hi - lo };
    if (area.width <= 0 || area.height <= 0) continue;
    const edge = findEdge(read(area.x, area.y, area.width, area.height), area.width, area.height, side, detection.background);
    if (edge === null) continue;
    if (side === 'left') left = lo + edge;
    else if (side === 'right') right = hi - edge;
    else if (side === 'top') top = lo + edge;
    else bottom = hi - edge;
  }
  if (right - left < 1 || bottom - top < 1) return rect;
  return { x: left, y: top, width: right - left, height: bottom - top };
}

// findEdge: within the band, inward from `side`, how many lines from the outside the first line with 15% or more
// non-background is; null if it is all background.
function findEdge(data: Uint8ClampedArray | Uint8Array, width: number, height: number, side: Side, background: Rgb): number | null {
  const limit = side === 'left' || side === 'right' ? width : height;
  for (let depth = 0; depth < limit; depth += 1) {
    const points = line(side, depth, width, height);
    let off = 0;
    for (const [x, y] of points) if (!near(pixel(data, width, x, y), background)) off += 1;
    if (off / points.length >= CONTENT_LINE) return depth;
  }
  return null;
}

// toFrameRect: converts sample image coordinates back to frame coordinates, adding one cell on each side so
// anti-aliased edges are not cut off.
export function toFrameRect(rect: Rect, frameWidth: number, frameHeight: number): Rect {
  const sx = frameWidth / SAMPLE_WIDTH;
  const sy = frameHeight / SAMPLE_HEIGHT;
  const x = Math.max(0, Math.floor((rect.x - 1) * sx));
  const y = Math.max(0, Math.floor((rect.y - 1) * sy));
  const right = Math.min(frameWidth, Math.ceil((rect.x + rect.width + 1) * sx));
  const bottom = Math.min(frameHeight, Math.ceil((rect.y + rect.height + 1) * sy));
  return { x, y, width: right - x, height: bottom - y };
}

function sameRect(a: Rect | null, b: Rect | null): boolean {
  if (!a || !b) return a === b;
  return Math.abs(a.x - b.x) <= SAME_RECT_SLACK
    && Math.abs(a.y - b.y) <= SAME_RECT_SLACK
    && Math.abs(a.x + a.width - b.x - b.width) <= SAME_RECT_SLACK
    && Math.abs(a.y + a.height - b.y - b.height) <= SAME_RECT_SLACK;
}

// RectStabilizer: the first result is used directly; after that a new range is adopted only when two consecutive
// frames agree on it, so the view does not jitter with the cursor or scrolling.
export class RectStabilizer {
  private current: Rect | null | undefined;
  private candidate: Rect | null | undefined;
  private seen = 0;

  update(next: Rect | null): Rect | null {
    if (this.current === undefined || sameRect(next, this.current)) {
      if (this.current === undefined) this.current = next;
      this.candidate = undefined;
      this.seen = 0;
      return this.current;
    }
    if (this.candidate !== undefined && sameRect(next, this.candidate)) this.seen += 1;
    else {
      this.candidate = next;
      this.seen = 1;
    }
    if (this.seen >= 2) {
      this.current = next;
      this.candidate = undefined;
      this.seen = 0;
    }
    return this.current;
  }
}
