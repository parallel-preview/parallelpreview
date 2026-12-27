import { iconRegistry } from '../../shell';
import { MediaDownloadButton } from './MediaDownloadButton';
import { useFrameReport } from './FrameReport';
import { useMediaPlaybackUrl } from '../../lib/useMediaPlaybackUrl';
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type CSSProperties, type ReactNode, type TouchEvent as ReactTouchEvent } from 'react';
import { useTranslation } from '../../i18n/react';
import { closeLayer } from '../../lib/router';
import { eventText } from '../../lib/boxEvents';
import { flattenMedia, positionOf, type MediaItem } from '../../lib/boxMedia';
import { lookStyle } from '../../lib/selfTest';
import { LOOK_GREEN } from '../../theme';
import { formatClock, formatDate } from '../../lib/time';
import { intlLocale } from '../../i18n/config';
import { isCapacitor, isElectron, isMacOS } from '../../lib/platform';
import { unlockOrientation } from '../../host/media';
import { holdLayoutMode } from '../../host/media';
import './MediaViewer.css';
import type { BoxEvent } from '../../api/types';

const CloseIcon = iconRegistry.close;
const ChevronIcon = iconRegistry['chevron-up'];

// MediaViewer — a step's recording or screenshot, shown full screen. Previous / next walk through all of this box's files (oldest first):
// arrow keys on a computer, swipe or the buttons below on a phone; Esc, the X in the top-right corner, or the phone's back button closes it.
// The top row has the step's title and time on the left, and download, report here and close on the right; under the image is the step's description (one to three paragraphs written by the AI, only if present), then previous / next.
// testSet is the AI's self-test set of screenshots (opened by tapping a screenshot in the AI section of the box page): it walks only that section's step screenshots, no recordings, with page dots below (tap to jump), and the green boxes scale with the image.
// The caller must pushLayer first (at the moment of the tap), so the back button closes this layer instead of leaving the page.

// This much of the video's bottom edge is the native playback controls (the progress bar); a swipe starting here is scrubbing, not moving to the next one
const VIDEO_CONTROLS_PX = 56;
const SWIPE_PX = 50;
// Maximum number of page dots; past that it shows "n of total" instead
const MAX_DOTS = 20;
// The download button in the top-right corner: same height and corner radius as the X, light gray background, no border; icon only on phones
const HEADER_BUTTON = 'h-10 rounded-full border-0 bg-white/10 px-3.5 text-[14px] text-white hover:bg-white/20 hover:text-white max-sm:w-10 max-sm:px-0';

interface Props {
  boxId?: string;
  reviewId?: string;
  steps: BoxEvent[];
  // Which one is open (mediaKey)
  start: string;
  onClose: () => void;
  // "Reload" when it can't be opened (the presigned URL expired): reads again to get a fresh URL
  onExpired?: () => void;
  testSet?: boolean;
}

// caption — the top row: for a self-test recording step, that step's description; otherwise what the step did (eventText)
function caption(item: MediaItem, t: (key: string, options?: Record<string, unknown>) => string): string {
  return item.media.kind === 'image' && item.media.note ? item.media.note : eventText(item.step, t);
}

// stepWhen — only the time for today, with the date for earlier days
function stepWhen(iso: string, locale: string): string {
  const sameDay = new Date(iso).toDateString() === new Date().toDateString();
  return sameDay ? formatClock(iso) : `${formatDate(iso, locale)} ${formatClock(iso)}`;
}

export function MediaViewer({ steps, start, onClose, onExpired, boxId, reviewId, testSet = false }: Props) {
  const { t, i18n } = useTranslation();
  const frameReport = useFrameReport(boxId, reviewId);
  const imageRef = useRef<HTMLImageElement>(null);
  const items = useMemo(() => testSet ? testPictures(flattenMedia(steps)) : flattenMedia(steps), [steps, testSet]);
  const [current, setCurrent] = useState(start);
  const lastPos = useRef(0);
  const pos = positionOf(items, current, lastPos.current);
  const item = items[pos];
  const [failed, setFailed] = useState('');
  const [imageSource, setImageSource] = useState<{ key: string; retryIndex: number; objectUrl: string } | null>(null);
  const [retryIndex, setRetryIndex] = useState(0);
  const [readyMedia, setReadyMedia] = useState('');
  const readyKey = `${item?.key}:${retryIndex}`;
  const playbackUrl = useMediaPlaybackUrl(readyKey, item?.media.url);
  const dialogRef = useRef<HTMLDivElement>(null);
  const videoRef = useRef<HTMLVideoElement>(null);
  const touch = useRef<{ x: number; y: number } | null>(null);
  const onCloseRef = useRef(onClose);
  const closing = useRef(false);

  useEffect(() => {
    lastPos.current = pos;
  }, [pos]);
  useEffect(() => {
    onCloseRef.current = onClose;
  }, [onClose]);
  useEffect(() => { setReadyMedia(''); }, [readyKey]);

  useEffect(() => {
    if (!isCapacitor) return;
    const releaseLayout = holdLayoutMode();
    const lockOrientation = unlockOrientation();
    return () => { void lockOrientation().then(releaseLayout); };
  }, []);

  // A refreshed signed URL does not change the image already on screen. Revoke
  // the blob only when we actually replace that image or close the viewer.
  useEffect(() => {
    const objectUrl = imageSource?.objectUrl;
    return () => { if (objectUrl) URL.revokeObjectURL(objectUrl); };
  }, [imageSource?.objectUrl]);

  // A popstate comes in when going back one entry (closing this layer), and that is where it actually closes; a double tap must not go back two entries
  const close = useCallback(() => {
    if (closing.current) return;
    closing.current = true;
    if (!closeLayer()) onCloseRef.current();
  }, []);

  const go = useCallback((step: number) => {
    const next = items[pos + step];
    if (next) setCurrent(next.key);
  }, [items, pos]);

  // While the circling layer is open, the back button is handled by that layer (useFrameReport); this layer stays
  useEffect(() => {
    const onPop = () => { if (!frameReport.active) onCloseRef.current(); };
    window.addEventListener('popstate', onPop);
    return () => window.removeEventListener('popstate', onPop);
  }, [frameReport.active]);

  useEffect(() => {
    if (frameReport.active) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') close();
      // While the video has focus, the arrow keys would normally seek: here they always mean previous / next
      else if (e.key === 'ArrowLeft') go(-1);
      else if (e.key === 'ArrowRight') go(1);
      else return;
      e.preventDefault();
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [close, go, frameReport.active]);

  useEffect(() => {
    dialogRef.current?.focus();
  }, []);

  // Preload one on each side, so switching doesn't flash black first
  useEffect(() => {
    for (const near of [items[pos - 1], items[pos + 1]]) {
      const src = near && (near.media.kind === 'image' ? near.media.url : near.poster);
      if (src) new Image().src = src;
    }
  }, [items, pos]);

  // A thumbnail can cache an S3 response without CORS headers. Reusing that
  // response for a CORS-enabled <img> makes the full-size viewer fail even
  // though the signed URL is valid. Fetch afresh, then display a local blob URL
  // that can also be drawn into the report canvas.
  useEffect(() => {
    if (!item || item.media.kind !== 'image') return;
    if (imageSource?.key === item.key && imageSource.retryIndex === retryIndex) return;
    const key = item.key;
    const source = item.media.url;
    const controller = new AbortController();
    setFailed('');
    void fetch(source, { mode: 'cors', cache: 'reload', signal: controller.signal })
      .then((response) => {
        if (!response.ok) throw new Error(`Image request failed: ${response.status}`);
        return response.blob();
      })
      .then((blob) => {
        if (!blob.size) throw new Error('Empty image');
        if (!controller.signal.aborted) setImageSource({ key, retryIndex, objectUrl: URL.createObjectURL(blob) });
      })
      .catch(() => { if (!controller.signal.aborted) setFailed(source); });
    return () => controller.abort();
  }, [item?.key, item?.media.kind, item?.media.url, retryIndex, imageSource]);

  const onTouchStart = (e: ReactTouchEvent) => {
    const video = videoRef.current;
    const p = e.touches[0];
    if (e.touches.length !== 1 || (video && video.contains(e.target as Node) && p.clientY > video.getBoundingClientRect().bottom - VIDEO_CONTROLS_PX)) {
      touch.current = null;
      return;
    }
    touch.current = { x: p.clientX, y: p.clientY };
  };
  const onTouchEnd = (e: ReactTouchEvent) => {
    const from = touch.current;
    touch.current = null;
    if (!from) return;
    const p = e.changedTouches[0];
    const dx = p.clientX - from.x;
    const dy = p.clientY - from.y;
    if (Math.abs(dx) > SWIPE_PX && Math.abs(dx) > Math.abs(dy) * 1.5) go(dx < 0 ? 1 : -1);
  };

  const broken = !item || failed === item.media.url;
  const detail = item?.media.kind === 'image' ? item.media.detail || [] : [];

  return (
    <div
      ref={dialogRef}
      role="dialog"
      aria-modal="true"
      aria-label={t('mediaTitle')}
      tabIndex={-1}
      className="psbx-media-viewer fixed inset-0 flex flex-col bg-black text-white outline-none"
      style={{ zIndex: 'var(--z-overlay)' }}
      data-testid="media-viewer"
      data-kind={item?.media.kind}
      data-no-sidebar-swipe
    >
      <div
        className="psbx-media-viewer-header flex shrink-0 items-center gap-2"
        style={{
          paddingTop: 'var(--app-inset-top)',
          height: 'calc(56px + var(--app-inset-top))',
          paddingLeft: isElectron && isMacOS ? 86 : 'calc(16px + var(--app-inset-left))',
          paddingRight: 'calc(12px + var(--app-inset-right))',
          WebkitAppRegion: isElectron ? 'drag' : undefined,
        } as CSSProperties}
      >
        <div className="mr-1 min-w-0 flex-1" data-testid="media-viewer-caption">
          <div className="truncate text-[14px] leading-[20px]">{item ? caption(item, t) : ''}</div>
          <div className="truncate font-mono text-[12px] leading-[16px] text-white/60">{item ? stepWhen(item.step.at, intlLocale(i18n.language)) : ''}</div>
        </div>
        {item && <MediaDownloadButton source={item.media.url} name={`parallelpreview-${item.media.kind}-${item.key}`} kind={item.media.kind} className={HEADER_BUTTON} labelClassName="max-sm:sr-only" />}
        {frameReport.ready && item && <button
          type="button"
          disabled={broken || readyMedia !== readyKey}
          className="h-10 shrink-0 whitespace-nowrap rounded-full bg-white px-4 text-[14px] font-medium text-black outline-none enabled:hover:bg-white/85 focus-visible:ring-2 focus-visible:ring-white/60 focus-visible:ring-offset-2 focus-visible:ring-offset-black disabled:opacity-40"
          style={{ WebkitAppRegion: 'no-drag' } as CSSProperties}
          onClick={() => {
            const element = item.media.kind === 'video' ? videoRef.current : imageRef.current;
            if (element) void frameReport.open(element, caption(item, t), item.step.at);
          }}
          data-testid="media-report"
        >
          {t('reportHere')}
        </button>}
        <button
          type="button"
          onClick={close}
          className="flex size-10 shrink-0 items-center justify-center rounded-full bg-white/10 outline-none hover:bg-white/20 focus-visible:ring-2 focus-visible:ring-white/60"
          style={{ WebkitAppRegion: 'no-drag' } as CSSProperties}
          aria-label={t('close')}
          title={t('close')}
          data-testid="media-viewer-close"
        >
          <CloseIcon className="size-5" />
        </button>
      </div>
      {/* Image area: the black margin doesn't close it; on phones swipe left or right for previous / next */}
      <div className="psbx-media-viewer-content relative min-h-0 flex-1" onTouchStart={onTouchStart} onTouchEnd={onTouchEnd}>
        <div
          className="absolute inset-0 flex items-center justify-center p-2"
          style={{ paddingLeft: 'calc(8px + var(--app-inset-left))', paddingRight: 'calc(8px + var(--app-inset-right))' }}
          data-testid="media-viewer-stage"
        >
          {broken ? (
            <div className="flex max-w-xs flex-col items-center gap-3 text-center text-[13px] text-white/80" data-testid="media-viewer-failed">
              <span>{t('mediaItemFailed')}</span>
              {onExpired && (
                <button
                  type="button"
                  className="rounded-[6px] bg-white/15 px-3 py-2 hover:bg-white/25 touch-input:min-h-11"
                  onClick={() => {
                    setFailed('');
                    setRetryIndex((current) => current + 1);
                    onExpired();
                  }}
                >
                  {t('mediaReload')}
                </button>
              )}
            </div>
          ) : item.media.kind === 'video' ? (
            <video
              key={readyKey}
              ref={videoRef}
              src={playbackUrl}
              poster={item.poster}
              crossOrigin="anonymous"
              controls
              playsInline
              autoPlay
              muted
              preload="auto"
              className="max-h-full max-w-full bg-black"
              onLoadedData={() => setReadyMedia(readyKey)}
              onError={() => setFailed(item.media.url)}
              data-testid="media-viewer-video"
            />
          ) : imageSource?.key === item.key && imageSource.retryIndex === retryIndex ? (
            <FittedImage key={imageSource.objectUrl} looks={item.media.kind === 'image' ? item.media.looks : undefined}>
              {(style, measure) => <img
                ref={imageRef}
                src={imageSource.objectUrl}
                alt=""
                className="block max-h-full max-w-full object-contain"
                style={style}
                onLoad={(e) => { measure(e.currentTarget); setReadyMedia(readyKey); }}
                onError={() => setFailed(item.media.url)}
                data-testid="media-viewer-image"
              />}
            </FittedImage>
          ) : (
            <span role="status" className="text-[13px] text-white/70">{t('loading')}</span>
          )}
        </div>
      </div>
      <div className="psbx-media-viewer-bottom shrink-0">
        {frameReport.error && <p role="alert" className="px-4 pt-2 text-center text-sm text-red-300">{frameReport.error}</p>}
        {detail.length > 0 && (
          <div
            className="mx-auto max-h-[30vh] w-full max-w-3xl overflow-y-auto pt-3 text-[14px] leading-[22px] text-white/90 sm:text-[15px] sm:leading-6"
            style={{ paddingLeft: 'calc(16px + var(--app-inset-left))', paddingRight: 'calc(16px + var(--app-inset-right))' }}
            data-testid="media-viewer-detail"
          >
            {detail.map((para, i) => <p key={i} className="mt-2 break-words first:mt-0">{para}</p>)}
          </div>
        )}
        <div
          className="psbx-media-viewer-footer flex items-center justify-center gap-6"
          style={{ paddingBottom: 'var(--app-inset-bottom)', height: 'calc(64px + var(--app-inset-bottom))' }}
        >
          <StepButton next={false} disabled={pos <= 0} onClick={() => go(-1)} className={testSet ? 'hidden [@media(hover:hover)]:flex' : undefined} />
          {testSet && items.length <= MAX_DOTS ? (
            <div className="flex flex-wrap items-center justify-center" data-testid="media-viewer-dots">
              {items.map((x, i) => (
                <button
                  key={x.key}
                  type="button"
                  onClick={() => setCurrent(x.key)}
                  aria-label={t('selfTestStep', { n: i + 1 })}
                  aria-current={i === pos ? 'step' : undefined}
                  className="group flex size-6 items-center justify-center outline-none focus-visible:ring-2 focus-visible:ring-white/60 touch-input:size-8"
                >
                  <span className={`size-2 rounded-full ${i === pos ? 'bg-white' : 'bg-white/35 group-hover:bg-white/60'}`} />
                </button>
              ))}
            </div>
          ) : (
            <span className="min-w-[4.5rem] text-center text-[13px] tabular-nums text-white/75" data-testid="media-viewer-counter">
              {t('mediaCounter', { n: items.length ? pos + 1 : 0, total: items.length })}
            </span>
          )}
          <StepButton next disabled={pos >= items.length - 1} onClick={() => go(1)} className={testSet ? 'hidden [@media(hover:hover)]:flex' : undefined} />
        </div>
      </div>
      {frameReport.editor}
    </div>
  );
}

// testPictures — the AI self-test set: only each step's screenshot (those with atMs), in the order the steps were recorded, no recordings.
function testPictures(items: MediaItem[]): MediaItem[] {
  const at = (x: MediaItem) => (x.media.kind === 'image' ? x.media.atMs : undefined);
  return items.filter((x) => typeof at(x) === 'number').sort((a, b) => at(a)! - at(b)!);
}

// FittedImage — an enlarged screenshot: computes the width and height that fit the image area (never larger than the original), with the green boxes on a layer of the same size so they scale with the image.
// Until the original size is known, lay it out with max-h / max-w, then switch to the computed size once it is read.
function FittedImage({ looks, children }: {
  looks?: { x: number; y: number; w: number; h: number }[];
  children: (style: CSSProperties | undefined, measure: (img: HTMLImageElement) => void) => ReactNode;
}) {
  const area = useRef<HTMLDivElement>(null);
  const [room, setRoom] = useState<{ w: number; h: number } | null>(null);
  const [natural, setNatural] = useState<{ w: number; h: number } | null>(null);

  useLayoutEffect(() => {
    const el = area.current;
    if (!el) return;
    const measure = () => setRoom({ w: el.clientWidth, h: el.clientHeight });
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(el);
    return () => observer.disconnect();
  }, []);

  const scale = room && natural ? Math.min(1, room.w / natural.w, room.h / natural.h) : 0;
  const size = scale > 0 ? { width: natural!.w * scale, height: natural!.h * scale } : undefined;
  return (
    <div ref={area} className="flex size-full items-center justify-center">
      <div className="relative max-h-full max-w-full" style={size}>
        {children(size ? { width: '100%', height: '100%', maxWidth: 'none', maxHeight: 'none' } : undefined, (img) => {
          if (img.naturalWidth > 0 && img.naturalHeight > 0) setNatural({ w: img.naturalWidth, h: img.naturalHeight });
        })}
        {size && looks?.map((look, i) => (
          <span key={i} aria-hidden className="pointer-events-none absolute border-[3px]" style={{ ...lookStyle(look), borderColor: LOOK_GREEN }} data-testid="media-viewer-look" />
        ))}
      </div>
    </div>
  );
}

function StepButton({ next, disabled, onClick, className = 'flex' }: { next: boolean; disabled: boolean; onClick: () => void; className?: string }) {
  const { t } = useTranslation();
  return (
    <button
      type="button"
      disabled={disabled}
      onClick={onClick}
      className={`${className} size-11 items-center justify-center rounded-full bg-white/10 outline-none enabled:hover:bg-white/20 focus-visible:ring-2 focus-visible:ring-white/60 disabled:opacity-30`}
      aria-label={t(next ? 'mediaNext' : 'mediaPrev')}
      title={t(next ? 'mediaNext' : 'mediaPrev')}
      data-testid={next ? 'media-viewer-next' : 'media-viewer-prev'}
    >
      <ChevronIcon className={`size-5 ${next ? 'rotate-90' : '-rotate-90'}`} />
    </button>
  );
}
