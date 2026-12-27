import { useEffect, useLayoutEffect, useRef, useState, type CSSProperties, type ReactNode, type RefObject } from 'react';
import { RectStabilizer, SAMPLE_HEIGHT, SAMPLE_WIDTH, detectContent, refineFrameRect, toFrameRect, type Rect } from '../../lib/contentRect';
import { frameSize } from '../../shell';

// ScreenView — puts one frame of a box's screen into a container. fit="content" enlarges only the part with content (see lib/contentRect),
// wrapped in a frame exactly that size (viewportRef) that hides everything outside it; fit="screen" scales the whole screen proportionally.
// The img box always keeps the screen's aspect ratio, so converting click coordinates via getBoundingClientRect (mapPointToFrame in lib/takeoverInput) isn't affected by the cropping.
// rotateToFit: when the container is portrait and the content landscape, rotate 90 degrees clockwise to fill it (viewing a landscape screen full screen on an upright phone), marking the outer layer with data-rotated;
// during takeover, TakeoverStage uses that mark to map taps and swipes back to screen coordinates.

interface Props {
  // One of two sources: src is a JPEG (MJPEG stream), canvas is the canvas that decoded H.264 frames are drawn onto.
  src?: string | null;
  canvas?: HTMLCanvasElement | null;
  // A canvas source has no onLoad to hook, so changes to this value signal that another frame was drawn.
  frameKey?: number;
  fit: 'content' | 'screen';
  imgRef?: RefObject<HTMLImageElement | HTMLCanvasElement | null>;
  viewportRef?: RefObject<HTMLDivElement | null>;
  imgTestId?: string;
  rotateToFit?: boolean;
  zoom?: number;
  pan?: { x: number; y: number };
  // Aspect ratio (width / height) of the displayed area; reported only when it changes
  onViewAspect?: (ratio: number) => void;
  className?: string;
  // What to show before there is a frame
  children?: ReactNode;
}

// applyStyle applies a React-style style object to a real DOM element: numbers get px, everything else is copied as is.
function applyStyle(el: HTMLElement, style: CSSProperties): void {
  for (const [key, value] of Object.entries(style)) {
    if (value === undefined || value === null) continue;
    el.style.setProperty(kebab(key), typeof value === 'number' ? `${value}px` : String(value));
  }
}

function kebab(key: string): string {
  return key.replace(/[A-Z]/g, (c) => `-${c.toLowerCase()}`);
}

function sameRect(a: Rect | null, b: Rect | null): boolean {
  if (!a || !b) return a === b;
  return a.x === b.x && a.y === b.y && a.width === b.width && a.height === b.height;
}

export function ScreenView({ src = null, canvas = null, frameKey = 0, fit, imgRef, viewportRef, imgTestId = 'screen-frame', rotateToFit = false, zoom = 1, pan = { x: 0, y: 0 }, onViewAspect, className, children }: Props) {
  const boxRef = useRef<HTMLDivElement>(null);
  const localImgRef = useRef<HTMLImageElement | HTMLCanvasElement | null>(null);
  const img = imgRef ?? localImgRef;
  const holderRef = useRef<HTMLDivElement>(null);
  const canvasRef = useRef<HTMLCanvasElement | null>(null);
  const stabilizer = useRef(new RectStabilizer());
  // A small full-resolution canvas for edge finding, and the result found: reused while the sample area is unchanged, so edges aren't searched on every frame.
  const edgeCanvasRef = useRef<HTMLCanvasElement | null>(null);
  const refined = useRef<{ coarse: Rect; width: number; height: number; frame: Rect } | null>(null);
  const [size, setSize] = useState({ width: 0, height: 0 });
  const [natural, setNatural] = useState({ width: 0, height: 0 });
  const [crop, setCrop] = useState<Rect | null>(null);

  useLayoutEffect(() => {
    const el = boxRef.current;
    if (!el) return;
    const measure = () => setSize((prev) => (prev.width === el.clientWidth && prev.height === el.clientHeight ? prev : { width: el.clientWidth, height: el.clientHeight }));
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(el);
    return () => observer.disconnect();
  }, []);

  const onLoad = () => {
    const el = img.current;
    if (!el) return;
    const { width, height } = frameSize(el);
    setNatural((prev) => (prev.width === width && prev.height === height ? prev : { width, height }));
    if (fit !== 'content') return;
    const canvas = canvasRef.current ?? (canvasRef.current = document.createElement('canvas'));
    canvas.width = SAMPLE_WIDTH;
    canvas.height = SAMPLE_HEIGHT;
    const ctx = canvas.getContext('2d', { willReadFrequently: true });
    if (!ctx) return;
    ctx.drawImage(el, 0, 0, SAMPLE_WIDTH, SAMPLE_HEIGHT);
    const detection = detectContent(ctx.getImageData(0, 0, SAMPLE_WIDTH, SAMPLE_HEIGHT).data, SAMPLE_WIDTH, SAMPLE_HEIGHT);
    const found = stabilizer.current.update(detection?.rect ?? null);
    let next = found ? toFrameRect(found, width, height) : null;
    const cached = refined.current;
    if (found && cached && sameRect(cached.coarse, found) && cached.width === width && cached.height === height) {
      next = cached.frame;
    } else if (found && next && detection && sameRect(detection.rect, found)) {
      // One sample pixel covers several pixels: near the cropped edges, find the real edge at full resolution, otherwise a strip of black border is kept.
      const edge = edgeCanvasRef.current ?? (edgeCanvasRef.current = document.createElement('canvas'));
      const ectx = edge.getContext('2d', { willReadFrequently: true });
      if (ectx) {
        next = refineFrameRect(next, detection, (x, y, w, h) => {
          edge.width = w;
          edge.height = h;
          ectx.drawImage(el, x, y, w, h, 0, 0, w, h);
          return ectx.getImageData(0, 0, w, h).data;
        }, width, height);
        refined.current = { coarse: found, width, height, frame: next };
      }
    }
    setCrop((prev) => (sameRect(prev, next) ? prev : next));
  };

  // canvas source: attach the canvas the decoder created to the viewport; size and content-box measurement follow the same path as <img>.
  useEffect(() => {
    const holder = holderRef.current;
    if (!holder || !canvas) return;
    canvas.setAttribute('data-testid', imgTestId);
    canvas.draggable = false;
    holder.appendChild(canvas);
    img.current = canvas;
    return () => {
      if (canvas.parentNode === holder) holder.removeChild(canvas);
      if (img.current === canvas) img.current = null;
    };
  }, [canvas, imgTestId, img]);

  useEffect(() => {
    if (canvas && canvas.width && canvas.height) onLoad();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [canvas, frameKey]);

  const view = fit === 'content' && crop ? crop : { x: 0, y: 0, width: natural.width, height: natural.height };
  const aspect = view.width && view.height ? view.width / view.height : 0;
  useEffect(() => {
    if (aspect) onViewAspect?.(aspect);
  }, [aspect, onViewAspect]);
  const rotated = rotateToFit && view.width > view.height && size.height > size.width;
  const area = rotated ? { width: size.height, height: size.width } : size;
  let viewportStyle: CSSProperties = { position: 'absolute', inset: 0, visibility: 'hidden' };
  let imgStyle: CSSProperties = {};
  if (natural.width && natural.height && area.width && area.height) {
    const scale = Math.min(area.width / view.width, area.height / view.height) * zoom;
    const limitX = Math.max(0, (view.width * scale - area.width) / 2);
    const limitY = Math.max(0, (view.height * scale - area.height) / 2);
    viewportStyle = {
      position: 'absolute',
      overflow: 'hidden',
      width: view.width * scale,
      height: view.height * scale,
      left: (area.width - view.width * scale) / 2 + Math.max(-limitX, Math.min(limitX, pan.x)),
      top: (area.height - view.height * scale) / 2 + Math.max(-limitY, Math.min(limitY, pan.y)),
    };
    imgStyle = {
      position: 'absolute',
      maxWidth: 'none',
      width: natural.width * scale,
      height: natural.height * scale,
      left: -view.x * scale,
      top: -view.y * scale,
    };
  }

  // React adds px to numbers in style automatically, a plain Object.assign onto the DOM doesn't; the canvas would stay at its native size.
  if (canvas) applyStyle(canvas, imgStyle);

  const hasFrame = src !== null || canvas !== null;
  return (
    <div ref={boxRef} className={`relative overflow-hidden ${className || ''}`} data-fit={fit} data-crop={crop ? `${crop.x},${crop.y},${crop.width},${crop.height}` : ''}>
      {hasFrame ? (
        <div
          style={rotated
            ? { position: 'absolute', left: '50%', top: '50%', width: area.width, height: area.height, transform: 'translate(-50%, -50%) rotate(90deg)' }
            : { position: 'absolute', inset: 0 }}
          data-rotated={rotated || undefined}
        >
          <div ref={viewportRef} style={viewportStyle}>
            {canvas
              ? <div ref={holderRef} style={{ position: 'absolute', inset: 0 }} />
              : <img ref={img as RefObject<HTMLImageElement | null>} src={src || ''} alt="" draggable={false} onLoad={onLoad} style={imgStyle} data-testid={imgTestId} />}
          </div>
        </div>
      ) : children}
    </div>
  );
}
