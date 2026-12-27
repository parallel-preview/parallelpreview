import { useCallback, useEffect, useRef, useState } from 'react';
import { useTranslation } from '../../i18n/react';
import { endpoints } from '../../config/api';
import { api } from '../../api/client';
import { ScreenView } from './ScreenView';
import { thumbnailScale } from '../../lib/screenScale';

// BoxLiveScreen: the box's live screen, using read-only viewing (watch=1): it never puts the box into takeover or pauses the agent.
// List thumbnails use scale='thumbnail' and fps 0.5: the downscale factor is chosen from this cell's actual pixels (2 for a
// full-width phone, 3-4 for a small desktop card, lib/screenScale.ts),
// and with visibleOnly only cards scrolled into view on a visible page stream, since viewing streams count as the box's outbound
// traffic (costing credits). The full page opened by tapping uses the original size and enlarges only the region with content.

const RETRY_MS = 3000;

interface Props {
  boxId: string;
  token: string;
  live: boolean; // don't connect unless the box is ready or in takeover
  scale: number | 'thumbnail';
  fps: number;
  fit: 'content' | 'screen';
  rotateToFit?: boolean;
  visibleOnly?: boolean; // disconnect when scrolled out of view or the page is hidden (background tab, minimised window), keeping the last frame so returning doesn't flash "connecting"
  // The frame kept from before freezing: frozen boxes have no stream, and without it only "no screen" would show
  poster?: string;
  className?: string;
  onStateChange?: (state: 'connecting' | 'live' | 'off') => void;
  onViewAspect?: (ratio: number) => void;
}

export function BoxLiveScreen({ boxId, token, live, scale, fps, fit, rotateToFit = false, visibleOnly = false, poster, className, onStateChange, onViewAspect }: Props) {
  const { t } = useTranslation();
  const [src, setSrc] = useState<string | null>(null);
  const [state, setState] = useState<'connecting' | 'live' | 'off'>('off');
  const urlRef = useRef<string | null>(null);
  const frameRef = useRef<HTMLDivElement>(null);
  const [measuredScale, setMeasuredScale] = useState<number | null>(null);
  const [inView, setInView] = useState(!visibleOnly);
  const [pageVisible, setPageVisible] = useState(() => typeof document === 'undefined' || document.visibilityState !== 'hidden');
  const streamScale = scale === 'thumbnail' ? measuredScale : scale;

  useEffect(() => {
    if (scale !== 'thumbnail') return;
    const el = frameRef.current;
    if (!el) return;
    const measure = () => setMeasuredScale(thumbnailScale(el.clientWidth, window.devicePixelRatio || 1));
    measure();
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(measure);
    observer.observe(el);
    return () => observer.disconnect();
  }, [scale]);

  useEffect(() => {
    const el = frameRef.current;
    if (!visibleOnly || !el || typeof IntersectionObserver === 'undefined') {
      setInView(true);
      return;
    }
    const observer = new IntersectionObserver(([entry]) => setInView(entry.isIntersecting), { rootMargin: '200px 0px' });
    observer.observe(el);
    // Background tabs don't run layout, so IntersectionObserver won't report; page visibility has to be watched separately
    const onVisibility = () => setPageVisible(document.visibilityState !== 'hidden');
    document.addEventListener('visibilitychange', onVisibility);
    return () => {
      observer.disconnect();
      document.removeEventListener('visibilitychange', onVisibility);
    };
  }, [visibleOnly]);

  // Clear the frame only when switching boxes, unmounting, or the box goes offline; keep the last frame when disconnecting just
  // because it scrolled out of view or the downscale factor changed
  const dropFrame = useCallback(() => {
    if (urlRef.current) {
      URL.revokeObjectURL(urlRef.current);
      urlRef.current = null;
    }
    setSrc(null);
  }, []);
  useEffect(() => dropFrame, [boxId, token, dropFrame]);

  useEffect(() => {
    onStateChange?.(state);
  }, [state, onStateChange]);

  useEffect(() => {
    if (!live || !token) {
      setState('off');
      dropFrame();
      return;
    }
    if (!inView || (visibleOnly && !pageVisible) || streamScale === null) {
      setState('off');
      return;
    }
    let ws: WebSocket | null = null;
    let closed = false;
    let retry: ReturnType<typeof setTimeout> | null = null;
    const again = () => {
      if (closed) return;
      setState('off');
      retry = setTimeout(() => void connect(), RETRY_MS);
    };
    const connect = async () => {
      setState('connecting');
      try {
        const view = await api.boxViewToken(token, boxId);
        if (closed) return;
        ws = new WebSocket(endpoints.boxWatchWs(boxId, view.token, streamScale, fps));
        ws.binaryType = 'blob';
        ws.onopen = () => setState('live');
        ws.onmessage = (ev) => {
          if (typeof ev.data === 'string') return; // messages such as hello
          const next = URL.createObjectURL(ev.data as Blob);
          if (urlRef.current) URL.revokeObjectURL(urlRef.current);
          urlRef.current = next;
          setSrc(next);
        };
        ws.onclose = again;
      } catch {
        again();
      }
    };
    void connect();
    return () => {
      closed = true;
      if (retry) clearTimeout(retry);
      ws?.close();
    };
  }, [boxId, token, live, inView, visibleOnly, pageVisible, streamScale, fps, dropFrame]);

  return (
    <div ref={frameRef} className={`relative overflow-hidden bg-[var(--stage-background)] ${className || ''}`} data-testid="box-screen" data-state={state}>
      <ScreenView src={src || poster || null} fit={fit} rotateToFit={rotateToFit} onViewAspect={onViewAspect} className="h-full w-full">
        <div className="flex h-full w-full items-center justify-center text-[12px] text-muted-foreground">
          {state === 'connecting' ? t('boxesConnecting') : t('boxesNoScreen')}
        </div>
      </ScreenView>
    </div>
  );
}
