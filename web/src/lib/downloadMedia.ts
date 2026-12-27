import { saveBlobToDisk } from '../shell';

export type DownloadMediaKind = 'image' | 'video' | 'audio';

const extensions: Record<string, string> = {
  'image/jpeg': 'jpg', 'image/png': 'png', 'image/webp': 'webp', 'image/gif': 'gif',
  'video/mp4': 'mp4', 'video/webm': 'webm', 'video/quicktime': 'mov',
  'audio/mp4': 'm4a', 'audio/x-m4a': 'm4a', 'audio/webm': 'webm',
  'audio/mpeg': 'mp3', 'audio/wav': 'wav', 'audio/ogg': 'ogg',
};

export function mediaDownloadName(name: string, type: string, kind: DownloadMediaKind): string {
  const extension = extensions[type.split(';')[0].trim().toLowerCase()] || { image: 'jpg', video: 'mp4', audio: 'm4a' }[kind];
  return `${name.replace(/[^a-zA-Z0-9_.-]/g, '_')}.${extension}`;
}

// Drafts save the original Blob directly; sent media fetches the original file, never a thumbnail or player preview URL.
export async function downloadReviewMedia(source: Blob | string, name: string, kind: DownloadMediaKind, contentType?: string): Promise<boolean> {
  let blob: Blob;
  if (typeof source === 'string') {
    // The thumbnail may have cached the same image with no-cors; requesting again gets the original bytes we can save.
    const response = await fetch(source, { mode: 'cors', cache: 'reload' });
    if (!response.ok) throw new Error(`Media download failed: ${response.status}`);
    blob = await response.blob();
  } else blob = source;
  if (!blob.size) throw new Error('Empty media');
  const type = contentType || blob.type;
  return saveBlobToDisk(blob, mediaDownloadName(name, type, kind), type);
}
