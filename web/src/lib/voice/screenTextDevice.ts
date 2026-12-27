import { Capacitor, registerPlugin } from '../../host/native';
import { bridge } from '../platform';
import type { Recognize, ScreenTextItem } from './screenText';

// Reading the words off the takeover screen on this device: the current frame, and the recognition each platform has.
//   - iPhone and Android: a native plugin named ScreenText (Apple Vision, ML Kit)
//   - Desktop: the shell's recognizeScreenText (Vision on Mac, Windows.Media.Ocr on Windows)
//   - A browser has none: null
// The picture stays in this device's memory.

// Longest side: Windows takes 2600 at most, and a smaller picture is read faster on a phone; words stay readable
const MAX_SIDE = 1600;
const JPEG_QUALITY = 0.85;

interface ScreenTextPlugin {
  recognize(options: { image: string }): Promise<{ items?: ScreenTextItem[] }>;
}

const nativePlugin = registerPlugin<ScreenTextPlugin>('ScreenText');

export function deviceRecognizer(): Recognize | null {
  const desktop = bridge()?.recognizeScreenText;
  if (typeof desktop === 'function') return (image) => desktop(image).catch(() => null);
  if (Capacitor.isNativePlatform() && Capacitor.isPluginAvailable('ScreenText')) {
    return (image) => nativePlugin.recognize({ image }).then((r) => r.items ?? null, () => null);
  }
  return null;
}

// The takeover screen's frame as base64 JPEG: the largest canvas (decoded H.264) or img (MJPEG) under root. null when
// there is no frame, the picture has not loaded, or it is from another origin and cannot be drawn
export function frameImage(root: ParentNode | null | undefined): string | null {
  if (!root) return null;
  let best: HTMLCanvasElement | HTMLImageElement | null = null;
  let bestW = 0;
  let bestH = 0;
  for (const el of Array.from(root.querySelectorAll('canvas, img'))) {
    const isImg = el instanceof HTMLImageElement;
    if (isImg && !el.complete) continue;
    const w = isImg ? el.naturalWidth : (el as HTMLCanvasElement).width;
    const h = isImg ? el.naturalHeight : (el as HTMLCanvasElement).height;
    if (w * h > bestW * bestH) {
      best = el as HTMLCanvasElement | HTMLImageElement;
      bestW = w;
      bestH = h;
    }
  }
  if (!best || !bestW || !bestH) return null;
  const scale = Math.min(1, MAX_SIDE / Math.max(bestW, bestH));
  const canvas = document.createElement('canvas');
  canvas.width = Math.max(1, Math.round(bestW * scale));
  canvas.height = Math.max(1, Math.round(bestH * scale));
  const ctx = canvas.getContext('2d');
  if (!ctx) return null;
  try {
    ctx.drawImage(best, 0, 0, canvas.width, canvas.height);
    return canvas.toDataURL('image/jpeg', JPEG_QUALITY).split(',')[1] || null;
  } catch {
    return null;
  }
}
