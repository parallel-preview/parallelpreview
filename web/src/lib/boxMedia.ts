import type { BoxEvent, BoxMedia } from '../api/types';

// boxMedia.ts — the recordings and screenshots each step leaves behind ("see everything it did, step by step").
// Shared by the timeline, the "Screenshots & recordings" page and the media viewer: the same step must be recognizable as the same in all three places, and previous / next must walk the same row.

// stepKey — a step's identity. control gives no id, so it is built from time, kind and content; the timeline uses it as its key too, so they line up.
export function stepKey(e: BoxEvent): string {
  return `e${e.at}${e.kind}${e.summary}`;
}

// mediaKey — one file within a step (its position in media).
export function mediaKey(step: string, index: number): string {
  return `${step}#${index}`;
}

type VideoMedia = Extract<BoxMedia, { kind: 'video' }>;

export interface MediaItem {
  key: string;
  step: BoxEvent;
  media: BoxMedia;
  // A screenshot of the same step: used as the cover before the recording starts playing
  poster?: string;
}

function usable(m: BoxMedia | undefined): m is BoxMedia {
  return !!m && !!m.url && (m.kind === 'video' || m.kind === 'image');
}

// stepMedia — a step's files in display order: recordings first, then screenshots, each kind in original order. index is its position in media.
export function stepMedia(media: BoxMedia[] | undefined): { media: BoxMedia; index: number }[] {
  return (media || [])
    .map((m, index) => ({ media: m, index }))
    .filter((x) => usable(x.media))
    .sort((a, b) => (a.media.kind === b.media.kind ? a.index - b.index : a.media.kind === 'video' ? -1 : 1));
}

function posterOf(media: BoxMedia[] | undefined): string | undefined {
  return (media || []).find((m) => usable(m) && m.kind === 'image')?.url;
}

// flattenMedia — all of the box's files in one row (oldest first): previous / next in the media viewer walks this row.
export function flattenMedia(steps: BoxEvent[]): MediaItem[] {
  const out: MediaItem[] = [];
  for (const step of steps) {
    const key = stepKey(step);
    const poster = posterOf(step.media);
    for (const { media, index } of stepMedia(step.media)) {
      out.push({ key: mediaKey(key, index), step, media, poster: media.kind === 'video' ? poster : undefined });
    }
  }
  return out;
}

// mergeMediaSteps — merges several step lists into one: the later list wins for the same step (its URLs are freshly signed), sorted by time oldest first, steps without files dropped.
export function mergeMediaSteps(...lists: BoxEvent[][]): BoxEvent[] {
  const byKey = new Map<string, BoxEvent>();
  for (const list of lists) {
    for (const step of list) {
      if (stepMedia(step.media).length === 0) continue;
      byKey.set(stepKey(step), step);
    }
  }
  return [...byKey.values()].sort((a, b) => Date.parse(a.at) - Date.parse(b.at));
}

// stepThumb — the one thumbnail shown for a timeline step: the screenshot if there is one (it is the cover when there is a recording, and tapping plays the recording); a recording alone is a dark block with a play button.
// index is the file to open on tap.
export function stepThumb(media: BoxMedia[] | undefined): { index: number; image?: string; video?: VideoMedia } | null {
  const ordered = stepMedia(media);
  if (ordered.length === 0) return null;
  const video = ordered.map((x) => x.media).find((m): m is VideoMedia => m.kind === 'video');
  const image = posterOf(media);
  return { index: ordered[0].index, image, video };
}

// formatClipLength — recording length, the "0:14" in the thumbnail's corner; omitted when unknown.
export function formatClipLength(sec: number | undefined): string {
  if (sec == null || !Number.isFinite(sec) || sec < 0) return '';
  const total = Math.max(1, Math.round(sec));
  return `${Math.floor(total / 60)}:${String(total % 60).padStart(2, '0')}`;
}

// positionOf — which item the media viewer is on now. If that item is gone (the list changed), stay near the previous position rather than jumping back to the first.
export function positionOf(items: MediaItem[], key: string, fallback: number): number {
  const at = items.findIndex((item) => item.key === key);
  if (at >= 0) return at;
  return Math.max(0, Math.min(fallback, items.length - 1));
}
