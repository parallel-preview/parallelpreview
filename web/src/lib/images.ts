// Message images: before sending, scaled so the long edge is 1568px and converted to JPEG; at most 4 per message.
import { PAPER_WHITE } from '../theme';

const MAX_EDGE = 1568;
export const MAX_IMAGES = 4;

export interface PendingImage {
  id: string;
  blob: Blob;
  url: string;
  width: number;
  height: number;
}

function loadImage(url: string): Promise<HTMLImageElement> {
  return new Promise((resolve, reject) => {
    const img = new Image();
    img.onload = () => resolve(img);
    img.onerror = () => reject(new Error('image decode failed'));
    img.src = url;
  });
}

export async function prepareImage(file: Blob): Promise<PendingImage> {
  const source = URL.createObjectURL(file);
  try {
    const img = await loadImage(source);
    const scale = Math.min(1, MAX_EDGE / Math.max(img.naturalWidth, img.naturalHeight));
    const width = Math.max(1, Math.round(img.naturalWidth * scale));
    const height = Math.max(1, Math.round(img.naturalHeight * scale));
    const canvas = document.createElement('canvas');
    canvas.width = width;
    canvas.height = height;
    const ctx = canvas.getContext('2d');
    if (!ctx) throw new Error('canvas unavailable');
    ctx.fillStyle = PAPER_WHITE;
    ctx.fillRect(0, 0, width, height);
    ctx.drawImage(img, 0, 0, width, height);
    const blob = await new Promise<Blob>((resolve, reject) => {
      canvas.toBlob((b) => (b ? resolve(b) : reject(new Error('image encode failed'))), 'image/jpeg', 0.9);
    });
    return { id: crypto.randomUUID(), blob, url: URL.createObjectURL(blob), width, height };
  } finally {
    URL.revokeObjectURL(source);
  }
}

// imageFiles: picks the images out of files from a file picker, paste, or drag and drop.
export function imageFiles(files: Iterable<File>): File[] {
  return [...files].filter((f) => f.type.startsWith('image/'));
}
