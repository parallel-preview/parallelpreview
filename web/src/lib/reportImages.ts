import { updateReportDraft, type ReportDraft, type ReportSource } from '../shell';

// Attached images in the report section: images the person picks from photos or files, or pasted screenshots, each
// added as one note in the draft (the same kind as a circled image, just without a circle), with the text left empty
// for the person to fill in.
// control accepts only JPEG, PNG, GIF and WebP (judged by content): these are kept as the original file when not too
// large, so text in screenshots stays sharp; other formats (iPhone HEIC etc.) or photos that are too large are
// redrawn here as JPEG with the long edge scaled to 2560.
const keptTypes = new Set(['image/jpeg', 'image/png', 'image/gif', 'image/webp']);
const keptBytes = 4 * 1024 * 1024, maxEdge = 2560;
// The most notes one report can hold (control's limit for reports)
export const reportNoteLimit = 40;

export async function reportImage(file: Blob): Promise<Blob> {
  // Read into memory first: on iOS a file from the photo library may become unreadable later (the same problem as
  // recordings in the draft)
  if (keptTypes.has(file.type) && file.size <= keptBytes) return new Blob([await file.arrayBuffer()], { type: file.type });
  const url = URL.createObjectURL(file);
  try {
    const image = new Image();
    image.src = url;
    await image.decode();
    const scale = Math.min(1, maxEdge / Math.max(image.naturalWidth, image.naturalHeight));
    const canvas = document.createElement('canvas');
    canvas.width = Math.round(image.naturalWidth * scale); canvas.height = Math.round(image.naturalHeight * scale);
    const ctx = canvas.getContext('2d'); if (!ctx) throw new Error('No canvas');
    ctx.drawImage(image, 0, 0, canvas.width, canvas.height);
    return await new Promise<Blob>((resolve, reject) => canvas.toBlob((blob) => blob ? resolve(blob) : reject(new Error('Image encode failed')), 'image/jpeg', 0.9));
  } finally { URL.revokeObjectURL(url); }
}

// Appends the images to the end of the draft; past a report's limit only up to the limit are added, and skipped is
// how many were not.
export function withImageNotes(draft: ReportDraft, images: Blob[], source: ReportSource, reviewId?: string): { draft: ReportDraft; skipped: number } {
  const added = images.slice(0, Math.max(0, reportNoteLimit - draft.notes.length));
  if (!added.length) return { draft, skipped: images.length };
  return {
    draft: { ...draft, reviewId: draft.reviewId || reviewId, notes: [...draft.notes, ...added.map((image) => ({ id: crypto.randomUUID(), text: '', source, image }))] },
    skipped: images.length - added.length,
  };
}

// unreadable: how many images could not be read (corrupt file, not an image) and were not added
export async function attachReportImages(key: string, files: Blob[], source: ReportSource, reviewId?: string): Promise<{ skipped: number; unreadable: number }> {
  const read = await Promise.allSettled(files.map(reportImage));
  const images = read.flatMap((result) => result.status === 'fulfilled' ? [result.value] : []);
  let skipped = 0;
  if (images.length) await updateReportDraft(key, (current) => { const next = withImageNotes(current, images, source, reviewId); skipped = next.skipped; return next.draft; });
  return { skipped, unreadable: files.length - images.length };
}
