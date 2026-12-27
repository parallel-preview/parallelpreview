import { iconRegistry } from '../../shell';
import { useEffect, useRef, useState } from 'react';
import { useTranslation } from '../../i18n/react';

const CloseIcon = iconRegistry.close;

// ImageLightbox: tap an image in a message to see it full size; the close button or Esc closes it.
// zoomable: draft images have small text and need zooming for detail: pinch to zoom, drag with one finger when zoomed,
// double-tap to zoom / reset,
// and the scroll wheel zooms on a computer. Without zoomable (conversation images) it is just an image.
const MAX_SCALE = 5;
const DOUBLE_TAP_MS = 300;

type Point = { x: number; y: number };
type View = { scale: number; x: number; y: number };

export function ImageLightbox({ url, onClose, zoomable = false }: { url: string; onClose: () => void; zoomable?: boolean }) {
  const { t } = useTranslation();
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose();
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [onClose]);

  return (
    <div
      className="fixed inset-0 flex items-center justify-center bg-black/85 p-4"
      style={{ zIndex: 'var(--z-overlay)' }}
      role="dialog"
      aria-label={t('composerViewImage')}
      data-testid="image-lightbox"
      data-no-sidebar-swipe
    >
      {zoomable ? <ZoomableImage url={url} /> : <img src={url} alt="" className="max-h-full max-w-full object-contain" />}
      <button
        type="button"
        className="absolute right-3 flex size-11 items-center justify-center rounded-full bg-black/50 text-white"
        style={{ top: 'calc(12px + var(--app-inset-top))' }}
        aria-label={t('close')}
        onClick={onClose}
      >
        <CloseIcon className="size-5" />
      </button>
    </div>
  );
}

// ZoomableImage: a large image with pinch zoom and dragging; placed in a relative container, which it fills.
function ZoomableImage({ url }: { url: string }) {
  const [view, setView] = useState<View>({ scale: 1, x: 0, y: 0 });
  const pointers = useRef(new Map<number, Point>());
  // Two fingers: the distance and midpoint at the start, and the view at that moment; one finger (when zoomed): the last position
  const pinch = useRef<{ distance: number; center: Point; view: View } | null>(null);
  const drag = useRef<Point | null>(null);
  const lastTap = useRef(0);
  const stage = useRef<HTMLDivElement>(null);
  const clamp = (next: View): View => next.scale <= 1 ? { scale: 1, x: 0, y: 0 } : { ...next, scale: Math.min(MAX_SCALE, next.scale) };
  // Zoom around a point on screen: the image under that point stays put
  const zoomAt = (current: View, scale: number, at: Point): View => {
    const rect = stage.current!.getBoundingClientRect();
    const cx = at.x - rect.left - rect.width / 2, cy = at.y - rect.top - rect.height / 2;
    const ratio = scale / current.scale;
    return clamp({ scale, x: cx - (cx - current.x) * ratio, y: cy - (cy - current.y) * ratio });
  };

  return (
    <div
      ref={stage}
      className="absolute inset-0 flex touch-none items-center justify-center overflow-hidden p-4"
      onPointerDown={(e) => {
        e.currentTarget.setPointerCapture(e.pointerId);
        pointers.current.set(e.pointerId, { x: e.clientX, y: e.clientY });
        if (pointers.current.size === 2) {
          const [a, b] = [...pointers.current.values()];
          drag.current = null;
          pinch.current = { distance: Math.max(1, Math.hypot(a.x - b.x, a.y - b.y)), center: { x: (a.x + b.x) / 2, y: (a.y + b.y) / 2 }, view };
        } else if (pointers.current.size === 1) {
          drag.current = { x: e.clientX, y: e.clientY };
          const now = Date.now();
          if (now - lastTap.current < DOUBLE_TAP_MS) {
            lastTap.current = 0;
            setView((current) => current.scale > 1 ? { scale: 1, x: 0, y: 0 } : zoomAt(current, 2.5, { x: e.clientX, y: e.clientY }));
          } else lastTap.current = now;
        }
      }}
      onPointerMove={(e) => {
        if (!pointers.current.has(e.pointerId)) return;
        pointers.current.set(e.pointerId, { x: e.clientX, y: e.clientY });
        if (pointers.current.size === 2 && pinch.current) {
          const [a, b] = [...pointers.current.values()], start = pinch.current;
          const center = { x: (a.x + b.x) / 2, y: (a.y + b.y) / 2 };
          const scaled = zoomAt(start.view, start.view.scale * Math.hypot(a.x - b.x, a.y - b.y) / start.distance, start.center);
          setView(clamp({ ...scaled, x: scaled.x + center.x - start.center.x, y: scaled.y + center.y - start.center.y }));
        } else if (pointers.current.size === 1 && drag.current && view.scale > 1) {
          const from = drag.current;
          drag.current = { x: e.clientX, y: e.clientY };
          setView((current) => ({ ...current, x: current.x + e.clientX - from.x, y: current.y + e.clientY - from.y }));
        }
      }}
      onPointerUp={(e) => {
        pointers.current.delete(e.pointerId);
        if (pointers.current.size < 2) pinch.current = null;
        const left = [...pointers.current.values()][0];
        drag.current = left || null;
      }}
      onPointerCancel={() => { pointers.current.clear(); pinch.current = null; drag.current = null; }}
      onWheel={(e) => {
        const at = { x: e.clientX, y: e.clientY };
        setView((current) => zoomAt(current, current.scale * Math.exp(-e.deltaY / 400), at));
      }}
      data-testid="image-lightbox-stage"
    >
      <img
        src={url}
        alt=""
        draggable={false}
        className="max-h-full max-w-full select-none object-contain"
        style={{ transform: `translate(${view.x}px, ${view.y}px) scale(${view.scale})` }}
        data-testid="image-lightbox-image"
        data-scale={view.scale.toFixed(2)}
      />
    </div>
  );
}
