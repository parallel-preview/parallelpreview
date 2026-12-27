import { useTranslation } from '../../i18n/react';
import { formatClipLength, stepThumb, type MediaItem } from '../../lib/boxMedia';
import type { BoxMedia } from '../../api/types';

// MediaParts — thumbnails for recordings and screenshots: the one under each step of the takeover page's timeline, and each tile on the "Screenshots & recordings" page.

// PlayMark — the play button in the middle of a recording thumbnail.
export function PlayMark({ large = false }: { large?: boolean }) {
  return (
    <span className="pointer-events-none absolute inset-0 flex items-center justify-center" aria-hidden>
      <span className={`flex items-center justify-center rounded-full bg-black/60 text-white ${large ? 'size-11' : 'size-8'}`}>
        <svg viewBox="0 0 24 24" className={`${large ? 'size-5' : 'size-4'} translate-x-[1px]`} fill="currentColor">
          <path d="M8 5.14v13.72a1 1 0 0 0 1.52.85l10.9-6.86a1 1 0 0 0 0-1.7L9.52 4.29A1 1 0 0 0 8 5.14Z" />
        </svg>
      </span>
    </span>
  );
}

// ClipLength — the recording length in the thumbnail's bottom-right corner (0:14); omitted when unknown.
export function ClipLength({ sec }: { sec?: number }) {
  const text = formatClipLength(sec);
  if (!text) return null;
  return (
    <span className="pointer-events-none absolute bottom-1 right-1 rounded-[4px] bg-black/70 px-1 font-mono text-[11px] leading-[16px] text-white">
      {text}
    </span>
  );
}

// StepThumb — one thumbnail under a timeline step, at a fixed height (so the timeline doesn't jump as it loads). Shows the screenshot if there is one (the cover plus a play button when there is a recording);
// a recording alone is a dark block with a play button. onOpen receives the index in media of the file to open on tap.
export function StepThumb({ media, onOpen }: { media: BoxMedia[] | undefined; onOpen: (index: number) => void }) {
  const { t } = useTranslation();
  const thumb = stepThumb(media);
  if (!thumb) return null;
  return (
    <button
      type="button"
      onClick={() => onOpen(thumb.index)}
      className="relative flex h-[72px] min-w-[48px] max-w-[176px] shrink-0 items-center justify-center overflow-hidden rounded-[8px] bg-muted"
      aria-label={t(thumb.video ? 'mediaPlayRecording' : 'mediaViewScreenshot')}
      title={t(thumb.video ? 'mediaPlayRecording' : 'mediaViewScreenshot')}
      data-testid="timeline-media"
      data-kind={thumb.video ? 'video' : 'image'}
    >
      {thumb.image ? (
        <img src={thumb.image} alt="" loading="lazy" className="h-full w-auto max-w-[176px] object-cover" />
      ) : (
        <span className="block h-full w-[120px] bg-[var(--stage-background)]" />
      )}
      {thumb.video && <PlayMark />}
      {thumb.video && <ClipLength sec={thumb.video.durationSec} />}
    </button>
  );
}

// MediaTile — one tile on the "Screenshots & recordings" page: shown at the image's own aspect ratio (landscape fills the width, portrait keeps its ratio); onDims reports the orientation once it loads.
export function MediaTile({ item, portrait, onDims, onOpen }: { item: MediaItem; portrait: boolean; onDims: (w: number, h: number) => void; onOpen: () => void }) {
  const { t } = useTranslation();
  const video = item.media.kind === 'video';
  const picture = video ? item.poster : item.media.url;
  return (
    <button
      type="button"
      onClick={onOpen}
      className={`relative block w-full overflow-hidden rounded-[8px] ${portrait ? 'aspect-[9/16]' : 'aspect-[16/10]'} ${video ? 'bg-[var(--stage-background)]' : 'bg-muted'}`}
      aria-label={t(video ? 'mediaPlayRecording' : 'mediaViewScreenshot')}
      title={t(video ? 'mediaPlayRecording' : 'mediaViewScreenshot')}
      data-testid="media-tile"
      data-kind={item.media.kind}
    >
      {picture && (
        <img
          src={picture}
          alt=""
          loading="lazy"
          className="h-full w-full object-contain"
          onLoad={(e) => onDims(e.currentTarget.naturalWidth, e.currentTarget.naturalHeight)}
        />
      )}
      {video && <PlayMark large />}
      {video && item.media.kind === 'video' && <ClipLength sec={item.media.durationSec} />}
    </button>
  );
}
