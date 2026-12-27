// The "drag up with two fingers to see more" hint shows only until seen once, remembered per device. If storage can't be
// read (private mode) it counts as not seen; if it can't be written, the hint shows again next time. Tests pass a fake storage.
type FlagStorage = Pick<Storage, 'getItem' | 'setItem'> | null;
function deviceStorage(): FlagStorage {
  try { return typeof localStorage === 'undefined' ? null : localStorage; } catch { return null; }
}

// reportView: how the base image of the circling editor (ReportEditor) is laid out.
//   Images taller than the drawing area (portrait phone screenshots, one screen of a draft, long schema tables) open
//   at full width, aligned to the top; drag up with two fingers to see more (scroll wheel / trackpad on a computer).
//   Wide images (landscape screenshots, a whole draft) fit entirely. Marks are always stored as fractions of the image
//   (0-1) and multiplied by the original size when saving, so lines and text drawn after zooming or panning still
//   line up with the original image.

export interface Size { width: number; height: number }
export interface ReportView { scale: number; x: number; y: number }
export type ReportFit = 'width' | 'contain';

// Maximum width when filling width: on a computer it doesn't span the whole window, about as wide as a large phone
export const REPORT_FILL_MAX = 560;
export const REPORT_MAX_SCALE = 5;

export function fillSize(image: Size, stage: Size): Size {
  const width = Math.min(stage.width, REPORT_FILL_MAX);
  return { width, height: image.width > 0 ? width * image.height / image.width : 0 };
}

// reportFit: fill the width only if the image, at full width, is taller than the drawing area; otherwise fit it whole.
// While sizes are unknown, fit it whole.
export function reportFit(image: Size, stage: Size): ReportFit {
  if (!(image.width > 0 && image.height > 0 && stage.width > 0 && stage.height > 0)) return 'contain';
  return fillSize(image, stage).height > stage.height + 0.5 ? 'width' : 'contain';
}

// clampPan: when filling width, the image sits at the top and is centred horizontally in the drawing area (content is
// the unscaled size; scaling is around the image centre). After panning or zooming the image never leaves the area:
// no blank space shows above the top edge or below the bottom edge; if narrower than the area it is centred.
export function clampPan(view: ReportView, content: Size, stage: Size): ReportView {
  const scale = Math.max(1, Math.min(REPORT_MAX_SCALE, view.scale));
  const w = content.width * scale, h = content.height * scale;
  const left0 = (stage.width - content.width) / 2;
  let x = 0;
  if (w > stage.width) {
    const max = w / 2 - content.width / 2 - left0, min = stage.width - left0 - content.width / 2 - w / 2;
    x = Math.max(min, Math.min(max, view.x));
  }
  let y: number;
  if (h > stage.height) {
    const max = h / 2 - content.height / 2, min = stage.height - content.height / 2 - h / 2;
    y = Math.max(min, Math.min(max, view.y));
  } else y = h / 2 - content.height / 2;
  return { scale, x, y };
}

// screenRect: where the image actually is on screen. layout is the unscaled position; the transform is
// translate(x,y) scale(s), scaling around the image centre.
export function screenRect(layout: { left: number; top: number; width: number; height: number }, view: ReportView) {
  const width = layout.width * view.scale, height = layout.height * view.scale;
  return { left: layout.left + view.x + (layout.width - width) / 2, top: layout.top + view.y + (layout.height - height) / 2, width, height };
}

// pointOnImage: convert a pointer position on screen to a fraction of the image (0-1, clamped to the edges).
// rect is the image's actual on-screen position (getBoundingClientRect).
export function pointOnImage(client: { x: number; y: number }, rect: { left: number; top: number; width: number; height: number }) {
  return {
    x: Math.max(0, Math.min(1, (client.x - rect.left) / rect.width)),
    y: Math.max(0, Math.min(1, (client.y - rect.top) / rect.height)),
  };
}

// The "drag up with two fingers to see more" hint shown when filling width: hidden after the first drag, remembered per device
export const PAN_HINT_KEY = 'psbx.reportPanHintSeen.v1';
export function readPanHintSeen(storage: FlagStorage = deviceStorage()): boolean { try { return storage?.getItem(PAN_HINT_KEY) === '1'; } catch { return false; } }
export function markPanHintSeen(storage: FlagStorage = deviceStorage()): void { try { storage?.setItem(PAN_HINT_KEY, '1'); } catch { /* show it again next time */ } }
