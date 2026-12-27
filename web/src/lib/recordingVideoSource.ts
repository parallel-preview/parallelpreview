import { Capacitor, loadNative } from '../host/native';

export interface RecordingVideoSource { url: string; dispose: () => void | Promise<void> }

const PREVIEW_DIR = 'review-preview';
const inApp = () => window.self === window.top && Capacitor.isNativePlatform();

// Preview files are only for this run's screens. Ones not deleted in time when the system ends the app or the web
// layer reloads would stay on the phone forever, so the whole folder is cleared once, before this run first writes a
// preview file (and also when the box list is read, in deviceCleanup).
let previewsCleared: Promise<void> | null = null;
export function clearRecordingPreviews(): Promise<void> {
  if (!previewsCleared) previewsCleared = (async () => {
    if (!inApp()) return;
    const { Filesystem, Directory } = await loadNative();
    await Filesystem.rmdir({ path: PREVIEW_DIR, directory: Directory.Cache, recursive: true });
  })().catch(() => {});
  return previewsCleared;
}

// WKWebView's media loader can reject a valid local recording behind a blob URL.
// A native cache file gives it a stable, seekable source. Keep the draft's original
// Blob for downloads and upload; this temporary playback copy belongs to the view.
export async function recordingVideoSource(blob: Blob): Promise<RecordingVideoSource> {
  if (!inApp()) {
    const url = URL.createObjectURL(blob);
    return { url, dispose: () => URL.revokeObjectURL(url) };
  }
  await clearRecordingPreviews();
  const { Filesystem, Directory } = await loadNative();
  const mime = blob.type.split(';')[0].trim().toLowerCase();
  const extension = mime === 'video/webm' ? 'webm' : mime === 'video/quicktime' ? 'mov' : 'mp4';
  const path = `${PREVIEW_DIR}/${crypto.randomUUID()}.${extension}`;
  const data = await new Promise<string>((resolve, reject) => {
    const reader = new FileReader();
    // A recording's MIME type carries codecs (video/mp4; codecs=avc1.42000a,mp4a.40.2) and so contains commas: the
    // base64 starts after the last comma. Taking the first comma would hand native "mp4a.40.2;base64,…", which
    // writeFile rejects with "input parameters aren't valid".
    reader.onload = () => { const value = reader.result as string; resolve(value.slice(value.lastIndexOf(',') + 1)); };
    reader.onerror = () => reject(reader.error);
    reader.readAsDataURL(blob);
  });
  const { uri } = await Filesystem.writeFile({ path, data, directory: Directory.Cache, recursive: true });
  return { url: Capacitor.convertFileSrc(uri), dispose: () => Filesystem.deleteFile({ path, directory: Directory.Cache }).then(() => {}, () => {}) };
}
