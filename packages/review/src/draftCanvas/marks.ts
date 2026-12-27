// The draft canvas's geometry: how draft images split into pages, where a mark is kept, how the canvas zooms,
// and how a mark is drawn into the image that is sent.
// One draft image (drawn by sandbox_draft) holds several phones; the server gives each phone's rectangle in image pixels.
// A mark is kept as fractions of its image (top left 0,0, bottom right 1,1), so both views and any screen size share it.

export interface DraftRect { x: number; y: number; w: number; h: number }
export interface DraftBoard { url: string; width: number; height: number; phones?: DraftRect[] }
export type DraftMarkKind = 'circle' | 'arrow' | 'dot';
export type DraftPoint = [number, number];
/** version: the id of the version it is on; board: which image, from 0 */
export interface DraftMark { version: string; board: number; kind: DraftMarkKind; points: DraftPoint[] }
/** One page: which part of which image, in image pixels */
export interface DraftPage { board: number; rect: DraftRect }
/** One piece on the canvas: which image, what part of it, and where it sits (canvas units are image pixels) */
export interface DraftTile { board: number; rect: DraftRect; x: number; y: number }
/** How the canvas is looked at: its (0,0) is at x, y on the stage; scale is stage px per canvas unit */
export interface DraftView { x: number; y: number; scale: number }
export interface DraftSize { width: number; height: number }

const BOARD_GAP = 72;
const MAX_POINTS = 160;
export const MIN_SCALE = 0.1;
export const MAX_SCALE = 3;

const clamp = (value: number, low: number, high: number) => Math.max(low, Math.min(high, value));

/** One page per phone, in image order; an image without phone rectangles is one page */
export function draftPages(boards: DraftBoard[]): DraftPage[] {
  return boards.flatMap((board, index) => {
    const rects = (board.phones || []).flatMap((phone) => {
      const x = Math.max(0, phone.x), y = Math.max(0, phone.y);
      const w = Math.min(phone.x + phone.w, board.width) - x, h = Math.min(phone.y + phone.h, board.height) - y;
      return w > 0 && h > 0 ? [{ x, y, w, h }] : [];
    });
    return (rects.length ? rects : [{ x: 0, y: 0, w: board.width, h: board.height }]).map((rect) => ({ board: index, rect }));
  });
}

/** All screens: every image side by side, tops aligned */
export function boardTiles(boards: DraftBoard[]): DraftTile[] {
  let x = 0;
  return boards.map((board, index) => {
    const tile = { board: index, rect: { x: 0, y: 0, w: board.width, h: board.height }, x, y: 0 };
    x += board.width + BOARD_GAP;
    return tile;
  });
}

export function pageTiles(page: DraftPage | undefined): DraftTile[] {
  return page ? [{ ...page, x: 0, y: 0 }] : [];
}

export function tilesSize(tiles: DraftTile[]): DraftSize {
  return { width: Math.max(0, ...tiles.map((tile) => tile.x + tile.rect.w)), height: Math.max(0, ...tiles.map((tile) => tile.y + tile.rect.h)) };
}

export function markBounds(mark: DraftMark): DraftRect {
  const xs = mark.points.map((point) => point[0]), ys = mark.points.map((point) => point[1]);
  const x = Math.min(...xs), y = Math.min(...ys);
  return { x, y, w: Math.max(...xs) - x, h: Math.max(...ys) - y };
}

/** The page a mark is on: the phone its center falls in, else the nearest one (a heading, the gap between two). -1 without that image */
export function pageOfMark(pages: DraftPage[], boards: DraftBoard[], mark: DraftMark): number {
  const board = boards[mark.board];
  if (!board) return -1;
  const bounds = markBounds(mark);
  const x = (bounds.x + bounds.w / 2) * board.width, y = (bounds.y + bounds.h / 2) * board.height;
  const away = ({ rect }: DraftPage) => Math.hypot(Math.max(rect.x - x, 0, x - rect.x - rect.w), Math.max(rect.y - y, 0, y - rect.y - rect.h));
  let best = -1;
  pages.forEach((page, index) => {
    if (page.board === mark.board && (best < 0 || away(page) < away(pages[best]))) best = index;
  });
  return best;
}

/**
 * The view on opening and on a new page. A page fits and is centered; all screens stay readable: fit the width, but not below 40%, starting at the top left.
 * fill (one by one on a phone): a portrait screen fills the width and a landscape one the height, from the top left, so circling is precise without zooming; on a tablet one phone is at most 520 wide.
 */
export function fitView(mode: 'all' | 'page', size: DraftSize, stage: DraftSize, fill = false): DraftView {
  if (!(size.width > 0) || !(size.height > 0) || !(stage.width > 0) || !(stage.height > 0)) return { x: 0, y: 0, scale: 1 };
  const pad = mode === 'page' ? fill ? 8 : 12 : 24;
  const wide = (stage.width - pad * 2) / size.width, tall = (stage.height - pad * 2) / size.height;
  const scale = mode === 'all' ? clamp(wide, 0.4, 0.8)
    : fill ? clamp(Math.max(Math.min(wide, 520 / size.width), tall), MIN_SCALE, MAX_SCALE)
    : clamp(Math.min(wide, tall), MIN_SCALE, 1);
  const w = size.width * scale, h = size.height * scale;
  return { scale, x: w + pad * 2 <= stage.width ? (stage.width - w) / 2 : pad, y: h + pad * 2 <= stage.height ? (stage.height - h) / 2 : pad };
}

/** Never dragged out of sight: at least 60px of the canvas stays on the stage */
export function keepInStage(view: DraftView, size: DraftSize, stage: DraftSize): DraftView {
  const w = size.width * view.scale, h = size.height * view.scale, keep = 60;
  return { scale: view.scale, x: clamp(view.x, Math.min(keep - w, 0), Math.max(stage.width - keep, 0)), y: clamp(view.y, Math.min(keep - h, 0), Math.max(stage.height - keep, 0)) };
}

/** Zooms to scale, keeping what is under `at` where it is */
export function zoomAt(view: DraftView, scale: number, at: { x: number; y: number }): DraftView {
  const next = clamp(scale, MIN_SCALE, MAX_SCALE), ratio = next / view.scale;
  return { scale: next, x: at.x - (at.x - view.x) * ratio, y: at.y - (at.y - view.y) * ratio };
}

/** Which piece a point on the stage is on, and where in that image; with clampTo it is always that piece, pulled back to its edge */
export function pointOnTile(tiles: DraftTile[], boards: DraftBoard[], view: DraftView, at: { x: number; y: number }, clampTo?: DraftTile): { tile: DraftTile; point: DraftPoint } | null {
  const x = (at.x - view.x) / view.scale, y = (at.y - view.y) / view.scale;
  const tile = clampTo || tiles.find((item) => x >= item.x && x <= item.x + item.rect.w && y >= item.y && y <= item.y + item.rect.h);
  const board = tile && boards[tile.board];
  if (!tile || !board) return null;
  const px = clamp(x - tile.x, 0, tile.rect.w) + tile.rect.x, py = clamp(y - tile.y, 0, tile.rect.h) + tile.rect.y;
  return { tile, point: [round(px / board.width), round(py / board.height)] };
}
const round = (value: number) => Math.round(value * 10_000) / 10_000;

/** A mark read back from the server; undefined when malformed (the note still has its image and text) */
export function readMark(value: unknown): DraftMark | undefined {
  const mark = value as Partial<DraftMark> | null | undefined;
  if (!mark || typeof mark.version !== 'string' || !Number.isInteger(mark.board) || !['circle', 'arrow', 'dot'].includes(mark.kind as string)) return undefined;
  if (!Array.isArray(mark.points) || !mark.points.length || !mark.points.every((point) => Array.isArray(point) && point.length === 2 && point.every(Number.isFinite))) return undefined;
  return mark as DraftMark;
}

/** The area a mark takes on the stage; null when it is on none of these pieces */
export function markOnStage(mark: DraftMark, tiles: DraftTile[], boards: DraftBoard[], view: DraftView): DraftRect | null {
  const board = boards[mark.board];
  if (!board) return null;
  const bounds = markBounds(mark);
  const x = bounds.x * board.width, y = bounds.y * board.height, w = bounds.w * board.width, h = bounds.h * board.height;
  const tile = tiles.find((item) => item.board === mark.board && x + w >= item.rect.x && x <= item.rect.x + item.rect.w && y + h >= item.rect.y && y <= item.rect.y + item.rect.h);
  if (!tile) return null;
  return { x: view.x + (x - tile.rect.x + tile.x) * view.scale, y: view.y + (y - tile.rect.y + tile.y) * view.scale, w: w * view.scale, h: h * view.scale };
}

/** Enough points for one stroke: too many are sampled evenly, ends kept; an arrow keeps only its ends */
export function markPoints(kind: DraftMarkKind, points: DraftPoint[]): DraftPoint[] {
  if (kind === 'dot') return points.slice(0, 1);
  if (kind === 'arrow') return [points[0], points[points.length - 1]];
  if (points.length <= MAX_POINTS) return points;
  return Array.from({ length: MAX_POINTS }, (_, index) => points[Math.round((index * (points.length - 1)) / (MAX_POINTS - 1))]);
}

/** A mark's line as an SVG path in image pixels; unit is image pixels per stage px, so an arrowhead keeps its size when zooming */
export function markPath(mark: DraftMark, board: DraftSize, unit: number): string {
  const points = mark.points.map(([x, y]) => [x * board.width, y * board.height]);
  if (mark.kind === 'dot') return '';
  if (mark.kind === 'arrow') {
    const [from, to] = [points[0], points[points.length - 1]];
    const angle = Math.atan2(to[1] - from[1], to[0] - from[0]), head = 14 * unit;
    const wing = (turn: number) => `${to[0] - head * Math.cos(angle + turn)} ${to[1] - head * Math.sin(angle + turn)}`;
    return `M${from[0]} ${from[1]}L${to[0]} ${to[1]}M${wing(0.5)}L${to[0]} ${to[1]}L${wing(-0.5)}`;
  }
  return points.map(([x, y], index) => `${index ? 'L' : 'M'}${x} ${y}`).join('');
}

/** What to crop for sending: the phone the mark is on, widened to hold all of the mark */
export function markCrop(mark: DraftMark, boards: DraftBoard[], pages: DraftPage[]): DraftRect | null {
  const board = boards[mark.board], page = pages[pageOfMark(pages, boards, mark)];
  if (!board || !page) return null;
  const bounds = markBounds(mark), pad = 30;
  const left = clamp(Math.min(page.rect.x, bounds.x * board.width - pad), 0, board.width), top = clamp(Math.min(page.rect.y, bounds.y * board.height - pad), 0, board.height);
  const right = clamp(Math.max(page.rect.x + page.rect.w, (bounds.x + bounds.w) * board.width + pad), 0, board.width);
  const bottom = clamp(Math.max(page.rect.y + page.rect.h, (bounds.y + bounds.h) * board.height + pad), 0, board.height);
  return { x: left, y: top, w: right - left, h: bottom - top };
}

/** Center of the number badge, in image pixels: a circle's top left, an arrow's start, the dot itself */
export function badgeAt(mark: DraftMark, board: DraftSize): { x: number; y: number } {
  if (mark.kind === 'arrow' || mark.kind === 'dot') return { x: mark.points[0][0] * board.width, y: mark.points[0][1] * board.height };
  const bounds = markBounds(mark);
  return { x: bounds.x * board.width, y: bounds.y * board.height };
}

/** The original draft image. The one on screen may be cached from a response without CORS headers, which would make a canvas unreadable, so it is fetched again */
export async function fetchDraftImage(url: string): Promise<Blob> {
  const response = await fetch(url, { mode: 'cors', cache: 'reload' });
  if (!response.ok) throw new Error(`Image request failed: ${response.status}`);
  const image = await response.blob();
  if (!image.size) throw new Error('Empty image');
  return image;
}

const IMAGE_EDGE = 1600;

/** Draws a mark into the draft: crops the phone, adds the line and its number, returns a JPEG. source is the original image */
export async function drawMark(source: Blob, mark: DraftMark, number: number, boards: DraftBoard[], pages: DraftPage[], color: string): Promise<Blob> {
  const crop = markCrop(mark, boards, pages);
  const board = boards[mark.board];
  if (!crop || !board) throw new Error('Draft mark has no page');
  const image = await createImageBitmap(source);
  // The file's pixels are not always the size the server gave
  const pixel = image.width / board.width;
  const scale = Math.min(1, IMAGE_EDGE / Math.max(crop.w, crop.h));
  const canvas = document.createElement('canvas');
  canvas.width = Math.round(crop.w * scale); canvas.height = Math.round(crop.h * scale);
  const ctx = canvas.getContext('2d');
  if (!ctx) throw new Error('Canvas unavailable');
  ctx.drawImage(image, crop.x * pixel, crop.y * pixel, crop.w * pixel, crop.h * pixel, 0, 0, canvas.width, canvas.height);
  image.close();
  ctx.setTransform(scale, 0, 0, scale, -crop.x * scale, -crop.y * scale);
  ctx.lineCap = 'round'; ctx.lineJoin = 'round';
  const line = new Path2D(markPath(mark, board, 2));
  ctx.strokeStyle = 'white'; ctx.lineWidth = 11; ctx.stroke(line);
  ctx.strokeStyle = color; ctx.lineWidth = 6; ctx.stroke(line);
  const radius = 22, center = badgeAt(mark, board);
  const x = clamp(center.x, crop.x + radius + 4, crop.x + crop.w - radius - 4), y = clamp(center.y, crop.y + radius + 4, crop.y + crop.h - radius - 4);
  ctx.beginPath(); ctx.arc(x, y, radius, 0, Math.PI * 2);
  ctx.fillStyle = color; ctx.fill(); ctx.strokeStyle = 'white'; ctx.lineWidth = 4; ctx.stroke();
  ctx.fillStyle = 'white'; ctx.font = '700 26px sans-serif'; ctx.textAlign = 'center'; ctx.textBaseline = 'middle';
  ctx.fillText(String(number), x, y + 1);
  return new Promise((resolve, reject) => canvas.toBlob((blob) => blob ? resolve(blob) : reject(new Error('Image encoding failed')), 'image/jpeg', 0.9));
}
